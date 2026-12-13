package main

import (
	"context"
	"fmt"
	"os"
	"time"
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
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if ctx.Err() != nil {
					return
				}
				check, stop := context.WithTimeout(ctx, 2*time.Minute)
				err := reconcile(check)
				stop()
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
