package antigravity

import (
	"encoding/json"
	"errors"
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
