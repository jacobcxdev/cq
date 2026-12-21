package codexdesktop

import (
	"encoding/json"
	"encoding/xml"
	"io"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jacobcxdev/cq/internal/agentcontext"
)

// Inspect the initial request once. Tool continuations have a separate,
// call-ID-bound path. Never import an arbitrary user item as an instruction,
// or forward a Responses transcript to a resumed ACP agent.
type geminiInputItem struct {
	Type, Role string
	Content    json.RawMessage
	Metadata   json.RawMessage `json:"internal_chat_message_metadata_passthrough"`
}

// Codex has already resolved overrides, application context and model
// changes. Use the current provider request, even for a pre-CQ chat. Only
// explicit developer text has this role. Ignore annotations and opaque data.
func geminiDeveloperItems(items []geminiInputItem) []geminiInstruction {
	var text []geminiInstruction
	for _, item := range items {
		if item.Type != "message" || item.Role != "developer" {
			continue
		}
		var parts []struct{ Type, Text string }
		if json.Unmarshal(item.Content, &parts) != nil {
			continue
		}
		var meta struct {
			Kinds []string `json:"content_item_kinds"`
		}
		classified := len(item.Metadata) != 0 && json.Unmarshal(item.Metadata, &meta) == nil && len(meta.Kinds) == len(parts)
		for i, part := range parts {
			if part.Type == "input_text" && part.Text != "" {
				entry := geminiInstruction{text: part.Text}
				if classified {
					entry.kind = meta.Kinds[i]
				}
				text = append(text, entry)
			}
		}
	}
	return text
}

type geminiUserBlocks struct {
	rules, environment string
	envFirst           bool
	text               []string
}

// Work backwards from the accepted input. A resumed thread can carry a full
// prefix, a compacted replacement or no item IDs. Only the most recent
// snapshot for each kind is relevant. Visible history has its own handoff.
func geminiBlocks(items []geminiInputItem) (out geminiUserBlocks) {
	current := true
	for i := len(items) - 1; i >= 0; i-- {
		m := items[i]
		if m.Type != "message" || m.Role != "user" {
			if m.Role == "assistant" || m.Type == "function_call" || m.Type == "custom_tool_call" {
				current = false
			}
			continue
		}
		var parts []struct{ Type, Text string }
		if json.Unmarshal(m.Content, &parts) != nil || len(parts) == 0 {
			break
		}
		if out.text == nil {
			if len(parts) == 1 && strings.HasPrefix(parts[0].Text, "<skill>") {
				continue
			}
			for _, p := range parts {
				if p.Type != "input_text" || strings.TrimSpace(p.Text) == "" {
					return geminiUserBlocks{}
				}
				out.text = append(out.text, p.Text)
			}
			continue
		}
		// Revalidate rule content against its actual files on any prefix.
		// Environment data must come from the current turn's context, never
		// a quoted or user-authored block from a prior turn.
		for j := len(parts) - 1; j >= 0; j-- {
			p := parts[j]
			if p.Type != "input_text" {
				continue
			}
			switch {
			case out.rules == "" && strings.HasPrefix(p.Text, "# AGENTS.md instructions"):
				out.rules = p.Text
			case current && out.environment == "" && strings.HasPrefix(p.Text, "<environment_context>"):
				out.environment = p.Text
				out.envFirst = out.rules != ""
			}
		}
		if out.rules != "" && out.environment != "" {
			break
		}
	}
	return out
}

// A user can type an identical wrapper. Reuse it only when every currently
// selected document matches in full and in order. A stale source list never
// selects a file for reading. Changed or removed rules use the fresh snapshot.
func (b geminiUserBlocks) matchesRules(set agentcontext.RuleSet, s geminiScope, cwd string) bool {
	header, body, ok := strings.Cut(b.rules, "\n\n<INSTRUCTIONS>\n")
	if !ok || len(set.Documents) == 0 || s.environmentDisabled || s.instructionSources != nil && len(s.instructionSources) != len(set.Documents) {
		return false
	}
	if header != "# AGENTS.md instructions" && (cwd == "" || header != "# AGENTS.md instructions for "+cwd && header != "# AGENTS.md instructions for "+s.cwd) {
		return false
	}
	body, ok = strings.CutSuffix(body, "</INSTRUCTIONS>")
	if !ok {
		return false
	}
	body = strings.TrimPrefix(body, "These AGENTS.md instructions replace all previously provided AGENTS.md instructions.\n\n")
	for i, d := range set.Documents {
		if s.instructionSources != nil && !s.sameSource(s.instructionSources[i], cwd, d.Path) {
			return false
		}
		body = strings.TrimSpace(body)
		if i > 0 {
			body = strings.TrimSpace(strings.TrimPrefix(body, "--- project-doc ---"))
		}
		content := strings.TrimSpace(d.Text)
		if content == "" || !strings.HasPrefix(body, content) {
			return false
		}
		body = body[len(content):]
	}
	return strings.TrimSpace(body) == ""
}

// Compare both spellings of a selected directory (e.g. /var and
// /private/var) without opening a path supplied by the renderer.
func (s geminiScope) sameSource(source, cwd, path string) bool {
	if filepath.Clean(source) == path {
		return true
	}
	rel, err := filepath.Rel(s.cwd, source)
	return err == nil && cwd != "" && filepath.Join(cwd, rel) == path
}

// An explicit selection can only narrow ordinary project discovery.
// Skip unselected documents before opening them, including stale files
// that now exceed the configured budget.
func (s geminiScope) loadInstructions(home, root, cwd string, budget *int) (agentcontext.RuleSet, error) {
	if s.instructionSources != nil && len(s.instructionSources) == 0 {
		return agentcontext.RuleSet{}, nil
	}
	return agentcontext.LoadSelectedInstructions(home, root, cwd, func(path string) bool {
		return s.instructionSources == nil || slices.ContainsFunc(s.instructionSources, func(source string) bool { return s.sameSource(source, cwd, path) })
	}, budget)
}

// This is user-level data. Enforcement comes exclusively from the current
// native scope. Never substitute an earlier workspace or elevation here.
func (b geminiUserBlocks) matchesEnvironment(scope geminiScope, cwd, shell string) bool {
	if !scope.directReads() || cwd == "" || scope.environmentID != "local" || b.environment == "" || !strings.HasSuffix(b.environment, "</environment_context>") {
		return false
	}
	var env struct {
		XMLName xml.Name `xml:"environment_context"`
		CWD     string   `xml:"cwd"`
		Shell   string   `xml:"shell"`
		Roots   []string `xml:"filesystem>workspace_roots>root"`
	}
	if !geminiEnvironmentXML(b.environment, scope.sandbox) || xml.Unmarshal([]byte(b.environment), &env) != nil || env.CWD != cwd && env.CWD != scope.cwd || env.Shell != shell {
		return false
	}
	var roots []string
	if json.Unmarshal(scope.roots, &roots) != nil || len(roots) != len(env.Roots) {
		return false
	}
	for i, r := range roots {
		if env.Roots[i] != r || !visibleGeminiPath(r) {
			return false
		}
	}
	return visibleGeminiPath(env.CWD)
}

// Ignore an unfamiliar representation and use accepted scope facts. In
// particular encoding/xml alone accepts extra elements or another root.
func geminiEnvironmentXML(text, sandbox string) bool {
	d := xml.NewDecoder(strings.NewReader(text))
	depth := 0
	inAgents := false
	write := false
	for {
		tok, err := d.Token()
		if err != nil {
			return false
		}
		switch v := tok.(type) {
		case xml.StartElement:
			if v.Name.Space != "" {
				return false
			}
			depth++
			attr := ""
			switch v.Name.Local {
			case "environment_context", "cwd", "shell", "current_date", "timezone", "filesystem", "workspace_roots", "root", "special", "path":
			case "subagents":
				if depth != 2 {
					return false
				}
				inAgents = true
			case "agent":
				if depth != 3 || len(v.Attr) != 1 || !strings.HasPrefix(v.Attr[0].Value, "/root/") || !inAgents {
					return false
				}
				attr = "name"
			case "permission_profile", "file_system":
				attr = "type"
				if len(v.Attr) != 1 {
					return false
				}
				profile, fs := "managed", "restricted"
				if sandbox == "dangerFullAccess" {
					profile, fs = "disabled", "unrestricted"
				}
				if v.Name.Local == "permission_profile" && v.Attr[0].Value != profile || v.Name.Local == "file_system" && v.Attr[0].Value != fs {
					return false
				}
			case "entry":
				attr = "access"
				if len(v.Attr) != 1 {
					return false
				}
				switch v.Attr[0].Value {
				case "write":
					write = true
				case "read", "none":
				default:
					return false
				}
			default:
				return false
			}
			if attr == "" && len(v.Attr) != 0 || attr != "" && v.Attr[0].Name != (xml.Name{Local: attr}) {
				return false
			}
		case xml.EndElement:
			if v.Name.Local == "subagents" {
				inAgents = false
			}
			depth--
			if depth == 0 {
				_, err = d.Token()
				return err == io.EOF && write == (sandbox == "workspaceWrite")
			}
		case xml.CharData:
		default:
			return false
		}
	}
}
