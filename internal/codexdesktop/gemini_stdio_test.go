package codexdesktop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

func geminiPrepare(t *testing.T, g *geminiDesktop, b *cloudBridge, request string) ([]byte, bool, error) {
	t.Helper()
	var msg cloudMessage
	if err := json.Unmarshal([]byte(request), &msg); err != nil {
		t.Fatal(err)
	}
	return b.prepareDesktopModel(g, msg, []byte(request))
}

func TestGeminiPickerDoesNotBlockChat(t *testing.T) {
	g := testGemini(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	output := &bytes.Buffer{}
	b := &cloudBridge{ctx: ctx, output: output}
	started, release := make(chan struct{}), make(chan struct{})
	original := g.models
	g.models = func(ctx context.Context, binary, dir string) ([]antigravity.Model, error) {
		close(started)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
		}
		return original(ctx, binary, dir)
	}
	request := `{"method":"model/list","id":1,"params":{}}`
	got, handled, err := geminiPrepare(t, g, b, request)
	if err != nil || handled || string(got) != request {
		t.Fatalf("catalogue request %s %v", got, err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("no discovery")
	}
	reply := []byte(`{"id":1,"result":{"data":[{"model":"stock"}],"nextCursor":"next"}}`)
	if g.observe(reply) != nil {
		t.Fatal("released picker before discovery")
	}
	interrupt := `{"method":"turn/interrupt","id":2,"params":{"threadId":"stock"}}`
	got, handled, err = geminiPrepare(t, g, b, interrupt)
	if err != nil || handled || string(got) != interrupt {
		t.Fatal("native interrupt changed")
	}
	response := []byte(`{"id":2,"result":{}}`)
	if !bytes.Equal(g.observe(response), response) {
		t.Fatal("native reply lost")
	}
	close(release)
	b.workers.Wait()
	var result struct {
		Result struct {
			Data       []struct{ Model string }
			NextCursor string
		}
	}
	if json.Unmarshal(output.Bytes(), &result) != nil || len(result.Result.Data) != 3 || result.Result.Data[0].Model != "stock" || result.Result.Data[1].Model != "cq-agy-gemini-4-neon" || result.Result.NextCursor != "next" {
		t.Fatal(output.String())
	}
}

func TestGeminiThreadPickerPreservesOtherErrors(t *testing.T) {
	g := testGemini(t)
	if err := g.discover(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		provider, missing, kind string
		code                    int
	}{
		{"openai", geminiProvider, "modelProviderNotConfigured", -32600},
		{geminiProvider, "other", "modelProviderNotConfigured", -32600},
		{geminiProvider, geminiProvider, "accessDenied", -32600},
		{geminiProvider, geminiProvider, "modelProviderNotConfigured", 403},
	} {
		raw := cloudHarnessRaw(map[string]any{"id": 2, "error": map[string]any{"code": tc.code, "data": map[string]string{"type": tc.kind, "modelProvider": tc.missing}}})
		if !bytes.Equal(g.pickerReply(raw, tc.provider, true), raw) {
			t.Fatalf("hid unrelated provider failure: %+v", tc)
		}
	}
}

func TestGeminiPickerUnavailableAndExhausted(t *testing.T) {
	for _, tc := range []struct {
		status     string
		signedIn   bool
		wantGemini bool
	}{
		{"429", true, true}, {"403", true, false}, {"429", false, false},
	} {
		g := testGemini(t)
		var calls int
		if !tc.signedIn {
			g.models = func(context.Context, string, string) ([]antigravity.Model, error) {
				calls++
				return nil, antigravity.ErrUnavailable
			}
		}
		output := &bytes.Buffer{}
		b := &cloudBridge{ctx: t.Context(), output: output}
		for range 2 {
			_, _, err := geminiPrepare(t, g, b, `{"id":"id","method":"model/list","params":{"modelProvider":"openai"}}`)
			if err != nil {
				t.Fatal(err)
			}
			raw := `{"id":"id","error":{"code":` + tc.status + `,"message":"original"}}`
			if g.observe([]byte(raw)) != nil {
				t.Fatal("duplicate model list")
			}
			b.workers.Wait()
			if strings.Contains(output.String(), "Gemini Neon") != tc.wantGemini || (!tc.wantGemini && strings.TrimSpace(output.String()) != raw) {
				t.Fatal(output.String())
			}
			output.Reset()
		}
		if !tc.signedIn && calls != 1 {
			t.Fatalf("failed discovery retried %d times", calls)
		}
	}
}

func TestGeminiExplicitSelectionAndIsolation(t *testing.T) {
	g := testGemini(t)
	b := &cloudBridge{ctx: t.Context()}
	for _, raw := range []string{
		`{"id":1,"method":"thread/resume","params":{"threadId":"stock","model":"cq-agy-gemini-4-neon"}}`,
		`{"id":1,"method":"turn/start","params":{"threadId":"stock","model":"cq-agy-gemini-4-neon"}}`,
		`{"id":1,"method":"turn/start","params":{"threadId":"stock","model":"cq-agy-gemini-4-neon","collaborationMode":{"settings":{"model":"other"}}}}`,
	} {
		if forward, handled, err := geminiPrepare(t, g, b, raw); !handled || forward != nil || !errors.Is(err, errDesktopSwitch) {
			t.Fatalf("unsafe provider change %s %v", forward, err)
		}
	}
	for _, raw := range []string{
		`{"id":1,"method":"thread/list","params":{"modelProviders":["third-party"]}}`,
		`{"id":1,"method":"thread/list","params":{"modelProviders":[]}}`,
		`{"id":1,"method":"model/list","params":{"modelProvider":"third-party"}}`,
		`{"id":1,"method":"model/list","params":{"cursor":"more"}}`,
	} {
		if forward, handled, err := geminiPrepare(t, g, b, raw); handled || string(forward) != raw || err != nil {
			t.Fatalf("mutated native request %s %v", forward, err)
		}
	}
	request := `{"id":2,"method":"thread/start","params":{"model":"cq-agy-gemini-4-neon"}}`
	if forward, handled, err := geminiPrepare(t, nil, b, request); !handled || forward != nil || err == nil {
		t.Fatal("sent to native without agy")
	}
	if _, handled, err := geminiPrepare(t, g, b, request); !handled || err != nil {
		t.Fatal(err)
	}
	if reply := g.observe([]byte(`{"id":2,"result":{"modelProvider":"openai","thread":{"id":"wrong"}}}`)); !bytes.Contains(reply, []byte("error")) || len(g.threads) != 0 {
		t.Fatal("accepted wrong provider")
	}
	if _, _, err := geminiPrepare(t, g, b, request); err != nil {
		t.Fatal(err)
	}
	g.observe([]byte(`{"id":2,"result":{"modelProvider":"cq-antigravity","thread":{"id":"A"}}}`))
	turn := `{"id":3,"method":"turn/start","params":{"threadId":"A","input":[{"type":"text","text":"hi"}],"collaborationMode":{"settings":{"model":"cq-agy-gemini-4-neon","reasoning_effort":"low"}}}}`
	if got, handled, err := geminiPrepare(t, g, b, turn); err != nil || !handled || !bytes.Contains(got, []byte("cq_acp_task")) {
		t.Fatalf("lost metadata %s %v", got, err)
	}
	if _, _, err := geminiPrepare(t, g, b, turn); err == nil {
		t.Fatal("accepted concurrent task")
	}
	g.observe([]byte(`{"id":3,"error":{"code":-1}}`))
	if g.threads["A"].ticket != "" || len(g.display.tasks) != 0 {
		t.Fatal("failed task still active")
	}
	if err := os.WriteFile(filepath.Join(g.config, "gemini-account"), []byte("disconnected\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got, handled, err := geminiPrepare(t, g, b, turn); err == nil || !handled || got != nil {
		t.Fatal("sent after disconnect")
	}
}

func TestGeminiResumeAfterCLIRemoval(t *testing.T) {
	g := testGemini(t)
	if err := SaveJSON(filepath.Join(g.threadDir("saved"), "selection.json"), map[string]string{"model": "cq-agy-gemini-4-neon", "effort": "low"}); err != nil {
		t.Fatal(err)
	}
	g.binary = ""
	b := &cloudBridge{ctx: t.Context()}
	got, handled, err := geminiPrepare(t, g, b, `{"id":17,"method":"thread/resume","params":{"threadId":"saved"}}`)
	if got != nil || !handled || !errors.Is(err, antigravity.ErrUnavailable) {
		t.Fatal("saved chat could open without agy")
	}
}

func TestGeminiResponsesRetainRequestIdentity(t *testing.T) {
	g := testGemini(t)
	b := &cloudBridge{ctx: t.Context()}
	_, _, err := geminiPrepare(t, g, b, `{"id":3,"method":"thread/start","params":{"model":"cq-agy-gemini-4-neon"}}`)
	if err != nil {
		t.Fatal(err)
	}
	reply := g.observe([]byte(`{"id":3,"result":{"thread":{"id":"x"},"modelProvider":"cq-antigravity","model":"other"}}`))
	if !bytes.Contains(reply, []byte("error")) || len(g.threads) != 0 {
		t.Fatal("accepted unrequested model")
	}
}

func TestGeminiPickerDoesNotReplaceGlobalModel(t *testing.T) {
	g := testGemini(t)
	b := &cloudBridge{ctx: t.Context()}
	for _, tc := range []struct {
		request  string
		retained int
	}{
		{`{"method":"config/value/write","id":1,"params":{"expectedVersion":"v1","keyPath":"model","value":"cq-agy-gemini-4-neon","mergeStrategy":"replace"}}`, 0},
		{`{"method":"config/batchWrite","id":1,"params":{"expectedVersion":"v1","edits":[{"keyPath":"model","value":"cq-agy-gemini-4-neon","mergeStrategy":"replace"},{"keyPath":"model_reasoning_effort","value":"medium","mergeStrategy":"replace"},{"keyPath":"other","value":true,"mergeStrategy":"replace"}]}}`, 1},
	} {
		got, _, err := geminiPrepare(t, g, b, tc.request)
		var r struct {
			Method string
			ID     int
			Params struct {
				ExpectedVersion string
				Edits           []struct{ KeyPath string }
			}
		}
		if err != nil || json.Unmarshal(got, &r) != nil || r.Method != "config/batchWrite" || r.ID != 1 || r.Params.ExpectedVersion != "v1" || r.Params.Edits == nil || len(r.Params.Edits) != tc.retained || tc.retained > 0 && r.Params.Edits[0].KeyPath != "other" || bytes.Contains(got, []byte("cq-agy-")) {
			t.Fatalf("wrong config write %s %v", got, err)
		}
		stock := strings.ReplaceAll(tc.request, "cq-agy-gemini-4-neon", "gpt-6.3-astra")
		if got, _, err := geminiPrepare(t, g, b, stock); err != nil || string(got) != stock {
			t.Fatal("changed ordinary preference")
		}
	}
}
