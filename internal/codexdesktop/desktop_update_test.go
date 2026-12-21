package codexdesktop

import (
	"testing"
	"time"
)

func TestDesktopUpdateReplacement(t *testing.T) {
	const attempt = "--codex-update-attempt=07a697ce-51bb-445e-a766-942c79386a63"
	for _, tc := range []struct {
		name       string
		arguments  []string
		newVersion string
		want       bool
	}{
		{"updater replacement", []string{attempt}, "26.1201.5006.0", true},
		{"manual launch", nil, "26.1201.5006.0", false},
		{"same package", []string{attempt}, "26.1123.13983.0", false},
		{"rollback", []string{attempt}, "26.1120.6357.0", false},
		{"malformed version", []string{attempt}, "26.1201.5006", false},
		{"ambiguous update", []string{attempt, attempt}, "26.1201.5006.0", false},
		{"missing attempt ID", []string{"--codex-update-attempt="}, "26.1201.5006.0", false},
		{"renderer subprocess", []string{attempt, "--type=renderer"}, "26.1201.5006.0", false},
		{"already managed", []string{attempt, "--cq-desktop-runtime=somewhere"}, "26.1201.5006.0", false},
		{"already owns a pipe", []string{attempt, "--remote-debugging-pipe"}, "26.1201.5006.0", false},
		{"unrelated launch arguments", []string{attempt, "--profile-directory=secondary"}, "26.1201.5006.0", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := desktopUpdateReplacement("26.1123.13983.0", tc.newVersion, tc.arguments); got != tc.want {
				t.Errorf("replacement = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestStoreActivationRecovery(t *testing.T) {
	const old, next = "26.1209.5187.0", "26.1212.2500.0"
	for _, tc := range []struct {
		name, version       string
		elapsed             time.Duration
		busy, running, want bool
	}{
		{"slow update without replacement", next, 32 * time.Second, true, false, true},
		{"manual quit", old, 32 * time.Second, true, false, false},
		{"no failure evidence", next, 32 * time.Second, false, false, false},
		{"new session already open", next, 32 * time.Second, true, true, false},
		{"rollback", "26.1201.100.0", 32 * time.Second, true, false, false},
		{"expired handoff", next, 2 * time.Minute, true, false, false},
		{"invalid clock", next, -time.Second, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := retryStoreActivation(old, tc.version, tc.elapsed, tc.busy, tc.running); got != tc.want {
				t.Fatalf("retry = %v, want %v", got, tc.want)
			}
		})
	}
}
