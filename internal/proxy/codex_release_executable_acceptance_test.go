//go:build darwin

package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	stdhttputil "net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jacobcxdev/cq/internal/fsutil"
	cqhttputil "github.com/jacobcxdev/cq/internal/httputil"
)

const codexReleaseExecutableAcceptanceEnvironment = "CQ_RUN_CODEX_RELEASE_EXECUTABLE_ACCEPTANCE"

func TestCodexReleaseExecutableCredentialSocketFits(t *testing.T) {
	credential := codexLiveAcceptanceCredential{localToken: "local-validation-token"}
	credential.material.AccessToken = "access-secret"
	credential.material.IDToken = "identity-secret"
	credential.material.AccountID = "validation-account"
	isolation := newCodexReleaseExecutableIsolationWithEgress(t, credential, credential, "http://127.0.0.1:1")
	temporaryCredentialSocket := filepath.Join(isolation.config, "cq", "state", ".cq-credential-"+strings.Repeat("f", 32)+".sock")
	if len(temporaryCredentialSocket) >= len(syscall.RawSockaddrUnix{}.Path) {
		t.Fatalf("validation credential socket path has %d bytes, limit is %d", len(temporaryCredentialSocket), len(syscall.RawSockaddrUnix{}.Path)-1)
	}
}

type codexReleaseExecutableProcess struct {
	command    *exec.Cmd
	port       int
	localToken string
	done       chan struct{}
	stderr     *codexReleaseExecutableDiagnosticBuffer
	stopOnce   sync.Once
	stopErr    error
}

type codexReleaseSystemProxySnapshot struct {
	listenerPIDs string
	mode         string
	statusCode   int
}

type codexReleaseExecutableDiagnosticBuffer struct {
	mu   sync.Mutex
	data []byte
}

func TestCodexExactExecutableNormalPassesThroughLiveUpstream(t *testing.T) {
	if os.Getenv(codexReleaseExecutableAcceptanceEnvironment) != "1" {
		t.Skip("release executable acceptance requires explicit opt-in")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	productionBefore, err := captureCodexReleaseSystemProxySnapshot()
	if err != nil {
		t.Fatal(err)
	}
	productionChecked := false
	t.Cleanup(func() {
		if productionChecked {
			return
		}
		after, checkErr := captureCodexReleaseSystemProxySnapshot()
		if checkErr != nil || after != productionBefore {
			t.Error("system proxy changed during release executable acceptance")
		}
	})
	clientCredential, err := readCodexLiveAcceptanceCredential(codexReleaseExecutableNormalClientAuthPath())
	if err != nil {
		t.Fatalf("snapshot system Codex client auth: %v", err)
	}
	routingCredential, verifySource, err := prepareCodexReleaseNormalRouting(ctx, clientCredential)
	if err != nil {
		t.Fatal(err)
	}
	sourceChecked := false
	t.Cleanup(func() {
		if sourceChecked {
			return
		}
		if err := verifySource(); err != nil {
			t.Error(err)
		}
	})

	clientPath, err := resolveCodexAcceptanceClientExecutable()
	if err != nil {
		t.Fatalf("resolve installed Codex client: %v", err)
	}
	clientProof, err := captureCodexInstalledExecutable(clientPath)
	if err != nil {
		t.Fatalf("capture installed Codex client: %v", err)
	}
	cqPath := os.Getenv("CQ_CODEX_PROXY_ACCEPTANCE_EXECUTABLE")
	if !filepath.IsAbs(cqPath) {
		t.Fatal("CQ release acceptance executable must be absolute")
	}
	cqProof, err := captureCodexInstalledExecutable(cqPath)
	if err != nil {
		t.Fatalf("capture CQ release acceptance executable: %v", err)
	}

	isolation := newCodexReleaseExecutableIsolation(t, routingCredential, clientCredential)
	process, err := startCodexReleaseExecutableProcess(cqProof, isolation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if stopErr := process.Stop(); stopErr != nil {
			t.Error(stopErr)
		}
	})
	baseURL := "http://127.0.0.1:" + strconv.Itoa(isolation.port)
	if err := waitCodexReleaseExecutableNormalReady(ctx, process, baseURL); err != nil {
		t.Fatal(err)
	}
	if err := verifyCodexReleaseExecutableListenerOwnership(process); err != nil {
		t.Fatal(err)
	}
	for _, webSocket := range []bool{false, true} {
		appServerIsolation := newCodexTaskAffinityAcceptanceIsolationDirectories(t)
		if err := writeCodexReleaseExecutableClientAuthSnapshot(filepath.Join(appServerIsolation.codexHome, "auth.json"), clientCredential); err != nil {
			t.Fatal(err)
		}
		if err := runCodexAppServerContinuityAcceptance(ctx, clientProof, baseURL, appServerIsolation, webSocket); err != nil {
			t.Fatalf("release executable normal continuity (websocket=%t): %v; CQ diagnostics: %s", webSocket, err, process.diagnostic())
		}
		if err := waitCodexReleaseExecutableNormalReady(ctx, process, baseURL); err != nil {
			t.Fatalf("release executable lost normal readiness (websocket=%t): %v", webSocket, err)
		}
	}
	afterCQ, err := captureCodexInstalledExecutable(cqProof.path)
	if err != nil || afterCQ != cqProof {
		t.Fatal("CQ release acceptance executable changed during validation")
	}
	if err := process.Stop(); err != nil {
		t.Fatal(err)
	}
	evidence := codexReleaseExecutableRouteEvidenceFromEvents(readDiagnosticsEvents(t, isolation.diagnostics))
	if evidence.httpOK == 0 || evidence.webSocketProtocols == 0 || evidence.failures != 0 {
		t.Fatalf(
			"release executable normal route evidence = HTTP POST /responses-or-compact 200: %d, WebSocket GET /responses 101: %d, failures: %d (503: %d, 502: %d), want positive/positive/0",
			evidence.httpOK,
			evidence.webSocketProtocols,
			evidence.failures,
			evidence.status503,
			evidence.status502,
		)
	}
	t.Logf(
		"release executable normal route evidence: port=%d HTTP POST /responses-or-compact 200=%d WebSocket GET /responses 101=%d",
		isolation.port,
		evidence.httpOK,
		evidence.webSocketProtocols,
	)
	if err := verifySource(); err != nil {
		t.Fatal(err)
	}
	productionAfter, err := captureCodexReleaseSystemProxySnapshot()
	if err != nil || productionAfter != productionBefore {
		t.Fatal("system proxy changed during release executable acceptance")
	}
	productionChecked = true
	sourceChecked = true
}

func TestCodexExactExecutableDegradedRescuePassesThroughLiveUpstream(t *testing.T) {
	if os.Getenv(codexReleaseExecutableAcceptanceEnvironment) != "1" {
		t.Skip("release executable acceptance requires explicit opt-in")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	productionBefore, err := captureCodexReleaseSystemProxySnapshot()
	if err != nil {
		t.Fatal(err)
	}
	productionChecked := false
	t.Cleanup(func() {
		if productionChecked {
			return
		}
		after, checkErr := captureCodexReleaseSystemProxySnapshot()
		if checkErr != nil || after != productionBefore {
			t.Error("system proxy changed during degraded rescue acceptance")
		}
	})
	clientCredential, err := readCodexLiveAcceptanceCredential(os.Getenv("CQ_CODEX_LIVE_AUTH_FILE"))
	if err != nil {
		t.Fatalf("snapshot system Codex client auth: %v", err)
	}
	clientPath, err := resolveCodexAcceptanceClientExecutable()
	if err != nil {
		t.Fatalf("resolve installed Codex client: %v", err)
	}
	clientProof, err := captureCodexInstalledExecutable(clientPath)
	if err != nil {
		t.Fatalf("capture installed Codex client: %v", err)
	}
	cqPath := os.Getenv("CQ_CODEX_PROXY_ACCEPTANCE_EXECUTABLE")
	if !filepath.IsAbs(cqPath) {
		t.Fatal("CQ release acceptance executable must be absolute")
	}
	cqProof, err := captureCodexInstalledExecutable(cqPath)
	if err != nil {
		t.Fatalf("capture CQ release acceptance executable: %v", err)
	}

	isolation := newCodexReleaseExecutableIsolation(t, clientCredential, clientCredential)
	if err := fsutil.SecureAtomicWrite(
		fsutil.OSFileSystem{},
		filepath.Join(isolation.config, "cq", "codex-routing-mode.json"),
		[]byte(`{"version":2}`),
	); err != nil {
		t.Fatal(err)
	}
	process, err := startCodexReleaseExecutableProcess(cqProof, isolation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if stopErr := process.Stop(); stopErr != nil {
			t.Error(stopErr)
		}
	})
	baseURL := "http://127.0.0.1:" + strconv.Itoa(isolation.port)
	if err := waitCodexReleaseExecutableDegraded(ctx, process, baseURL); err != nil {
		t.Fatal(err)
	}
	if err := verifyCodexReleaseExecutableListenerOwnership(process); err != nil {
		t.Fatal(err)
	}
	diagnostic := process.diagnostic()
	if !strings.Contains(diagnostic, "unsupported Codex routing mode journal version 2") ||
		!strings.Contains(diagnostic, "runtime worker boot failed") {
		t.Fatalf("release executable did not fail worker boot through injected routing journal: %s", diagnostic)
	}
	if err := enterCodexReleaseExecutableRescue(ctx, process, baseURL); err != nil {
		t.Fatal(err)
	}
	if err := waitCodexReleaseExecutableRescueReady(ctx, process, baseURL); err != nil {
		t.Fatal(err)
	}
	for _, webSocket := range []bool{false, true} {
		clientBaseURL := baseURL
		var webSocketUpgrades atomic.Int32
		var rejectedFallbacks atomic.Int32
		var rejectedMu sync.Mutex
		var rejectedRoutes []string
		var webSocketOnly *httptest.Server
		if webSocket {
			target, err := url.Parse(baseURL)
			if err != nil {
				t.Fatal(err)
			}
			reverseProxy := stdhttputil.NewSingleHostReverseProxy(target)
			webSocketOnly = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.Method == http.MethodGet && request.URL.EscapedPath() == legacyCodexResponsesPath && websocket.IsWebSocketUpgrade(request) {
					webSocketUpgrades.Add(1)
					reverseProxy.ServeHTTP(writer, request)
					return
				}
				if request.Method == http.MethodGet && request.URL.EscapedPath() == "/models" {
					http.Error(writer, "release acceptance model catalogue disabled", http.StatusNotFound)
					return
				}
				rejectedFallbacks.Add(1)
				rejectedMu.Lock()
				rejectedRoutes = append(rejectedRoutes, request.Method+" "+request.URL.EscapedPath())
				rejectedMu.Unlock()
				http.Error(writer, "release acceptance WebSocket fallback refused", http.StatusServiceUnavailable)
			}))
			t.Cleanup(webSocketOnly.Close)
			clientBaseURL = webSocketOnly.URL
		}
		appServerIsolation := newCodexTaskAffinityAcceptanceIsolationDirectories(t)
		if err := writeCodexReleaseExecutableClientAuthSnapshot(filepath.Join(appServerIsolation.codexHome, "auth.json"), clientCredential); err != nil {
			t.Fatal(err)
		}
		if err := runCodexAppServerContinuityAcceptance(ctx, clientProof, clientBaseURL, appServerIsolation, webSocket); err != nil {
			t.Fatalf("release executable degraded rescue continuity (websocket=%t): %v; CQ diagnostics: %s", webSocket, err, process.diagnostic())
		}
		if webSocketOnly != nil {
			webSocketOnly.Close()
			if webSocketUpgrades.Load() != 1 || rejectedFallbacks.Load() != 0 {
				rejectedMu.Lock()
				routes := append([]string(nil), rejectedRoutes...)
				rejectedMu.Unlock()
				t.Fatalf("release executable degraded rescue WebSocket wire evidence = upgrades %d, rejected fallbacks %d %q, want 1/0", webSocketUpgrades.Load(), rejectedFallbacks.Load(), routes)
			}
		}
		if err := waitCodexReleaseExecutableRescueReady(ctx, process, baseURL); err != nil {
			t.Fatalf("release executable lost rescue readiness (websocket=%t): %v", webSocket, err)
		}
	}
	afterCQ, err := captureCodexInstalledExecutable(cqProof.path)
	if err != nil || afterCQ != cqProof {
		t.Fatal("CQ release acceptance executable changed during validation")
	}
	if err := process.Stop(); err != nil {
		t.Fatal(err)
	}
	productionAfter, err := captureCodexReleaseSystemProxySnapshot()
	if err != nil || productionAfter != productionBefore {
		t.Fatal("system proxy changed during degraded rescue acceptance")
	}
	productionChecked = true
}

func waitCodexReleaseExecutableDegraded(ctx context.Context, process *codexReleaseExecutableProcess, baseURL string) error {
	return waitCodexReleaseExecutableHealth(ctx, process, baseURL, http.StatusServiceUnavailable, "degraded", false, "")
}

func waitCodexReleaseExecutableRescueReady(ctx context.Context, process *codexReleaseExecutableProcess, baseURL string) error {
	return waitCodexReleaseExecutableHealth(ctx, process, baseURL, http.StatusOK, "ok", true, TrafficModeRescue)
}

func waitCodexReleaseExecutableHealth(
	ctx context.Context,
	process *codexReleaseExecutableProcess,
	baseURL string,
	wantStatusCode int,
	wantStatus string,
	wantReady bool,
	wantMode TrafficMode,
) error {
	waitCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	client := &http.Client{Timeout: 2 * time.Second}
	for {
		select {
		case <-waitCtx.Done():
			return fmt.Errorf("CQ release acceptance health timed out: %s", process.diagnostic())
		case <-process.done:
			return fmt.Errorf("CQ release acceptance exited before expected health: %s", process.diagnostic())
		default:
		}
		request, err := http.NewRequestWithContext(waitCtx, http.MethodGet, baseURL+"/health", nil)
		if err != nil {
			return err
		}
		response, requestErr := client.Do(request)
		if requestErr == nil {
			body, bodyErr := cqhttputil.ReadBody(response.Body)
			closeErr := response.Body.Close()
			var health struct {
				Status          string      `json:"status"`
				SupervisorAlive bool        `json:"supervisor_alive"`
				DataPlaneReady  bool        `json:"data_plane_ready"`
				Mode            TrafficMode `json:"mode"`
			}
			if bodyErr == nil && closeErr == nil && response.StatusCode == wantStatusCode && json.Unmarshal(body, &health) == nil &&
				health.Status == wantStatus && health.SupervisorAlive && health.DataPlaneReady == wantReady && health.Mode == wantMode {
				return nil
			}
		}
		timer := time.NewTimer(200 * time.Millisecond)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			return fmt.Errorf("CQ release acceptance health timed out: %s", process.diagnostic())
		case <-process.done:
			timer.Stop()
			return fmt.Errorf("CQ release acceptance exited before expected health: %s", process.diagnostic())
		case <-timer.C:
		}
	}
}

func enterCodexReleaseExecutableRescue(ctx context.Context, process *codexReleaseExecutableProcess, baseURL string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+RuntimeRescueEnterPath, http.NoBody)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+process.localToken)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return err
	}
	body, readErr := cqhttputil.ReadBody(response.Body)
	closeErr := response.Body.Close()
	if readErr != nil || closeErr != nil {
		return errors.New("read degraded rescue control response")
	}
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("degraded rescue control = %d: %s", response.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func newCodexReleaseExecutableIsolation(t *testing.T, routingCredential, clientCredential codexLiveAcceptanceCredential) codexReleaseExecutableIsolation {
	t.Helper()
	return newCodexReleaseExecutableIsolationWithEgress(t, routingCredential, clientCredential, newCodexLiveAcceptanceEgress(t).candidateProxyURL)
}

func startCodexReleaseExecutableProcess(proof codexInstalledExecutableProof, isolation codexReleaseExecutableIsolation) (*codexReleaseExecutableProcess, error) {
	current, err := captureCodexInstalledExecutable(proof.path)
	if err != nil || current != proof {
		return nil, errors.New("CQ release acceptance executable changed before launch")
	}
	environment := codexAcceptanceBaseEnvironment(isolation.home, isolation.codexHome, isolation.tmp, isolation.cache, isolation.config)
	for index := range environment {
		if environment[index] == "PATH=/usr/bin:/bin:/usr/sbin:/sbin:/opt/homebrew/bin" {
			environment[index] = "PATH=/bin:/usr/sbin:/sbin"
		}
	}
	profile, err := codexReleaseExecutableSandboxProfile(isolation.root)
	if err != nil {
		return nil, err
	}
	command := exec.Command(
		"/usr/bin/sandbox-exec", "-p", profile,
		proof.path, "proxy", "start", "--port", strconv.Itoa(isolation.port),
	)
	command.Env = append(environment,
		"XDG_DATA_HOME="+isolation.data,
		"CLAUDE_CONFIG_DIR="+isolation.claude,
		"NO_PROXY=127.0.0.1,localhost",
		"no_proxy=127.0.0.1,localhost",
	)
	command.Dir = isolation.root
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	diagnostic := &codexReleaseExecutableDiagnosticBuffer{}
	command.Stdout = diagnostic
	command.Stderr = diagnostic
	if err := command.Start(); err != nil {
		return nil, errors.New("start CQ release acceptance executable")
	}
	process := &codexReleaseExecutableProcess{
		command: command, port: isolation.port, localToken: isolation.localToken,
		done: make(chan struct{}), stderr: diagnostic,
	}
	go func() {
		_ = command.Wait()
		close(process.done)
	}()
	return process, nil
}

func codexReleaseExecutableSandboxProfile(root string) (string, error) {
	clean := filepath.Clean(root)
	resolved, err := filepath.EvalSymlinks(clean)
	if err != nil || resolved != clean || !filepath.IsAbs(clean) || clean == string(filepath.Separator) {
		return "", errors.New("CQ release acceptance sandbox root is unsafe")
	}
	return `(version 1) (allow default) (deny file-write*)` +
		` (allow file-write* (literal "/dev/null"))` +
		` (allow file-write* (subpath ` + strconv.Quote(clean) + `))` +
		` (deny process-exec (literal "/usr/bin/security"))`, nil
}

func waitCodexReleaseExecutableNormalReady(ctx context.Context, process *codexReleaseExecutableProcess, baseURL string) error {
	readyCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	ctx = readyCtx
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second}
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("CQ release acceptance normal readiness timed out: %s", process.diagnostic())
		case <-process.done:
			return fmt.Errorf("CQ release acceptance exited before readiness: %s", process.diagnostic())
		default:
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/health", nil)
		if err != nil {
			return err
		}
		response, requestErr := client.Do(request)
		if requestErr == nil {
			body, bodyErr := cqhttputil.ReadBody(response.Body)
			closeErr := response.Body.Close()
			var health struct {
				Status   string `json:"status"`
				Accounts struct {
					Claude int `json:"claude"`
				} `json:"accounts"`
				HTTPRouting      CodexModeStatus `json:"codex_turn_routing"`
				WebSocketRouting CodexModeStatus `json:"codex_ws_turn_routing"`
			}
			if bodyErr == nil && closeErr == nil && response.StatusCode == http.StatusOK && json.Unmarshal(body, &health) == nil &&
				health.Status == "ok" && health.Accounts.Claude == 0 &&
				health.HTTPRouting.Configured == CodexRoutingEnforce && health.HTTPRouting.Effective == CodexRoutingEnforce &&
				health.WebSocketRouting.Configured == CodexRoutingEnforce && health.WebSocketRouting.Effective == CodexRoutingEnforce &&
				strings.Contains(process.diagnostic(), "cq: claude accounts: 0") {
				if err := verifyCodexReleaseExecutableNormalMode(ctx, client, baseURL, process.localToken); err == nil {
					return nil
				}
			}
		}
		timer := time.NewTimer(200 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("CQ release acceptance normal readiness timed out: %s", process.diagnostic())
		case <-process.done:
			timer.Stop()
			return fmt.Errorf("CQ release acceptance exited before readiness: %s", process.diagnostic())
		case <-timer.C:
		}
	}
}

func verifyCodexReleaseExecutableNormalMode(ctx context.Context, client *http.Client, baseURL, localToken string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+RuntimeRescueStatusPath, http.NoBody)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+localToken)
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	body, readErr := cqhttputil.ReadBody(response.Body)
	closeErr := response.Body.Close()
	var status struct {
		Mode TrafficMode `json:"mode"`
	}
	if readErr != nil || closeErr != nil || response.StatusCode != http.StatusOK || json.Unmarshal(body, &status) != nil || status.Mode != TrafficModeNormal {
		return errors.New("CQ release acceptance proxy is not in normal mode")
	}
	return nil
}

func verifyCodexReleaseExecutableListenerOwnership(process *codexReleaseExecutableProcess) error {
	if process == nil || process.command == nil || process.command.Process == nil {
		return errors.New("CQ release acceptance process is unavailable")
	}
	pids, err := codexReleaseListenerPIDs(process.port)
	if err != nil || len(pids) == 0 {
		return errors.New("CQ release acceptance listener ownership is unavailable")
	}
	wantGroup := process.command.Process.Pid
	for _, pid := range pids {
		group, groupErr := syscall.Getpgid(pid)
		if groupErr == nil && group == wantGroup {
			return nil
		}
	}
	return errors.New("CQ release acceptance listener is outside validation process group")
}

func captureCodexReleaseSystemProxySnapshot() (codexReleaseSystemProxySnapshot, error) {
	var snapshot codexReleaseSystemProxySnapshot
	port, err := codexLiveAcceptancePort(os.Getenv(codexLiveEgressPortEnvironment))
	if err != nil {
		return snapshot, err
	}
	pids, err := codexReleaseListenerPIDs(port)
	if err != nil {
		return snapshot, err
	}
	if len(pids) == 0 {
		return snapshot, nil
	}
	values := make([]string, len(pids))
	for index, pid := range pids {
		values[index] = strconv.Itoa(pid)
	}
	snapshot.listenerPIDs = strings.Join(values, ",")
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	defer transport.CloseIdleConnections()
	// The installed proxy may be serving large turns while validation runs.
	// Allow its health response to complete without relaxing snapshot equality.
	client := &http.Client{Transport: transport, Timeout: 15 * time.Second}
	response, err := client.Get("http://127.0.0.1:" + strconv.Itoa(port) + "/health")
	if err != nil {
		return snapshot, errors.New("read system proxy health")
	}
	body, readErr := cqhttputil.ReadBody(response.Body)
	closeErr := response.Body.Close()
	var health struct {
		Status string      `json:"status"`
		Mode   TrafficMode `json:"mode"`
	}
	if readErr != nil || closeErr != nil || json.Unmarshal(body, &health) != nil || health.Status == "" {
		return snapshot, errors.New("decode system proxy health")
	}
	snapshot.statusCode = response.StatusCode
	snapshot.mode = string(health.Mode)
	if snapshot.mode == "" {
		snapshot.mode = string(TrafficModeNormal)
	}
	return snapshot, nil
}

func codexReleaseListenerPIDs(port int) ([]int, error) {
	command := exec.Command("/usr/sbin/lsof", "-nP", "-tiTCP:"+strconv.Itoa(port), "-sTCP:LISTEN")
	output, err := command.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return nil, nil
		}
		return nil, errors.New("inspect CQ listener ownership")
	}
	fields := strings.Fields(string(output))
	pids := make([]int, 0, len(fields))
	for _, field := range fields {
		pid, parseErr := strconv.Atoi(field)
		if parseErr != nil || pid <= 1 {
			return nil, errors.New("decode CQ listener ownership")
		}
		pids = append(pids, pid)
	}
	return pids, nil
}

func (process *codexReleaseExecutableProcess) Stop() error {
	if process == nil {
		return nil
	}
	process.stopOnce.Do(func() {
		pid := process.command.Process.Pid
		if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
			process.stopErr = fmt.Errorf("stop CQ release acceptance process group: %w", err)
		}
		select {
		case <-process.done:
		case <-time.After(5 * time.Second):
			if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				process.stopErr = errors.Join(process.stopErr, fmt.Errorf("kill CQ release acceptance process group: %w", err))
			}
			select {
			case <-process.done:
			case <-time.After(5 * time.Second):
				process.stopErr = errors.Join(process.stopErr, errors.New("CQ release acceptance process group did not exit"))
			}
		}
		if !waitCodexReleaseExecutableProcessGroupGone(pid, 2*time.Second) {
			if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				process.stopErr = errors.Join(process.stopErr, fmt.Errorf("kill remaining CQ release acceptance process group: %w", err))
			}
			if !waitCodexReleaseExecutableProcessGroupGone(pid, 2*time.Second) {
				process.stopErr = errors.Join(process.stopErr, errors.New("CQ release acceptance process group remains alive"))
			}
		}
		address := net.JoinHostPort("127.0.0.1", strconv.Itoa(process.port))
		if connection, err := net.DialTimeout("tcp4", address, 200*time.Millisecond); err == nil {
			_ = connection.Close()
			process.stopErr = errors.Join(process.stopErr, errors.New("CQ release acceptance listener remains reachable"))
		}
	})
	return process.stopErr
}

func waitCodexReleaseExecutableProcessGroupGone(pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		err := syscall.Kill(-pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return true
		}
		if err != nil || time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (process *codexReleaseExecutableProcess) diagnostic() string {
	if process == nil || process.stderr == nil {
		return ""
	}
	return process.stderr.String()
}

func (buffer *codexReleaseExecutableDiagnosticBuffer) Write(value []byte) (int, error) {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	const limit = 32 << 10
	remaining := limit - len(buffer.data)
	if remaining > 0 {
		buffer.data = append(buffer.data, value[:min(len(value), remaining)]...)
	}
	return len(value), nil
}

func (buffer *codexReleaseExecutableDiagnosticBuffer) String() string {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	return sanitiseCodexAcceptanceDiagnostic(string(buffer.data))
}
