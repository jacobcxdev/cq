package zcode

import (
	"context"
	"encoding/json"
	"regexp"
)

// Accept only public static JSON assets. The document also describes API
// endpoints and request mappings, neither of which controls CQ's transport.
var providerAssetURL = regexp.MustCompile(`^https://cdn-zcode\.z\.ai/zcode/assets/[A-Za-z0-9_-]+\.json$`)

type catalogueRule struct {
	Match  string `json:"modelMatch"`
	Config struct {
		Properties struct {
			ContextWindow int `json:"contextWindow"`
			InputFormat   struct {
				Image *bool `json:"supportsImage"`
			} `json:"inputFormat"`
		} `json:"properties"`
		Options struct {
			MaxOutput struct {
				Max int `json:"max"`
			} `json:"maxOutputTokens"`
			Reasoning struct {
				Values []string `json:"values"`
			} `json:"reasoningLevel"`
		} `json:"optionSpecs"`
	} `json:"config"`
}

func (c *ModelCatalogue) fetchProviderAsset(ctx context.Context, target string) (*modelCatalogueSnapshot, error) {
	if !providerAssetURL.MatchString(target) {
		return nil, &Error{Code: "model_catalogue_invalid_response"}
	}
	data, err := c.readCatalogue(ctx, target, false)
	if err != nil {
		return nil, err
	}
	var asset struct {
		SchemaVersion int `json:"schemaVersion"`
		Config        struct {
			Providers struct {
				Rules []struct {
					ID     string `json:"providerId"`
					Config struct {
						IDs []string `json:"builtinModelIds"`
					} `json:"config"`
				} `json:"providerRules"`
			} `json:"providerConfigRules"`
			Models struct {
				Rules []catalogueRule `json:"modelRules"`
			} `json:"modelConfigRules"`
		} `json:"config"`
	}
	if json.Unmarshal(data, &asset) != nil || asset.SchemaVersion != 1 {
		return nil, &Error{Code: "model_catalogue_invalid_response"}
	}
	snapshot := &modelCatalogueSnapshot{models: map[string]string{}}
	for _, provider := range asset.Config.Providers.Rules {
		switch provider.ID {
		case "account:zai-individual-coding-plan", "account:zai-team-coding-plan", "account:zai-start-plan":
			for _, id := range provider.Config.IDs {
				if err := snapshot.add(ModelDefinition{ID: id, Name: id}); err != nil {
					return nil, err
				}
			}
		}
	}
	if len(snapshot.models) == 0 || len(snapshot.models) > 256 || len(asset.Config.Models.Rules) > 512 {
		return nil, &Error{Code: "model_catalogue_invalid_response"}
	}
	// Later, more specific rules override only the fields they supply.
	for _, rule := range asset.Config.Models.Rules {
		if ctx.Err() != nil {
			return nil, &Error{Code: "model_catalogue_cancelled"}
		}
		if rule.Match == "" || len(rule.Match) > 512 {
			continue
		}
		match, err := regexp.Compile("(?i)^(?:" + rule.Match + ")$")
		if err != nil {
			continue
		}
		for i := range snapshot.definitions {
			model := &snapshot.definitions[i]
			if !match.MatchString(model.ID) {
				continue
			}
			if n := rule.Config.Properties.ContextWindow; n > 0 {
				model.ContextWindow = n
			}
			if image := rule.Config.Properties.InputFormat.Image; image != nil {
				model.Vision = *image
			}
			if n := rule.Config.Options.MaxOutput.Max; n > 0 {
				model.MaxOutputTokens = n
			}
			if values := rule.Config.Options.Reasoning.Values; values != nil {
				model.ReasoningLevels = values
			}
		}
	}
	return snapshot, nil
}
