package codexdesktop

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/jacobcxdev/cq/internal/fsutil"
)

func setEnvironment(env []string, key, value string) []string {
	result := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if !matchesEnvironmentKey(entry, key) {
			result = append(result, entry)
		}
	}
	return append(result, key+"="+value)
}

func environmentValue(env []string, key string) string {
	for _, entry := range env {
		if matchesEnvironmentKey(entry, key) {
			_, value, _ := strings.Cut(entry, "=")
			return value
		}
	}
	return ""
}

func matchesEnvironmentKey(entry, key string) bool {
	name, _, found := strings.Cut(entry, "=")
	return found && (name == key || runtime.GOOS == "windows" && strings.EqualFold(name, key))
}

func launchWrite(path string, data []byte, mode os.FileMode) error {
	if mode == 0o600 {
		fsys, err := dotsFileSystem(path)
		if err != nil {
			return err
		}
		return fsutil.SecureAtomicWrite(fsys, path, data)
	}
	return launcherWrite(path, data, mode)
}

func publicCertificate(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, errors.New("Public certificate bundle unavailable")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 8*1024*1024 {
		return nil, errors.New("Public certificate bundle invalid")
	}
	data, err := io.ReadAll(io.LimitReader(file, 8*1024*1024+1))
	if err != nil || len(data) > 8*1024*1024 {
		return nil, errors.New("Public certificate bundle invalid")
	}
	if block, _ := pem.Decode(data); block == nil {
		return nil, errors.New("Public certificate bundle invalid")
	}
	return data, nil
}

// uniquePEMBundle preserves distinct trust material when a relaunch inherits
// the bundles generated for its previous launch.
func uniquePEMBundle(parts ...[]byte) []byte {
	var bundle []byte
	seen := map[string]bool{}
	for _, part := range parts {
		for {
			block, rest := pem.Decode(part)
			if block == nil {
				break
			}
			encoded := pem.EncodeToMemory(block)
			key := string(encoded)
			if !seen[key] {
				bundle = append(bundle, encoded...)
				seen[key] = true
			}
			part = rest
		}
	}
	return bundle
}

// PrepareLaunch preserves the normal profile and public TLS roots while adding
// account-owned transports. It writes only this installation's private state.
func PrepareLaunch(s *Settings, baseURL, executable string) ([]string, []string, error) {
	return prepareLaunch(s, baseURL, executable, os.Environ())
}
func prepareLaunch(s *Settings, baseURL, executable string, env []string) ([]string, []string, error) {
	if err := ValidateRuntimePaths(s.RuntimeRoot); err != nil {
		return nil, nil, err
	}
	// These describe the Spotlight/Raycast launcher, not the signed desktop app.
	// Let AppKit discover the launched app's own bundle and process identity.
	env = slices.DeleteFunc(slices.Clone(env), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		return key == "__CFBundleIdentifier" || key == "XPC_SERVICE_NAME" || key == "XPC_FLAGS"
	})
	native := s.IntegrationMode == "native"
	if native {
		if baseURL == "" {
			return nil, nil, errors.New("CQ proxy base URL unavailable")
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, nil, err
		}
		normalHome := environmentValue(env, "CODEX_HOME")
		if normalHome == "" {
			normalHome = filepath.Join(home, ".codex")
		}
		resolved, err := CanonicalPath(normalHome)
		expected, e := CanonicalPath(filepath.Dir(s.SystemAuth))
		sameHome := resolved == expected || runtime.GOOS == "windows" && strings.EqualFold(resolved, expected)
		if err != nil || e != nil || !filepath.IsAbs(normalHome) || !sameHome {
			return nil, nil, errors.New("Native Dots launch requires the configured normal CODEX_HOME")
		}
		for _, entry := range env {
			if matchesEnvironmentKey(entry, "CODEX_ELECTRON_USER_DATA_PATH") {
				return nil, nil, errors.New("Native Dots launch requires the normal desktop profile")
			}
			_, value, _ := strings.Cut(entry, "=")
			if matchesEnvironmentKey(entry, "CODEX_HOME") && value == "" {
				return nil, nil, errors.New("Native Dots launch requires the configured normal CODEX_HOME")
			}
		}
		if runtime.GOOS == "windows" && environmentValue(env, "CODEX_HOME") != "" {
			env = setEnvironment(env, "CODEX_HOME", normalHome)
		}
		if runtime.GOOS == "darwin" {
			// An isolated launch can leave this override in the parent
			// environment. On macOS it also hides the native update menu.
			env = slices.DeleteFunc(env, func(entry string) bool {
				return entry == "CODEX_SPARKLE_ENABLED=false"
			})
		}
	}
	portData, err := ReadOwned(filepath.Join(s.RuntimeRoot, "port"), s.RuntimeRoot)
	if err != nil {
		return nil, nil, err
	}
	port, err := strconv.Atoi(strings.TrimSpace(string(portData)))
	if err != nil || port < 1 || port > 65535 {
		return nil, nil, errors.New("Dot proxy port invalid")
	}
	realtimeData, err := ReadOwned(filepath.Join(s.RuntimeRoot, "realtime-port"), s.RuntimeRoot)
	if err != nil {
		return nil, nil, err
	}
	realtime, err := strconv.Atoi(strings.TrimSpace(string(realtimeData)))
	if err != nil || realtime < 1 || realtime > 65535 {
		return nil, nil, errors.New("Dot realtime port invalid")
	}
	certificate, err := ReadOwned(filepath.Join(s.RuntimeRoot, "leaf-cert.pem"), s.RuntimeRoot)
	if err != nil {
		return nil, nil, err
	}
	block, _ := pem.Decode(certificate)
	if block == nil {
		return nil, nil, errors.New("Dot certificate invalid")
	}
	parsed, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, nil, errors.New("Dot certificate invalid")
	}
	digest := sha256.Sum256(parsed.RawSubjectPublicKeyInfo)
	spki := base64.StdEncoding.EncodeToString(digest[:])
	args := []string{}
	var debug any
	if native {
		args = append(args, desktopRuntimeMarker+s.RuntimeRoot)
	} else {
		listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(s.DebugPort)))
		if err != nil {
			return nil, nil, err
		}
		debugPort := listener.Addr().(*net.TCPAddr).Port
		_ = listener.Close()
		debug = debugPort
		args = append(args, "--user-data-dir="+filepath.Join(s.RuntimeRoot, "user-data"), "--remote-debugging-port="+strconv.Itoa(debugPort), "--remote-debugging-address=127.0.0.1")
		env = setEnvironment(env, "CODEX_HOME", filepath.Join(s.RuntimeRoot, "codex-home"))
		env = setEnvironment(env, "CODEX_ELECTRON_USER_DATA_PATH", filepath.Join(s.RuntimeRoot, "user-data"))
		env = setEnvironment(env, "CODEX_SPARKLE_ENABLED", "false")
	}
	transport := "tcp"
	if native {
		transport = "pipe"
	}
	if err = SaveJSON(filepath.Join(s.RuntimeRoot, "launch.json"), map[string]any{"debug_transport": transport, "debug_port": debug, "proxy_port": port, "catalogue_revision": s.CatalogueRevision(), "asar_sha256": s.ASARSHA256}); err != nil {
		return nil, nil, err
	}
	args = append(args, "--ignore-certificate-errors-spki-list="+spki, "--proxy-server=http://127.0.0.1:"+strconv.Itoa(realtime), "--proxy-bypass-list=localhost;127.0.0.1")
	if native {
		env = desktopSkydiveEnvironment(s, env, realtime)
	}
	env = setEnvironment(env, "CQ_DOTS_CONFIG", filepath.Join(filepath.Dir(s.RuntimeRoot), "settings.json"))
	env = setEnvironment(env, "CQ_DOTS_CQ_PATH", executable)
	env = setEnvironment(env, "OPENAI_BASE_URL", baseURL)
	// Desktop binds Remote enrollment signatures to its configured API origin.
	// Keep the public identity; the existing CONNECT proxy routes its encrypted
	// traffic to the private Probe without changing that origin.
	apiBaseURL := "https://localhost:" + strconv.Itoa(port) + "/backend-api"
	if native {
		apiBaseURL = "https://chatgpt.com/backend-api"
	}
	env = setEnvironment(env, "CODEX_API_BASE_URL", apiBaseURL)
	env = setEnvironment(env, "CODEX_APP_SERVER_CHATGPT_BASE_URL", "https://localhost:"+strconv.Itoa(port)+"/backend-api")
	trustPath := filepath.Join(s.RuntimeRoot, "native-trust.pem")
	caVariable := "SSL_CERT_FILE"
	if runtime.GOOS == "windows" || native && runtime.GOOS == "darwin" {
		// An injected SSL_CERT_FILE replaces native root discovery and loses
		// certificates the user approved in macOS Keychain.
		caVariable = "CODEX_CA_CERTIFICATE"
	}
	temporaryBundle := false
	if native && runtime.GOOS == "darwin" {
		// A relaunch can inherit the old launcher's generated override.
		env = slices.DeleteFunc(env, func(entry string) bool {
			path, ok := strings.CutPrefix(entry, "SSL_CERT_FILE=")
			if !ok || path == "" {
				return false
			}
			if path == trustPath {
				return true
			}
			// A parent proxy can delete its temporary bundle before relaunch.
			// Preserve live bundles and fail closed on missing custom paths.
			name := filepath.Base(path)
			if filepath.Dir(path) != filepath.Clean(os.TempDir()) || !strings.HasPrefix(name, "proxy_cert_") || !strings.HasSuffix(name, ".pem") {
				return false
			}
			if _, err := strconv.ParseUint(name[len("proxy_cert_"):len(name)-len(".pem")], 10, 64); err != nil {
				return false
			}
			_, err := os.Lstat(path)
			temporaryBundle = err == nil
			return errors.Is(err, os.ErrNotExist)
		})
	}
	public, err := launchPublicTrust(env, caVariable)
	if err != nil {
		return nil, nil, err
	}
	var extra []byte
	if extraPath := environmentValue(env, "NODE_EXTRA_CA_CERTS"); extraPath != "" {
		extra, err = publicCertificate(extraPath)
		if err != nil {
			return nil, nil, err
		}
	}
	trust := uniquePEMBundle(public, extra, certificate)
	additional := uniquePEMBundle(extra, certificate)
	if err = launchWrite(trustPath, trust, 0o600); err != nil {
		return nil, nil, err
	}
	if err = launchWrite(filepath.Join(s.RuntimeRoot, "native-extra-ca.pem"), additional, 0o600); err != nil {
		return nil, nil, err
	}
	if temporaryBundle {
		// The validated CA now lives in native-trust.pem. Do not pass
		// the short-lived path to helpers or the next app update.
		env = slices.DeleteFunc(env, func(entry string) bool { return matchesEnvironmentKey(entry, "SSL_CERT_FILE") })
	}
	env = setEnvironment(env, caVariable, trustPath)
	env = setEnvironment(env, "NODE_EXTRA_CA_CERTS", filepath.Join(s.RuntimeRoot, "native-extra-ca.pem"))
	if native {
		// Electron's Node WebSockets use the platform's configured roots.
		env = setEnvironment(env, "NODE_USE_SYSTEM_CA", "1")
	}
	bypass, seen := []string{}, map[string]bool{}
	for _, host := range append(strings.Split(environmentValue(env, "NO_PROXY"), ","), "localhost", "127.0.0.1") {
		if host != "" && !seen[host] {
			bypass = append(bypass, host)
			seen[host] = true
		}
	}
	env = setEnvironment(env, "NO_PROXY", strings.Join(bypass, ","))
	launcher, env, err := prepareCloudLauncher(s, env)
	if err != nil {
		return nil, nil, err
	}
	// CODEX_CLI_PATH selects our local wrapper without forcing remote hosts to
	// spawn another local app-server against the same thread store.
	env = slices.DeleteFunc(env, func(entry string) bool {
		return matchesEnvironmentKey(entry, "CODEX_APP_SERVER_FORCE_CLI")
	})
	env = setEnvironment(env, "CODEX_CLI_PATH", launcher)
	return args, env, nil
}

func launchPublicTrust(env []string, caVariable string) ([]byte, error) {
	path := environmentValue(env, caVariable)
	if path == "" && caVariable != "SSL_CERT_FILE" {
		path = environmentValue(env, "SSL_CERT_FILE")
	}
	if path == "" {
		// The Codex-specific bundle supplements the platform's native roots.
		if caVariable == "CODEX_CA_CERTIFICATE" {
			return nil, nil
		}
		path = "/etc/ssl/cert.pem"
	}
	return publicCertificate(path)
}

func prepareCloudLauncher(s *Settings, env []string) (string, []string, error) {
	if runtime.GOOS == "windows" {
		root := filepath.Dir(s.RuntimeRoot)
		launcher := WindowsCloudWrapperPath(root)
		if err := windowsValidatePrivateFile(launcher); err != nil {
			return "", nil, errors.New("Windows Dots cloud helper unavailable or redirected")
		}
		return launcher, setEnvironment(env, WindowsCloudRootEnv, root), nil
	}
	script := "#!/bin/sh\nexec " + shellQuote(helperExecutable(s)) + " __dots cloud-stdio " + shellQuote(filepath.Dir(s.RuntimeRoot)) + " \"$@\"\n"
	launcher := filepath.Join(s.RuntimeRoot, "cloud-stdio-launch")
	return launcher, env, launchWrite(launcher, []byte(script), 0o700)
}

const WindowsCloudRootEnv = "CQ_DOTS_WINDOWS_CLOUD_ROOT"

// WindowsCloudWrapperPath binds the Desktop CLI redirection to the installed
// private runtime helper. The ordinary CQ executable never consumes the marker.
func WindowsCloudWrapperPath(root string) string {
	return filepath.Join(root, "runtime", desktopRuntimeName+".exe")
}
