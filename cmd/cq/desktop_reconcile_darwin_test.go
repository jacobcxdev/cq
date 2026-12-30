package main

import (
	"testing"

	"github.com/jacobcxdev/cq/internal/proxy"
)

func TestDarwinDesktopUpgradeWhileProxyBusy(t *testing.T) {
	var receipt proxy.RuntimeUpgradeReceiptV1
	receipt.Candidate.SHA256, receipt.Previous.SHA256 = "installed", "serving"
	for _, tc := range []struct {
		phase, code, owner string
		ok                 bool
	}{
		{"committed", "", "installed", true},
		{"committed", "", "serving", false},
		{"deferred", "quiet_deadline", "serving", true},
		{"deferred", "quiet_deadline", "superseded", false},
		{"deferred", "upgrade_unsupported", "serving", false},
		{"waiting", "", "serving", false},
		{"rolling_back", "", "installed", false},
	} {
		receipt.Phase, receipt.ErrorCode = tc.phase, tc.code
		if darwinDesktopUpgradeEligible(receipt, tc.owner) != tc.ok {
			t.Errorf("unexpected Desktop reconciliation eligibility for %+v", tc)
		}
	}
}
