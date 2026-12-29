package proxy

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRescueForwardsOnlyUpstreamCredentials(t *testing.T) {
	const control = "test-control"
	privateHeaders := []string{"Proxy-Authorization", "X-Api-Key", "X-Cq-Token", runtimeCallerAuthorityHeader, "X-CQ-Candidate-Control", "X-CQ-Serving-Challenge", "X-CQ-Native-Caller"}
	for _, path := range []string{"/responses", "/responses/compact"} {
		t.Run(path, func(t *testing.T) {
			calls := 0
			relay := &RescueRelay{Origin: testRescueOrigin(t), LocalToken: control, Transport: rescueRoundTripperFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.String() != DefaultCodexUpstream+path || r.Header.Get("Authorization") != "Bearer opaque-token" || r.Header.Get("OpenAI-Beta") != "preserved" {
					t.Error("rescue changed destination or caller")
				}
				for _, name := range privateHeaders {
					if r.Header.Get(name) != "" {
						t.Errorf("forwarded private header %s", name)
					}
				}
				return &http.Response{StatusCode: http.StatusAccepted, Header: make(http.Header), Body: http.NoBody}, nil
			})}
			for _, auth := range []string{"Bearer " + control, "Bearer opaque-token"} {
				r := testRescueRequest(t, http.MethodPost, path, nil)
				r.Header.Set("Authorization", auth)
				r.Header.Set("OpenAI-Beta", "preserved")
				for _, name := range privateHeaders {
					r.Header.Set(name, control)
				}
				w := httptest.NewRecorder()
				relay.ServeHTTP(w, r)
				want := http.StatusAccepted
				if auth == "Bearer "+control {
					want = http.StatusForbidden
				}
				if w.Code != want {
					t.Fatalf("status %d, want %d", w.Code, want)
				}
			}
			if calls != 1 {
				t.Fatalf("upstream calls = %d, want 1", calls)
			}
		})
	}
}
