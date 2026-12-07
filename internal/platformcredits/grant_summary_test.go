package platformcredits

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

const grantTestOrganisation = "org-fixture"

var grantTestObserved = time.Unix(1_796_600_000, 0).UTC()

func TestParseGrantSummaryDashboardShape(t *testing.T) {
	body := grantTestSummary("5.1234569", "6.2345679", "1.111111", false,
		grantTestRow("grant-a", "6.2345679", "1.111111", "1796582104.443981", "1799260467.0", false, false))
	reading, err := parseGrantSummary([]byte(body), grantTestOrganisation, grantTestObserved)
	if err != nil {
		t.Fatal(err)
	}
	want := Reading{
		Organization: grantTestOrganisation, AvailableMicros: 5_123_456, GrantedMicros: 6_234_567,
		ObservedAt: grantTestObserved, ExpiresAt: time.Unix(1_799_260_467, 0).UTC(),
	}
	if reading != want {
		t.Fatalf("reading = %+v, want %+v", reading, want)
	}
}

func TestParseGrantSummaryUsesOnlyActiveUnusedBalance(t *testing.T) {
	body := grantTestSummary("7.508", "11.508", "4", false,
		grantTestRow("early", "2", "0", "1796500000", "1796600100.9999999999", false, false),
		grantTestRow("later", "3.5", "0", "1796500000", "1799999999", false, false),
		grantTestRow("permanent", "2", "0", "1796500000", "null", false, false),
		grantTestRow("future", "1", "0", "1796600000.1", "1796600001", false, false),
		grantTestRow("expired", "1", "0", "1796500000", "1796600000", false, false),
		grantTestRow("scheduled", "1", "0", "1796500000", "1796600001", true, false),
		grantTestRow("held", "1", "0", "1796500000", "1796600001", false, true),
		grantTestRow("spent", "4", "4", "1796500000", "1796600001", false, false))
	reading, err := parseGrantSummary([]byte(body), grantTestOrganisation, grantTestObserved)
	if err != nil || reading.AvailableMicros != 7_500_000 || reading.GrantedMicros != 11_500_000 ||
		!reading.ExpiresAt.Equal(time.Unix(1_796_600_100, 0)) {
		t.Fatalf("reading = %+v, err = %v", reading, err)
	}
}

func TestParseGrantSummaryRetainsCapacityWhenDepleted(t *testing.T) {
	body := grantTestSummary("0", "4", "4", false,
		grantTestRow("spent", "4", "4", "1796500000", "1796600001", false, false))
	reading, err := parseGrantSummary([]byte(body), grantTestOrganisation, grantTestObserved)
	if err != nil || reading.AvailableMicros != 0 || reading.GrantedMicros != 4_000_000 || !reading.ExpiresAt.IsZero() {
		t.Fatalf("reading = %+v, err = %v", reading, err)
	}
}

func TestParseGrantSummaryRoundsAfterExactSubtraction(t *testing.T) {
	const available = "0.0000029"
	body := grantTestSummary(available, available, "0", false,
		grantTestRow("grant-a", "0.000002", "9e-7", "1796500000", "null", false, false),
		grantTestRow("grant-b", "8e-7", "0", "1796500000", "null", false, false))
	reading, err := parseGrantSummary([]byte(body), grantTestOrganisation, grantTestObserved)
	if err != nil || reading.AvailableMicros != 1 || !reading.ExpiresAt.IsZero() {
		t.Fatalf("reading = %+v, err = %v", reading, err)
	}
}

func TestParseGrantSummaryAcceptsZeroAtNegativeBalance(t *testing.T) {
	body := grantTestSummary("-0.1", "0", "1e-1", false)
	reading, err := parseGrantSummary([]byte(body), grantTestOrganisation, grantTestObserved)
	if err != nil || reading.AvailableMicros != 0 || !reading.ExpiresAt.IsZero() {
		t.Fatalf("reading = %+v, err = %v", reading, err)
	}
}

func TestParseGrantSummaryUsesLowerReportedBalance(t *testing.T) {
	body := grantTestSummary("1.005", "1.005", "0", false,
		grantTestRow("grant-a", "2", "0", "1796500000", "null", false, false))
	reading, err := parseGrantSummary([]byte(body), grantTestOrganisation, grantTestObserved)
	if err != nil || reading.AvailableMicros != 1_005_000 {
		t.Fatalf("reading = %+v, err = %v", reading, err)
	}
}

func TestParseGrantSummaryRejectsUnreliableBalance(t *testing.T) {
	row := grantTestRow("grant-a", "2", "0", "1796500000", "1799260467", false, false)
	valid := grantTestSummary("2", "2", "0", false, row)
	large := make([]string, 201)
	for i := range large {
		large[i] = strings.Replace(row, "grant-a", fmt.Sprintf("grant-%d", i), 1)
	}

	for _, tc := range []struct{ name, body string }{
		{"active basis missing", grantTestSummary("2", "2", "0", false)},
		{"active basis insufficient", grantTestSummary("2.011", "2.011", "0", false, row)},
		{"summary does not reconcile", grantTestSummary("2", "2", "0.011", false, row)},
		{"negative total granted", grantTestSummary("0", "-1e-8", "0", false)},
		{"negative total used", grantTestSummary("0", "0", "-1e-8", false)},
		{"negative amount", grantTestSummary("0", "0", "0", false, grantTestRow("grant-a", "-1e-8", "0", "1796500000", "null", false, false))},
		{"negative grant used", grantTestSummary("0", "0", "0", false, grantTestRow("grant-a", "2", "-1e-8", "1796500000", "null", false, false))},
		{"spent exceeds amount below a microdollar", grantTestSummary("0", "0", "0", false, grantTestRow("grant-a", "2.0000000001", "2.0000000002", "1796500000", "null", false, false))},
		{"money beyond bound below float precision", grantTestSummary("100000000.0000000001", "100000000.0000000001", "0", false, row)},
		{"planning flag absent", strings.Replace(valid, `"is_scheduled":false,`, "", 1)},
		{"planning flag null", strings.Replace(valid, `"is_scheduled":false`, `"is_scheduled":null`, 1)},
		{"held flag absent", strings.Replace(valid, `,"is_held_for_prepaid_transition":false`, "", 1)},
		{"expiry absent", strings.Replace(valid, `,"expires_at":1799260467`, "", 1)},
		{"expiry before fractional start", strings.Replace(valid, "1799260467", "1796499999.9", 1)},
		{"epoch above upper bound", strings.Replace(valid, "1799260467", "253402300799.00000001", 1)},
		{"negative fractional epoch", strings.Replace(valid, "1796500000", "-1e-8", 1)},
		{"duplicate grant row", grantTestSummary("2", "2", "0", false, row, row)},
		{"duplicate field", strings.Replace(valid, `"total_available":2`, `"total_available":2,"total_available":1`, 1)},
		{"duplicate escaped field", strings.Replace(valid, `"total_available":2`, `"total_available":2,"total_\u0061vailable":1`, 1)},
		{"wrong field case", strings.Replace(valid, "total_available", "TOTAL_AVAILABLE", 1)},
		{"second value", valid + "{}"},
		{"truncated", valid[:len(valid)-1]},
		{"invalid Unicode", strings.Replace(valid, "grant-a", string([]byte{0xff}), 1)},
		{"absent rows", strings.Replace(valid, `"data":[`+row+`]`, `"data":null`, 1)},
		{"paginated grant list", grantTestSummary("2", "2", "0", true, row)},
		{"pagination with nonboolean value", strings.Replace(valid, `"has_more":false`, `"has_more":null`, 1)},
		{"too many rows", grantTestSummary("2", "2", "0", false, large...)},
		{"too many bytes", valid + strings.Repeat(" ", 256*1024)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reading, err := parseGrantSummary([]byte(tc.body), grantTestOrganisation, grantTestObserved)
			if !errors.Is(err, ErrBalanceUnavailable) || reading != (Reading{}) {
				t.Fatalf("reading = %+v, err = %v, want unavailable", reading, err)
			}
		})
	}
}

func TestParseGrantSummarySupportsMaxBalance(t *testing.T) {
	body := grantTestSummary("1e8", "100000000", "0", false,
		grantTestRow("grant-a", "1e8", "0", "1796500000", "253402300799.0", false, false))
	reading, err := parseGrantSummary([]byte(body), grantTestOrganisation, grantTestObserved)
	if err != nil || reading.AvailableMicros != 100_000_000_000_000 || !reading.ExpiresAt.Equal(time.Unix(253_402_300_799, 0)) {
		t.Fatalf("reading = %+v, err = %v", reading, err)
	}
}

func grantTestSummary(available, granted, used string, more bool, rows ...string) string {
	return fmt.Sprintf(`{"object":"credit_summary","total_available":%s,"total_granted":%s,"total_used":%s,"grants":{"object":"list","has_more":%t,"data":[%s]}}`, available, granted, used, more, strings.Join(rows, ","))
}

func grantTestRow(id, amount, used, start, expiry string, scheduled, held bool) string {
	return fmt.Sprintf(`{"object":"credit_summary","id":%q,"grant_amount":%s,"used_amount":%s,"effective_at":%s,"expires_at":%s,"is_scheduled":%t,"is_held_for_prepaid_transition":%t}`, id, amount, used, start, expiry, scheduled, held)
}
