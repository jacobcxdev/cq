package output

import (
	"fmt"
	"math"
	"net/http"

	"github.com/jacobcxdev/cq/internal/provider"
	"github.com/jacobcxdev/cq/internal/quota"
)

func usageErrorMessage(id provider.ID, failure *quota.ErrorInfo) string {
	refresh := usageRefreshAction(id)
	if failure == nil {
		return "usage unavailable — " + refresh
	}
	switch failure.Code {
	case "usage_unverified":
		return "usage unknown — " + refresh
	case "not_configured":
		return "account not configured — " + usageSignInAction(id)
	case "no_token":
		return "credentials missing — " + usageSignInAction(id)
	case "auth_expired":
		if failure.SignInCommand != "" {
			return "sign in again with " + failure.SignInCommand
		}
		switch id {
		case provider.Codex:
			return "sign-in required — sign in again where you added this account"
		case provider.Gemini:
			return "sign-in required — sign in again to Antigravity"
		case provider.ZAI:
			if failure.HTTPStatus == http.StatusUnauthorized || failure.HTTPStatus == http.StatusForbidden {
				return "API key rejected — replace the configured key"
			}
		}
		return "sign-in required — " + usageSignInAction(id)
	case "free_plan":
		return "usage unavailable on free plan — select another account"
	case "parse_error":
		return "usage data unreadable — " + refresh
	case "empty_result":
		return "provider returned no usage — " + refresh
	}
	switch {
	case failure.HTTPStatus == http.StatusTooManyRequests:
		return "usage check rate limited — retry later"
	case failure.HTTPStatus == http.StatusUnauthorized:
		return "sign-in required — " + usageSignInAction(id)
	case failure.HTTPStatus == http.StatusForbidden:
		return "usage access denied — check account permissions"
	case failure.HTTPStatus >= http.StatusInternalServerError:
		return "provider error — retry later"
	default:
		return "usage unavailable — " + refresh
	}
}

func usageRefreshAction(id provider.ID) string {
	switch id {
	case provider.Claude, provider.Codex, provider.Gemini, provider.Grok, provider.ZAI:
		return fmt.Sprintf("run cq check %s --refresh", id)
	default:
		return "run cq check --refresh"
	}
}

func usageSignInAction(id provider.ID) string {
	switch id {
	case provider.Gemini:
		return "sign in to Antigravity"
	case provider.Claude, provider.Codex, provider.Grok, provider.ZAI:
		return fmt.Sprintf("run cq %s login", id)
	default:
		return "check account setup"
	}
}

// fmtDuration formats seconds into a human-readable duration string.
func fmtDuration(s int64) string {
	if s <= 0 {
		return "now"
	}
	d := s / 86400
	h := (s % 86400) / 3600
	m := (s % 3600) / 60
	if d > 0 {
		if h > 0 {
			return fmt.Sprintf("%dd %dh", d, h)
		}
		return fmt.Sprintf("%dd", d)
	}
	if h > 0 {
		if m > 0 {
			return fmt.Sprintf("%dh %dm", h, m)
		}
		return fmt.Sprintf("%dh", h)
	}
	if m > 0 {
		return fmt.Sprintf("%dm", m)
	}
	return "<1m"
}

// calcPace returns the expected remaining percentage given a window period,
// reset epoch, and current epoch.
func calcPace(periodS, resetEpoch, nowEpoch int64) int {
	if periodS <= 0 {
		return 100
	}
	elapsed := periodS - (resetEpoch - nowEpoch)
	if elapsed < 0 {
		elapsed = 0
	}
	if elapsed > periodS {
		elapsed = periodS
	}
	return int(math.Round(float64(100) - float64(elapsed)*100.0/float64(periodS)))
}

// periodSeconds returns the period length in seconds for a window name.
func periodSeconds(name quota.WindowName) int64 {
	d := quota.PeriodFor(name)
	if d <= 0 {
		return 0
	}
	return int64(d.Seconds())
}
