package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/httputil"
)

func toolRequest(t *testing.T, url, body string, change func(*http.Request), status int) string {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	if change != nil {
		change(req)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal("could not contact tool endpoint")
	}
	defer res.Body.Close()
	result, err := httputil.ReadBody(res.Body)
	if err != nil || res.StatusCode != status {
		t.Fatalf("response %d, err %v, expected %d", res.StatusCode, err, status)
	}
	return string(result)
}

func toolFixture(call func(context.Context, json.RawMessage) (string, error)) Tool {
	return Tool{Name: "read_test", Description: "Read test", InputSchema: map[string]any{"type": "object"}, Call: call}
}

func TestServeToolsACPSession(t *testing.T) {
	config, closeServer, err := ServeTools(t.Context(), []Tool{toolFixture(func(ctx context.Context, args json.RawMessage) (string, error) {
		if string(args) != `{"ok":1}` {
			t.Errorf("unexpected args %s", args)
		}
		return "hello", nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	defer closeServer()
	url := config["url"].(string)
	if config["name"] != "cq" || config["type"] != "http" || !strings.HasPrefix(url, "http://127.0.0.1:") {
		t.Fatal("unexpected ACP server config")
	}
	for _, tc := range []struct{ method, params, contains string }{
		{"server/discover", `{}`, `"result":{}`},
		{"initialize", `{"protocolVersion":"2025-11-25"}`, `"protocolVersion":"2025-11-25"`},
		{"ping", `{}`, `"result":{}`},
		{"tools/list", `{}`, `"inputSchema":{"type":"object"}`},
		{"tools/call", `{"name":"read_test","arguments":{"ok":1}}`, `"text":"hello"`},
	} {
		body := `{"id":"99","jsonrpc":"2.0","method":"` + tc.method + `","params":` + tc.params + `}`
		got := toolRequest(t, url, body, nil, http.StatusOK)
		if !strings.Contains(got, `"id":"99"`) || !strings.Contains(got, tc.contains) {
			t.Fatalf("unexpected %s response %s", tc.method, got)
		}
	}
	if got := toolRequest(t, url, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, nil, http.StatusAccepted); got != "" {
		t.Fatalf("notification returned body %s", got)
	}
}

const callFixture = `{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"read_test"}}`

func TestServeToolsRejectsInvalidConfig(t *testing.T) {
	valid := toolFixture(func(context.Context, json.RawMessage) (string, error) { return "", nil })
	for _, tools := range [][]Tool{
		nil, {toolFixture(nil)}, {valid, valid},
		{{Name: "bad name", InputSchema: valid.InputSchema, Call: valid.Call}},
		{{Name: "test", Call: valid.Call}},
		{{Name: "test", Call: valid.Call, InputSchema: map[string]any{"type": "object", "x": valid.Call}}},
	} {
		if _, closer, err := ServeTools(t.Context(), tools); err == nil {
			closer()
			t.Error("accepted invalid tool set")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := ServeTools(ctx, []Tool{valid}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled context returned %v", err)
	}
}

func TestServeToolsIsolatedEndpoints(t *testing.T) {
	tool := toolFixture(func(context.Context, json.RawMessage) (string, error) {
		t.Error("invalid request invoked a tool")
		return "", nil
	})
	open := func() string {
		cfg, closer, err := ServeTools(t.Context(), []Tool{tool})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(closer)
		return cfg["url"].(string)
	}
	url, other := open(), open()
	crossTurn := url[:strings.LastIndex(url, "/")] + other[strings.LastIndex(other, "/"):]
	toolRequest(t, crossTurn, callFixture, nil, http.StatusForbidden)
	toolRequest(t, url+"?x", callFixture, nil, http.StatusForbidden)
	toolRequest(t, url, callFixture, func(r *http.Request) { r.Host = "other.localhost" }, http.StatusForbidden)
	toolRequest(t, url, callFixture, func(r *http.Request) { r.Header.Set("Origin", "null") }, http.StatusForbidden)
	toolRequest(t, url, callFixture, func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }, http.StatusForbidden)
	toolRequest(t, url, callFixture, func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }, http.StatusUnsupportedMediaType)
	toolRequest(t, url, "", func(r *http.Request) { r.Method = "GET" }, http.StatusMethodNotAllowed)
	toolRequest(t, url, strings.Repeat(" ", httputil.MaxResponseBody)+callFixture, nil, http.StatusRequestEntityTooLarge)
	for _, bad := range []string{
		"{", callFixture + "{}",
		strings.Replace(callFixture, `"id":12,`, "", 1),
		strings.Replace(callFixture, "12", "null", 1),
	} {
		toolRequest(t, url, bad, nil, http.StatusBadRequest)
	}
	for _, bad := range []string{
		strings.Replace(callFixture, "read_test", "other", 1),
		strings.Replace(callFixture, `"read_test"`, `"read_test","arguments":[]`, 1),
		strings.Replace(callFixture, "tools/call", "other", 1),
	} {
		if got := toolRequest(t, url, bad, nil, http.StatusOK); !strings.Contains(got, `"error"`) {
			t.Fatalf("expected RPC error, got %s", got)
		}
	}
}

func TestServeToolsRedactionAndLimits(t *testing.T) {
	for _, tc := range []struct {
		call func() (string, error)
		want string
	}{
		{func() (string, error) { return "private", errors.New("private") }, "Tool failed"},
		{func() (string, error) { panic("private") }, "Tool failed"},
		{func() (string, error) { return "private", ToolError("permission denied") }, "permission denied"},
		{func() (string, error) { return strings.Repeat("x", httputil.MaxResponseBody+1), nil }, "Tool response too large"},
		{func() (string, error) { return strings.Repeat("\n", httputil.MaxResponseBody/2), nil }, "Tool response too large"},
	} {
		observed := make(chan json.RawMessage, 1)
		cfg, closer, err := ServeObservedTools(t.Context(), []Tool{toolFixture(func(context.Context, json.RawMessage) (string, error) { return tc.call() })},
			func(context.Context, string, json.RawMessage) func(json.RawMessage) {
				return func(result json.RawMessage) { observed <- result }
			})
		if err != nil {
			t.Fatal(err)
		}
		got := toolRequest(t, cfg["url"].(string), callFixture, nil, http.StatusOK)
		closer()
		var wire struct{ Result json.RawMessage }
		if json.Unmarshal([]byte(got), &wire) != nil || len(observed) != 1 || string(<-observed) != string(wire.Result) {
			t.Errorf("display differed from safe MCP response for %s", tc.want)
		}
		if strings.Contains(got, "private") || !strings.Contains(got, `"isError":true`) || !strings.Contains(got, tc.want) {
			t.Errorf("incorrect handling of %s", tc.want)
		}
	}
}

func TestServeToolsCancellation(t *testing.T) {
	for _, mode := range []string{"notification", "turn", "close"} {
		t.Run(mode, func(t *testing.T) {
			turn, cancel := context.WithCancel(t.Context())
			defer cancel()
			entered, stopped := make(chan struct{}), make(chan struct{})
			observed := make(chan json.RawMessage, 2)
			cfg, closer, err := ServeObservedTools(turn, []Tool{toolFixture(func(ctx context.Context, _ json.RawMessage) (string, error) {
				close(entered)
				<-ctx.Done()
				close(stopped)
				return "", ctx.Err()
			})}, func(context.Context, string, json.RawMessage) func(json.RawMessage) {
				return func(result json.RawMessage) { observed <- result }
			})
			if err != nil {
				t.Fatal(err)
			}
			defer closer()
			url := cfg["url"].(string)
			client := &http.Client{Timeout: 5 * time.Second}
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer func() {
					if recover() != nil {
						t.Error("client panic")
					}
				}()
				res, err := client.Post(url, "application/json", strings.NewReader(callFixture))
				if err == nil {
					res.Body.Close()
				}
			}()
			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				t.Fatal("tool did not start")
			}
			if got := toolRequest(t, url, callFixture, nil, http.StatusOK); !strings.Contains(got, "already running") {
				t.Error("duplicate call accepted")
			}
			switch mode {
			case "notification":
				toolRequest(t, url, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":12}}`, nil, http.StatusAccepted)
			case "turn":
				cancel()
			case "close":
				var wg sync.WaitGroup
				for range 8 {
					wg.Go(closer)
				}
				wg.Wait()
			}
			select {
			case <-stopped:
			case <-time.After(2 * time.Second):
				t.Fatal("tool did not stop")
			}
			<-done
			select {
			case raw := <-observed:
				if string(raw) != `{"content":[{"text":"Tool cancelled","type":"text"}],"isError":true}` {
					t.Error("incorrect cancellation or duplicate call was observed")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("missing cancellation receipt")
			}
			if mode == "notification" {
				toolRequest(t, url, `{"jsonrpc":"2.0","id":4,"method":"ping"}`, nil, http.StatusOK)
			}
			closer()
			if res, err := client.Get(url); err == nil {
				res.Body.Close()
				t.Error("endpoint remained open")
			}
		})
	}
}

func TestToolImagesOnlyOnMatchingSuccessfulCall(t *testing.T) {
	png := Image{Data: "iVBORw0KGgo=", MIMEType: "image/png"}
	if AttachToolImages(t.Context(), []Image{png}) {
		t.Error("image attached outside an MCP call")
	}
	for _, mode := range []string{"image", "redacted", "overflow", "text"} {
		t.Run(mode, func(t *testing.T) {
			cfg, stop, err := ServeTools(t.Context(), []Tool{toolFixture(func(ctx context.Context, _ json.RawMessage) (string, error) {
				if AttachToolImages(ctx, nil) || AttachToolImages(ctx, []Image{{Data: png.Data, MIMEType: "image/jpeg"}}) {
					t.Error("accepted invalid attachment")
				}
				if mode == "text" {
					return "only text", nil
				}
				if !AttachToolImages(ctx, []Image{png}) || AttachToolImages(ctx, []Image{png}) {
					t.Error("expected one attachment set per call")
				}
				switch mode {
				case "redacted":
					return "", ToolError("withheld")
				case "overflow":
					return strings.Repeat("x", httputil.MaxResponseBody-1500), nil
				}
				return "", nil
			})})
			if err != nil {
				t.Fatal(err)
			}
			defer stop()
			out := toolRequest(t, cfg["url"].(string), callFixture, nil, http.StatusOK)
			if strings.Contains(out, png.Data) != (mode == "image") || strings.Contains(out, `"isError":true`) != (mode == "redacted") {
				t.Error("wrong text or image result")
			}
			if mode == "overflow" && !strings.Contains(out, "Images omitted") {
				t.Error("lost text near wire limit")
			}
		})
	}
}
