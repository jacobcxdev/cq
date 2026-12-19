package gemini

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/provider"
	"github.com/jacobcxdev/cq/internal/quota"
)

func TestUsageAndExplicitAccountListing(t *testing.T) {
	if _, ok := any(New()).(provider.Discoverer); ok {
		t.Fatal("cache hits must not invoke the CLI")
	}
	p := &Provider{usage: func(context.Context) ([]byte, error) {
		return quotaFixture(validGeminiBuckets), nil
	}}
	results, err := p.Fetch(t.Context(), time.Time{})
	if err != nil || len(results) != 1 || !results[0].IsUsable() || results[0].Windows[quota.Window5Hour].RemainingPct != 43 {
		t.Fatalf("quota = %#v, err = %v", results, err)
	}
	accounts, err := p.Accounts(t.Context())
	if err != nil || len(accounts) != 1 || accounts[0].AccountID != results[0].AccountID || !accounts[0].Active || accounts[0].Label != "Antigravity CLI" {
		t.Fatalf("accounts = %#v, err = %v", accounts, err)
	}
}

func TestUsageFailuresAreClassifiedAndRedacted(t *testing.T) {
	const private = "PRIVATE_CLI_DIAGNOSTIC"
	for _, tc := range []struct {
		name string
		body []byte
		err  error
		code string
	}{
		{"missing", nil, exec.ErrNotFound, "not_configured"},
		{"cancelled", nil, context.Canceled, "fetch_error"},
		{"deadline", nil, context.DeadlineExceeded, "fetch_error"},
		{"failed", quotaFixture(validGeminiBuckets), errors.New(private), "fetch_error"},
		{"malformed", []byte(private), nil, "parse_error"},
		{"third party only", quotaFixture(""), nil, "api_error"},
		{"panic", nil, nil, "fetch_panic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &Provider{usage: func(context.Context) ([]byte, error) {
				if tc.name == "panic" {
					panic(private)
				}
				return tc.body, tc.err
			}}
			result, err := p.Fetch(t.Context(), time.Time{})
			if err != nil || len(result) != 1 || result[0].Error == nil || result[0].Error.Code != tc.code || result[0].AccountID != antigravityAccountID || len(result[0].Windows) > 0 || strings.Contains(result[0].Error.Message, private) {
				t.Fatalf("unexpected result %#v, err = %v", result, err)
			}
			accounts, err := p.Accounts(t.Context())
			if len(accounts) != 0 || (err == nil) != (tc.code == "not_configured") || (err != nil && strings.Contains(err.Error(), private)) {
				t.Fatalf("unexpected accounts %#v, err = %v", accounts, err)
			}
		})
	}
}
