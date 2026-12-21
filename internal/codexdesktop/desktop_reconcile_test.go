package codexdesktop

import (
	"context"
	"errors"

	"strings"
	"testing"
)

func TestDesktopIdleRequiresEveryRenderer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values []any
		err    error
		want   bool
	}{
		{"single", []any{true}, nil, true},
		{"multiple", []any{true, true}, nil, true},
		{"busy", []any{true, false}, nil, false},
		{"missing", nil, nil, false},
		{"incomplete", []any{true, map[string]any{"installed": false}}, nil, false},
		{"failed", []any{true}, errors.New("renderer unavailable"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := nativeEvaluationFunc(func(_ context.Context, expression string) ([]any, error) {
				if expression == "" || expression != desktopCQUpgradeScript {
					t.Fatal("unexpected probe")
				}
				return tc.values, tc.err
			})
			if got := allDesktopRenderersIdle(t.Context(), probe, desktopCQUpgradeScript); got != tc.want {
				t.Fatalf("idle = %v, want %v", got, tc.want)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if allDesktopRenderersIdle(ctx, probe, desktopCQUpgradeScript) {
				t.Fatal("cancelled probe authorised shutdown")
			}
		})
	}
}

func TestDesktopCatalogueStaleWithoutUpgradeMarker(t *testing.T) {
	s := &Settings{ASARSHA256: strings.Repeat("a", 64)}
	for _, tc := range []struct {
		name, revision, archive string
		want                    bool
	}{
		{"unchanged", s.CatalogueRevision(), s.ASARSHA256, false},
		{"changed", strings.Repeat("b", 64), s.ASARSHA256, true},
		{"different package", strings.Repeat("b", 64), strings.Repeat("c", 64), false},
		{"incomplete", "", s.ASARSHA256, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			launch := desktopLaunchRevision{Revision: tc.revision, Archive: tc.archive}
			if got := launch.staleFor(s); got != tc.want {
				t.Fatalf("stale = %v, want %v", got, tc.want)
			}
		})
	}
}
