package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jacobcxdev/cq/internal/testutil"
)

func TestRunCodexInstalledWebSocketValidationUsesIsolatedCandidate(t *testing.T) {
	t.Setenv("TMP", testutil.PrivateRoot(t))
	executable := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(executable, []byte("exact client"), 0o500); err != nil {
		t.Fatal(err)
	}
	clientBuild := "0.146.0"
	markerDir := testutil.PrivateRoot(t)
	testutil.SetPrivateDir(t, markerDir)
	var runnerErr error
	runner := testCodexAcceptanceRunner(func(ctx context.Context, command codexAcceptanceCommand) ([]byte, error) {
		authBytes, err := os.ReadFile(filepath.Join(commandEnv(command.env, "CODEX_HOME"), "auth.json"))
		if err != nil {
			return nil, err
		}
		var auth struct {
			Tokens struct {
				AccessToken string `json:"access_token"`
			} `json:"tokens"`
		}
		if err := json.Unmarshal(authBytes, &auth); err != nil {
			return nil, err
		}
		if err := requestCodexAcceptanceUserSettings(command, auth.Tokens.AccessToken); err != nil {
			return nil, err
		}
		if err := requestCodexInstalledFixtureModels(command, auth.Tokens.AccessToken); err != nil {
			return nil, err
		}
		header := make(http.Header)
		header.Set("Authorization", "Bearer "+auth.Tokens.AccessToken)
		address := "ws" + strings.TrimPrefix(command.endpoint, "http")
		connection, _, err := websocket.DefaultDialer.DialContext(ctx, address, header)
		if err != nil {
			runnerErr = err
			return nil, err
		}
		defer connection.Close()
		prewarm := []byte(`{"type":"response.create","model":"gpt-5.6-sol","generate":false,"client_metadata":{"x-codex-turn-metadata":"{\"session_id\":\"session-a\",\"thread_id\":\"thread-a\",\"turn_id\":\"\",\"request_kind\":\"prewarm\"}"},"input":[]}`)
		if err := connection.WriteMessage(websocket.TextMessage, prewarm); err != nil {
			return nil, err
		}
		for {
			_, reply, err := connection.ReadMessage()
			if err != nil {
				return nil, err
			}
			if strings.Contains(string(reply), `"type":"response.completed"`) {
				break
			}
		}
		frame := codexTerminatingWSFrame("installed-turn", `,"previous_response_id":"acceptance-prewarm"`)
		if err := connection.WriteMessage(websocket.TextMessage, frame); err != nil {
			return nil, err
		}
		for {
			_, reply, err := connection.ReadMessage()
			if err != nil {
				return nil, err
			}
			if strings.Contains(string(reply), `"type":"response.completed"`) {
				break
			}
		}
		return nil, os.WriteFile(command.outputPath, []byte("PONG\n"), 0o600)
	})

	marker, err := runCodexInstalledWebSocketValidationWithDependencies(
		context.Background(), "cq-build", clientBuild, markerDir,
		codexInstalledWebSocketValidationDependencies{
			workspace:         testCodexInstalledWorkspace(t),
			markerOps:         testCodexReadinessMarkerOps(t, markerDir),
			resolveExecutable: func() (string, error) { return executable, nil },
			captureExecutable: captureTestCodexInstalledClient,
			runVersion: func(context.Context, string, codexInstalledExecutableProof) ([]byte, error) {
				return []byte("codex-cli " + clientBuild + "\n"), nil
			},
			runner: runner,
			now:    func() time.Time { return time.Unix(40_000, 0).UTC() },
		},
	)
	if err != nil {
		t.Fatalf("validation error = %v; runner error = %v", err, runnerErr)
	}
	if marker.Transport != CodexRoutingWebSocket || marker.InstalledResult != "passed" {
		t.Fatalf("marker = %#v", marker)
	}
	loaded, err := testLoadCodexReadinessMarker(t, markerDir, CodexRoutingWebSocket)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(loaded, marker) {
		t.Fatalf("loaded marker = %#v, want %#v", loaded, marker)
	}
}

func TestRunCodexInstalledWebSocketAcceptanceRejectsClientWithoutPrewarm(t *testing.T) {
	t.Setenv("TMP", testutil.PrivateRoot(t))
	executable := filepath.Join(t.TempDir(), "codex")
	material := "exact client"
	if err := os.WriteFile(executable, []byte(material), 0o500); err != nil {
		t.Fatal(err)
	}
	runner := testCodexAcceptanceRunner(func(ctx context.Context, command codexAcceptanceCommand) ([]byte, error) {
		authBytes, err := os.ReadFile(filepath.Join(commandEnv(command.env, "CODEX_HOME"), "auth.json"))
		if err != nil {
			return nil, err
		}
		var auth struct {
			Tokens struct {
				AccessToken string `json:"access_token"`
			} `json:"tokens"`
		}
		if err := json.Unmarshal(authBytes, &auth); err != nil {
			return nil, err
		}
		if err := requestCodexAcceptanceUserSettings(command, auth.Tokens.AccessToken); err != nil {
			return nil, err
		}
		if err := requestCodexInstalledFixtureModels(command, auth.Tokens.AccessToken); err != nil {
			return nil, err
		}
		header := make(http.Header)
		header.Set("Authorization", "Bearer "+auth.Tokens.AccessToken)
		address := "ws" + strings.TrimPrefix(command.endpoint, "http")
		connection, _, err := websocket.DefaultDialer.DialContext(ctx, address, header)
		if err != nil {
			return nil, err
		}
		defer connection.Close()
		if err := connection.WriteMessage(websocket.TextMessage, codexTerminatingWSFrame("installed-turn", "")); err != nil {
			return nil, err
		}
		for {
			_, reply, err := connection.ReadMessage()
			if err != nil {
				return nil, err
			}
			if strings.Contains(string(reply), `"type":"response.completed"`) {
				break
			}
		}
		return nil, os.WriteFile(command.outputPath, []byte("PONG\n"), 0o600)
	})
	_, err := runCodexInstalledWebSocketAcceptance(
		context.Background(), "cq-build", "0.146.0", testCodexInstalledExecutableProof(executable, material), runner, testCodexInstalledWorkspace(t),
	)
	if !errors.Is(err, errCodexInstalledListenerAcceptance) {
		t.Fatalf("acceptance error = %v, want listener acceptance failure", err)
	}
}

func requestCodexInstalledFixtureModels(command codexAcceptanceCommand, nativeToken string) error {
	modelsURL := strings.TrimSuffix(command.endpoint, legacyCodexResponsesPath) + "/models?client_version=0.146.0"
	request, err := http.NewRequest(http.MethodGet, modelsURL, nil)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+nativeToken)
	request.Header.Set("ChatGPT-Account-ID", "acceptance-bootstrap")
	response, err := (&http.Client{Timeout: 5 * time.Second}).Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	var catalogue struct {
		Native bool `json:"cq_validation_native_auth"`
	}
	if response.StatusCode != http.StatusOK || json.NewDecoder(response.Body).Decode(&catalogue) != nil || !catalogue.Native {
		return errors.New("installed fixture did not discover native catalogue")
	}
	return nil
}

func TestRunCodexInstalledWebSocketValidationLeavesMarkerAbsentOnFailure(t *testing.T) {
	markerDir := testutil.PrivateRoot(t)
	testutil.SetPrivateDir(t, markerDir)
	_, required := DefaultCodexRoutingRequirements("cq-build", "0.146.0")
	prior := testCodexMarker(required)
	prior.CQExecutableSHA256 = ""
	prior.ClientExecutableSHA256 = ""
	prior.ServiceKind = ""
	prior.ServiceIdentitySHA256 = ""
	if err := testSaveCodexReadinessMarker(t, markerDir, prior); err != nil {
		t.Fatal(err)
	}
	_, err := runCodexInstalledWebSocketValidationWithDependencies(
		context.Background(), "cq-build", required.ClientBuild, markerDir,
		codexInstalledWebSocketValidationDependencies{
			workspace:         testCodexInstalledWorkspace(t),
			markerOps:         testCodexReadinessMarkerOps(t, markerDir),
			resolveExecutable: func() (string, error) { return "", errors.New("unavailable") },
		},
	)
	if err == nil {
		t.Fatal("validation failure accepted")
	}
	if _, err := os.Stat(codexReadinessPath(markerDir, CodexRoutingWebSocket)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed validation retained marker: %v", err)
	}
}
