package codexdesktop

import "github.com/jacobcxdev/cq/internal/dots"

func nativeDotHub(s *Settings) dots.NativeHub {
	if s.IntegrationMode != "native" || len(s.Dots) < 2 || s.NativeBindings == nil || s.NativeBindings.Rspack == nil {
		return dots.NativeHub{}
	}
	hub := dots.NativeHub{
		AppVersion: s.AppVersion, AppBuild: s.AppBuild,
		ModuleAsset: s.ModuleAsset, ASARSHA256: s.ASARSHA256,
	}
	if selectors := s.NativeBindings.Rspack.TeamHub; selectors != nil {
		hub.Selectors = &dots.HubSelectors{
			Gate:      dots.HubSelector(selectors.Gate),
			Groups:    dots.HubSelector(selectors.Groups),
			Members:   dots.HubSelector(selectors.Members),
			Reachable: dots.HubSelector(selectors.Reachable),
			Catalogue: dots.HubSelector(selectors.Catalogue),
		}
	}
	return hub
}

func nativeDotHubSupported(s *Settings) bool {
	return nativeDotHub(s).Supported()
}

func nativeDotHubScript(s *Settings) string {
	return nativeDotHub(s).Script(s.SystemAccountID)
}
