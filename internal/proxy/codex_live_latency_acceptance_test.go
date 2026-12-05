//go:build darwin

package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
)

const codexLiveLatencyAcceptanceEnvironment = "CQ_RUN_CODEX_LIVE_LATENCY_ACCEPTANCE"

func TestCodexLiveProxyLatencyMatchesDirect(t *testing.T) {
	if os.Getenv(codexLiveLatencyAcceptanceEnvironment) != "1" {
		t.Skip("live Codex latency acceptance requires explicit opt-in")
	}
	credential, err := readCodexLiveAcceptanceCredential(os.Getenv("CQ_CODEX_LIVE_AUTH_FILE"))
	if err != nil {
		t.Fatal(err)
	}
	clientPath, err := resolveCodexAcceptanceClientExecutable()
	if err != nil {
		t.Fatal(err)
	}
	client, err := captureCodexInstalledExecutable(clientPath)
	if err != nil {
		t.Fatal(err)
	}
	selection, err := codexLiveAcceptanceSelectedModel()
	if err != nil {
		t.Fatal(err)
	}
	egress := newCodexLiveAcceptanceEgress(t)
	listener, supervisor, traffic := newCodexLiveNormalAcceptanceServer(t, credential)
	if listener.URL == "http://127.0.0.1:19280" || supervisor.TrafficMode() != TrafficModeNormal || !supervisor.AdmissionReady() {
		t.Fatal("live Codex latency acceptance did not use isolated normal proxy")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	for _, webSocket := range []bool{false, true} {
		direct := make([]time.Duration, 0, 3)
		proxied := make([]time.Duration, 0, 3)
		for sample := range 3 {
			output := fmt.Sprintf("LIVE-LATENCY-%t-%d", webSocket, sample)
			directIsolation, proxyIsolation := newCodexLiveLatencyProfiles(t, credential, selection.catalogue)
			started := time.Now()
			if err := runCodexLiveDirectLatencyTurn(ctx, client, directIsolation, webSocket, output, egress); err != nil {
				t.Fatalf("direct Codex latency sample: %v", err)
			}
			direct = append(direct, time.Since(started))

			beforeWebSockets, beforeResponses, _ := traffic.snapshot()
			started = time.Now()
			if err := runCodexTaskAffinityAcceptanceTurnForTransport(ctx, codexTaskAffinityAcceptanceRunner{}, client, listener.URL, proxyIsolation, false, webSocket, output); err != nil {
				t.Fatalf("proxied Codex latency sample: %v", err)
			}
			proxied = append(proxied, time.Since(started))
			afterWebSockets, afterResponses, _ := traffic.snapshot()
			if webSocket {
				if afterWebSockets-beforeWebSockets != 1 || afterResponses != beforeResponses {
					t.Fatalf("proxied WebSocket sample traffic = %d handshakes/%d HTTP requests, want 1/0", afterWebSockets-beforeWebSockets, afterResponses-beforeResponses)
				}
			} else if afterResponses-beforeResponses != 1 || afterWebSockets != beforeWebSockets {
				t.Fatalf("proxied HTTP sample traffic = %d handshakes/%d HTTP requests, want 0/1", afterWebSockets-beforeWebSockets, afterResponses-beforeResponses)
			}
		}
		directMedian := medianCodexLiveLatency(direct)
		proxyMedian := medianCodexLiveLatency(proxied)
		maximumProxyMedian := directMedian + max(2*time.Second, directMedian/2)
		t.Logf("Codex live latency websocket=%t direct=%s proxied=%s overhead=%s limit=%s", webSocket, directMedian, proxyMedian, proxyMedian-directMedian, maximumProxyMedian-directMedian)
		if proxyMedian > maximumProxyMedian {
			t.Fatalf("proxied median %s exceeds direct median %s by more than %s", proxyMedian, directMedian, maximumProxyMedian-directMedian)
		}
	}
}

func newCodexLiveLatencyProfiles(t *testing.T, credential codexLiveAcceptanceCredential, catalogue []byte) (codexTaskAffinityAcceptanceIsolation, codexTaskAffinityAcceptanceIsolation) {
	t.Helper()
	direct := newCodexTaskAffinityAcceptanceIsolationDirectories(t)
	if err := writeCodexLiveLatencyAuth(filepath.Join(direct.codexHome, "auth.json"), credential); err != nil {
		t.Fatal(err)
	}
	proxied := newCodexLiveAcceptanceIsolation(t, credential.localToken)
	for _, home := range []string{direct.codexHome, proxied.codexHome} {
		if err := os.WriteFile(filepath.Join(home, "models_cache.json"), catalogue, 0o600); err != nil {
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
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("latency profile catalogue permissions: %v", err)
		}
	}
}

func runCodexLiveDirectLatencyTurn(ctx context.Context, client codexInstalledExecutableProof, isolation codexTaskAffinityAcceptanceIsolation, webSocket bool, output string, egress codexLiveAcceptanceEgress) error {
	before, err := captureCodexInstalledExecutable(client.path)
	if err != nil || before != client {
		return fmt.Errorf("direct Codex executable changed")
	}
	outputPath := filepath.Join(isolation.root, strings.ToLower(output)+".txt")
	args, err := codexLiveAcceptanceExecArguments(DefaultCodexUpstream, isolation.work, outputPath, webSocket)
	if err != nil {
		return err
	}
	args = slices.DeleteFunc(args, func(value string) bool { return value == "--ephemeral" })
	args[len(args)-1] = "Reply with exactly " + output + " and no other text."
	environment := append(codexAcceptanceBaseEnvironment(isolation.home, isolation.codexHome, isolation.tmp, isolation.cache, isolation.config),
		"XDG_DATA_HOME="+isolation.data,
		"OPENAI_BASE_URL="+DefaultCodexUpstream,
	)
	command := codexAcceptanceCommand{
		executable: client.path,
		args:       args,
		env:        egress.environment(environment),
		dir:        isolation.work,
		endpoint:   DefaultCodexUpstream + legacyCodexResponsesPath,
		outputPath: outputPath,
	}
	command = codexLiveLatencyConfinedCommand(command, egress, isolation.root, client)
	sampleContext, cancelSample := context.WithTimeout(ctx, 60*time.Second)
	defer cancelSample()
	if _, err := (codexTaskAffinityAcceptanceRunner{}).Run(sampleContext, command); err != nil {
		if ctx.Err() == nil && sampleContext.Err() == context.DeadlineExceeded {
			return fmt.Errorf("direct Codex request deadline exceeded: %w", err)
		}
		return err
	}
	after, err := captureCodexInstalledExecutable(client.path)
	if err != nil || after != client {
		return fmt.Errorf("direct Codex executable changed")
	}
	result, err := os.ReadFile(outputPath)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(result)) != output {
		return fmt.Errorf("direct Codex output mismatch")
	}
	return nil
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
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

func medianCodexLiveLatency(samples []time.Duration) time.Duration {
	ordered := append([]time.Duration(nil), samples...)
	sort.Slice(ordered, func(left, right int) bool { return ordered[left] < ordered[right] })
	return ordered[len(ordered)/2]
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
