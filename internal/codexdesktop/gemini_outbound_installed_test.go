package codexdesktop

import (
	"bytes"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jacobcxdev/cq/internal/httputil"
	"github.com/jacobcxdev/cq/internal/modelregistry"
	"github.com/jacobcxdev/cq/internal/proxy"
)

// Exercise the normal proxy envelope restoration and Z.ai translation. Both
// destinations are local fixtures with no account or upstream inference.
type geminiOutboundFixture struct {
	handler http.Handler
	seen    chan []byte
}

func newGeminiOutboundFixture(t *testing.T, cfg *proxy.Config) *geminiOutboundFixture {
	f := &geminiOutboundFixture{seen: make(chan []byte, 1)}
	zai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.capture(w, r, "glm-5.3-flash")
	}))
	t.Cleanup(zai.Close)
	s := &proxy.Server{
		Config: cfg, CodexNativeHTTP: f, ZAIUpstream: zai.URL,
		ZAIAPIKey: func() (string, error) { return "fixture", nil },
		Catalog:   modelregistry.NewCatalog(modelregistry.Snapshot{Entries: []modelregistry.Entry{{Provider: modelregistry.ProviderZAI, ID: "glm-5.3-flash", Source: modelregistry.SourceNative}}}),
	}
	var err error
	f.handler, err = s.RuntimeHandler()
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *geminiOutboundFixture) TryServe(w http.ResponseWriter, r *http.Request, _ bool) (bool, string) {
	f.capture(w, r, "gpt-6.3-astra")
	return true, "gpt-6.3-astra"
}

func (f *geminiOutboundFixture) capture(w http.ResponseWriter, r *http.Request, model string) {
	body, err := httputil.ReadBody(r.Body)
	request := cloudHarnessObject(body)
	if err != nil || cloudHarnessString(request, "model") != model {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	select {
	case f.seen <- request["input"]:
		switchReply(w, "fixture")
	default:
		w.WriteHeader(http.StatusTooManyRequests)
	}
}

// Discard the post-restart recall answer in both histories. Its echoed facts
// must never mask a missing checkpoint or a lost private MCP receipt.
func (f *geminiOutboundFixture) verify(t *testing.T, rpc *harnessInstalledRPC, id, before, discarded string, facts []string) {
	t.Helper()
	fork := cloudThreadID(rpc.call("thread/fork", map[string]any{"threadId": id, "beforeTurnId": before, "excludeTurns": true, "sandbox": "read-only", "approvalPolicy": "never"}))
	rpc.call("thread/revert", map[string]any{"threadId": id, "beforeTurnId": before})
	for _, target := range []struct{ id, model string }{{fork, "gpt-6.3-astra"}, {id, "glm-5.3-flash"}} {
		next := rand.Text()
		rpc.call("turn/start", map[string]any{"threadId": target.id, "model": target.model, "effort": "high", "input": []map[string]string{{"type": "text", "text": next}}})
		for {
			ev := rpc.next()
			if ev.Method == "turn/completed" && cloudThreadID(ev.Params) == target.id {
				if cloudHarnessString(cloudHarnessObject(cloudHarnessObject(ev.Params)["turn"]), "status") != "completed" {
					t.Fatalf("%s outbound failed", target.model)
				}
				break
			}
		}
		select {
		case input := <-f.seen:
			if bytes.Contains(input, []byte("Antigravity owns this turn.")) || bytes.Contains(input, []byte("call_cq_discovery_")) || bytes.Contains(input, []byte(geminiAdapterSearch)) {
				t.Errorf("%s inherited ACP-only context", target.model)
			}
			if bytes.Contains(input, []byte(discarded)) || bytes.Contains(input, []byte("cq_compaction_v1:")) || bytes.Contains(input, []byte("encrypted_content")) {
				t.Errorf("%s stale or opaque input", target.model)
			}
			last := bytes.Index(input, []byte(next))
			if last < 0 || bytes.Count(input, []byte(next)) != 1 {
				t.Errorf("%s new request missing or repeated", target.model)
			}
			for i, fact := range facts {
				if at := bytes.Index(input, []byte(fact)); at < 0 || at >= last {
					t.Errorf("%s missing or misplaced marker %d", target.model, i)
				}
			}
		default:
			t.Fatal("missing outbound request")
		}
	}
}
