package gemini

import (
	"context"
	"errors"
	"os/exec"
	"time"

	"github.com/jacobcxdev/cq/internal/provider"
	"github.com/jacobcxdev/cq/internal/quota"
)

// Provider reads the signed-in account's quota through Antigravity CLI.
type Provider struct {
	usage func(context.Context) ([]byte, error)
}

func New() *Provider {
	return &Provider{usage: runUsage}
}

// Accounts is only called for explicit account listings. It runs agy, so it
// must not implement provider.Discoverer, which runs even on cache hits.
func (p *Provider) Accounts(ctx context.Context) ([]provider.Account, error) {
	if failure := p.check(ctx).Error; failure != nil {
		if failure.Code == "not_configured" {
			return nil, nil
		}
		return nil, errors.New(failure.Message)
	}
	return []provider.Account{{AccountID: antigravityAccountID, Label: "Antigravity CLI", Active: true}}, nil
}

func (p *Provider) Fetch(ctx context.Context, _ time.Time) ([]quota.Result, error) {
	return []quota.Result{p.check(ctx)}, nil
}

func (p *Provider) check(ctx context.Context) (result quota.Result) {
	defer func() {
		if recover() != nil {
			result = usageError("fetch_panic", "Gemini provider failed")
		}
	}()
	body, err := p.usage(ctx)
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return usageError("not_configured", "Antigravity CLI not installed")
	case errors.Is(err, context.DeadlineExceeded):
		return usageError("fetch_error", "Antigravity quota check timed out")
	case err != nil:
		return usageError("fetch_error", "Antigravity quota check failed. Run agy usage --json to check your sign-in")
	}
	result, err = parseQuotaSummary(body)
	if errors.Is(err, errGeminiQuotaUnavailable) {
		return usageError("api_error", "Gemini quota not reported by Antigravity")
	}
	if err != nil {
		return usageError("parse_error", "invalid Antigravity usage response")
	}
	return result
}

func usageError(code, message string) quota.Result {
	result := quota.ErrorResult(code, message, 0)
	result.AccountID = antigravityAccountID
	result.Active = true
	return result
}
