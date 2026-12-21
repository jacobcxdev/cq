package codexdesktop

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/jacobcxdev/cq/internal/winpackage"
)

const desktopComputerUseGuidanceLine = "- Do not automate the ChatGPT desktop app UI or Codex CLI or Codex extensions within Windows apps."
const desktopGuidanceLimit = 1 << 20

func removeDesktopComputerUseGuidanceLine(home string) error {
	if !cleanAbsolute(home) {
		return errors.New("Computer Use guidance requires an absolute Codex home")
	}
	bundle := filepath.Join(home, "plugins", "cache", "openai-bundled", "computer-use")
	versions, err := os.ReadDir(bundle)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var result error
	for _, version := range versions {
		if !version.IsDir() {
			continue
		}
		path := filepath.Join(bundle, version.Name(), "docs", "guidance.md")
		if err := winpackage.CheckPath(path); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			result = errors.Join(result, err)
			continue
		}
		if err := updateDesktopComputerUseGuidance(filepath.Dir(path)); err != nil {
			result = errors.Join(result, err)
		}
	}
	return result
}

func updateDesktopComputerUseGuidance(dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	const name = "guidance.md"
	file, err := root.Open(name)
	if err != nil {
		return err
	}
	info, statErr := file.Stat()
	data, readErr := io.ReadAll(io.LimitReader(file, desktopGuidanceLimit+1))
	if err := errors.Join(statErr, readErr, file.Close()); err != nil {
		return err
	}
	if !info.Mode().IsRegular() || len(data) > desktopGuidanceLimit {
		return errors.New("Computer Use guidance is not a bounded regular file")
	}
	lines := bytes.SplitAfter(data, []byte("\n"))
	var updated bytes.Buffer
	for _, line := range lines {
		text := bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
		if !bytes.Equal(text, []byte(desktopComputerUseGuidanceLine)) {
			updated.Write(line)
		}
	}
	if updated.Len() == len(data) {
		return nil
	}

	tempName := ".cq-guidance-" + rand.Text()
	temp, err := root.OpenFile(tempName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return err
	}
	defer root.Remove(tempName)
	_, writeErr := temp.Write(updated.Bytes())
	if err := errors.Join(writeErr, temp.Sync(), temp.Close()); err != nil {
		return err
	}
	current, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !os.SameFile(info, current) || current.Size() != info.Size() || !current.ModTime().Equal(info.ModTime()) {
		return errors.New("Computer Use guidance changed during launch")
	}
	return root.Rename(tempName, name)
}
