package antigravity

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestPromptInactivity(t *testing.T) {
	for _, active := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			in := make(chan message)
			c := client{ctx: t.Context(), id: "s", in: probeWriteCloser{io.Discard}, incoming: in}
			done := make(chan error, 1)
			go func() { done <- c.call("session/prompt", fields{}, nil) }()
			synctest.Wait()
			update := func(sid, kind string) {
				var m message
				if err := json.Unmarshal([]byte(`{"method":"session/update","params":{"sessionId":"`+sid+`","update":{"sessionUpdate":"`+kind+`","content":{"type":"text","text":"unshown"},"used":42,"size":100}}}`), &m); err != nil {
					t.Fatal(err)
				}
				in <- m
			}
			time.Sleep(4 * time.Minute)
			if active {
				update("s", "agent_thought_chunk")
			} else {
				update("other", "agent_thought_chunk")
				update("s", "usage_update")
			}
			time.Sleep(2 * time.Minute)
			synctest.Wait()
			select {
			case err := <-done:
				if active || err == nil {
					t.Fatalf("unexpected exit %v", err)
				}
			default:
				if !active {
					t.Error("abandoned prompt held open by unrelated activity")
				}
				in <- message{ID: json.RawMessage("1"), Result: json.RawMessage(`{"stopReason":"end_turn"}`)}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestPromptInactivityWaitsForTool(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		in := make(chan message)
		c := client{ctx: t.Context(), id: "s", in: probeWriteCloser{io.Discard}, incoming: in, toolActive: func() bool { return true }}
		done := make(chan error, 1)
		go func() { done <- c.call("session/prompt", fields{}, nil) }()
		synctest.Wait()
		time.Sleep(12 * time.Minute)
		select {
		case err := <-done:
			t.Fatalf("premature timeout: %v", err)
		case in <- message{ID: json.RawMessage("1"), Result: json.RawMessage(`{"stopReason":"end_turn"}`)}:
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

func TestSafeProviderFailure(t *testing.T) {
	for raw, want := range map[string]string{
		`{"code":-32000,"message":"PRIVATE"}`:                          "sign-in",
		`{"code":-32000,"data":{"status":"RESOURCE_EXHAUSTED"}}`:       "rate limit",
		`{"code":429,"message":"PRIVATE"}`:                             "rate limit",
		`{"data":{"status":"RESOURCE_EXHAUSTED","details":"PRIVATE"}}`: "rate limit",
		`{"code":-32603,"message":"429 PRIVATE"}`:                      "did not complete",
	} {
		got := rpcFailure(json.RawMessage(raw)).Error()
		if strings.Contains(got, "PRIVATE") || !strings.Contains(got, want) {
			t.Fatalf("incorrect error classification: %s", got)
		}
	}
}

func TestRuntimeHealth(t *testing.T) {
	for _, test := range []struct {
		name   string
		method string
		reply  string
		want   string
	}{
		{"exit", "session/prompt", "", "disconnected"},
		{"auth before session", "initialize", `{"id":1,"error":{"code":401,"message":"PRIVATE"}}`, "sign-in"},
		{"old protocol", "initialize", `{"id":1,"result":{"protocolVersion":0}}`, "Update agy"},
		{"mode", "session/set_mode", `{"id":1,"error":{"code":-32602,"message":"PRIVATE"}}`, "permission mode"},
	} {
		t.Run(test.name, func(t *testing.T) {
			in := make(chan message, 1)
			if test.reply != "" {
				var m message
				if err := json.Unmarshal([]byte(test.reply), &m); err != nil {
					t.Fatal(err)
				}
				in <- m
			}
			close(in)
			c := client{ctx: t.Context(), id: "s", in: probeWriteCloser{io.Discard}, incoming: in}
			var err error
			if test.method == "initialize" {
				err = c.initialise(Request{})
			} else {
				err = c.call(test.method, fields{}, nil)
			}
			if err == nil || !strings.Contains(err.Error(), test.want) || strings.Contains(err.Error(), "PRIVATE") {
				t.Fatalf("wrong failure %v", err)
			}
		})
	}
}
