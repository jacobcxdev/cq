package resetcoord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/httputil"
	"github.com/jacobcxdev/cq/internal/quota"
)

const testBearer = "example-device-credential"

func TestCoordinatorEndpointMustBeHTTPSOrigin(t *testing.T) {
	for _, endpoint := range []string{"http://127.0.0.1:8080", "https://user:pass@example.test", "https://example.test/other", "https://example.test?token=secret", "https://example.test#fragment", "https:///"} {
		if _, err := New(endpoint, testBearer, nil); err == nil {
			t.Errorf("accepted invalid endpoint %q", endpoint)
		}
	}
}

func TestCoordinatorNeverFollowsRedirect(t *testing.T) {
	var redirected atomic.Bool
	sink := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		redirected.Store(true)
	}))
	defer sink.Close()
	source := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, sink.URL+"/capture", http.StatusTemporaryRedirect)
	}))
	defer source.Close()
	client, err := New(source.URL, testBearer, source.Client())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Read(t.Context(), ""); err == nil {
		t.Fatal("redirect accepted")
	}
	if redirected.Load() {
		t.Fatal("redirect forwarded")
	}
}

func TestCoordinatorReadPreservesConditionalRequest(t *testing.T) {
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/state" || r.Header.Get("Authorization") != "Bearer "+testBearer {
			t.Errorf("unexpected state request")
		}
		w.Header().Set("ETag", `"revision-2"`)
		if r.Header.Get("If-None-Match") == `"revision-2"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"policy":{"revision":2}}`)
	}))
	defer s.Close()
	client, err := New(s.URL, testBearer, s.Client())
	if err != nil {
		t.Fatal(err)
	}
	first, err := client.Read(t.Context(), "")
	if err != nil || first.State.Policy.Revision != 2 || first.ETag != `"revision-2"` {
		t.Fatalf("first read = %+v, %v", first, err)
	}
	second, err := client.Read(t.Context(), first.ETag)
	if err != nil || !second.NotModified || second.ETag != first.ETag {
		t.Fatalf("conditional read = %+v, %v", second, err)
	}
}

func TestCoordinatorBoundsAndRedactsErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"oversized", http.StatusOK, strings.Repeat("x", httputil.MaxResponseBody+1), httputil.ErrBodyTooLarge},
		{"untrusted-error", http.StatusForbidden, `{"error":"secret data with spaces"}`, &RemoteError{Status: http.StatusForbidden}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer s.Close()
			client, err := New(s.URL, testBearer, s.Client())
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Read(context.Background(), "")
			if tc.name == "oversized" {
				if !errors.Is(err, tc.want) {
					t.Fatalf("oversized body: %v", err)
				}
			} else {
				var remote *RemoteError
				if !errors.As(err, &remote) || remote.Status != tc.status || strings.Contains(err.Error(), "secret") {
					t.Fatalf("unexpected remote error shape: %v", err)
				}
			}
		})
	}
}

func TestCoordinatorArmRequiresMatchingReceipt(t *testing.T) {
	for _, reply := range []string{
		`{}`,
		`{"claim":{"id":"different","state":"armed","reset_at":1000}}`,
		`{"claim":{"id":"claim1","state":"reserved","reset_at":1000}}`,
		`{"claim":{"id":"claim1","state":"armed","reset_at":900}}`,
	} {
		t.Run(reply, func(t *testing.T) {
			s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/arm" || r.Method != http.MethodPost {
					t.Error("unexpected arm request")
				}
				fmt.Fprint(w, reply)
			}))
			defer s.Close()
			client, err := New(s.URL, testBearer, s.Client())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.Arm(t.Context(), ArmRequest{ClaimID: "claim1", ResetAt: 1000}); err == nil {
				t.Fatal("invalid arm receipt accepted")
			}
		})
	}
}

func TestCoordinatorMutationWire(t *testing.T) {
	requests := make(chan string, 3)
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer "+testBearer || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("unexpected mutation metadata")
		}
		body, err := httputil.ReadBody(r.Body)
		if err != nil {
			t.Error(err)
		}
		requests <- r.URL.Path + " " + string(body)
		switch r.URL.Path {
		case "/v1/reserve":
			fmt.Fprint(w, `{"claim":{"id":"claim1","device":"pc","account":"a","grant":"g","request_id":"k","state":"reserved","reset_at":1000}}`)
		case "/v1/arm":
			fmt.Fprint(w, `{"claim":{"id":"claim1","state":"armed","reset_at":1000}}`)
		case "/v1/complete":
			fmt.Fprint(w, `{"claim":{"id":"claim1","outcome":"applied","result_reset_at":2000}}`)
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}))
	defer s.Close()
	client, err := New(s.URL, testBearer, s.Client())
	if err != nil {
		t.Fatal(err)
	}
	claim, err := client.Reserve(t.Context(), ReserveRequest{Revision: 9, Account: "a", Grant: "g", RequestID: "k"})
	if err != nil || claim.ID != "claim1" {
		t.Fatalf("reserve: %+v %v", claim, err)
	}
	claim, err = client.Arm(t.Context(), ArmRequest{ClaimID: claim.ID, ResetAt: 1000, Remaining: 0, ObservedAt: 900})
	if err != nil || claim.State != Armed {
		t.Fatalf("arm: %+v %v", claim, err)
	}
	claim, err = client.Complete(t.Context(), CompleteRequest{ClaimID: claim.ID, Outcome: Applied, ResetAt: 2000})
	if err != nil || claim.ResultResetAt != 2000 {
		t.Fatalf("complete: %+v %v", claim, err)
	}
	for _, want := range []string{
		`/v1/reserve {"revision":9,"account":"a","grant":"g","request_id":"k"}`,
		`/v1/arm {"claim_id":"claim1","reset_at":1000,"remaining":0,"observed_at":900}`,
		`/v1/complete {"claim_id":"claim1","outcome":"applied","reset_at":2000}`,
	} {
		if got := <-requests; got != want {
			t.Errorf("request = %q, want %q", got, want)
		}
	}
}

func TestCoordinatorActivationAcknowledgesPausingCutover(t *testing.T) {
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/activate" || r.Header.Get("Authorization") != "Bearer "+testBearer {
			t.Error("unexpected activation request")
		}
		fmt.Fprint(w, `{"instance_id":"portfolio","device":"pc","devices":[{"id":"pc","active":true}],"policy":{"enabled":false}}`)
	}))
	defer s.Close()
	client, err := New(s.URL, testBearer, s.Client())
	if err != nil {
		t.Fatal(err)
	}
	state, err := client.Activate(t.Context())
	if err != nil || state.InstanceID != "portfolio" || state.Device != "pc" || len(state.Devices) != 1 || !state.Devices[0].Active || state.Policy.Enabled {
		t.Fatalf("invalid activation receipt: %+v, %v", state, err)
	}
}

func TestCoordinatorInstanceBindingIsRequiredBeforeAcceptingArm(t *testing.T) {
	const instance = "binding1"
	for _, returned := range []string{"", instance, "other-instance"} {
		t.Run(returned, func(t *testing.T) {
			s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("CQ-Reset-Instance") != instance {
					t.Error("missing bound instance request header")
				}
				if returned != "" {
					w.Header().Set("CQ-Reset-Instance", returned)
				}
				fmt.Fprint(w, `{"claim":{"id":"claim1","state":"armed","reset_at":1000}}`)
			}))
			defer s.Close()
			unbound, err := New(s.URL, testBearer, s.Client())
			if err != nil {
				t.Fatal(err)
			}
			client, err := unbound.BindInstance(instance)
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Arm(t.Context(), ArmRequest{ClaimID: "claim1", ResetAt: 1000})
			if returned == instance && err != nil {
				t.Fatal(err)
			}
			if returned != instance && !errors.Is(err, ErrInstanceMismatch) {
				t.Fatalf("arm with unexpected instance: %v", err)
			}
		})
	}
}

func TestCoordinatorRetireRequiresExactInstanceAndTombstone(t *testing.T) {
	const id = "retirement-instance"
	for _, tc := range []struct {
		name, header, body string
		want               bool
	}{
		{"success", id, `{"instance_id":"retirement-instance","retired":true}`, true},
		{"identity missing", "", `{"instance_id":"retirement-instance","retired":true}`, false},
		{"identity changed", id, `{"instance_id":"different-instance","retired":true}`, false},
		{"not retired", id, `{"instance_id":"retirement-instance"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/retire" || r.Header.Get(instanceHeader) != id || r.Header.Get("Authorization") != "Bearer "+testBearer {
					t.Error("retirement sent without required authority")
				}
				body, err := httputil.ReadBody(r.Body)
				if err != nil || string(body) != `{"instance_id":"retirement-instance"}` {
					t.Error("retirement sent with wrong instance body")
				}
				w.Header().Set(instanceHeader, tc.header)
				fmt.Fprint(w, tc.body)
			}))
			defer s.Close()
			client, err := New(s.URL, testBearer, s.Client())
			if err != nil {
				t.Fatal(err)
			}
			state, err := client.Retire(t.Context(), id)
			if tc.want && (err != nil || !state.Retired) {
				t.Fatalf("expected retirement receipt: %+v %v", state, err)
			}
			if !tc.want && err == nil {
				t.Fatal("accepted invalid retirement receipt")
			}
		})
	}
}

func TestCoordinatorHintTransportPreservesExpiryAndExplicitClear(t *testing.T) {
	now := time.Unix(300, 549_982_235).UTC()
	hint := &quota.DemandHint{Start: now, Until: now.Add(time.Hour), Multiplier: 2, ReferenceRate: 0.2}
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/hint" || r.Header.Get(instanceHeader) != "portfolio" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		var body struct {
			Revision uint64          `json:"policy_revision"`
			Hint     json.RawMessage `json:"hint"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Revision != 4 {
			t.Errorf("unexpected request %+v: %v", body, err)
		}
		switch calls.Add(1) {
		case 1:
			var got quota.DemandHint
			if err := json.Unmarshal(body.Hint, &got); err != nil || !got.Until.Equal(hint.Until) || !got.Start.Equal(now) {
				t.Errorf("precision lost: %s (%v)", body.Hint, err)
			}
		case 2:
			if string(body.Hint) != "null" {
				t.Errorf("expected explicit clear, got %s", body.Hint)
			}
		}
		w.Header().Set(instanceHeader, "portfolio")
		_ = json.NewEncoder(w).Encode(map[string]any{"hint": body.Hint})
	}))
	defer server.Close()
	client, err := New(server.URL, testBearer, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	client, err = client.BindInstance("portfolio")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.SetHint(t.Context(), HintRequest{PolicyRevision: 4, Hint: &quota.DemandHint{}}); err == nil {
		t.Fatal("invalid hint reached transport")
	}
	got, err := client.SetHint(t.Context(), HintRequest{PolicyRevision: 4, Hint: hint})
	if err != nil || got.Hint == nil || !got.Hint.Until.Equal(hint.Until) {
		t.Fatalf("unexpected hint response %+v: %v", got.Hint, err)
	}
	got, err = client.SetHint(t.Context(), HintRequest{PolicyRevision: 4})
	if err != nil || got.Hint != nil || calls.Load() != 2 {
		t.Fatalf("unexpected clear response %+v: %v", got.Hint, err)
	}
}

func TestCoordinatorExpandChecksInstanceAndPausedRoster(t *testing.T) {
	for _, tc := range []struct {
		name, receipt string
		want          bool
	}{
		{"success", `{"instance_id":"expected","accounts":["a","b"],"roster_mismatch":true}`, true},
		{"swapped", `{"instance_id":"other","accounts":["a","b"],"roster_mismatch":true}`, false},
		{"partial", `{"instance_id":"expected","accounts":["a"],"roster_mismatch":true}`, false},
		{"enabled", `{"instance_id":"expected","accounts":["a","b"],"roster_mismatch":true,"policy":{"enabled":true}}`, false},
		{"unfenced", `{"instance_id":"expected","accounts":["a","b"]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/expand" || r.Header.Get(instanceHeader) != "expected" || r.Header.Get("Authorization") != "Bearer "+testBearer {
					t.Error("expansion sent without required authority")
				}
				body, err := httputil.ReadBody(r.Body)
				if err != nil || string(body) != `{"instance_id":"expected","accounts":["a","b"]}` {
					t.Error("unexpected expansion request")
				}
				w.Header().Set(instanceHeader, "expected")
				fmt.Fprint(w, tc.receipt)
			}))
			defer s.Close()
			client, err := New(s.URL, testBearer, s.Client())
			if err != nil {
				t.Fatal(err)
			}
			err = client.Expand(t.Context(), "expected", []string{"b", "a"})
			if (err == nil) != tc.want {
				t.Fatalf("unexpected expansion result %v", err)
			}
		})
	}
}
