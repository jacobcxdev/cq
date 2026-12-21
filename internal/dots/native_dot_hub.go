package dots

import (
	_ "embed"
	"encoding/json"
	"runtime"
	"strconv"
	"strings"
)

// Older renderers lack discoverable Team Dot selectors. Retain their exact pins.
const (
	dotHubArchive39845 = "20ec22a75d2fd7fee6a13358617716437887a77d1f9dfb48c1615d561db40947"
	dotHubArchive2770  = "6dbc1c26cdf43ab72d04519807f1935386ab509bdded4fa2f56b72831ccd03ee"
	dotHubArchive29803 = "b9e516de7c5ef608bf83a6313c815f5a7ef8819e4f08aef04c69744ecfc59cf8"
	dotHubArchive30607 = "e60f32facfaebf94310f18b95e4883799506541356204b9589ac373e192897e6"
	dotHubArchive30866 = "c6488597167abbbeff5a2422cdbe63f7466143b9770a224c9bc6ac2168631f13"
	dotHubArchive33106 = "5609ffc31be92c3fea3193bec625386595bdb74b84c48916c096d6ebe191c578"
	dotHubArchive33981 = "b6a93f6112445258f41c4b1b629bf8af689b76f89d9541e104f5060d70c8a2a1"
	dotHubArchive5083  = "7b5175d7932e26f8fca91fb0b25bc85e424304ce368c8ce21a68b1be2c174b28"
	dotHubArchive5006  = "8b134f495f406732c14870888991317c06739df93534d17987a3dc7b5521901f"
	dotHubArchive6357  = "c524092e7df40f372081771fe2afe1b2fdf4920c6df014c5432b4517a5330ba0"
)

//go:embed native_dot_hub.js
var nativeDotHubJS string

// HubSelector references a verified renderer export.
type HubSelector struct {
	Module string `json:"module"`
	Export string `json:"export"`
}

type HubSelectors struct {
	Gate, Groups, Members, Reachable, Catalogue HubSelector
}

// NativeHub describes a candidate renderer and its optional verified selectors.
type NativeHub struct {
	AppVersion  string
	AppBuild    string
	ModuleAsset string
	ASARSHA256  string
	Selectors   *HubSelectors
}

func (s NativeHub) teamSupported() bool {
	if s.Selectors != nil {
		return true
	}
	return (s.AppBuild == "30607" && s.ASARSHA256 == dotHubArchive30607) ||
		(s.AppBuild == "30866" && s.ASARSHA256 == dotHubArchive30866) ||
		(s.AppBuild == "33106" && s.ASARSHA256 == dotHubArchive33106) ||
		(s.AppBuild == "33981" && s.ASARSHA256 == dotHubArchive33981) ||
		(runtime.GOOS == "darwin" && s.AppVersion == "26.1209.32027" && s.AppBuild == "39845" &&
			s.ModuleAsset == "348410.b8dde5fe54.js" && s.ASARSHA256 == dotHubArchive39845) ||
		(runtime.GOOS == "windows" && ((s.AppVersion == "26.1209.2770.0" && s.AppBuild == "2770" &&
			s.ModuleAsset == "348410.c259594015.js" && s.ASARSHA256 == dotHubArchive2770) || (s.AppVersion == "26.1120.5083.0" &&
			s.AppBuild == "5083" && s.ModuleAsset == "348410.477a16d4d9.js" && s.ASARSHA256 == dotHubArchive5083) ||
			(s.AppVersion == "26.1120.6357.0" && s.AppBuild == "6357" &&
				s.ModuleAsset == "348410.f0081c7d18.js" && s.ASARSHA256 == dotHubArchive6357) ||
			(s.AppVersion == "26.1123.13983.0" && s.AppBuild == "13983" &&
				s.ModuleAsset == "348410.edd33fd3e8.js" && s.ASARSHA256 == dotHubArchive33106) ||
			(s.AppVersion == "26.1201.5006.0" && s.AppBuild == "5006" &&
				s.ModuleAsset == "348410.814aad19a5.js" && s.ASARSHA256 == dotHubArchive5006)))
}

func (s NativeHub) Supported() bool {
	return s.AppBuild == "29803" && s.ASARSHA256 == dotHubArchive29803 || s.teamSupported()
}

func (s NativeHub) Script(systemAccountID string) string {
	if !s.Supported() {
		return "null"
	}
	selectors, _ := json.Marshal(s.Selectors)
	reachabilityExport := "bb"
	if s.AppBuild == "5006" || s.AppBuild == "33981" || s.AppBuild == "39845" || s.AppBuild == "2770" {
		reachabilityExport = "Jm"
	}
	if s.Selectors != nil {
		reachabilityExport = s.Selectors.Reachable.Export
	}
	reachable, _ := json.Marshal(reachabilityExport)
	account, _ := json.Marshal(systemAccountID)
	return strings.NewReplacer(
		"CQ_HUB_SELECTORS", string(selectors),
		"CQ_TEAM_DOT_HUB", strconv.FormatBool(s.teamSupported()),
		"CQ_DOT_REACHABILITY_EXPORT", string(reachable),
		"CQ_SYSTEM_ACCOUNT", string(account),
	).Replace(nativeDotHubJS)
}
