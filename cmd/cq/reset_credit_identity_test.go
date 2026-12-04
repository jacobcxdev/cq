package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/jacobcxdev/cq/internal/aggregate"
	"github.com/jacobcxdev/cq/internal/app"
	"github.com/jacobcxdev/cq/internal/provider/codex"
)

func TestResetUsePreviewDistinguishesSameGrantWithoutAccountID(t *testing.T) {
	var output bytes.Buffer
	err := renderCodexResetUsePreview(&output, app.CodexResetUsePlan{
		Email:  "b@example.com",
		Credit: codex.ResetCredit{ID: "shared"},
		Recommendation: &aggregate.ResetSchedule{Items: []aggregate.ResetScheduleItem{
			{CreditID: "shared", AccountEmail: "a@example.com", Status: aggregate.ResetUnsupported},
			{CreditID: "shared", AccountEmail: "b@example.com", Status: aggregate.ResetScheduled},
		}},
	})
	if err != nil || !strings.Contains(output.String(), "Recommendation: "+codexResetRecommendationStatus(aggregate.ResetScheduled)) {
		t.Fatalf("preview selected wrong grant: %s (%v)", output.String(), err)
	}
}
