package antigravity

import (
	"bufio"
	"encoding/json"
	"io"
	"strconv"
	"strings"
)

// Print-mode events also carry user text, tool data, and thought metadata.
// Only public agent_response deltas and the terminal response are displayable.
func readOrchestrator(r io.Reader, req Request, totals *TurnUsage, emit func(string) error) (string, error) {
	return newOrchestratorStream(r).read(req, totals, emit)
}

type orchestratorStream struct {
	*bufio.Scanner
	initialised bool
}

func newOrchestratorStream(r io.Reader) *orchestratorStream {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(nil, 16<<20)
	return &orchestratorStream{Scanner: scanner}
}

func (scanner *orchestratorStream) read(req Request, totals *TurnUsage, emit func(string) error) (string, error) {
	id := ""
	step := -1
	// The terminal usage covers the whole conversation. On resume the
	// stream contains only this prompt's steps, including both roles.
	usage := make(map[int]TurnUsage)
	var pending string
	sent := false
	flush := func() error {
		if pending == "" {
			return nil
		}
		if !sent && strings.TrimSpace(pending) == quotaWarning {
			return errUsageLimit
		}
		text := pending
		pending, sent = "", true
		return emit(text)
	}
	initialised := scanner.initialised
	for scanner.Scan() {
		var event struct {
			Event string
			Step  struct {
				ID    string `json:"conversation_id"`
				Type  string `json:"step_type"`
				Index int    `json:"step_index"`
				Text  string `json:"text_delta"`
				State string
				Tool  string `json:"tool_name"`
				Usage json.RawMessage
			} `json:"step_update"`
			Result struct {
				ID                      string `json:"conversation_id"`
				Status, Response, Error string
				Usage                   json.RawMessage
			}
		}
		if json.Unmarshal(scanner.Bytes(), &event) != nil {
			return "", errProtocol
		}
		switch event.Event {
		case "init":
			if initialised {
				return "", errProtocol
			}
			initialised, scanner.initialised = true, true
		case "step_update":
			s := event.Step
			if !initialised || !sessionID.MatchString(s.ID) || id != "" && id != s.ID || req.SessionID != "" && s.ID != req.SessionID {
				return "", errProtocol
			}
			id = s.ID
			if req.SessionID != "" && s.State == "DONE" && len(s.Usage) > 0 {
				usage[s.Index] = orchestratorUsage(s.Usage)
			}
			if s.Type == "tool" && req.OnTool != nil {
				status := "in_progress"
				if s.State == "DONE" {
					status = "completed"
				}
				req.OnTool(ToolUpdate{ID: strconv.Itoa(s.Index), Title: s.Tool, Kind: "execute", Status: status})
			}
			if s.Type != "agent_response" {
				continue
			}
			if step != s.Index {
				if err := flush(); err != nil {
					return "", err
				}
				if sent && req.OnMessageBoundary != nil {
					req.OnMessageBoundary()
				}
				step, sent = s.Index, false
			}
			pending += s.Text
			if !sent && len(pending) <= 256 && strings.HasPrefix(quotaWarning, strings.TrimSpace(pending)) {
				continue
			}
			if err := flush(); err != nil {
				return "", err
			}
		case "result":
			result := event.Result
			if strings.TrimSpace(result.Response) == quotaWarning || strings.Contains(result.Error, "RESOURCE_EXHAUSTED") {
				return "", errUsageLimit
			}
			if result.Status != "SUCCESS" {
				// The CLI may only report an unknown model when its
				// catalogue lookup failed. Do not infer a DNS failure from
				// that alone, or relay arbitrary provider text into the chat.
				switch {
				case strings.Contains(result.Error, "dial tcp: lookup "), strings.Contains(result.Error, "no such host"):
					return "", ToolError("Antigravity reported a DNS lookup failure. Check connectivity and the last action before retrying.")
				case strings.Contains(result.Error, "unknown model key"):
					return "", ToolError("Antigravity could not resolve the selected model. Check connectivity and model availability before retrying.")
				}
				return "", errTurn
			}
			if !initialised || !sessionID.MatchString(result.ID) || id != "" && result.ID != id || req.SessionID != "" && result.ID != req.SessionID {
				return "", errProtocol
			}
			if req.SessionID == "" {
				*totals = orchestratorUsage(result.Usage)
			} else {
				for _, u := range usage {
					if u.TotalTokens == 0 || totals.TotalTokens > 1<<48-u.TotalTokens {
						*totals = TurnUsage{}
						break
					}
					totals.InputTokens += u.InputTokens
					totals.OutputTokens += u.OutputTokens
					totals.ThoughtTokens += u.ThoughtTokens
					totals.CachedReadTokens += u.CachedReadTokens
					totals.TotalTokens += u.TotalTokens
				}
			}
			if !sent && pending == "" {
				if strings.TrimSpace(result.Response) == "" {
					return "", errTurn
				}
				return result.ID, emit(result.Response)
			}
			return result.ID, flush()
		}
	}
	return "", ErrDisconnected
}

// The CLI reports cache reads separately from input_tokens and total_tokens.
// Codex counts them as part of input. Invalid telemetry cannot fail a reply.
func orchestratorUsage(raw json.RawMessage) TurnUsage {
	var u struct {
		Input    int64 `json:"input_tokens"`
		Output   int64 `json:"output_tokens"`
		Cached   int64 `json:"cache_read_tokens"`
		Thoughts int64 `json:"thinking_tokens"`
		Total    int64 `json:"total_tokens"`
	}
	if json.Unmarshal(raw, &u) != nil || u.Total <= 0 || u.Total > 1<<48 ||
		min(u.Input, u.Output, u.Cached, u.Thoughts) < 0 || max(u.Input, u.Output, u.Thoughts) > u.Total || u.Cached > 1<<48-u.Total {
		return TurnUsage{}
	}
	return TurnUsage{InputTokens: u.Input + u.Cached, OutputTokens: u.Output, CachedReadTokens: u.Cached, ThoughtTokens: u.Thoughts, TotalTokens: u.Total + u.Cached}
}
