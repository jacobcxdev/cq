//go:build !windows

package codexdesktop

func nativeAppPresentation(*Settings, int, []string) func() { return func() {} }
