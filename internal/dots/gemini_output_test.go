package dots

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
	"github.com/jacobcxdev/cq/internal/httputil"
)

func TestGeminiOutputBoundaries(t *testing.T) {
	policy := (&geminiEntry{}).native()["truncation_policy"].(map[string]any)
	if policy["mode"] != "tokens" || policy["limit"] != 10000 {
		t.Error("native tools must have the same token budget as Astra")
	}
	entry := geminiHostEntry{namespace: "codex_app", Tool: "read_thread", InputSchema: json.RawMessage(`{"type":"object"}`)}
	var response string
	invoke := func() (string, error) {
		return entry.invoke(t.Context(), json.RawMessage(`{}`), func(context.Context, string, string, json.RawMessage) (string, error) { return response, nil })
	}
	response = "START" + strings.Repeat("readable ", 4200) + "MIDDLE" + strings.Repeat("readable ", 4200) + "END"
	if result, err := invoke(); err != nil || result != response {
		t.Errorf("lost content in %d byte response: %v", len(response), err)
	}
	response += "access_token"
	if result, err := invoke(); result != "" || err == nil || strings.Contains(err.Error(), "access_token") {
		t.Error("exposed sensitive output")
	}
	response = strings.Repeat("\n", 1<<19)
	if result, err := invoke(); result != "" || err == nil || !strings.Contains(err.Error(), "itemLimit") {
		t.Error("missing advice to reduce thread page size before JSON exceeds transport limit")
	}
}

func TestGeminiNativeToolImageResult(t *testing.T) {
	task := &geminiDisplayTask{actions: make(chan *geminiAction, 1)}
	offered, err := task.nativeTools(strings.NewReader(`{"tools":[{"type":"function","name":"view_image","parameters":{"type":"object"}}]}`))
	if err != nil || len(offered.tools) != 1 || offered.tools[0].Name != "view_image" {
		t.Fatal("missing native view_image", err)
	}
	server, stop, err := antigravity.ServeTools(t.Context(), offered.tools)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	go func() {
		defer func() {
			if recover() != nil {
				t.Error("image result panic")
			}
		}()
		select {
		case <-t.Context().Done():
		case action := <-task.actions:
			body := `{"input":[{"type":"function_call_output","call_id":"unrelated","output":[{"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgox"}]},{"type":"function_call_output","call_id":"` + action.id + `","output":[{"type":"input_text","text":"public"},{"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgo="},{"type":"input_image","image_url":"https://private.invalid/asset"}]}]}`
			result, ok := action.output(strings.NewReader(body))
			if !ok {
				t.Error("matching result ignored")
			}
			action.result <- result
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, server["url"].(string), strings.NewReader(`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"view_image","arguments":{"path":"sample.png"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal("missing image response")
	}
	defer response.Body.Close()
	data, err := httputil.ReadBody(response.Body)
	var got struct {
		Result struct {
			Content []struct{ Type, Text, Data, MimeType string }
		}
	}
	if err != nil || json.Unmarshal(data, &got) != nil {
		t.Fatal("invalid tool response")
	}
	parts := got.Result.Content
	if len(parts) != 2 || !strings.Contains(parts[0].Text, "public") || strings.Contains(parts[0].Text, "private") || parts[1].Type != "image" || parts[1].MimeType != "image/png" || parts[1].Data != "iVBORw0KGgo=" {
		t.Fatal("image was lost or unrelated media forwarded")
	}
}
