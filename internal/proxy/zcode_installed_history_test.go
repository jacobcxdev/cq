package proxy

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/testutil"
)

func zcodeInstalledHistoryFixture(fsys fsutil.FileSystem, path string) ([]json.RawMessage, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Dir(path) == path {
		return nil, errors.New("saved-history fixture must be an absolute private file")
	}
	data, err := fsutil.ReadSecureFile(fsys, path, maxRequestBody)
	if err != nil {
		return nil, errors.New("saved-history fixture requires private ownership and permissions")
	}
	var history []json.RawMessage
	if json.Unmarshal(data, &history) != nil || len(history) == 0 {
		return nil, errors.New("saved-history fixture must contain a non-empty Responses input array")
	}
	for _, item := range history {
		var object map[string]json.RawMessage
		if json.Unmarshal(item, &object) != nil || object == nil {
			return nil, errors.New("saved-history fixture contains an invalid input item")
		}
	}
	return history, nil
}

func TestZCodeInstalledHistoryFixture(t *testing.T) {
	dir := testutil.PrivateRoot(t)
	testutil.SetPrivateDir(t, dir)
	fsys := testutil.PrivateFS(t, dir)
	path := filepath.Join(dir, "history.json")
	valid := `[{"type":"function_call","call_id":"synthetic-call","name":"synthetic_tool","arguments":"{bad"},{"type":"function_call_output","call_id":"synthetic-call","output":"synthetic-result"},{"type":"function_call_output","output":"synthetic-idless"}]`
	for _, test := range []struct {
		name, content string
		mode          os.FileMode
		valid         bool
	}{
		{"preserved-malformed-and-identityless", valid, 0o600, true},
		{"public-file", valid, 0o644, false},
		{"empty", `[]`, 0o600, false},
		{"object", `{}`, 0o600, false},
		{"non-object-item", `["synthetic"]`, 0o600, false},
		{"invalid-json", `[{`, 0o600, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(test.content), 0o600); err != nil {
				t.Fatal(err)
			}
			testutil.SetMode(t, path, test.mode)
			history, err := zcodeInstalledHistoryFixture(fsys, path)
			if (err == nil) != test.valid {
				t.Fatal("private fixture validation did not match its contract")
			}
			if test.valid {
				var call struct{ Arguments string }
				if len(history) != 3 || json.Unmarshal(history[0], &call) != nil || call.Arguments != "{bad" {
					t.Fatal("fixture loader changed malformed historical arguments")
				}
			}
		})
	}
	if _, err := zcodeInstalledHistoryFixture(fsys, "relative-history.json"); err == nil {
		t.Fatal("relative history fixture accepted")
	}
}
