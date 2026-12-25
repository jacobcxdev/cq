package zcode

import (
	"context"
	"os/exec"
	"time"

	"github.com/chromedp/chromedp"
)

// VerifySilentFirst runs the official SDK in an ordinary headless Chromium.
// Human challenges and unavailable browsers fall back to the visible verifier.
func VerifySilentFirst(ctx context.Context, config VerificationConfig, openURL func(context.Context, string) error) (VerificationProof, error) {
	if openURL == nil {
		return VerificationProof{}, &VerificationError{Code: "invalid_config"}
	}
	return verifySilentFirst(ctx, config, openURL, silentVerification)
}

func verifySilentFirst(ctx context.Context, config VerificationConfig, openURL func(context.Context, string) error, silent func(context.Context, string) bool) (VerificationProof, error) {
	proof, err := Verify(ctx, config, func(ctx context.Context, target string) error {
		if silent(ctx, target) {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return &VerificationError{Code: "interaction_required"}
	})
	if err == nil || ctx.Err() != nil || !config.valid() {
		return proof, err
	}
	return Verify(ctx, config, openURL)
}

// No credentials enter the browser. Success is returned through the same
// nonce-protected callback as the visible verifier.
func silentVerification(ctx context.Context, target string) bool {
	completed, _ := silentVerificationResult(ctx, target)
	return completed
}

func silentVerificationResult(ctx context.Context, target string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	options := append([]chromedp.ExecAllocatorOption{}, chromedp.DefaultExecAllocatorOptions[:]...)
	// Prefer the supported full Chrome browser over headless_shell or a
	// distribution Chromium launcher when Chrome is installed.
	if executable, err := exec.LookPath("google-chrome"); err == nil {
		options = append(options, chromedp.ExecPath(executable))
	}
	allocator, stop := chromedp.NewExecAllocator(ctx, options...)
	defer stop()
	browser, closeBrowser := chromedp.NewContext(allocator)
	defer closeBrowser()

	if err := chromedp.Do(browser, chromedp.Navigate(target)); err != nil {
		return false, err
	}
	if _, err := chromedp.Run(browser, chromedp.Poll[bool]("window.cqVerificationFinished || window.cqVerificationInteraction")); err != nil {
		return false, err
	}
	completed, err := chromedp.Run(browser, chromedp.Evaluate[bool]("window.cqVerificationDelivered === true"))
	return completed, err
}
