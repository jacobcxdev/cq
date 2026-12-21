//go:build !windows

package main

import (
	"errors"
	"io"
	"os"
	"os/exec"

	"github.com/jacobcxdev/cq/internal/fsutil"
)

const candidateTokenFD = 3

func attachCandidateTokenPipe(command *exec.Cmd, reader *os.File) {
	command.ExtraFiles = []*os.File{reader}
}

func candidateTokenReader(fd int) *os.File {
	return os.NewFile(uintptr(fd), "candidate-runtime-token")
}

func openCandidateExecutable(path string) (io.ReadCloser, error) {
	pathInfo, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !pathInfo.Mode().IsRegular() || pathInfo.Mode()&os.ModeSymlink != 0 || pathInfo.Mode().Perm()&0o022 != 0 {
		return nil, fsutil.ErrUnsafeSecurePath
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	openedInfo, err := file.Stat()
	if err != nil || !os.SameFile(pathInfo, openedInfo) {
		return nil, errors.Join(fsutil.ErrUnsafeSecurePath, err, file.Close())
	}
	return file, nil
}
