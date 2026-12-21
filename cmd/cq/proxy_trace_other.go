//go:build !windows

package main

import "os"

func openProxyTraceLog(path string) (*os.File, error) {
	return os.Open(path)
}
