package main

import (
	"errors"
	"io"
	"testing"
)

func TestMSIUninstallDuringReplacement(t *testing.T) {
	oldPending, oldFactory := windowsMSIPendingReplacement, serviceLifecycleFactory
	t.Cleanup(func() { windowsMSIPendingReplacement, serviceLifecycleFactory = oldPending, oldFactory })
	uninstall, lookup := errors.New("service uninstall reached"), errors.New("installer lookup failed")
	serviceLifecycleFactory = func(string) (*serviceLifecycle, error) { return nil, uninstall }
	for _, tc := range []struct {
		name    string
		pending bool
		err     error
		want    error
	}{
		{"old package", true, nil, nil},
		{"normal removal", false, nil, uninstall},
		{"lookup failed", false, lookup, lookup},
	} {
		t.Run(tc.name, func(t *testing.T) {
			windowsMSIPendingReplacement = func() (bool, error) { return tc.pending, tc.err }
			if err := runService([]string{"uninstall", "--owner=winget"}); !errors.Is(err, tc.want) {
				t.Fatalf("uninstall: %v", err)
			}
			args := []string{"service", "__package-rollback"}
			if handled, _, err := runPureGlobalInspection(args, io.Discard, io.Discard); handled {
				t.Fatalf("inspection intercepted rollback: %v", err)
			}
			if err := runService(args[1:]); !errors.Is(err, uninstall) {
				t.Fatalf("rollback: %v", err)
			}
		})
	}
}

func TestPrivateMSICommitReachesServiceHandler(t *testing.T) {
	old := windowsMSICommitHook
	t.Cleanup(func() { windowsMSICommitHook = old })
	handlerErr := errors.New("commit handler reached")
	windowsMSICommitHook = func() error { return handlerErr }

	args := []string{"service", "__package-committed"}
	if handled, _, err := runPureGlobalInspection(args, io.Discard, io.Discard); handled {
		t.Fatalf("inspection intercepted private installer command: %v", err)
	}
	if err := runService(args[1:]); !errors.Is(err, handlerErr) {
		t.Fatalf("service returned %v, want commit handler result", err)
	}
	for _, rejected := range [][]string{
		{"service", "__package-committed", "--help"},
		{"service", "__package-committed", "--owner=winget"},
	} {
		if handled, _, err := runPureGlobalInspection(rejected, io.Discard, io.Discard); !handled || err == nil {
			t.Fatalf("inspection accepted private command with extra arguments: %v", rejected)
		}
	}
	windowsMSICommitHook = nil
	if handled, _, err := runPureGlobalInspection(args, io.Discard, io.Discard); !handled || err == nil {
		t.Fatal("inspection accepted private command without a platform handler")
	}
}
