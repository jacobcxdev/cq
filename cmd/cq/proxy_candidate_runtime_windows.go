package main

import (
	"io"
	"os"
	"os/exec"

	"github.com/jacobcxdev/cq/internal/fsutil"
)

// Windows does not support Cmd.ExtraFiles. The runtime has no interactive
// input, so use its inherited stdin handle for the same one-shot pipe.
const candidateTokenFD = 0

func attachCandidateTokenPipe(command *exec.Cmd, reader *os.File) {
	command.Stdin = reader
}

func candidateTokenReader(_ int) *os.File {
	return os.Stdin
}

func openCandidateExecutable(path string) (io.ReadCloser, error) {
	return fsutil.OSFileSystem{}.OpenRetainedRegularFileNoFollow(path, fsutil.RetainedRegularFileExecutableDenyReplacement)
}
