package main

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jacobcxdev/cq/internal/codexdesktop"
)

func TestDesktopReconciliationRetriesAndStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		stop := startDesktopReconciliation(t.Context(), func(ctx context.Context) error {
			attempt := calls.Add(1)
			if _, ok := ctx.Deadline(); !ok {
				t.Error("unbounded desktop check")
			}
			if attempt == 1 {
				return errors.New("desktop not ready")
			}
			<-ctx.Done()
			return ctx.Err()
		})
		synctest.Wait()
		if calls.Load() != 0 {
			t.Fatal("ran before proxy startup settled")
		}
		time.Sleep(3*time.Minute + time.Second)
		synctest.Wait()
		if calls.Load() != 2 {
			t.Fatalf("expected delayed retry without overlap, got %d calls", calls.Load())
		}
		stop()
		time.Sleep(2 * time.Minute)
		if calls.Load() != 2 {
			t.Fatal("poll survived proxy shutdown")
		}
	})
}

func TestDesktopUpgradeRetriesDuringShortIdleWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		stop := startDesktopReconciliation(t.Context(), func(ctx context.Context) error {
			if calls.Add(1) == 1 {
				return codexdesktop.ErrDesktopUpgradePending
			}
			return nil
		})
		defer stop()
		time.Sleep(time.Minute + 15*time.Second)
		synctest.Wait()
		if calls.Load() != 2 {
			t.Fatalf("missed idle window after deferred upgrade: got %d attempts", calls.Load())
		}
		time.Sleep(40 * time.Second)
		synctest.Wait()
		if calls.Load() != 2 {
			t.Fatal("fast retry continued after adoption")
		}
	})
}
