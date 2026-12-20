package dots

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

type geminiContextSettings struct {
	instructions string
	project      bool
	compactLimit int64
	descriptions bool
	skillChars   int
}

// Resolve the effective project settings through Codex, including its trust
// decisions. Never read session logs or forward the config object to ACP.
func (t geminiTurn) contextSettings(ctx context.Context, cwd string) geminiContextSettings {
	lookup, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	params := map[string]any{"includeLayers": false}
	if cwd != "" {
		params["cwd"] = cwd
	}
	result, err := t.call(lookup, "config/read", params)
	if err != nil {
		return geminiSettings(nil)
	}
	return geminiSettings(result)
}

func geminiSettings(result cloudMessage) geminiContextSettings {
	cfg := cloudHarnessObject(result["config"])
	settings := geminiContextSettings{skillChars: 8000}
	_ = json.Unmarshal(cfg["model_auto_compact_token_limit"], &settings.compactLimit)
	origin := cloudHarnessObject(cloudHarnessObject(result["origins"])["developer_instructions"])
	switch source := cloudHarnessString(cloudHarnessObject(origin["name"]), "type"); source {
	case "user", "project":
		value := strings.TrimSpace(cloudHarnessString(cfg, "developer_instructions"))
		if cloudHarnessString(origin, "version") != "" && value != "" && len(value) <= 32<<10 && !geminiHistorySensitive.MatchString(value) {
			settings.instructions = value
			settings.project = source == "project"
		}
	}
	// Codex omits descriptions by default. Use its unknown-window budget
	// until ACP reports usage, approximating explicit token limits in chars.
	settings.descriptions = string(cloudHarnessConfigValue(cfg, []string{"features", "omit_skill_descriptions"})) == "false"
	var tokens int
	if json.Unmarshal(cloudHarnessConfigValue(cfg, []string{"skills", "max_context_tokens"}), &tokens) == nil && tokens > 0 && tokens <= 10000 {
		settings.skillChars = 4 * tokens
	}
	return settings
}

func (s geminiContextSettings) skillIndex(skills []geminiSkill) string {
	for {
		var index strings.Builder
		remaining := s.skillChars
		for _, skill := range skills {
			// Scan path components separately. A long path alone must not
			// look like a single opaque credential.
			pathWords := strings.ReplaceAll(filepath.ToSlash(skill.Path), "/", " ")
			if !skill.Enabled || !geminiHostName.MatchString(skill.Name) ||
				!filepath.IsAbs(skill.Path) || filepath.Base(skill.Path) != "SKILL.md" ||
				geminiHistorySensitive.MatchString(skill.Name+" "+pathWords) {
				continue
			}
			line := fmt.Sprintf("\n %s %q", skill.Name, skill.Path)
			if s.descriptions && skill.Description != "" && !geminiHistorySensitive.MatchString(skill.Description) {
				line += fmt.Sprintf(" %q", skill.Description)
			}
			remaining -= utf8.RuneCountInString(line)
			if remaining < 0 {
				if !s.descriptions {
					return index.String() + "\n More skills available via codex_skills."
				}
				break
			}
			index.WriteString(line)
		}
		if remaining >= 0 {
			return index.String()
		}
		// Keep names and locations before spending space on descriptions.
		s.descriptions = false
	}
}
