package proxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
)

type codexAppServerMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

func awaitCodexAppServerResponse(decoder *json.Decoder, id int) (json.RawMessage, error) {
	for {
		message, err := decodeCodexAppServerMessage(decoder)
		if err != nil {
			return nil, err
		}
		if string(message.ID) != strconv.Itoa(id) {
			continue
		}
		if len(message.Error) != 0 && string(message.Error) != "null" {
			return nil, errors.New("Codex app-server request failed")
		}
		return message.Result, nil
	}
}

func awaitCodexAppServerTurn(decoder *json.Decoder, id int, threadID string) error {
	responseSeen := false
	completed := false
	for !responseSeen || !completed {
		message, err := decodeCodexAppServerMessage(decoder)
		if err != nil {
			return err
		}
		if string(message.ID) == strconv.Itoa(id) {
			if len(message.Error) != 0 && string(message.Error) != "null" {
				return errors.New("Codex app-server turn request failed")
			}
			responseSeen = true
		}
		if message.Method != "turn/completed" {
			continue
		}
		var notification struct {
			ThreadID string `json:"threadId"`
			Turn     struct {
				Status string          `json:"status"`
				Error  json.RawMessage `json:"error"`
			} `json:"turn"`
		}
		if err := json.Unmarshal(message.Params, &notification); err != nil || notification.ThreadID != threadID {
			continue
		}
		if notification.Turn.Status != "completed" {
			return errors.New("Codex app-server turn did not complete")
		}
		completed = true
	}
	return nil
}

func awaitCodexAppServerTextTurn(decoder *json.Decoder, id int, threadID, expectedText string) error {
	responseSeen := false
	textSeen := false
	for {
		message, err := decodeCodexAppServerMessage(decoder)
		if err != nil {
			return err
		}
		if string(message.ID) == strconv.Itoa(id) {
			if len(message.Error) != 0 && string(message.Error) != "null" {
				return errors.New("Codex app-server text turn request failed")
			}
			responseSeen = true
		}
		switch message.Method {
		case "item/completed":
			var notification struct {
				ThreadID string `json:"threadId"`
				Item     struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"item"`
			}
			if json.Unmarshal(message.Params, &notification) == nil && notification.ThreadID == threadID && notification.Item.Type == "agentMessage" && notification.Item.Text == expectedText {
				textSeen = true
			}
		case "turn/completed":
			var notification struct {
				ThreadID string `json:"threadId"`
				Turn     struct {
					Status string `json:"status"`
				} `json:"turn"`
			}
			if json.Unmarshal(message.Params, &notification) != nil || notification.ThreadID != threadID {
				continue
			}
			if notification.Turn.Status != "completed" {
				return errors.New("Codex app-server text turn did not complete")
			}
			if !responseSeen || !textSeen {
				return fmt.Errorf("Codex app-server text turn evidence incomplete: response=%t text=%t", responseSeen, textSeen)
			}
			return nil
		}
	}
}

func awaitCodexAppServerToolTurn(decoder *json.Decoder, id int, threadID, finalText string) error {
	responseSeen := false
	toolSeen := false
	continuationSeen := false
	agentTextBytes := 0
	for {
		message, err := decodeCodexAppServerMessage(decoder)
		if err != nil {
			return err
		}
		if string(message.ID) == strconv.Itoa(id) {
			if len(message.Error) != 0 && string(message.Error) != "null" {
				return errors.New("Codex app-server tool turn request failed")
			}
			responseSeen = true
		}
		switch message.Method {
		case "item/completed":
			var notification struct {
				ThreadID string `json:"threadId"`
				Item     struct {
					Type     string `json:"type"`
					Text     string `json:"text"`
					Status   string `json:"status"`
					ExitCode *int   `json:"exitCode"`
				} `json:"item"`
			}
			if json.Unmarshal(message.Params, &notification) != nil || notification.ThreadID != threadID {
				continue
			}
			switch notification.Item.Type {
			case "agentMessage":
				agentTextBytes += len(notification.Item.Text)
				if notification.Item.Text == finalText {
					if !toolSeen {
						return errors.New("Codex app-server continuation arrived before tool execution")
					}
					continuationSeen = true
				}
			case "commandExecution":
				if notification.Item.Status != "completed" || notification.Item.ExitCode == nil || *notification.Item.ExitCode != 0 {
					return errors.New("Codex app-server tool execution failed")
				}
				toolSeen = true
			}
		case "turn/completed":
			var notification struct {
				ThreadID string `json:"threadId"`
				Turn     struct {
					Status string `json:"status"`
				} `json:"turn"`
			}
			if json.Unmarshal(message.Params, &notification) != nil || notification.ThreadID != threadID {
				continue
			}
			if notification.Turn.Status != "completed" {
				return errors.New("Codex app-server tool turn did not complete")
			}
			if !responseSeen || !toolSeen || !continuationSeen {
				return fmt.Errorf(
					"Codex app-server tool turn evidence incomplete: response=%t tool=%t continuation=%t agent_text_bytes=%d",
					responseSeen,
					toolSeen,
					continuationSeen,
					agentTextBytes,
				)
			}
			return nil
		}
	}
}

var errCodexAppServerResponseRead = errors.New("read Codex app-server response")

func decodeCodexAppServerMessage(decoder *json.Decoder) (codexAppServerMessage, error) {
	var message codexAppServerMessage
	if err := decoder.Decode(&message); err != nil {
		return message, errCodexAppServerResponseRead
	}
	if message.Method == "error" {
		return message, fmt.Errorf("Codex app-server reported an error: %s", codexAppServerSafeErrorClassification(message.Params))
	}
	return message, nil
}

func codexAppServerSafeErrorClassification(params json.RawMessage) string {
	var notification struct {
		Error struct {
			CodexErrorInfo json.RawMessage `json:"codexErrorInfo"`
			Message        string          `json:"message"`
		} `json:"error"`
		WillRetry bool `json:"willRetry"`
	}
	if json.Unmarshal(params, &notification) != nil {
		return "unknown will_retry=unknown"
	}
	classification := "unknown"
	var name string
	if json.Unmarshal(notification.Error.CodexErrorInfo, &name) == nil {
		switch name {
		case "contextWindowExceeded", "sessionBudgetExceeded", "usageLimitExceeded", "serverOverloaded", "cyberPolicy", "misalignmentPolicyViolation", "internalServerError", "unauthorized", "badRequest", "threadRollbackFailed", "sandboxError", "other":
			classification = name
		}
	} else {
		var connection map[string]struct {
			HTTPStatusCode *uint16 `json:"httpStatusCode"`
		}
		if json.Unmarshal(notification.Error.CodexErrorInfo, &connection) == nil && len(connection) == 1 {
			for kind, detail := range connection {
				switch kind {
				case "httpConnectionFailed", "responseStreamConnectionFailed", "responseStreamDisconnected", "responseTooManyFailedAttempts":
					status := "unknown"
					if detail.HTTPStatusCode != nil {
						status = strconv.Itoa(int(*detail.HTTPStatusCode))
					}
					classification = kind + "(status=" + status + ")"
				}
			}
		}
	}
	return classification + " will_retry=" + strconv.FormatBool(notification.WillRetry) + " message=" + codexAppServerSafeMessageClassification(notification.Error.Message)
}

func codexAppServerSafeMessageClassification(message string) string {
	lower := strings.ToLower(message)
	classes := make([]string, 0, 8)
	if strings.Contains(lower, "usage limit has been reached") || strings.Contains(lower, "you've hit your usage limit") ||
		strings.Contains(lower, "usage_limit_reached") {
		classes = append(classes, "usage_limit_reached")
	}
	if strings.Contains(lower, "websocket") && (strings.Contains(lower, "closed") || strings.Contains(lower, "disconnect")) {
		classes = append(classes, "websocket_closed")
	}
	if strings.Contains(lower, "before response.completed") || strings.Contains(lower, "before completion") {
		classes = append(classes, "response_incomplete")
	}
	for _, status := range []string{"401", "403", "502", "503"} {
		if strings.Contains(lower, "status "+status) || strings.Contains(lower, "status="+status) {
			classes = append(classes, "status_"+status)
		}
	}
	if strings.Contains(lower, "authentication required") || strings.Contains(lower, "login required") || strings.Contains(lower, "not logged in") {
		classes = append(classes, "auth_required")
	}
	if strings.Contains(lower, "refresh token") {
		classes = append(classes, "refresh_token")
	}
	if strings.Contains(lower, "failed to refresh") || strings.Contains(lower, "refresh failed") {
		classes = append(classes, "refresh_failed")
	}
	if strings.Contains(lower, "expired") && (strings.Contains(lower, "auth") || strings.Contains(lower, "token")) {
		classes = append(classes, "auth_expired")
	}
	if strings.Contains(lower, "unauthorized") {
		classes = append(classes, "unauthorized")
	}
	if strings.Contains(lower, "forbidden") {
		classes = append(classes, "forbidden")
	}
	if len(classes) == 0 {
		keywords := make([]string, 0, 8)
		for _, keyword := range []string{
			"access", "account", "api", "associated", "audience", "auth", "bearer", "chatgpt", "claim", "config", "credential",
			"decode", "environment", "error", "exchange", "expired", "failed", "file", "invalid", "issuer", "key", "load", "login",
			"mismatch", "missing", "oauth", "obtain", "openai", "parse", "permission", "provided", "refresh", "required", "sandbox",
			"scope", "signed", "stored", "token", "unable", "unknown", "unsupported", "valid",
		} {
			if strings.Contains(lower, keyword) {
				keywords = append(keywords, keyword)
			}
		}
		if len(keywords) == 0 {
			return "unclassified"
		}
		return "keywords_" + strings.Join(keywords, "_")
	}
	return strings.Join(classes, ",")
}

func TestDecodeCodexAppServerMessageReportsSafeErrorClassification(t *testing.T) {
	decoder := json.NewDecoder(strings.NewReader(`{"method":"error","params":{"error":{"message":"must-not-appear websocket closed by server before response.completed unexpected status 502 Bad Gateway","additionalDetails":"must-not-appear","codexErrorInfo":{"responseStreamDisconnected":{"httpStatusCode":502}}},"threadId":"private","turnId":"private","willRetry":false}}`))
	_, err := decodeCodexAppServerMessage(decoder)
	if err == nil || !strings.Contains(err.Error(), "responseStreamDisconnected(status=502)") || !strings.Contains(err.Error(), "will_retry=false") ||
		!strings.Contains(err.Error(), "message=websocket_closed,response_incomplete,status_502") {
		t.Fatalf("safe app-server error classification missing: %v", err)
	}
	if strings.Contains(err.Error(), "must-not-appear") || strings.Contains(err.Error(), "private") {
		t.Fatalf("app-server error leaked private details: %v", err)
	}
}

func TestCodexAppServerSafeMessageClassificationReportsAuthWithoutRawMessage(t *testing.T) {
	private := "must-not-appear"
	got := codexAppServerSafeMessageClassification(private + " authentication required: failed to refresh refresh token")
	if got != "auth_required,refresh_token,refresh_failed" || strings.Contains(got, private) {
		t.Fatalf("safe auth classification = %q", got)
	}
}

func TestAwaitCodexAppServerToolTurnRequiresOrderedEvidence(t *testing.T) {
	stream := strings.Join([]string{
		`{"id":3,"result":{"turn":{"id":"turn-1"}}}`,
		`{"method":"item/completed","params":{"threadId":"thread-1","turnId":"turn-1","item":{"id":"command-1","type":"commandExecution","command":"read message","commandActions":[],"cwd":"/tmp","status":"completed","exitCode":0}}}`,
		`{"method":"item/completed","params":{"threadId":"thread-1","turnId":"turn-1","item":{"id":"message-2","type":"agentMessage","text":"LIVE-APP-SERVER-TOOL-PONG"}}}`,
		`{"method":"turn/completed","params":{"threadId":"thread-1","turn":{"id":"turn-1","items":[],"status":"completed"}}}`,
	}, "\n")
	decoder := json.NewDecoder(strings.NewReader(stream))
	if err := awaitCodexAppServerToolTurn(decoder, 3, "thread-1", "LIVE-APP-SERVER-TOOL-PONG"); err != nil {
		t.Fatalf("ordered app-server tool turn: %v", err)
	}
}

func TestAwaitCodexAppServerToolTurnRejectsContinuationBeforeTool(t *testing.T) {
	stream := strings.Join([]string{
		`{"id":3,"result":{"turn":{"id":"turn-1"}}}`,
		`{"method":"item/completed","params":{"threadId":"thread-1","turnId":"turn-1","item":{"id":"message-2","type":"agentMessage","text":"LIVE-APP-SERVER-TOOL-PONG"}}}`,
		`{"method":"turn/completed","params":{"threadId":"thread-1","turn":{"id":"turn-1","items":[],"status":"completed"}}}`,
	}, "\n")
	decoder := json.NewDecoder(strings.NewReader(stream))
	if err := awaitCodexAppServerToolTurn(decoder, 3, "thread-1", "LIVE-APP-SERVER-TOOL-PONG"); err == nil {
		t.Fatal("app-server continuation before tool succeeded")
	}
}

func TestAwaitCodexAppServerTextTurnRequiresExactText(t *testing.T) {
	stream := strings.Join([]string{
		`{"id":3,"result":{"turn":{"id":"turn-1"}}}`,
		`{"method":"item/completed","params":{"threadId":"thread-1","turnId":"turn-1","item":{"id":"message-1","type":"agentMessage","text":"LIVE-APP-SERVER-STARTING"}}}`,
		`{"method":"turn/completed","params":{"threadId":"thread-1","turn":{"id":"turn-1","items":[],"status":"completed"}}}`,
	}, "\n")
	decoder := json.NewDecoder(strings.NewReader(stream))
	if err := awaitCodexAppServerTextTurn(decoder, 3, "thread-1", "LIVE-APP-SERVER-STARTING"); err != nil {
		t.Fatalf("app-server text turn: %v", err)
	}
}
