package dots

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testGeminiDisplay(t *testing.T) *geminiDisplay {
	t.Helper()
	d, err := newGeminiDisplay(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.close)
	return d
}

func geminiDisplayRequest(t *testing.T, url, thread, ticket string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), "POST", url+"/responses", strings.NewReader(`{"input":"private history"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Thread-Id", thread)
	req.Header.Set("X-Codex-Turn-Metadata", `{"thread_id":"`+thread+`","cq_acp_task":"`+ticket+`"}`)
	return req
}

func geminiDisplayResponse(t *testing.T, req *http.Request, status int) string {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second}
	r, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	if r.StatusCode != status || r.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("status %d, CORS %q", r.StatusCode, r.Header.Get("Access-Control-Allow-Origin"))
	}
	var body strings.Builder
	if _, err := io.Copy(&body, r.Body); err != nil {
		t.Fatal(err)
	}
	return body.String()
}

func TestGeminiDisplaySingleUse(t *testing.T) {
	d := testGeminiDisplay(t)
	const thread = "test-thread"
	const first = "One\n\nevent: hello"
	var calls atomic.Int32
	ticket, err := d.register(thread, func(ctx context.Context, emit func(string) error, _ geminiNative) error {
		calls.Add(1)
		if err := emit(first); err != nil {
			return err
		}
		return emit(" 🦉")
	})
	if err != nil {
		t.Fatal(err)
	}
	request := func() *http.Request { return geminiDisplayRequest(t, d.baseURL(), thread, ticket) }
	for _, mutate := range []func(*http.Request){
		func(r *http.Request) { r.Method = "GET" },
		func(r *http.Request) { r.Host = "other.example" },
		func(r *http.Request) { r.URL.Path = "/responses" },
		func(r *http.Request) { r.Header.Set("Origin", "https://example.org") },
		func(r *http.Request) { r.Header.Set("Thread-Id", "other") },
		func(r *http.Request) { r.Header.Set("X-Codex-Turn-Metadata", "{") },
		func(r *http.Request) { r.Header.Set("X-Codex-Turn-Metadata", `{"cq_acp_task":"unknown"}`) },
		func(r *http.Request) { r.Header.Add("X-Codex-Turn-Metadata", `{}`) },
	} {
		req := request()
		mutate(req)
		geminiDisplayResponse(t, req, http.StatusNotFound)
	}
	if calls.Load() != 0 {
		t.Fatal("unrelated request started a task")
	}
	sse := geminiDisplayResponse(t, request(), http.StatusOK)
	if strings.Contains(sse, "private history") || strings.Contains(sse, ticket) {
		t.Fatal("private metadata or request echoed")
	}
	var types, parts []string
	for _, frame := range strings.Split(strings.TrimSpace(sse), "\n\n") {
		name, data, ok := strings.Cut(frame, "\ndata: ")
		var event struct {
			Type     string
			Sequence int `json:"sequence_number"`
			Delta    string
			Item     struct{ Content []struct{ Text string } }
		}
		if !ok || json.Unmarshal([]byte(data), &event) != nil || name != "event: "+event.Type || event.Sequence != len(types) {
			t.Fatal("invalid SSE event")
		}
		types = append(types, event.Type)
		if event.Type == "response.output_text.delta" {
			parts = append(parts, event.Delta)
		}
		if event.Type == "response.output_item.done" && (len(event.Item.Content) != 1 || event.Item.Content[0].Text != first+" 🦉") {
			t.Fatal("lost final answer")
		}
	}
	if strings.Join(types, ",") != "response.created,response.output_item.added,response.output_text.delta,response.output_text.delta,response.output_item.done,response.completed" || strings.Join(parts, "") != first+" 🦉" {
		t.Fatalf("wrong lifecycle %v", types)
	}
	geminiDisplayResponse(t, request(), http.StatusNotFound)
	if calls.Load() != 1 {
		t.Fatal("one ticket ran multiple times")
	}
}

func TestGeminiDisplayFailure(t *testing.T) {
	d := testGeminiDisplay(t)
	for _, run := range []func(context.Context, func(string) error, geminiNative) error{
		func(context.Context, func(string) error, geminiNative) error {
			return errors.New("private failure")
		},
		func(context.Context, func(string) error, geminiNative) error { panic("private panic") },
		func(context.Context, func(string) error, geminiNative) error { return nil },
	} {
		ticket, err := d.register("t", run)
		if err != nil {
			t.Fatal(err)
		}
		body := geminiDisplayResponse(t, geminiDisplayRequest(t, d.baseURL(), "t", ticket), 200)
		if !strings.Contains(body, "response.failed") || strings.Contains(body, "response.completed") || strings.Contains(body, "private") {
			t.Fatal("missing sanitised failure")
		}
	}
}

func TestGeminiDisplayInterrupt(t *testing.T) {
	d := testGeminiDisplay(t)
	for _, how := range []string{"discard", "disconnect", "close"} {
		cancelled := make(chan struct{})
		started := make(chan struct{})
		ticket, err := d.register("t", func(ctx context.Context, _ func(string) error, _ geminiNative) error {
			close(started)
			<-ctx.Done()
			close(cancelled)
			return ctx.Err()
		})
		if err != nil {
			t.Fatal(err)
		}
		client := &http.Client{Timeout: 5 * time.Second}
		open := func() *http.Request { return geminiDisplayRequest(t, d.baseURL(), "t", ticket) }
		r, err := client.Do(open())
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("task did not start")
		}
		geminiDisplayResponse(t, open(), 404)
		switch how {
		case "discard":
			d.discard(ticket)
		case "disconnect":
			r.Body.Close()
		case "close":
			d.close()
		}
		select {
		case <-cancelled:
		case <-time.After(time.Second):
			t.Fatalf("task outlived %s", how)
		}
		r.Body.Close()
	}
	if _, err := d.register("t", func(context.Context, func(string) error, geminiNative) error { return nil }); err == nil {
		t.Fatal("registered after close")
	}
}

func TestGeminiDisplayPendingTicket(t *testing.T) {
	d := testGeminiDisplay(t)
	for _, how := range []string{"discard", "expire"} {
		ticket, err := d.register("t", func(context.Context, func(string) error, geminiNative) error {
			t.Error("inactive ticket started work")
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if how == "discard" {
			d.discard(ticket)
		} else {
			d.mu.Lock()
			d.tasks[ticket].expiry.Reset(0)
			d.mu.Unlock()
			deadline := time.Now().Add(time.Second)
			for {
				d.mu.Lock()
				pending := d.tasks[ticket] != nil
				d.mu.Unlock()
				if !pending {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("expired ticket retained")
				}
				time.Sleep(time.Millisecond)
			}
		}
		geminiDisplayResponse(t, geminiDisplayRequest(t, d.baseURL(), "t", ticket), 404)
	}
}
