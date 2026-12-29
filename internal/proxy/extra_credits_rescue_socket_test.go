package proxy

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/testutil"
)

func TestRescueOpenSocketSurvivesCreditToggle(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := (&websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		for {
			kind, body, err := c.ReadMessage()
			if err != nil {
				return
			}
			calls.Add(1)
			if c.WriteMessage(kind, body) != nil {
				return
			}
		}
	}))
	defer upstream.Close()
	target, _ := url.Parse(upstream.URL)
	policy := &codex.ExtraCreditsPolicy{FS: fsutil.NewMemFS(), Path: testutil.Abs("/state/codex-extra-credits.json")}
	relay := &RescueRelay{Origin: testRescueOrigin(t), Transport: rescueRoundTripperFunc(func(r *http.Request) (*http.Response, error) {
		out := r.Clone(r.Context())
		u := *r.URL
		u.Scheme = target.Scheme
		u.Host = target.Host
		out.URL = &u
		out.Host = u.Host
		return http.DefaultTransport.RoundTrip(out)
	})}
	server := httptest.NewServer(relay)
	defer server.Close()
	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/responses", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if err := c.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-6-astra"}`)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.ReadMessage(); err != nil {
		t.Fatal(err)
	}
	if err := policy.Set("account-a", false); err != nil {
		t.Fatal(err)
	}
	guard := &CodexExtraCreditsGuard{Policy: policy}
	if err := guard.Check(t.Context(), RouteChoice{AccountKey: "account-a"}); err == nil {
		t.Fatal("normal mode admitted restricted account without allowance")
	}
	if err := c.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-6-astra"}`)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.ReadMessage(); err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("upstream calls=%d, want 2", got)
	}
}
