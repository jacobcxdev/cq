package antigravity

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestToolBridgeRebind(t *testing.T) {
	var bridge ToolBridge
	defer bridge.Close()
	var first, second atomic.Int32
	bind := func(text string, calls *atomic.Int32, description string) (string, func()) {
		tool := toolFixture(func(context.Context, json.RawMessage) (string, error) { return text, nil })
		tool.Description = description
		cfg, stop, err := bridge.Bind(t.Context(), []Tool{tool}, func(context.Context, string, json.RawMessage) func(json.RawMessage) {
			calls.Add(1)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return cfg["url"].(string), stop
	}
	url, stop := bind(strings.Repeat("a", 16000), &first, "read")
	_, cursor := pageRequest(t, url, "read_test", "{}", false)
	if cursor == "" {
		t.Fatal("expected a page")
	}
	stop()
	toolRequest(t, url, callFixture, nil, http.StatusGone)
	next, finish := bind("second", &second, "read")
	if next != url {
		t.Fatal("changed stable endpoint")
	}
	stop()
	pageRequest(t, next, ReadToolResult, cursor, true)
	if got, _ := pageRequest(t, next, "read_test", "{}", false); got != "second" || first.Load() != 1 || second.Load() != 2 {
		t.Fatalf("wrong binding %q %d %d", got, first.Load(), second.Load())
	}
	finish()
	changed, end := bind("third", &second, "changed")
	defer end()
	if changed == url {
		t.Fatal("retained obsolete catalogue")
	}
}

func TestToolBridgeCancelInFlight(t *testing.T) {
	var bridge ToolBridge
	defer bridge.Close()
	started, done := make(chan struct{}), make(chan struct{})
	tools := []Tool{toolFixture(func(ctx context.Context, _ json.RawMessage) (string, error) {
		close(started)
		<-ctx.Done()
		close(done)
		return "", ctx.Err()
	})}
	cfg, stop, err := bridge.Bind(t.Context(), tools, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := bridge.Bind(t.Context(), tools, nil); err == nil {
		t.Fatal("replaced a live turn")
	}
	go func() {
		defer func() {
			if recover() != nil {
				t.Error("request panicked")
			}
		}()
		req, err := http.NewRequestWithContext(t.Context(), "POST", cfg["url"].(string), strings.NewReader(callFixture))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		if res, err := http.DefaultClient.Do(req); err == nil {
			res.Body.Close()
		}
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("tool not running")
	}
	stop()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("tool not cancelled")
	}
}
