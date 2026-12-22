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
		clients []int32
		err     error
		want    error
	}{
		{"old package", []int32{-1}, nil, nil},
		{"installed client before replacement", []int32{5, -1}, nil, nil},
		{"advertised clients before replacement", []int32{1, 1, -1}, nil, nil},
		{"normal removal", nil, nil, uninstall},
		{"only advertised clients", []int32{1, 1}, nil, uninstall},
		{"installed and advertised clients", []int32{1, 1, 5}, nil, uninstall},
		{"lookup failed", nil, lookup, lookup},
		{"later lookup failed", []int32{1}, lookup, lookup},
	} {
		t.Run(tc.name, func(t *testing.T) {
			windowsMSIPendingReplacement = func() (bool, error) {
				return hasPendingMSIReplacement(func(index uint32) (int32, bool, error) {
					if int(index) == len(tc.clients) {
						return 0, false, tc.err
					}
					return tc.clients[index], true, nil
				})
			}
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
