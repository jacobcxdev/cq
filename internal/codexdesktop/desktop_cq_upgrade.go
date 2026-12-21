package codexdesktop

import (
	"context"
	_ "embed"
	"errors"
	"os"
	"strings"
)

// ErrDesktopUpgradePending asks the worker to retry once a managed session may be idle.
var ErrDesktopUpgradePending = errors.New("desktop upgrade pending")

//go:embed desktop_cq_upgrade.js
var desktopCQUpgradeScript string

func desktopIdle(ctx context.Context, s *Settings) bool {
	return allDesktopRenderersIdle(ctx, NewNativeEvaluator(s), desktopIdleScript(s))
}

func desktopIdleScript(s *Settings) string {
	if b := s.NativeBindings; b != nil && b.Rspack != nil {
		return strings.Replace(desktopCQUpgradeScript, "const runtime = null;", "const runtime = (await import("+nativeJSON("app://-/assets/"+b.BusAsset)+")).__webpack_require__;", 1)
	}
	return desktopCQUpgradeScript
}

func allDesktopRenderersIdle(ctx context.Context, evaluator NativeEvaluator, script string) bool {
	values, err := evaluator.EvaluateAll(ctx, script)
	if err != nil || len(values) == 0 || ctx.Err() != nil {
		return false
	}
	// A failed target can appear as a placeholder in a successful batch.
	for _, value := range values {
		if value != true {
			return false
		}
	}
	return true
}

// DesktopCatalogueStale reports a verified change on the same app build.
// Missing launch state or a Store update cannot authorise a background restart.
func (c Controller) DesktopCatalogueStale() (bool, error) {
	s, err := c.settings()
	if err != nil {
		return false, err
	}
	if s.IntegrationMode != "native" || len(s.Dots) == 0 {
		return false, nil
	}
	launch, err := readDesktopLaunch(s)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return launch.staleFor(s), nil
}

func (launch desktopLaunchRevision) staleFor(s *Settings) bool {
	return launch.matchesBuild(s) && launch.Revision != s.CatalogueRevision()
}

func (launch desktopLaunchRevision) matchesBuild(s *Settings) bool {
	return launch.Archive == s.ASARSHA256 && digestPattern.MatchString(launch.Revision)
}

func adoptDesktopRuntimeAfterUpgrade(ctx context.Context, current bool, stop func(context.Context) (bool, error), launch func(context.Context) error) (bool, error) {
	if current {
		return true, nil
	}
	stopped, err := stop(ctx)
	if err != nil || !stopped {
		return false, err
	}
	err = launch(ctx)
	return err == nil, err
}
