package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func decodeCodexLiveAcceptanceModel(body json.RawMessage, requested string) (string, error) {
	var response struct {
		Data []struct {
			Model     string `json:"model"`
			IsDefault bool   `json:"isDefault"`
			Hidden    bool   `json:"hidden"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return "", errors.New("decode live Codex model list")
	}
	selected := ""
	for _, model := range response.Data {
		if (requested == "" && !model.IsDefault) || (requested != "" && model.Model != requested) {
			continue
		}
		if selected != "" || model.Hidden || model.Model == "" || strings.TrimSpace(model.Model) != model.Model {
			return "", errors.New("live Codex model selection is invalid or ambiguous")
		}
		selected = model.Model
	}
	if selected == "" {
		return "", errors.New("selected live Codex model is unavailable")
	}
	return selected, nil
}

func readCodexLiveDiscoveryCatalogue(authPath, callerPath string) ([]byte, error) {
	catalogue, err := readCodexLiveAcceptanceModelCache(authPath)
	if errors.Is(err, errLiveModelCacheMissing) && filepath.IsAbs(callerPath) {
		return readCodexLiveAcceptanceModelCache(callerPath)
	}
	return catalogue, err
}

func TestCodexLiveDiscoveryCatalogueUsesNativeCallerCache(t *testing.T) {
	authPath := filepath.Join(t.TempDir(), "managed.auth.json")
	callerPath := filepath.Join(t.TempDir(), "auth.json")
	cache := filepath.Join(filepath.Dir(callerPath), "models_cache.json")
	if err := os.WriteFile(cache, []byte("native catalogue"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readCodexLiveDiscoveryCatalogue(authPath, callerPath)
	if err != nil || string(got) != "native catalogue" {
		t.Fatalf("native caller catalogue = %q, %v", got, err)
	}
	managedCache := filepath.Join(filepath.Dir(authPath), "models_cache.json")
	if err := os.WriteFile(managedCache, []byte("managed catalogue"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = readCodexLiveDiscoveryCatalogue(authPath, callerPath)
	if err != nil || string(got) != "managed catalogue" {
		t.Fatalf("managed catalogue = %q, %v", got, err)
	}
	if err := os.Remove(managedCache); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(cache, managedCache); err != nil {
		t.Fatal(err)
	}
	if _, err := readCodexLiveDiscoveryCatalogue(authPath, callerPath); err == nil {
		t.Fatal("invalid managed catalogue was accepted")
	}
}

func TestCodexLiveAcceptanceDefaultModel(t *testing.T) {
	for _, test := range []struct {
		name string
		body string
		want string
	}{
		{name: "native default", body: `{"data":[{"model":"older-sol","isDefault":false},{"model":"newer-sol","isDefault":true}]}`, want: "newer-sol"},
		{name: "order independent", body: `{"data":[{"model":"newer-sol","isDefault":true},{"model":"older-sol","isDefault":false}]}`, want: "newer-sol"},
		{name: "no default", body: `{"data":[{"model":"older-sol","isDefault":false}]}`},
		{name: "ambiguous default", body: `{"data":[{"model":"first","isDefault":true},{"model":"second","isDefault":true}]}`},
		{name: "hidden default", body: `{"data":[{"model":"hidden","isDefault":true,"hidden":true}]}`},
		{name: "empty model", body: `{"data":[{"model":"","isDefault":true}]}`},
		{name: "padded model", body: `{"data":[{"model":" model ","isDefault":true}]}`},
		{name: "invalid response", body: `{"data":`},
	} {
		t.Run(test.name, func(t *testing.T) {
			model, err := decodeCodexLiveAcceptanceModel(json.RawMessage(test.body), "")
			if test.want == "" {
				if err == nil {
					t.Fatalf("selected %q from invalid catalogue", model)
				}
				return
			}
			if err != nil || model != test.want {
				t.Fatalf("selected model = %q, %v; want %q", model, err, test.want)
			}
		})
	}
}

func TestCodexLiveAcceptanceExplicitModel(t *testing.T) {
	for _, fixture := range []struct {
		name, model, body, want string
	}{
		{"visible alternate", "gpt-alt", `{"data":[{"model":"gpt-default","isDefault":true},{"model":"gpt-alt"}]}`, "gpt-alt"},
		{"unknown alternate", "gpt-missing", `{"data":[{"model":"gpt-default","isDefault":true}]}`, ""},
		{"hidden alternate", "gpt-alt", `{"data":[{"model":"gpt-alt","hidden":true}]}`, ""},
		{"duplicate alternate", "gpt-alt", `{"data":[{"model":"gpt-alt"},{"model":"gpt-alt"}]}`, ""},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			got, err := decodeCodexLiveAcceptanceModel(json.RawMessage(fixture.body), fixture.model)
			if got != fixture.want || (err == nil) != (fixture.want != "") {
				t.Fatalf("model = %q, error = %v, want %q", got, err, fixture.want)
			}
		})
	}
}

func TestCodexLiveAcceptanceModelKeepsInstalledFixturesOffline(t *testing.T) {
	for _, key := range []string{
		"CQ_RUN_CODEX_LIVE_UPSTREAM_ACCEPTANCE", "CQ_RUN_CODEX_LIVE_LATENCY_ACCEPTANCE",
		"CQ_RUN_CODEX_RELEASE_EXECUTABLE_ACCEPTANCE", "CQ_RUN_CODEX_TASK_AFFINITY_ACCEPTANCE",
	} {
		t.Setenv(key, "1")
	}
	t.Setenv("CQ_CODEX_LIVE_AUTH_FILE", "")
	isolation := codexTaskAffinityAcceptanceIsolation{root: t.TempDir(), work: t.TempDir()}
	runner := testCodexAcceptanceRunner(func(_ context.Context, command codexAcceptanceCommand) ([]byte, error) {
		for index, argument := range command.args {
			if argument == "--model" && index+1 < len(command.args) && command.args[index+1] == "gpt-5.6-sol" {
				return nil, os.WriteFile(command.outputPath, []byte("PONG\n"), 0o600)
			}
		}
		return nil, errors.New("synthetic check did not retain its reviewed model")
	})
	if err := runCodexTaskAffinityAcceptanceTurn(context.Background(), runner, codexInstalledExecutableProof{}, "http://127.0.0.1:29280", isolation, false, "PONG"); err != nil {
		t.Fatal(err)
	}
}

var errLiveModelCacheMissing = errors.New("live Codex model cache is unavailable")

func readCodexLiveAcceptanceModelCache(authPath string) ([]byte, error) {
	cachePath := filepath.Join(filepath.Dir(authPath), "models_cache.json")
	before, err := os.Lstat(cachePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, errLiveModelCacheMissing
	}
	if err != nil || before.Mode()&os.ModeSymlink != 0 || !before.Mode().IsRegular() {
		return nil, errors.New("live Codex model cache is invalid")
	}
	file, err := os.Open(cachePath)
	if err != nil {
		return nil, errors.New("open live Codex model cache")
	}
	body, readErr := io.ReadAll(io.LimitReader(file, (4<<20)+1))
	closeErr := file.Close()
	if readErr != nil || closeErr != nil || len(body) == 0 || len(body) > 4<<20 {
		clearBytes(body)
		return nil, errors.New("read live Codex model cache")
	}
	after, err := os.Lstat(cachePath)
	if err != nil || !os.SameFile(before, after) {
		clearBytes(body)
		return nil, errors.New("live Codex model cache changed during read")
	}
	return body, nil
}
