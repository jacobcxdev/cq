package antigravity

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestAssistantNonTextOutput(t *testing.T) {
	var text strings.Builder
	c := client{id: "active", emit: func(delta string) error { text.WriteString(delta); return nil }}
	chunk := func(session, kind string) message {
		var msg message
		msg.Method = "session/update"
		msg.Params.SessionID = session
		msg.Params.Update.SessionUpdate = "agent_message_chunk"
		msg.Params.Update.Content, _ = json.Marshal(fields{"type": kind, "text": "visible", "uri": "file:///PRIVATE", "data": "PRIVATE", "name": "PRIVATE", "resource": fields{"uri": "file:///PRIVATE", "text": "PRIVATE"}})
		return msg
	}
	if err := c.receive(chunk("active", "image")); err != nil {
		t.Fatal(err)
	}
	c.prompting.Store(true)
	if err := c.receive(chunk("other", "image")); err != nil || text.Len() != 0 {
		t.Fatal("accepted replay or foreign output")
	}
	for _, kind := range []string{"text", "image", "audio", "resource", "resource_link", "future-format-PRIVATE", "text"} {
		if err := c.receive(chunk("active", kind)); err != nil {
			t.Fatal(err)
		}
	}
	got := text.String()
	if !c.text || !strings.HasPrefix(got, "visible") || !strings.HasSuffix(got, "visible") || strings.Count(got, "cannot display") != 5 || strings.Contains(got, "PRIVATE") || !strings.Contains(got, "image") || !strings.Contains(got, "audio") || !strings.Contains(got, "resource link") {
		t.Fatal("non-text output was lost, exposed raw content, or swallowed surrounding text")
	}
	c.text = false
	text.Reset()
	if err := c.receive(chunk("active", "image")); err != nil || !c.text || text.Len() == 0 {
		t.Fatal("standalone image had no explicit notice")
	}
	failed := errors.New("closed")
	c.emit = func(string) error { return failed }
	if !errors.Is(c.receive(chunk("active", "image")), failed) {
		t.Fatal("write failure lost")
	}
	if !errors.Is(c.receive(chunk("active", "")), errProtocol) {
		t.Fatal("accepted malformed content")
	}
}

// agy can return a warning as an ordinary assistant message with end_turn.
// Only the complete, standalone warning is a failed response.
func TestAssistantQuotaWarning(t *testing.T) {
	const warning = "⚠ RESOURCE_EXHAUSTED (code 429): Resource has been exhausted (e.g. check quota)."
	for _, tc := range []struct {
		name   string
		chunks []string
		limit  bool
	}{
		{"standalone", []string{warning}, true},
		{"after-progress", []string{warning[:9], warning[9:]}, true},
		{"after-tool", []string{warning}, true},
		{"chunked", []string{"\n", "⚠ ", "RESOURCE_", warning[len("⚠ RESOURCE_"):], "\n"}, true},
		{"quoted", []string{"The CLI printed ", warning}, false},
		{"explained", []string{warning, "\nCheck the limits."}, false},
		{"partial", []string{"⚠ RESOURCE_"}, false},
		{"ordinary", []string{"⚠ ", "Use the backup."}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := make(chan message, len(tc.chunks)+3)
			var prior, finalID string
			if tc.name == "after-progress" || tc.name == "after-tool" {
				prior = "Found the missing entry."
				var m message
				m.Method = "session/update"
				m.Params.SessionID = "active"
				m.Params.Update.SessionUpdate = "agent_message_chunk"
				m.Params.Update.Content, _ = json.Marshal(fields{"type": "text", "text": prior})
				if tc.name == "after-progress" {
					m.Params.Update.MessageID = "first"
					finalID = "last"
				}
				in <- m
				if tc.name == "after-tool" {
					m.Params.Update.SessionUpdate = "tool_call"
					m.Params.Update.ToolCallID = "call"
					in <- m
				}
			}
			for _, delta := range tc.chunks {
				var m message
				m.Method = "session/update"
				m.Params.SessionID = "active"
				m.Params.Update.SessionUpdate = "agent_message_chunk"
				m.Params.Update.MessageID = finalID
				m.Params.Update.Content, _ = json.Marshal(fields{"type": "text", "text": delta})
				in <- m
			}
			in <- message{ID: json.RawMessage("1"), Result: json.RawMessage(`{"stopReason":"end_turn"}`)}
			close(in)
			var out strings.Builder
			c := client{ctx: t.Context(), id: "active", in: probeWriteCloser{io.Discard}, incoming: in, emit: func(s string) error { out.WriteString(s); return nil }}
			err := c.call("session/prompt", fields{}, nil)
			if tc.limit {
				if !errors.Is(err, rpcFailure(json.RawMessage(`{"code":429}`))) || out.String() != prior || c.text != (prior != "") {
					t.Fatalf("expected rate limit preserving only prior progress, got %v and %d bytes", err, out.Len())
				}
			} else if err != nil || out.String() != strings.Join(tc.chunks, "") || !c.text {
				t.Fatalf("ordinary reply changed, got %v and %d bytes", err, out.Len())
			}
		})
	}
}

// A subsequent tool or public message must see all preceding text in order.
func TestWarningPrefixBeforeActivity(t *testing.T) {
	for _, boundary := range []string{"tool", "message"} {
		t.Run(boundary, func(t *testing.T) {
			var out strings.Builder
			c := client{id: "active", emit: func(s string) error { out.WriteString(s); return nil },
				onMessageBoundary: func() { out.WriteString("|") }, onTool: func(ToolUpdate) { out.WriteString("|") }}
			c.prompting.Store(true)
			var m message
			m.Method = "session/update"
			m.Params.SessionID = "active"
			u := &m.Params.Update
			u.SessionUpdate = "agent_message_chunk"
			u.MessageID = "one"
			u.Content = json.RawMessage(`{"type":"text","text":"⚠ "}`)
			if err := c.receive(m); err != nil {
				t.Fatal(err)
			}
			if boundary == "tool" {
				u.SessionUpdate = "tool_call"
				u.ToolCallID = "test"
				if err := c.receive(m); err != nil {
					t.Fatal(err)
				}
				u.SessionUpdate = "agent_message_chunk"
			} else {
				u.MessageID = "two"
			}
			u.Content = json.RawMessage(`{"type":"text","text":"ready"}`)
			if err := c.receive(m); err != nil || out.String() != "⚠ |ready" {
				t.Fatalf("activity reordered or delayed, got %v and %d bytes", err, out.Len())
			}
		})
	}
}
