package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
)

func newCodexLiveLatencyProfiles(t *testing.T, credential codexLiveAcceptanceCredential, catalogue []byte) (codexTaskAffinityAcceptanceIsolation, codexTaskAffinityAcceptanceIsolation) {
	t.Helper()
	direct := newCodexTaskAffinityAcceptanceIsolationDirectories(t)
	if err := writeCodexLiveLatencyAuth(filepath.Join(direct.codexHome, "auth.json"), credential); err != nil {
		t.Fatal(err)
	}
	proxied := newCodexTaskAffinityAcceptanceIsolation(t, credential.localToken)
	for _, home := range []string{direct.codexHome, proxied.codexHome} {
		if err := writeCodexFixtureFile(filepath.Join(home, "models_cache.json"), catalogue); err != nil {
			t.Fatal(err)
		}
	}
	return direct, proxied
}

func TestCodexLiveLatencyProfilesShareFrozenCatalogue(t *testing.T) {
	credential := codexLiveAcceptanceCredential{localToken: "synthetic-proxy-token"}
	credential.material.AccessToken = "synthetic-direct-token"
	credential.material.IDToken = "synthetic-direct-id"
	credential.material.AccountID = "synthetic-direct-account"
	catalogue := []byte(`{"models":[{"slug":"synthetic-model"}],"etag":"frozen-native-catalogue"}`)
	direct, proxied := newCodexLiveLatencyProfiles(t, credential, catalogue)
	if direct.codexHome == proxied.codexHome {
		t.Fatal("direct and proxy profiles share a writable home")
	}
	for _, home := range []string{direct.codexHome, proxied.codexHome} {
		path := filepath.Join(home, "models_cache.json")
		body, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(body, catalogue) {
			t.Fatalf("latency profile catalogue differs from frozen input: %v", err)
		}
		info, err := (fsutil.OSFileSystem{}).Lstat(path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("latency profile catalogue permissions: %v", err)
		}
	}
}

func writeCodexLiveLatencyAuth(path string, credential codexLiveAcceptanceCredential) error {
	material := credential.material
	if material.AccessToken == "" || material.IDToken == "" || material.AccountID == "" || !filepath.IsAbs(path) {
		return fmt.Errorf("live Codex latency credential is incomplete")
	}
	encoded, err := json.Marshal(map[string]any{
		"auth_mode":      "chatgpt",
		"OPENAI_API_KEY": nil,
		"last_refresh":   time.Now().UTC().Format(time.RFC3339Nano),
		"tokens": map[string]any{
			"access_token":  material.AccessToken,
			"refresh_token": "",
			"id_token":      material.IDToken,
			"account_id":    material.AccountID,
		},
	})
	if err != nil {
		return err
	}
	return writeCodexFixtureFile(path, encoded)
}

func codexLiveLatencyConfinedCommand(command codexAcceptanceCommand, egress codexLiveAcceptanceEgress, root string, client codexInstalledExecutableProof) codexAcceptanceCommand {
	if egress.proxyEndpoint != "" {
		// Only the local relay is admitted; ignoring proxy policy cannot escape.
		// An explicit environment proxy must outrank macOS system-direct routing.
		for index, argument := range command.args {
			if argument == "features.respect_system_proxy=true" {
				command.args[index] = "features.respect_system_proxy=false"
			}
		}
		command.endpoint = egress.proxyEndpoint
		command.egressProxyURL = egress.proxyEndpoint
		command.sandboxWriteRoot = root
		command.loopbackOnly = true
		command.expectedExecutable = client
	}
	return command
}

func TestCodexLiveLatencyConfinedBaselineToRelay(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	egress := codexLiveAcceptanceEgress{proxyURL: "http://cq-live-token:private-authority@127.0.0.1:4567", proxyEndpoint: "http://127.0.0.1:4567"}
	command := codexLiveLatencyConfinedCommand(codexAcceptanceCommand{
		endpoint: DefaultCodexUpstream + legacyCodexResponsesPath,
		args:     []string{"exec", "-c", "features.respect_system_proxy=true", "prompt"},
	}, egress, root, codexInstalledExecutableProof{})
	if slices.Contains(command.args, "features.respect_system_proxy=true") || !slices.Contains(command.args, "features.respect_system_proxy=false") {
		t.Fatal("system route could override the explicit configured relay")
	}
	profile, err := codexAcceptanceSandboxProfile(command)
	if err != nil || !command.loopbackOnly || !strings.Contains(profile, `(deny network*)`) || !strings.Contains(profile, `localhost:4567`) || strings.Contains(profile, "chatgpt.com") {
		t.Fatal("baseline could escape the configured relay")
	}
	environment := egress.environment([]string{"HOME=" + root})
	found := false
	for _, entry := range environment {
		if entry == "HTTPS_PROXY="+egress.proxyURL {
			found = true
		}
	}
	if !found {
		t.Fatal("baseline omitted configured proxy")
	}
	if strings.Contains(sanitiseCodexAcceptanceDiagnostic("proxy="+egress.proxyURL), "private-authority") {
		t.Fatal("relay authority leaked in diagnostic")
	}
}
