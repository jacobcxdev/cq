package antigravity

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

// ACP v1 session selectors are identified by category, but setters require
// the agent's actual option ID. Each write returns a complete replacement.
type sessionConfig map[string]sessionSelect

type sessionSelect struct {
	id, current string
	values      []Model
}

func parseConfig(raw json.RawMessage) (sessionConfig, error) {
	type choice struct{ Value, Name string }
	var options []struct {
		ID, Category, Type string
		CurrentValue       json.RawMessage
		Options            []struct {
			choice
			Group   string
			Options []choice
		}
	}
	if json.Unmarshal(raw, &options) != nil {
		return nil, errProtocol
	}
	cfg := sessionConfig{}
	for _, option := range options {
		key := option.Category
		if key == "" {
			key = option.ID
		}
		if key != "model" && key != "thought_level" && key != "mode" || cfg[key].id != "" {
			continue
		}
		s := sessionSelect{id: option.ID}
		if option.Type != "select" || s.id == "" || json.Unmarshal(option.CurrentValue, &s.current) != nil || s.current == "" {
			return nil, errProtocol
		}
		for _, item := range option.Options {
			if item.Group == "" {
				s.values = append(s.values, Model{ID: item.Value, Name: item.Name})
				continue
			}
			for _, v := range item.Options {
				s.values = append(s.values, Model{ID: v.Value, Name: v.Name})
			}
		}
		if !hasModel(s.values, s.current) {
			return nil, errProtocol
		}
		cfg[key] = s
	}
	return cfg, nil
}

func hasModel(models []Model, id string) bool {
	return slices.ContainsFunc(models, func(m Model) bool { return m.ID == id })
}

// Legacy model IDs encode familiar levels as suffixes. The config API
// supplies a separate list and can introduce levels unknown to CQ.
func legacyEffort(level string) bool {
	switch level {
	case "none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra", "persistent":
		return true
	}
	return false
}

func (c *client) pickerModels() []Model {
	thought := c.config["thought_level"]
	if thought.current == "" {
		return c.models
	}
	// Levels apply only to the selected model. Never invent a cross product
	// or overwrite a real variant. The picker uses the first level as default.
	var models []Model
	for _, model := range c.models {
		i := strings.LastIndexByte(model.ID, '-')
		if model.ID != c.config["model"].current || legacyEffort(model.ID[i+1:]) {
			models = append(models, model)
			continue
		}
		first := len(models)
		add := func(level string) {
			id := model.ID + "-" + level
			if level != "" && modelID.MatchString(id) && !hasModel(c.models, id) && !hasModel(models[first:], id) {
				models = append(models, Model{ID: id, Name: model.Name, Effort: level})
			}
		}
		add(thought.current)
		for _, level := range thought.values {
			add(level.ID)
		}
		if len(models) == first {
			models = append(models, model)
		}
	}
	return models
}

func (c *client) setConfig(key, value string) error {
	s := c.config[key]
	if s.current == value {
		return nil
	}
	return c.sendConfig(key, value)
}

func (c *client) sendConfig(key, value string) error {
	s := c.config[key]
	if !hasModel(s.values, value) {
		return ErrModelUnavailable
	}
	var result struct{ ConfigOptions json.RawMessage }
	err := c.call("session/set_config_option", fields{"sessionId": c.id, "configId": s.id, "value": value}, &result)
	if errors.Is(err, errTurn) {
		return ErrModelUnavailable
	}
	if err != nil {
		return err
	}
	next, err := parseConfig(result.ConfigOptions)
	if err != nil || next[key].id != s.id || next[key].current != value {
		return errProtocol
	}
	c.config = next
	return nil
}

func (c *client) selectConfigModel(id string) error {
	var effort string
	if !hasModel(c.models, id) {
		// A level may contain hyphens. Match the longest offered model
		// prefix, then let setConfig verify the level for that model.
		base := ""
		for _, model := range c.models {
			if len(model.ID) > len(base) && strings.HasPrefix(id, model.ID+"-") {
				base = model.ID
			}
		}
		if base == "" || len(base)+1 >= len(id) {
			return ErrModelUnavailable
		}
		id, effort = base, id[len(base)+1:]
	}
	mode := c.config["mode"]
	if mode.id != "" {
		if !hasModel(mode.values, "default") {
			return ErrPermissionDenied
		}
		if err := c.setConfig("mode", "default"); err != nil {
			return err
		}
	} else if c.mode != "" && c.mode != "default" {
		if err := c.call("session/set_mode", fields{"sessionId": c.id, "modeId": "default"}, nil); err != nil {
			return err
		}
	}
	if err := c.setConfig("model", id); err != nil {
		return err
	}
	if effort != "" {
		if err := c.setConfig("thought_level", effort); err != nil {
			return err
		}
	}
	if got := c.config["mode"]; (mode.id != "" || got.id != "") && got.current != "default" {
		return ErrPermissionDenied
	}
	if c.config["model"].current != id {
		return ErrModelUnavailable
	}
	return nil
}
