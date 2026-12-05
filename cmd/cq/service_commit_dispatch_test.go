package main

import (
	"errors"
	"io"
	"testing"
)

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
