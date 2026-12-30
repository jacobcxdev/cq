package antigravity

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
)

// agy stream-json accepts text blocks only. Keep the original bytes in the
// private CLI workspace for its native image reader, never in project files.
// The workspace can outlive a turn, but its attachment permissions cannot.
type orchestratorImages struct {
	dir   string
	paths []string
}

func (a *orchestratorImages) attach(prompt string, images []Image) (string, error) {
	if len(images) == 0 {
		return prompt, nil
	}
	var text strings.Builder
	text.WriteString(prompt)
	text.WriteString("\n\nAttached images in order (open with built-in read_file):")
	for _, img := range images {
		data, err := base64.StdEncoding.DecodeString(img.Data)
		if err != nil {
			return "", errTurn
		}
		f, err := os.CreateTemp(a.dir, "attachment-*."+strings.TrimPrefix(img.MIMEType, "image/"))
		if err != nil {
			return "", err
		}
		a.paths = append(a.paths, f.Name())
		_, err = f.Write(data)
		closeErr := f.Close()
		if err != nil {
			return "", err
		}
		if closeErr != nil {
			return "", closeErr
		}
		text.WriteString("\n" + filepath.Base(f.Name()))
	}
	return text.String(), nil
}

func (a *orchestratorImages) clear() {
	for _, path := range a.paths {
		_ = os.Remove(path)
	}
	*a = orchestratorImages{}
}
