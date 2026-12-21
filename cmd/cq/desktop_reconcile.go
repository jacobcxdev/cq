package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/jacobcxdev/cq/internal/codexdesktop"
)

// The installed worker outlives individual refresh tasks and runs in the
// desktop user's session. Platform hooks verify installation and app ownership.
var reconcileDesktopUpgradeFn func(context.Context) error

func startDesktopReconciliation(parent context.Context, reconcile func(context.Context) error) func() {
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if recover() != nil {
				fmt.Fprintln(os.Stderr, "cq: desktop reconciliation panic")
			}
		}()
		// Allow the new worker to finish its handoff before checking the app.
		timer := time.NewTimer(time.Minute)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				if ctx.Err() != nil {
					return
				}
				check, stop := context.WithTimeout(ctx, 2*time.Minute)
				err := reconcile(check)
				stop()
				// A pending Windows handoff can otherwise miss the idle
				// interval between turns. Never overlap expensive checks.
				if errors.Is(err, codexdesktop.ErrDesktopUpgradePending) {
					timer.Reset(10 * time.Second)
					continue
				}
				timer.Reset(time.Minute)
				if err != nil && ctx.Err() == nil {
					fmt.Fprintf(os.Stderr, "cq: desktop reconciliation: %v\n", err)
				}
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}
