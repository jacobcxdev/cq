//go:build !darwin && !windows

package codexdesktop

import (
	"os"
	"path/filepath"
	"slices"
)

func nativeAppExecutable(s *Settings) string {
	return filepath.Join(s.AppPath, "Contents", "MacOS", "ChatGPT")
}
func nativeAppCheck(s *Settings) error { return AppCheck(s) }
func nativeAppArchive(s *Settings) (string, error) {
	return bundledRendererArchive(s.AppPath)
}
func nativePipeLaunchArgs(args []string) []string {
	return append(append([]string(nil), args...), "--remote-debugging-pipe")
}
func nativeDebugFlagsMatch(flags []string) bool {
	return slices.Equal(flags, []string{"--remote-debugging-pipe"})
}

func startNativeApp(executable string, args, env []string, input, output *os.File) (*os.Process, error) {
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	defer null.Close()
	return os.StartProcess(executable, append([]string{executable}, args...), &os.ProcAttr{
		Env: env, Files: []*os.File{null, null, null, input, output},
	})
}
