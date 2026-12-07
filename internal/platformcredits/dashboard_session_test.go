package platformcredits

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestDashboardSessionRead(t *testing.T) {
	const session = "sess-test-credential-without-live-access"
	for _, test := range []struct {
		name     string
		status   int
		header   string
		value    string
		expected error
	}{
		{name: "current balance", status: http.StatusOK},
		{name: "expired session", status: http.StatusUnauthorized, expected: ErrLoginRequired},
		{name: "verification required", status: http.StatusForbidden, header: "Cf-Mitigated", value: "challenge", expected: ErrBrowserVerificationRequired},
		{name: "cached balance", status: http.StatusOK, header: "Age", value: "90", expected: ErrBalanceUnavailable},
		{name: "redirect", status: http.StatusTemporaryRedirect, header: "Location", value: "/different", expected: ErrBalanceUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/v1/dashboard/billing/credit_grants" ||
					r.Header.Get("Authorization") != "Bearer "+session || r.Header.Get("OpenAI-Organization") != "org-expected" ||
					r.Header.Get("Cookie") != "" {
					t.Error("unexpected route, scope or credentials")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if test.header != "" {
					w.Header().Set(test.header, test.value)
				}
				w.WriteHeader(test.status)
				_, _ = fmt.Fprint(w, grantFixture("12.3456789", time.Now().Add(time.Hour)))
			}))
			defer server.Close()
			client := server.Client()
			client.CheckRedirect = dashboardBalanceClient.CheckRedirect
			reading, err := readDashboardSession(context.Background(), client, server.URL+"/v1/dashboard/billing/credit_grants", "org-expected", session)
			if test.expected == nil {
				if err != nil || reading.Organization != "org-expected" || reading.AvailableMicros != 12_345_678 {
					t.Fatalf("billing reading %+v, %v", reading, err)
				}
			} else if !errors.Is(err, test.expected) || reading != (Reading{}) {
				t.Fatalf("billing reading %+v, error %v, want %v", reading, err, test.expected)
			}
		})
	}
}
