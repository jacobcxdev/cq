package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/jacobcxdev/cq/internal/testutil"
)

type codexAcceptanceDiagnosticBuffer struct {
	data []byte
}

func TestCodexAcceptanceDiagnosticsAreBoundedAndRedacted(t *testing.T) {
	buffer := &codexAcceptanceDiagnosticBuffer{}
	input := make([]byte, 20<<10)
	if written, err := buffer.Write(input); err != nil || written != len(input) || len(buffer.data) != 16<<10 {
		t.Fatalf("diagnostic write = %d/%d bytes, error %v", written, len(buffer.data), err)
	}
	diagnostic := sanitiseCodexAcceptanceDiagnostic("safe detail\nAuthorization: secret\nBearer secret\naccess_token=secret")
	if !strings.Contains(diagnostic, "safe detail") || strings.Contains(diagnostic, "secret") || strings.Count(diagnostic, "[redacted credential diagnostic]") != 3 {
		t.Fatalf("diagnostic was not safely sanitised: %q", diagnostic)
	}
}

func (buffer *codexAcceptanceDiagnosticBuffer) Write(value []byte) (int, error) {
	const limit = 16 << 10
	remaining := limit - len(buffer.data)
	if remaining > 0 {
		buffer.data = append(buffer.data, value[:min(len(value), remaining)]...)
	}
	return len(value), nil
}

func sanitiseCodexAcceptanceDiagnostic(value string) string {
	lines := strings.Split(value, "\n")
	kept := lines[:0]
	for _, line := range lines {
		lower := strings.ToLower(line)
		if strings.Contains(lower, "authorization") || strings.Contains(lower, "bearer") || strings.Contains(lower, "token") {
			kept = append(kept, "[redacted credential diagnostic]")
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

type codexTaskAffinityAcceptanceIsolation struct {
	root          string
	home          string
	codexHome     string
	work          string
	tmp           string
	cache         string
	config        string
	data          string
	liveModelArgs func(baseURL, work, outputPath string, webSocket bool) ([]string, error)
}

func runCodexTaskAffinityAcceptanceTurn(
	ctx context.Context,
	runner codexAcceptanceRunner,
	client codexInstalledExecutableProof,
	baseURL string,
	isolation codexTaskAffinityAcceptanceIsolation,
	resume bool,
	output string,
) error {
	return runCodexTaskAffinityAcceptanceTurnForTransport(ctx, runner, client, baseURL, isolation, resume, false, output)
}

func runCodexTaskAffinityAcceptanceTurnForTransport(
	ctx context.Context,
	runner codexAcceptanceRunner,
	client codexInstalledExecutableProof,
	baseURL string,
	isolation codexTaskAffinityAcceptanceIsolation,
	resume bool,
	webSocket bool,
	output string,
) error {
	return runCodexTaskAffinityAcceptancePromptForTransport(
		ctx,
		runner,
		client,
		baseURL,
		isolation,
		resume,
		webSocket,
		false,
		"Reply with exactly "+output+" and no other text.",
		output,
	)
}

func runCodexTaskAffinityAcceptancePromptForTransport(
	ctx context.Context,
	runner codexAcceptanceRunner,
	client codexInstalledExecutableProof,
	baseURL string,
	isolation codexTaskAffinityAcceptanceIsolation,
	resume bool,
	webSocket bool,
	allowTools bool,
	prompt string,
	output string,
) error {
	outputPath := filepath.Join(isolation.root, strings.ToLower(output)+".txt")
	args := codexAcceptanceExecArgumentsForTransport(baseURL, isolation.work, outputPath, webSocket)
	if isolation.liveModelArgs != nil {
		var err error
		args, err = isolation.liveModelArgs(baseURL, isolation.work, outputPath, webSocket)
		if err != nil {
			return err
		}
	}
	if allowTools {
		args = slices.Insert(args, 1, "--json")
		args = slices.Insert(args, len(args)-1, "-c", "features.apps=false")
	}
	args = slices.DeleteFunc(args, func(value string) bool { return value == "--ephemeral" })
	if allowTools {
		args[len(args)-1] = "-"
	} else {
		args[len(args)-1] = prompt
	}
	if resume {
		args = slices.Insert(args, 1, "resume", "--last")
		args = removeCodexTaskAffinityUnsupportedResumeArguments(args)
	}
	environment := append(codexAcceptanceBaseEnvironment(isolation.home, isolation.codexHome, isolation.tmp, isolation.cache, isolation.config),
		"XDG_DATA_HOME="+isolation.data,
		"OPENAI_BASE_URL="+baseURL,
		"NO_PROXY=127.0.0.1,localhost",
		"no_proxy=127.0.0.1,localhost",
	)
	events, err := runner.Run(ctx, codexAcceptanceCommand{
		executable:         client.path,
		expectedExecutable: client,
		args:               args,
		env:                environment,
		dir:                isolation.work,
		endpoint:           baseURL + legacyCodexResponsesPath,
		outputPath:         outputPath,
		sandboxWriteRoot:   isolation.root,
		captureOutput:      allowTools,
		loopbackOnly:       true,
	})
	if err != nil {
		return err
	}
	if webSocket && codexAcceptanceWebSocketTransportFailed(events) {
		return fmt.Errorf("Codex task-affinity WebSocket transport fell back or disconnected before completion: %s", sanitiseCodexAcceptanceDiagnostic(string(events)))
	}
	if allowTools && !codexAcceptanceCompletedCommand(events) {
		return fmt.Errorf("Codex task-affinity shell command did not complete: %s", sanitiseCodexAcceptanceDiagnostic(string(events)))
	}
	result, err := os.ReadFile(outputPath)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(result)) != output {
		return fmt.Errorf("Codex task-affinity output mismatch: %s", sanitiseCodexAcceptanceDiagnostic(string(events)))
	}
	return nil
}

func codexAcceptanceWebSocketTransportFailed(output []byte) bool {
	diagnostic := strings.ToLower(string(output))
	return strings.Contains(diagnostic, "falling back from websockets to https transport") ||
		strings.Contains(diagnostic, "stream disconnected before completion") ||
		strings.Contains(diagnostic, "websocket closed by server before response.completed")
}

func codexAcceptanceCompletedCommand(events []byte) bool {
	for _, line := range strings.Split(string(events), "\n") {
		var event struct {
			Item struct {
				Type   string `json:"type"`
				Status string `json:"status"`
			} `json:"item"`
		}
		if json.Unmarshal([]byte(line), &event) == nil && event.Item.Type == "command_execution" && event.Item.Status == "completed" {
			return true
		}
	}
	return false
}

func TestCodexTaskAffinityWebSocketRejectsFallbackDespiteValidOutput(t *testing.T) {
	for _, diagnostic := range []string{
		"Falling back from WebSockets to HTTPS transport...",
		"stream disconnected before completion: websocket closed by server before response.completed",
	} {
		t.Run(diagnostic, func(t *testing.T) {
			isolation := codexTaskAffinityAcceptanceIsolation{
				root: t.TempDir(),
				work: t.TempDir(),
			}
			runner := testCodexAcceptanceRunner(func(_ context.Context, command codexAcceptanceCommand) ([]byte, error) {
				if err := os.WriteFile(command.outputPath, []byte("PONG\n"), 0o600); err != nil {
					return nil, err
				}
				return []byte(diagnostic), nil
			})

			err := runCodexTaskAffinityAcceptancePromptForTransport(
				context.Background(), runner, codexInstalledExecutableProof{},
				"http://127.0.0.1:29280", isolation, false, true, false,
				"Reply with exactly PONG and no other text.", "PONG",
			)
			if err == nil || !strings.Contains(err.Error(), "WebSocket transport") {
				t.Fatalf("WebSocket fallback result = %v, want transport failure", err)
			}
		})
	}
}

func removeCodexTaskAffinityUnsupportedResumeArguments(args []string) []string {
	result := make([]string, 0, len(args))
	for index := 0; index < len(args); index++ {
		if args[index] == "--color" || args[index] == "-s" || args[index] == "-C" {
			index++
			continue
		}
		result = append(result, args[index])
	}
	return result
}

func newCodexTaskAffinityAcceptanceIsolation(t *testing.T, localToken string) codexTaskAffinityAcceptanceIsolation {
	t.Helper()
	isolation := newCodexTaskAffinityAcceptanceIsolationDirectories(t)
	if err := writeCodexAcceptanceAuthWithToken(filepath.Join(isolation.codexHome, "auth.json"), localToken); err != nil {
		t.Fatal(err)
	}
	return isolation
}

func writeCodexFixtureFile(path string, data []byte) error {
	if runtime.GOOS == "windows" {
		return writeCodexPrivateFile(path, data)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

func codexTestAcceptanceRoot(t *testing.T, prefix string) string {
	if runtime.GOOS == "windows" {
		return testutil.PrivateRoot(t)
	}
	t.Helper()
	shortTempRoot, err := filepath.EvalSymlinks("/tmp")
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.MkdirTemp(shortTempRoot, prefix)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})
	return root
}

func newCodexTaskAffinityAcceptanceIsolationDirectories(t *testing.T) codexTaskAffinityAcceptanceIsolation {
	t.Helper()
	root := codexTestAcceptanceRoot(t, "cq-codex-task-affinity-")
	isolation := codexTaskAffinityAcceptanceIsolation{
		root:      root,
		home:      filepath.Join(root, "home"),
		codexHome: filepath.Join(root, "codex-home"),
		work:      filepath.Join(root, "work"),
		tmp:       filepath.Join(root, "tmp"),
		cache:     filepath.Join(root, "cache"),
		config:    filepath.Join(root, "config"),
		data:      filepath.Join(root, "data"),
	}
	for _, directory := range []string{isolation.home, isolation.codexHome, isolation.work, isolation.tmp, isolation.cache, isolation.config, isolation.data} {
		if err := os.Mkdir(directory, 0o700); err != nil {
			t.Fatal(err)
		}
		testutil.SetMode(t, directory, 0o700)
	}
	return isolation
}
