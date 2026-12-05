package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/app"
	"github.com/jacobcxdev/cq/internal/resetcoord"
)

func TestSharedResetRuntimeRejectsClaimForAnotherGrant(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/state":
			_ = json.NewEncoder(w).Encode(resetcoord.State{InstanceID: "portfolio", Device: "mac", Plan: &resetcoord.Plan{Revision: 8}})
		case "/v1/reserve":
			var body resetcoord.ReserveRequest
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Revision != 8 || body.Account != "opaque-account" || body.Grant != "opaque-grant" {
				t.Errorf("unexpected reservation %+v: %v", body, err)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"claim": resetcoord.Claim{
				ID: "claim", Device: "mac", State: resetcoord.Reserved, Account: body.Account, Grant: "another-grant", RequestID: body.RequestID,
			}})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	client, err := resetcoord.New(srv.URL, "test-token", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	authority := sharedResetRuntime{
		client:     client,
		instanceID: "portfolio",
		revision:   func() (uint64, error) { return 8, nil },
		identify: func(context.Context, app.CodexSharedResetRequest) (resetcoord.GrantRef, error) {
			return resetcoord.GrantRef{Account: "opaque-account", Grant: "opaque-grant"}, nil
		},
	}
	reservation, err := authority.Reserve(t.Context(), app.CodexSharedResetRequest{WeeklyResetAt: time.Now().Add(time.Hour)})
	if err == nil || reservation.ClaimID != "" {
		t.Fatalf("unexpected claim from another grant: %+v %v", reservation, err)
	}
}
