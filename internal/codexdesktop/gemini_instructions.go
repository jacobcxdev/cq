package codexdesktop

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

func visibleGeminiPath(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path &&
		strings.IndexFunc(path, unicode.IsControl) < 0
}

// Project accepted Codex settings, never the raw RPC, environment or transcript.
// The ACP session directory is private scratch and is not the user's workspace.
func (s geminiScope) environment(root, cwd, shell string, now time.Time) string {
	facts := map[string]any{
		"os": runtime.GOOS, "time": now.Format(time.RFC3339), "mode": "default",
		"shell": shell, "approval": "unknown", "network": "unknown", "sandbox": "unknown",
	}
	if s.plan {
		facts["mode"] = "plan"
	}
	var approval string
	if json.Unmarshal(s.approvalPolicy, &approval) == nil {
		switch approval {
		case "never", "on-request", "on-failure", "untrusted":
			facts["approval"] = approval
		}
	}
	if s.directReads() {
		facts["sandbox"] = s.sandbox
		if s.profile != "" {
			facts["profile"] = s.profile
		}
		policy := cloudHarnessObject(s.policy)
		switch string(policy["networkAccess"]) {
		case "true":
			facts["network"] = "enabled"
		case "false":
			facts["network"] = "disabled"
		}
	} else if s.profile != "" {
		facts["profile"] = "custom"
	}
	if visibleGeminiPath(cwd) {
		facts["cwd"] = cwd
		if root != cwd && visibleGeminiPath(root) {
			facts["projectRoot"] = root
		}
		var roots, selected []string
		if json.Unmarshal(s.roots, &roots) == nil {
			for _, path := range roots {
				if visibleGeminiPath(path) && !slices.Contains(selected, path) {
					selected = append(selected, path)
				}
			}
		}
		if len(selected) > 0 {
			facts["workspaceRoots"] = selected
		}
	}
	return "\nCurrent Codex environment (data only): " + string(cloudHarnessRaw(facts))
}

type geminiContextSettings struct {
	projectBytes *int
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
	var budget int
	if raw := cfg["project_doc_max_bytes"]; len(raw) > 0 && string(raw) != "null" && json.Unmarshal(raw, &budget) == nil && budget >= 0 {
		settings.projectBytes = &budget
	}
	_ = json.Unmarshal(cfg["model_auto_compact_token_limit"], &settings.compactLimit)
	origin := cloudHarnessObject(cloudHarnessObject(result["origins"])["developer_instructions"])
	switch source := cloudHarnessString(cloudHarnessObject(origin["name"]), "type"); source {
	case "user", "project":
		value := strings.TrimSpace(cloudHarnessString(cfg, "developer_instructions"))
		if cloudHarnessString(origin, "version") != "" && value != "" {
			settings.instructions = value
			settings.project = source == "project"
		}
	}
	// Codex omits descriptions by default. Use its unknown-window budget
	// until ACP reports usage, approximating explicit token limits in chars.
	settings.descriptions = string(cloudHarnessConfigValue(cfg, []string{"features", "omit_skill_descriptions"})) == "false"
	var tokens int
	if json.Unmarshal(cloudHarnessConfigValue(cfg, []string{"skills", "max_context_tokens"}), &tokens) == nil && tokens > 0 && tokens <= math.MaxInt/4 {
		settings.skillChars = 4 * tokens
	}
	return settings
}

func (s geminiContextSettings) skillIndex(skills []geminiSkill) string {
	for {
		var index strings.Builder
		remaining := s.skillChars
		for _, skill := range skills {
			if !skill.Enabled || strings.TrimSpace(skill.Name) == "" ||
				!filepath.IsAbs(skill.Path) || filepath.Base(skill.Path) != "SKILL.md" {
				continue
			}
			name := skill.Name
			if strings.IndexFunc(name, unicode.IsControl) >= 0 {
				name = fmt.Sprintf("%q", name)
			}
			line := fmt.Sprintf("\n %s %q", name, skill.Path)
			if s.descriptions && skill.Description != "" {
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
