package codexdesktop

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestGeminiSteerBoundToTurn(t *testing.T) {
	g := testGemini(t)
	g.display = testGeminiDisplay(t)
	b := &cloudBridge{ctx: t.Context()}
	ticket, err := g.display.register("thread", func(ctx context.Context, _ func(string) error, n geminiNative) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	g.threads = map[string]geminiThread{"thread": {model: geminiPrefix + "gemini-4-neon", effort: "low", turn: "target", ticket: ticket}}
	const request = `{"id":4,"method":"turn/steer","params":{"threadId":"thread","expectedTurnId":"target","clientUserMessageId":"one","input":[{"type":"text","text":"change"}],"responsesapiClientMetadataPatch":{"valid":"yes","cq_acp_task":"bad"}}}`
	for _, bad := range []string{strings.Replace(request, "target", "stale", 1), strings.Replace(request, `"text":"change"`, `"text":""`, 1)} {
		if _, h, e := geminiPrepare(t, g, b, bad); !h || e == nil {
			t.Fatal("accepted invalid steer")
		}
	}
	forward, h, e := geminiPrepare(t, g, b, request)
	if !h || e != nil {
		t.Fatalf("steer unavailable: %v", e)
	}
	meta := cloudHarnessObject(cloudHarnessObject(cloudHarnessObject(forward)["params"])["responsesapiClientMetadataPatch"])
	marker := cloudHarnessString(meta, "cq_acp_steer")
	if marker == "" || cloudHarnessString(meta, "valid") != "yes" || cloudHarnessString(meta, "cq_acp_task") != ticket {
		t.Fatal("bad steering receipt")
	}
	if _, _, e := geminiPrepare(t, g, b, request); e == nil {
		t.Fatal("duplicate RPC accepted")
	}
	g.observe([]byte(`{"id":4,"result":{"turnId":"wrong"}}`))
	if len(g.display.tasks[ticket].steering.pending) > 0 {
		t.Fatal("wrong turn retained")
	}
	if _, _, e := geminiPrepare(t, g, b, request); e != nil {
		t.Fatal(e)
	}
	g.observe([]byte(`{"id":4,"error":{"code":-1}}`))
	if _, _, e := geminiPrepare(t, g, b, request); e != nil {
		t.Fatal(e)
	}
	g.observe([]byte(`{"id":4,"result":{"turnId":"target"}}`))
	if _, _, e := geminiPrepare(t, g, b, strings.Replace(request, `"id":4`, `"id":5`, 1)); e == nil {
		t.Fatal("duplicate client message accepted")
	}
	g.display.discard(ticket)
	if _, _, e := geminiPrepare(t, g, b, request); e == nil {
		t.Fatal("cancelled task accepted a steer")
	}
}

func TestGeminiSteerOnlyNewInput(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(map[bool]string{false: "active", true: "finished during handoff"}[late], func(t *testing.T) {
			d := testGeminiDisplay(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ready, release := make(chan struct{}), make(chan struct{})
			ticket, err := d.register("thread", func(c context.Context, emit func(string) error, tools geminiNative) error {
				if tools.resume != nil {
					if !late || tools.resume.Prompt != "new" {
						t.Error("restarted active task or replayed old input")
					}
					return emit("resumed")
				}
				if err := emit("before"); err != nil {
					return err
				}
				close(ready)
				if late {
					select {
					case <-release:
						return nil
					case <-c.Done():
						return c.Err()
					}
				}
				select {
				case input := <-tools.steer:
					if input.Prompt != "new" {
						t.Error("wrong steer")
					}
					return emit("resumed")
				case <-c.Done():
					return c.Err()
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			client := &http.Client{Timeout: 5 * time.Second}
			r, err := client.Do(geminiDisplayRequest(t, d.baseURL(), "thread", ticket))
			if err != nil {
				t.Fatal(err)
			}
			defer r.Body.Close()
			select {
			case <-ready:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			s, err := d.steer(ticket, "thread", "turn", "user", geminiTask{Prompt: "new"})
			if err != nil {
				t.Fatal(err)
			}
			close(release)
			s.ack(cloudMessage{"result": cloudHarnessRaw(map[string]string{"turnId": "turn"})})
			var first strings.Builder
			if _, err := io.Copy(&first, r.Body); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(first.String(), `"phase":"commentary"`) {
				t.Fatal("partial reply marked final")
			}
			request := func(turn string) *http.Request {
				req := geminiDisplayRequest(t, d.baseURL(), "thread", ticket)
				req.Header.Set("X-Codex-Turn-Metadata", string(cloudHarnessRaw(map[string]string{"cq_acp_task": ticket, "turn_id": turn, "cq_acp_steer": s.marker})))
				return req
			}
			geminiDisplayResponse(t, request("wrong"), 404)
			body := geminiDisplayResponse(t, request("turn"), 200)
			if !strings.Contains(body, `"delta":"resumed"`) || strings.Contains(body, "before") || strings.Contains(body, "private history") {
				t.Fatal("steer lost or repeated data")
			}
			geminiDisplayResponse(t, request("turn"), 404)
		})
	}
}

func TestGeminiSteerCoalesced(t *testing.T) {
	d := testGeminiDisplay(t)
	ticket, err := d.register("thread", func(context.Context, func(string) error, geminiNative) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	first, err := d.steer(ticket, "thread", "turn", "1", geminiTask{Prompt: "first"})
	if err != nil {
		t.Fatal(err)
	}
	last, err := d.steer(ticket, "thread", "turn", "2", geminiTask{Prompt: "last"})
	if err != nil {
		t.Fatal(err)
	}
	ack := cloudMessage{"result": cloudHarnessRaw(map[string]string{"turnId": "turn"})}
	last.ack(ack)
	q := &first.task.steering
	if !q.receive("turn", last.marker) || len(q.input) != 0 {
		t.Fatal("input arrived before native acknowledgement")
	}
	first.ack(ack)
	if len(q.input) != 2 || (<-q.input).Prompt != "first" || (<-q.input).Prompt != "last" || q.receive("turn", last.marker) {
		t.Fatal("coalesced steers duplicated or reordered")
	}
}

// A steer can land before any assistant text. Codex needs a valid empty
// output list, and an interrupt must still tear down the pending ACP task.
func TestGeminiSteerBeforeFirstTokenAndCancel(t *testing.T) {
	d := testGeminiDisplay(t)
	started, cancelled := make(chan struct{}), make(chan struct{})
	ticket, err := d.register("thread", func(ctx context.Context, _ func(string) error, n geminiNative) error {
		close(started)
		<-ctx.Done()
		close(cancelled)
		return ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	r, err := (&http.Client{Timeout: 5 * time.Second}).Do(geminiDisplayRequest(t, d.baseURL(), "thread", ticket))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("no ACP task")
	}
	s, err := d.steer(ticket, "thread", "turn", "one", geminiTask{Prompt: "new"})
	if err != nil {
		t.Fatal(err)
	}
	s.ack(cloudMessage{"result": cloudHarnessRaw(map[string]string{"turnId": "turn"})})
	var events strings.Builder
	if _, err := io.Copy(&events, r.Body); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(events.String(), `"output":[],"status":"completed"`) {
		t.Fatal("invalid empty handoff")
	}
	d.discard(ticket)
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("interrupt lost during handoff")
	}
}
