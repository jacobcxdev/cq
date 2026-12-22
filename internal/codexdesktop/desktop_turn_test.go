package codexdesktop

import (
	"context"
	"os/exec"
	"testing"
)

func TestDesktopTurnRefreshOnlyForGatewayOwner(t *testing.T) {
	const id = "00000000-0000-7000-8000-000000000001"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cfg := &Settings{IntegrationMode: "native", NativeBindings: &NativeBindings{BusAsset: "fixture.js", Rspack: &NativeRspackBindings{}}}
	// Hold the preceding refresh to observe scheduling without a live renderer.
	previous := make(chan struct{})
	thread := &cloudHarnessThread{id: id, subscriptions: map[string]bool{"stdio": true, "gateway": true}, desktopRefresh: previous}
	h := &cloudHarness{b: &cloudBridge{ctx: ctx, cfg: cfg}, threads: map[string]*cloudHarnessThread{id: thread}}
	notify := func(source, method string) {
		t.Helper()
		if h.observeFrom(source, []byte(`{"method":"`+method+`","params":{"threadId":"`+id+`","turn":{"id":"turn"}}}`)) {
			t.Fatal("consumed a public notification")
		}
	}
	notify("stdio", "turn/started")
	notify("gateway", "turn/started")
	delete(thread.subscriptions, "stdio")
	notify("gateway", "item/started")
	if thread.desktopRefresh != previous {
		t.Fatal("refreshed on local, secondary or item notification")
	}
	notify("gateway", "turn/started")
	start := thread.desktopRefresh
	notify("gateway", "turn/completed")
	if start == previous || thread.desktopRefresh == start {
		t.Fatal("missing gateway turn refresh")
	}
	cancel()
	<-start
	<-thread.desktopRefresh
}

func TestDesktopRemoteTurn(t *testing.T) {
	if out, err := exec.Command("node", "desktop_turn_test.js").CombinedOutput(); err != nil {
		t.Fatalf("remote background turn: %v\n%s", err, out)
	}
}
