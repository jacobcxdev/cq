package proxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
)

// Fail a real masked WebSocket fragment at the socket boundary. The first
// fragment reaches the peer. A timeout on FIN has ambiguous delivery.
type uploadFaultConn struct {
	net.Conn
	armed, final, failed bool
	fragments            int
	deadline             time.Time
}

func (c *uploadFaultConn) SetWriteDeadline(t time.Time) error {
	c.deadline = t
	return c.Conn.SetWriteDeadline(t)
}
func (c *uploadFaultConn) Write(p []byte) (int, error) {
	if c.armed && len(p) > 0 {
		c.fragments++
		if c.fragments > 1 && (p[0]&0x80 != 0) == c.final {
			c.failed = true
			return 0, os.ErrDeadlineExceeded
		}
	}
	return c.Conn.Write(p)
}

func brokenUpload(t *testing.T, final bool) (*websocket.Conn, *uploadFaultConn) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		if _, _, err := c.ReadMessage(); err == nil {
			t.Error("broken connection delivered a complete message")
		}
	}))
	t.Cleanup(server.Close)
	var sock *uploadFaultConn
	dialer := websocket.Dialer{NetDialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		sock = &uploadFaultConn{Conn: c, final: final}
		return sock, nil
	}}
	c, _, err := dialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	sock.armed = true
	return c, sock
}

func TestCodexWSUploadRecovery(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		final, admitted, twice, reserved bool
		dials                            int
	}{
		{name: "interrupted fragment", dials: 2},
		{name: "ambiguous final fragment", final: true, dials: 1},
		{name: "admitted upgrade", admitted: true, dials: 1},
		{name: "second interruption", twice: true, dials: 2},
		{name: "reserve during recovery", reserved: true, dials: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			coordinator, _, _ := openCodexLeaseRuntimeTestCoordinator(t)
			runtimeLease := newCodexLeaseRuntimeTest(t, coordinator)
			plan := codexLeaseRuntimeTestPlan("turn-a", []CodexLeaseAttemptSlotPlan{{AccountKey: "account-a", CandidateID: "candidate-a", Kind: CodexAttemptSlotDirect}})
			frame := codexTerminatingWSFrame("turn-a", `,"instructions":"`+strings.Repeat("x", 180000)+`"`)
			downstream := &codexWSBrokerConnStub{reads: []codexWSBrokerRead{{messageType: websocket.TextMessage, payload: frame}, {err: io.EOF}}}
			first, sock := brokenUpload(t, tc.final)
			response := &http.Response{StatusCode: 101, Header: make(http.Header)}
			if tc.admitted {
				response.Header.Set("X-Codex-Turn-State", "admitted")
			}
			upstream := &codexWSBrokerConnStub{reads: []codexWSBrokerRead{
				{messageType: websocket.TextMessage, payload: []byte(`{"type":"response.created","response":{"id":"r"}}`)},
				{messageType: websocket.TextMessage, payload: []byte(`{"type":"response.completed","response":{"id":"r","end_turn":true}}`)},
			}}
			var second websocketRelayConn = upstream
			if tc.twice {
				second, _ = brokenUpload(t, false)
			}
			dialer := &codexWSBrokerDialerStub{outcomes: map[codex.AccountKey][]codexWSBrokerDialOutcome{"account-a": {{conn: first, response: response}, {conn: second, response: &http.Response{StatusCode: 101}}}}}
			if tc.reserved {
				plan.Slots = append(plan.Slots, CodexLeaseAttemptSlotPlan{AccountKey: "account-b", CandidateID: "candidate-b", Kind: CodexAttemptSlotDirect})
				dialer.outcomes["account-a"][1] = codexWSBrokerDialOutcome{err: &codexReserveLimitError{CachedUsageLimitError: &CachedUsageLimitError{}}, skipDispatch: true}
				dialer.connections = map[codex.AccountKey][]websocketRelayConn{"account-b": {upstream}}
			}
			broker, err := newCodexTerminatingWSBroker(codexTerminatingWSBrokerConfig{Plans: &codexWSBrokerPlannerStub{runtime: runtimeLease, slots: plan.Slots}, Upstream: dialer, UpstreamURL: "wss://example.invalid/responses", DownstreamGeneration: 41})
			if err != nil {
				t.Fatal(err)
			}
			err = broker.Serve(context.Background(), downstream)
			if !sock.failed || len(dialer.accounts) != tc.dials || sock.deadline.IsZero() {
				t.Fatalf("interrupted=%v dials=%v deadline=%v err=%v", sock.failed, dialer.accounts, sock.deadline, err)
			}
			got := upstream.writtenPayloads()
			if tc.dials > 1 && dialer.accounts[1] != "account-a" {
				t.Fatal("retry switched accounts")
			}
			if tc.dials >= 2 && !tc.twice {
				if err != nil || len(got) != 1 || !bytes.Equal(got[0], frame) || len(downstream.writtenPayloads()) != 2 {
					t.Fatalf("delivery: %v upstream=%d downstream=%d", err, len(got), len(downstream.writtenPayloads()))
				}
			} else if err == nil || len(got) != 0 {
				t.Fatalf("unexpected recovery: %v writes=%d", err, len(got))
			}
			if tc.final || tc.admitted {
				if f := classifyCodexWebSocketFailure(err); f.Reason != codexWebSocketFailureReasonUpstreamOutcomeIndeterminate {
					t.Fatalf("lost ambiguity: %+v", f)
				}
			}
			if tc.twice {
				if failure := classifyCodexWebSocketFailure(err); failure.Stage != codexWebSocketFailureStageUpstreamWrite || failure.Reason != codexWebSocketFailureReasonWriteTimeout {
					t.Fatalf("unexpected failure: %+v", failure)
				}
				if ok, reason, err := runtimeLease.requestPlanningAvailable(plan.Key, plan.Accounts, plan.Authority); err != nil || !ok {
					t.Fatalf("unfinished upload blocked a later retry: %s %v", reason, err)
				}
			}
		})
	}
}

// Shorten only a deadline set by the production uploader. The outer context
// fails the test if an unbounded write slips back in.
type uploadTestSocket struct {
	*websocket.Conn
	deadlines []time.Time
}

func (c *uploadTestSocket) SetWriteDeadline(at time.Time) error {
	c.deadlines = append(c.deadlines, at)
	if !at.IsZero() {
		at = time.Now().Add(250 * time.Millisecond)
	}
	return c.Conn.SetWriteDeadline(at)
}

func TestCodexWSUploadSocketDeadline(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		<-release
	}))
	defer server.Close()
	defer close(release)
	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.NetConn().(*net.TCPConn).SetWriteBuffer(4096); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sock := &uploadTestSocket{Conn: c}
	unfinished, err := writeCodexWSRequest(ctx, sock, websocket.BinaryMessage, make([]byte, 15<<20))
	var timeout net.Error
	if !unfinished || !errors.As(err, &timeout) || !timeout.Timeout() || ctx.Err() != nil {
		t.Fatalf("expected partial upload timeout before cancellation, got unfinished=%t err=%v ctx=%v", unfinished, err, ctx.Err())
	}
}

func TestCodexWSUploadCompressedProgress(t *testing.T) {
	frame := bytes.Repeat([]byte("progress"), 1<<16)
	done := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := (&websocket.Upgrader{EnableCompression: true}).Upgrade(w, r, nil)
		if err != nil {
			done <- err
			return
		}
		defer c.Close()
		_, got, err := c.ReadMessage()
		if err == nil && !bytes.Equal(got, frame) {
			err = errors.New("compressed upload changed")
		}
		done <- err
	}))
	defer server.Close()
	c, _, err := (&websocket.Dialer{EnableCompression: true}).Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	sock := &uploadTestSocket{Conn: c}
	if unfinished, err := writeCodexWSRequest(context.Background(), sock, websocket.TextMessage, frame); unfinished || err != nil {
		t.Fatalf("upload: %t %v", unfinished, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	d := sock.deadlines
	if len(d) < 3 || !d[len(d)-2].After(d[0]) || !d[len(d)-1].IsZero() {
		t.Fatalf("expected deadline renewal and reset: %v", d)
	}
}

func TestCodexWSUploadCancelledBeforeWrite(t *testing.T) {
	c, sock := brokenUpload(t, false)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	unfinished, err := writeCodexWSRequest(ctx, c, websocket.TextMessage, []byte("request"))
	if !errors.Is(err, context.Canceled) || !unfinished || sock.fragments != 0 {
		t.Fatalf("cancelled upload: err=%v unfinished=%t fragments=%d", err, unfinished, sock.fragments)
	}
}
