//go:build !windows

package codexdesktop

import "net/http"

func windowsNativeCloudGateway(*Probe, http.ResponseWriter, *http.Request) bool { return false }
