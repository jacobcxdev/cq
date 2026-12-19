package gemini

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

const validGeminiBuckets = `
	{"id":"gemini-weekly","remaining_fraction":0.734,"reset_time":"2026-08-27T06:56:51Z"},
	{"id":"gemini-5h","remaining_fraction":0.426,"reset_time":"2026-08-20T11:56:51Z"}`

func usageFixture(data string) []byte {
	return []byte(fmt.Sprintf(`{"status":"SUCCESS","num_turns":0,"command":{"name":"usage","data":%s}}`, data))
}

func quotaFixture(buckets string) []byte {
	return usageFixture(fmt.Sprintf(`{
		"groups":[
			{"buckets":[%s]},
			{"buckets":[
				{"id":"3p-weekly","remaining_fraction":0.01,"reset_time":"2026-08-27T06:56:51Z"},
				{"id":"3p-5h","remaining_fraction":0.02,"reset_time":"2026-08-20T11:56:51Z"}
			]}
		]
	}`, buckets))
}

func TestParseQuotaSummaryMapsOnlyGeminiBuckets(t *testing.T) {
	result, err := parseQuotaSummary(quotaFixture(validGeminiBuckets))
	if err != nil {
		t.Fatalf("parseQuotaSummary() error = %v", err)
	}
	if result.AccountID != "antigravity-cli" || !result.Active {
		t.Fatalf("identity = %q/%v, want antigravity-cli/true", result.AccountID, result.Active)
	}
	if result.Email != "" || result.Tier != "" {
		t.Fatalf("email/tier = %q/%q, want empty", result.Email, result.Tier)
	}
	if result.Status != quota.StatusOK {
		t.Fatalf("status = %q, want %q", result.Status, quota.StatusOK)
	}
	if len(result.Windows) != 2 {
		t.Fatalf("window count = %d, want 2", len(result.Windows))
	}
	fiveHour := result.Windows[quota.Window5Hour]
	if fiveHour.RemainingPct != 43 {
		t.Fatalf("5h remaining = %d, want 43", fiveHour.RemainingPct)
	}
	wantFiveHourReset := time.Date(2026, time.August, 20, 11, 56, 51, 0, time.UTC).Unix()
	if fiveHour.ResetAtUnix != wantFiveHourReset {
		t.Fatalf("5h reset = %d, want %d", fiveHour.ResetAtUnix, wantFiveHourReset)
	}
	weekly := result.Windows[quota.Window7Day]
	if weekly.RemainingPct != 73 {
		t.Fatalf("7d remaining = %d, want 73", weekly.RemainingPct)
	}
	wantWeeklyReset := time.Date(2026, time.August, 27, 6, 56, 51, 0, time.UTC).Unix()
	if weekly.ResetAtUnix != wantWeeklyReset {
		t.Fatalf("7d reset = %d, want %d", weekly.ResetAtUnix, wantWeeklyReset)
	}
}

func TestParseQuotaSummaryRejectsMalformedJSON(t *testing.T) {
	if _, err := parseQuotaSummary([]byte(`{"groups":`)); err == nil {
		t.Fatal("parseQuotaSummary() error = nil, want malformed JSON error")
	}
}

func TestParseQuotaSummaryRequiresExactlyOneOfEachGeminiBucket(t *testing.T) {
	tests := []struct {
		name    string
		buckets string
	}{
		{
			name:    "missing weekly",
			buckets: `{"id":"gemini-5h","remaining_fraction":0.5,"reset_time":"2026-08-20T11:56:51Z"}`,
		},
		{
			name:    "missing five hour",
			buckets: `{"id":"gemini-weekly","remaining_fraction":0.5,"reset_time":"2026-08-27T06:56:51Z"}`,
		},
		{
			name: "duplicate weekly",
			buckets: validGeminiBuckets + `,
				{"id":"gemini-weekly","remaining_fraction":0.4,"reset_time":"2026-08-27T06:56:51Z"}`,
		},
		{
			name: "missing fraction",
			buckets: `
				{"id":"gemini-weekly","reset_time":"2026-08-27T06:56:51Z"},
				{"id":"gemini-5h","remaining_fraction":0.5,"reset_time":"2026-08-20T11:56:51Z"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := parseQuotaSummary(quotaFixture(tt.buckets)); err == nil {
				t.Fatal("parseQuotaSummary() error = nil, want required bucket error")
			}
		})
	}
}

func TestParseQuotaSummaryClampsFractionsAndMarksExhausted(t *testing.T) {
	buckets := `
		{"id":"gemini-weekly","remaining_fraction":1.4,"reset_time":"2026-08-27T06:56:51Z"},
		{"id":"gemini-5h","remaining_fraction":-0.2,"reset_time":"2026-08-20T11:56:51Z"}`
	result, err := parseQuotaSummary(quotaFixture(buckets))
	if err != nil {
		t.Fatalf("parseQuotaSummary() error = %v", err)
	}
	if got := result.Windows[quota.Window7Day].RemainingPct; got != 100 {
		t.Fatalf("7d remaining = %d, want 100", got)
	}
	if got := result.Windows[quota.Window5Hour].RemainingPct; got != 0 {
		t.Fatalf("5h remaining = %d, want 0", got)
	}
	if result.Status != quota.StatusExhausted {
		t.Fatalf("status = %q, want %q", result.Status, quota.StatusExhausted)
	}
}

func TestParseQuotaSummaryUsesZeroForInvalidResetTime(t *testing.T) {
	buckets := `
		{"id":"gemini-weekly","remaining_fraction":0.5,"reset_time":"invalid"},
		{"id":"gemini-5h","remaining_fraction":0.5,"reset_time":""}`
	result, err := parseQuotaSummary(quotaFixture(buckets))
	if err != nil {
		t.Fatalf("parseQuotaSummary() error = %v", err)
	}
	if result.Windows[quota.Window7Day].ResetAtUnix != 0 || result.Windows[quota.Window5Hour].ResetAtUnix != 0 {
		t.Fatalf("reset times = %#v, want zero values", result.Windows)
	}
}

func TestParseQuotaSummaryDistinguishesUnreportedGeminiQuota(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		unavailable bool
	}{
		{name: "third party only", body: string(usageFixture(`{"groups":[{"buckets":[{"id":"3p-weekly","remaining_fraction":1},{"id":"3p-5h","remaining_fraction":1}]}]}`)), unavailable: true},
		{name: "disabled third party only", body: string(usageFixture(`{"groups":[{"buckets":[{"id":"3p-weekly"}]}]}`)), unavailable: true},
		{name: "empty groups", body: string(usageFixture(`{"groups":[]}`))},
		{name: "unknown buckets", body: string(usageFixture(`{"groups":[{"buckets":[{"id":"unknown","remaining_fraction":1}]}]}`))},
		{name: "partial Gemini", body: string(quotaFixture(`{"id":"gemini-5h","remaining_fraction":0.5}`))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := parseQuotaSummary([]byte(tt.body))
			if err == nil || errors.Is(err, errGeminiQuotaUnavailable) != tt.unavailable {
				t.Fatalf("parseQuotaSummary() error = %v, want unavailable %v", err, tt.unavailable)
			}
			if len(result.Windows) != 0 {
				t.Fatalf("windows = %#v, want no inferred Gemini quota", result.Windows)
			}
		})
	}
}

func TestParseQuotaSummaryRequiresSuccessfulUsageCommand(t *testing.T) {
	for _, data := range []string{
		`{"status":"ERROR","command":{"name":"usage","data":{"groups":[]}}}`,
		`{"status":"SUCCESS","command":{"name":"models","data":{"groups":[]}}}`,
		`{"status":"SUCCESS","command":{"name":"usage"}}`,
		`{"groups":[{"buckets":[` + validGeminiBuckets + `]}]}`,
	} {
		if _, err := parseQuotaSummary([]byte(data)); err == nil {
			t.Fatalf("accepted invalid envelope: %s", data)
		}
	}
}
