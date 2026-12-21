package codexdesktop

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// This fixture is a child test process with Chromium's exact inherited pipe layout.
func TestNativeLifetimeChild(t *testing.T) {
	if os.Getenv("CQ_NATIVE_LIFETIME_FIXTURE") != "1" {
		return
	}
	root := os.Getenv("CQ_NATIVE_FIXTURE_ROOT")
	pipe := nativeLifetimeInput(t)
	disconnected := make(chan struct{})
	go func() { defer func() { _ = recover(); close(disconnected) }(); _, _ = io.Copy(io.Discard, pipe) }()
	if err := os.WriteFile(filepath.Join(root, "ready"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case <-disconnected:
			_ = os.WriteFile(filepath.Join(root, "disconnected"), []byte("yes"), 0o600)
			os.Exit(2)
		default:
		}
		if _, err := os.Stat(filepath.Join(root, "finish")); err == nil {
			os.Exit(0)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
func TestNativeBrokerCancellationKeepsAppPipeUntilOwnExit(t *testing.T) {
	s := nativeLifetimeSettings(t)
	s.RuntimeRoot = nativeTestRoot(t)
	s.IntegrationMode = "native"
	env := []string{"CQ_NATIVE_LIFETIME_FIXTURE=1", "CQ_NATIVE_FIXTURE_ROOT=" + s.RuntimeRoot}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		defer func() {
			if recover() != nil {
				done <- os.ErrInvalid
			}
		}()
		done <- launchNativeBroker(ctx, &s, nativeAppExecutable(&s), []string{"-test.run=^TestNativeLifetimeChild$", "--", "--cq-desktop-runtime=" + s.RuntimeRoot}, env, startLifetimeChild)
	}()
	finish := func() { _ = os.WriteFile(filepath.Join(s.RuntimeRoot, "finish"), []byte("exit"), 0o600) }
	defer finish()
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, stateErr := os.Stat(filepath.Join(s.RuntimeRoot, nativeStateName))
		_, childErr := os.Stat(filepath.Join(s.RuntimeRoot, "ready"))
		if stateErr == nil && childErr == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("broker exited: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			finish()
			t.Fatal("broker did not become ready")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	deadline = time.Now().Add(2 * time.Second)
	for {
		if nativeEndpointClosed(s.RuntimeRoot) {
			break
		}
		if time.Now().After(deadline) {
			finish()
			t.Fatal("IPC did not stop")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case err := <-done:
		t.Fatalf("broker abandoned live app: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if _, err := os.Stat(filepath.Join(s.RuntimeRoot, "disconnected")); !os.IsNotExist(err) {
		t.Fatal("live app lost debug pipe")
	}
	finish()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("broker did not reap child")
	}
	if _, err := os.Stat(filepath.Join(s.RuntimeRoot, nativeStateName)); !os.IsNotExist(err) {
		t.Fatal("state was not cleaned")
	}
}
