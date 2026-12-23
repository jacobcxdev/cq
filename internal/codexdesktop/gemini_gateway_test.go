package codexdesktop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

const mobileNeon = "cq-agy-gemini-pro-orchestrator-neon"

func mobileFixture(t *testing.T) (*cloudHarnessGateway, *geminiDesktop) {
	f := newCloudGatewayFixture(t)
	h := f.harness
	h.b.harness = h
	h.b.local = &cloudLocal{input: cloudTestWriter{write: func([]byte) (int, error) { return 0, errors.New("unexpected private request") }}}
	h.gateway = f.gateway
	h.b.deps.environment = []string{"OPENAI_BASE_URL=http://127.0.0.1:12345"}
	g := testGemini(t)
	h.b.deps.gemini = g
	g.models = mobileModels
	return f.gateway, g
}
func mobileModels(context.Context, string, string) ([]antigravity.Model, error) {
	return []antigravity.Model{
		{ID: "gemini-pro-orchestrator", Name: "Orchestrator (Carbon)"},
		{ID: "gemini-pro-orchestrator-neon", Name: "Orchestrator (Neon)"},
		{ID: "gemini-4-hydrogen-high", Name: "Gemini Hydrogen (High)"},
		{ID: "gemini-4-neon-xhigh", Name: "Gemini Neon (XHigh)"},
		{ID: "gemini-4-carbon-medium", Name: "Gemini Carbon (Medium)"},
		{ID: "claude-opus-5-5-high", Name: "Claude Opus 5.5 (High)"},
	}, nil
}

func mobileFrame(native bool, stream string, seq int, msg string) []byte {
	kind := "client_message"
	if native {
		kind = "server_message"
	}
	return cloudHarnessRaw(map[string]any{"type": kind, "stream_id": stream, "client_id": "mobile", "seq_id": seq, "message": json.RawMessage(msg)})
}

func TestMobileModelList(t *testing.T) {
	gw, g := mobileFixture(t)
	s := &cloudHarnessGatewaySession{}
	g.track("7", geminiRPC{method: "local"})
	for _, tc := range []struct {
		stream, params string
		want           bool
	}{
		{"phone", "{}", true}, {"tablet", `{"cursor":"next"}`, false}, {"other", `{"modelProvider":"external"}`, false},
	} {
		raw := mobileFrame(false, tc.stream, 1, `{"method":"model/list","id":7,"params":`+tc.params+`}`)
		if got, err := gw.message(s, true, raw); err != nil || !bytes.Equal(raw, got) {
			t.Fatal("changed picker query", err)
		}
	}
	for _, stream := range []string{"tablet", "other", "phone"} {
		raw := mobileFrame(true, stream, 1, `{"id":7,"result":{"data":[{"model":"glm-5.4"},{"model":"grok-4"}],"nextCursor":"next"}}`)
		got, err := gw.message(s, false, raw)
		if err != nil {
			t.Fatal(err)
		}
		if stream != "phone" {
			if !bytes.Equal(got, raw) {
				t.Fatal("modified unrelated reply")
			}
			continue
		}
		e, ok := decodeCloudGatewayEnvelope(got)
		result := cloudHarnessObject(e.Message["result"])
		if !ok || e.Sequence != 1 || e.StreamID != stream || cloudHarnessString(result, "nextCursor") != "next" {
			t.Fatal("lost gateway framing or cursor")
		}
		for _, slug := range []string{mobileNeon, "cq-agy-gemini-pro-orchestrator", "cq-agy-gemini-pro-orchestrator-opus", "cq-agy-gemini-4-neon", "glm-5.4", "grok-4"} {
			if strings.Count(string(result["data"]), `"model":"`+slug+`"`) != 1 {
				t.Errorf("wanted one row for %s", slug)
			}
		}
		if !bytes.Contains(got, []byte("xhigh")) {
			t.Error("lost reasoning effort")
		}
		if replay, err := gw.message(s, false, raw); err != nil || !bytes.Equal(replay, got) {
			t.Error("picker changed on replay")
		}
	}
	if len(g.pending) != 1 || g.pending["7"].method != "local" {
		t.Fatal("request IDs leaked between clients")
	}
}

func TestMobileOrchestratorResume(t *testing.T) {
	gw, g := mobileFixture(t)
	s := &cloudHarnessGatewaySession{}
	if err := g.saveSelection("saved", mobileNeon, "xhigh"); err != nil {
		t.Fatal(err)
	}
	g.track("8", geminiRPC{method: "local"})
	send := func(native bool, seq int, body string) cloudMessage {
		t.Helper()
		got, err := gw.message(s, !native, mobileFrame(native, "phone", seq, body))
		if err != nil {
			t.Fatal(err)
		}
		e, ok := decodeCloudGatewayEnvelope(got)
		if !ok || e.Sequence != uint64(seq) {
			t.Fatal("lost envelope")
		}
		return cloudHarnessObject(e.Message["params"])
	}
	params := send(false, 1, `{"method":"thread/resume","id":7,"params":{"threadId":"saved"}}`)
	config := cloudHarnessObject(params["config"])
	if g.display == nil || cloudHarnessString(config, "openai_base_url") != g.display.baseURL() || cloudHarnessString(config, "model_catalog_json") == "" {
		t.Fatal("saved Orchestrator chat fell through to native provider")
	}
	send(true, 1, `{"id":7,"result":{"model":"`+mobileNeon+`","modelProvider":"openai","thread":{"id":"saved","modelProvider":"openai","status":{"type":"idle"}}}}`)
	const turn = `{"id":8,"method":"turn/start","params":{"threadId":"saved","input":[{"type":"text","text":"Continue"}]}}`
	out := send(false, 2, turn)
	ticket := cloudHarnessString(cloudHarnessObject(out["responsesapiClientMetadataPatch"]), "cq_acp_task")
	if ticket == "" || cloudHarnessString(out, "model") != mobileNeon || cloudHarnessString(out, "effort") != "xhigh" {
		t.Fatal("missing ACP task or changed selection")
	}
	if again := send(false, 2, turn); !bytes.Equal(again["responsesapiClientMetadataPatch"], out["responsesapiClientMetadataPatch"]) {
		t.Fatal("duplicate task on reconnect")
	}
	send(true, 2, `{"id":8,"error":{"code":-32000,"message":"test"}}`)
	if g.threads["saved"].ticket != "" || g.pending["8"].method != "local" {
		t.Fatal("failed turn leaked its ticket or claimed local reply")
	}
	// A disconnected socket can reconnect. A client_closed frame instead
	// retires its request IDs and any ticket still waiting for acceptance.
	send(false, 3, turn)
	gw.disconnected(s)
	if g.threads["saved"].ticket == "" {
		t.Fatal("lost task on network disconnect")
	}
	closed := []byte(`{"type":"client_closed","client_id":"mobile","stream_id":"phone"}`)
	if _, err := gw.message(&cloudHarnessGatewaySession{}, true, closed); err != nil {
		t.Fatal(err)
	}
	if len(g.pending) != 1 || g.pending["8"].method != "local" || g.threads["saved"].ticket != "" || len(gw.h.requests) != 0 {
		t.Fatal("closed phone left an orphaned task or affected Desktop")
	}
	if _, err := gw.message(&cloudHarnessGatewaySession{}, true, mobileFrame(false, "other", 1, turn)); err == nil {
		t.Fatal("unsubscribed client borrowed another client's chat")
	}
}
