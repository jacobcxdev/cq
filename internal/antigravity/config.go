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

// Match the exact effort spellings recognised by the Desktop picker.
func configEffort(level string) bool {
	switch level {
	case "minimal", "low", "medium", "high", "xhigh":
		return true
	}
	return false
}

func (c *client) pickerModels() []Model {
	thought := c.config["thought_level"]
	if !configEffort(thought.current) {
		return c.models
	}
	// Levels apply only to the selected model. Never invent a cross product
	// or overwrite a real variant. The picker uses the first level as default.
	var models []Model
	for _, model := range c.models {
		i := strings.LastIndexByte(model.ID, '-')
		if model.ID != c.config["model"].current || configEffort(model.ID[i+1:]) {
			models = append(models, model)
			continue
		}
		first := len(models)
		add := func(level string) {
			id := model.ID + "-" + level
			if configEffort(level) && modelID.MatchString(id) && !hasModel(c.models, id) && !hasModel(models[first:], id) {
				models = append(models, Model{ID: id, Name: model.Name})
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
		i := strings.LastIndexByte(id, '-')
		if i <= 0 || !configEffort(id[i+1:]) || !hasModel(c.models, id[:i]) {
			return ErrModelUnavailable
		}
		id, effort = id[:i], id[i+1:]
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
