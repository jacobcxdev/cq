package main

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/alecthomas/kong"
	"github.com/jacobcxdev/cq/internal/desktopnotify"
	zaiprov "github.com/jacobcxdev/cq/internal/provider/zai"
	"github.com/jacobcxdev/cq/internal/provider/zai/zcode"
)

func TestZCodeOfferMonitoringHasNoCLICommand(t *testing.T) {
	var tree ZAICmd
	parser, err := kong.New(&tree, kong.Writers(io.Discard, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parser.Parse([]string{"zcode", "claims", "watch"}); err == nil {
		t.Fatal("background offer monitoring was exposed as a CLI command")
	}
}

func TestZCodeOfferPollReportsEachAccountThroughReadOnlyFeed(t *testing.T) {
	var events []desktopnotify.Event
	poll := zcodeOfferNotifications{
		accounts: func() ([]zaiprov.Account, error) {
			return []zaiprov.Account{
				zcodeClaimAccount("one", "primary"),
				{ID: "key-only"},
				zcodeClaimAccount("two", "secondary"),
			}, nil
		},
		client: zcode.Client{HTTP: zcodeClaimTestDoer(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodGet || r.URL.Path != "/api/v1/marketing/touch" {
				t.Fatalf("offer polling sent %s %s", r.Method, r.URL.Path)
			}
			switch r.Header.Get("X-Device-Mid") {
			case "11111111-1111-4111-8111-111111111111":
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
			case "22222222-2222-4222-8222-222222222222":
				return zcodeClaimResponse(zcodeClaimOfferFixture), nil
			default:
				t.Fatal("poll used an unexpected browser identity")
				return nil, nil
			}
		})},
		publish: func(_ context.Context, event desktopnotify.Event) error {
			events = append(events, event)
			return nil
		},
	}
	err := poll.poll(t.Context())
	if err == nil || !strings.Contains(err.Error(), "primary") {
		t.Fatalf("expected failed account diagnostic, got %v", err)
	}
	if len(events) != 1 || events[0].Kind != desktopnotify.ZCodeOffer ||
		events[0].Key != "two\x00gift-campaign\x00gift-plan" || !strings.Contains(events[0].Body, "secondary") {
		t.Fatalf("unexpected offer events: %+v", events)
	}
}
