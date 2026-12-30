package proxy

import (
	"bytes"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
)

func TestCodexRedistributionAfterWebSocketDNSFailure(t *testing.T) {
	for _, transport := range []string{"websocket", "http"} {
		t.Run(transport, func(t *testing.T) {
			coordinator, seed, factory, ctx := codexWSQuotaReplanFixtureWithAnchor(t, "")
			factory.DefaultAccountKey = ""
			factory.Capacity = NewCodexCapacityLedger(factory.Now, time.Hour)
			restoreTestCodexQuota(factory.Capacity, "account-a", factory.Now())
			restoreTestCodexQuota(factory.Capacity, "account-b", factory.Now())
			scheduled, err := coordinator.RedistributeTaskAffinities(ctx)
			if err != nil || scheduled.ScheduledLeases != 1 {
				t.Fatalf("redistribution %+v, err %v", scheduled, err)
			}

			frame := codexTerminatingWSFrame("turn-b", "")
			dns := &net.DNSError{Err: "timeout", IsTimeout: true, IsTemporary: true}
			// DNS failed before any write. Only the subsequent disconnect
			// after sending the frame makes delivery uncertain and pins A.
			upstream := &codexWSBrokerConnStub{reads: []codexWSBrokerRead{{err: io.ErrUnexpectedEOF}}}
			dialer := &codexWSBrokerDialerStub{outcomes: map[codex.AccountKey][]codexWSBrokerDialOutcome{
				"account-a": {{err: dns}, {conn: upstream}},
			}}
			broker, err := newCodexTerminatingWSBroker(codexTerminatingWSBrokerConfig{
				Plans: factory, Capacity: factory.Capacity, Upstream: dialer,
				UpstreamURL: "wss://example.invalid/responses", DownstreamGeneration: 41,
			})
			if err != nil {
				t.Fatal(err)
			}
			downstream := &codexWSBrokerConnStub{
				reads:         []codexWSBrokerRead{{messageType: websocket.TextMessage, payload: frame}, {err: io.EOF}},
				controlWrites: make(chan codexWSBrokerWrite, 16),
			}
			if err := broker.Serve(ctx, downstream); !errors.Is(err, io.ErrUnexpectedEOF) ||
				len(dialer.accounts) != 2 || dialer.accounts[0] != "account-a" || dialer.accounts[1] != "account-a" {
				t.Fatalf("interrupted response = %v, accounts %v", err, dialer.accounts)
			}
			if writes := upstream.writtenPayloads(); len(writes) != 1 || !bytes.Equal(writes[0], frame) {
				t.Fatalf("expected exactly one original frame, got %q", writes)
			}

			// Only B now reports positive quota. A delta must not be reset
			// to chase that alternative until the same-account retry drains.
			factory.Capacity = NewCodexCapacityLedger(factory.Now, time.Hour)
			restoreTestCodexQuota(factory.Capacity, "account-b", factory.Now())
			protocol := CodexProtocolRequest{Model: seed.RequestedModel, Metadata: CodexTurnMetadataResult{
				Strong: true, Metadata: CodexTurnMetadata{SessionID: seed.Key.Lane.Session, ThreadID: seed.Key.Lane.Thread, TurnID: "turn-b", RequestKind: CodexRequestTurn},
			}}
			if factory.ShouldRedistribute(ctx, protocol, "account-a") {
				t.Fatal("requested a delta reset while the original account was still required")
			}
			factory.TransportKind = transport
			if transport == "http" {
				frame = bytes.Replace(frame, []byte(`"type":"response.create",`), nil, 1)
			}
			retry, err := factory.Build(ctx, CodexHTTPRequestPlanInput{Encoded: frame})
			if err != nil {
				t.Fatalf("same-turn retry: %#v", err)
			}
			defer retry.Frozen.Release()
			if accounts := retry.Dispatch.Accounts(); len(accounts) != 1 || accounts[0].Choice().AccountKey != "account-a" {
				t.Fatal("retry did not retain the original account exclusively")
			}
			handle, err := retry.leaseHandle.MarkDispatched()
			if err != nil {
				t.Fatal(err)
			}
			if transport == "websocket" {
				handle, err = handle.AdmitWebSocketContext(ctx, CodexWebSocketAdmissionEvidence{
					DownstreamGeneration: 42, UpstreamGeneration: 1, ResponseCreated: true, ResponseID: "retry-id",
				})
			} else {
				handle, err = handle.AdmitHTTP2xx()
			}
			if err != nil {
				t.Fatal(err)
			}
			handle, err = handle.ProviderCompleted(CodexHTTPCompletionEvidence{})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := handle.Drain(); err != nil {
				t.Fatal(err)
			}
			if !factory.ShouldRedistribute(ctx, protocol, "account-a") {
				t.Fatal("redistribution remained blocked after the retry drained")
			}
			key := NewCodexLeaseKey(protocol.Metadata.Metadata)
			snapshot, err := coordinator.LoadRouteSnapshot(ctx, key, []codex.AccountKey{"account-a", "account-b"}, factory.Authority)
			if err != nil || snapshot.RedistributionGeneration != scheduled.JournalGeneration {
				t.Fatalf("retry consumed pending redistribution: generation %d, err %v", snapshot.RedistributionGeneration, err)
			}
		})
	}
}
