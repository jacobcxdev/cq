package codexdesktop

import (
	"github.com/jacobcxdev/cq/internal/dots"

	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func preparedInstallationFixture(t *testing.T) (InstallOptions, *Settings) {
	t.Helper()
	options, pin := installationFixture(t)
	options.Root = filepath.Join(filepath.Dir(options.Root), "dots 'literal; $unexpanded")
	if err := PrivateDirectory(options.Root); err != nil {
		t.Fatal(err)
	}
	root, err := Provision(options.Root, "native")
	if err != nil {
		t.Fatal(err)
	}
	pin.RuntimeRoot, pin.SystemAuth, pin.CQAccounts = root, options.SystemAuth, options.CQAccounts
	pin.SystemAccountID, pin.SystemAlias, pin.IntegrationMode = "fixture-owner", dots.AccountAlias("fixture-owner"), "native"
	pin.Dots = map[string]Dot{}
	if err := pin.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := SaveJSON(filepath.Join(filepath.Dir(pin.RuntimeRoot), "settings.json"), &pin); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"port": "32123", "realtime-port": "32124"} {
		if err := launchWrite(filepath.Join(pin.RuntimeRoot, name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	options.Root = filepath.Dir(pin.RuntimeRoot)
	return options, &pin
}

func launchFixtureEnvironment(t *testing.T, s *Settings) ([]string, []byte, []byte) {
	t.Helper()
	if runtime.GOOS == "windows" {
		wrapper := WindowsCloudWrapperPath(filepath.Dir(s.RuntimeRoot))
		if _, err := os.Stat(wrapper); os.IsNotExist(err) {
			if err := launchWrite(wrapper, []byte("fixture"), 0o600); err != nil {
				t.Fatal(err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
	}
	certificate := func(name string) []byte {
		public, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), BasicConstraintsValid: true, IsCA: true, KeyUsage: x509.KeyUsageCertSign}
		der, err := x509.CreateCertificate(rand.Reader, template, template, public, private)
		if err != nil {
			t.Fatal(err)
		}
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	}
	public, extra := certificate("configured public roots"), certificate("configured node roots")
	publicPath, extraPath := filepath.Join(filepath.Dir(s.RuntimeRoot), "public.pem"), filepath.Join(filepath.Dir(s.RuntimeRoot), "extra.pem")
	for path, value := range map[string][]byte{publicPath: public, extraPath: extra} {
		if err := os.WriteFile(path, value, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return []string{"CODEX_HOME=" + filepath.Dir(s.SystemAuth), "SSL_CERT_FILE=" + publicPath, "NODE_EXTRA_CA_CERTS=" + extraPath, "OPENAI_BASE_URL=https://wrong.invalid", "OPENAI_BASE_URL=https://duplicate.invalid", "NO_PROXY=internal.example,localhost", "UNCHANGED=value with spaces"}, public, extra
}

func TestPrepareLaunchKeepsMacOSNativeTrust(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS native trust")
	}
	for _, inherited := range []string{"none", "live temporary proxy", "expired temporary proxy", "previous CQ bundle", "custom bundle"} {
		t.Run(inherited, func(t *testing.T) {
			_, s := preparedInstallationFixture(t)
			env, configured, _ := launchFixtureEnvironment(t, s)
			custom := environmentValue(env, "SSL_CERT_FILE")
			env = slices.DeleteFunc(env, func(entry string) bool {
				return matchesEnvironmentKey(entry, "SSL_CERT_FILE")
			})
			wantSSL := ""
			wantConfigured := 1
			switch inherited {
			case "none":
				env = setEnvironment(env, "CODEX_CA_CERTIFICATE", custom)
			case "live temporary proxy":
				t.Setenv("TMPDIR", t.TempDir())
				path := filepath.Join(os.TempDir(), "proxy_cert_123.pem")
				if err := os.WriteFile(path, configured, 0o600); err != nil {
					t.Fatal(err)
				}
				env = setEnvironment(env, "SSL_CERT_FILE", path)
			case "expired temporary proxy":
				t.Setenv("TMPDIR", t.TempDir())
				env = setEnvironment(env, "SSL_CERT_FILE", filepath.Join(os.TempDir(), "proxy_cert_437703350.pem"))
				wantConfigured = 0
			case "previous CQ bundle":
				wantConfigured = 0
				oldBundle := filepath.Join(s.RuntimeRoot, "native-trust.pem")
				if err := os.WriteFile(oldBundle, configured, 0o600); err != nil {
					t.Fatal(err)
				}
				env = setEnvironment(env, "SSL_CERT_FILE", oldBundle)
			case "custom bundle":
				wantSSL = custom
				env = setEnvironment(env, "SSL_CERT_FILE", custom)
			}
			_, env, err := prepareLaunch(s, "http://127.0.0.1:12345", "/stable/cq", env)
			if err != nil {
				t.Fatal(err)
			}
			if got := environmentValue(env, "SSL_CERT_FILE"); got != wantSSL {
				t.Fatalf("SSL_CERT_FILE = %q, want %q", got, wantSSL)
			}
			bundle, err := os.ReadFile(environmentValue(env, "CODEX_CA_CERTIFICATE"))
			if err != nil {
				t.Fatal(err)
			}
			leaf, err := os.ReadFile(filepath.Join(s.RuntimeRoot, "leaf-cert.pem"))
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Count(bundle, leaf) != 1 || bytes.Count(bundle, configured) != wantConfigured {
				t.Fatal("Codex bundle did not preserve the requested trust material")
			}
		})
	}
}

func TestPrepareLaunchTrustBundlesStayedStableAcrossRelaunches(t *testing.T) {
	_, s := preparedInstallationFixture(t)
	env, public, extra := launchFixtureEnvironment(t, s)
	leaf, err := os.ReadFile(filepath.Join(s.RuntimeRoot, "leaf-cert.pem"))
	if err != nil {
		t.Fatal(err)
	}
	first := map[string][]byte{}
	for attempt := 0; attempt < 5; attempt++ {
		_, env, err = prepareLaunch(s, "http://127.0.0.1:12345", "/stable/cq", env)
		if err != nil {
			t.Fatal(err)
		}
		for name, certificates := range map[string][][]byte{"native-trust.pem": {public, extra, leaf}, "native-extra-ca.pem": {extra, leaf}} {
			data, err := os.ReadFile(filepath.Join(s.RuntimeRoot, name))
			if err != nil {
				t.Fatal(err)
			}
			for _, certificate := range certificates {
				if bytes.Count(data, certificate) != 1 {
					t.Fatalf("%s attempt %d lost or duplicated a configured certificate", name, attempt+1)
				}
			}
			if attempt == 0 {
				first[name] = data
			} else if !bytes.Equal(first[name], data) {
				t.Fatalf("%s grew or changed across relaunch: %d -> %d bytes", name, len(first[name]), len(data))
			}
		}
	}
}

func TestPrepareLaunchPreservedNormalProfileTrustAndCQRouting(t *testing.T) {
	_, s := preparedInstallationFixture(t)
	input, public, extra := launchFixtureEnvironment(t, s)
	if runtime.GOOS == "darwin" {
		input = append(input, "CODEX_SPARKLE_ENABLED=false")
	}
	before := slices.Clone(input)
	args, env, err := prepareLaunch(s, "http://127.0.0.1:12345", "/stable/cq link", input)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(before, input) {
		t.Fatal("input environment mutated")
	}
	for key, want := range map[string]string{"CODEX_HOME": filepath.Dir(s.SystemAuth), "OPENAI_BASE_URL": "http://127.0.0.1:12345", "CQ_DOTS_CQ_PATH": "/stable/cq link", "NODE_USE_SYSTEM_CA": "1", "CODEX_API_BASE_URL": "https://chatgpt.com/backend-api", "CODEX_APP_SERVER_CHATGPT_BASE_URL": "https://localhost:32123/backend-api", "NO_PROXY": "internal.example,localhost,127.0.0.1", "UNCHANGED": "value with spaces"} {
		if got := environmentValue(env, key); got != want {
			t.Fatalf("%s = %q, want %q", key, got, want)
		}
		count := 0
		for _, entry := range env {
			if strings.HasPrefix(entry, key+"=") {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("%s appeared %d times", key, count)
		}
	}
	for _, entry := range env {
		if strings.HasPrefix(entry, "CODEX_ELECTRON_USER_DATA_PATH=") || strings.HasPrefix(entry, "CODEX_SPARKLE_ENABLED=") {
			t.Fatalf("normal desktop profile overridden: %q", entry)
		}
	}
	leaf, _ := os.ReadFile(filepath.Join(s.RuntimeRoot, "leaf-cert.pem"))
	block, _ := pem.Decode(leaf)
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	wantArgs := []string{"--cq-desktop-runtime=" + s.RuntimeRoot, "--ignore-certificate-errors-spki-list=" + base64.StdEncoding.EncodeToString(digest[:]), "--proxy-server=http://127.0.0.1:32124", "--proxy-bypass-list=localhost;127.0.0.1"}
	if !slices.Equal(args, wantArgs) {
		t.Fatalf("arguments %#v, want %#v", args, wantArgs)
	}
	for name, want := range map[string][]byte{"native-trust.pem": bytes.Join([][]byte{public, extra, leaf}, nil), "native-extra-ca.pem": bytes.Join([][]byte{extra, leaf}, nil)} {
		path := filepath.Join(s.RuntimeRoot, name)
		got, err := os.ReadFile(path)
		statErr := privateFixtureFile(t, path)
		if err != nil || statErr != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s did not preserve roots privately: %v, %v", name, err, statErr)
		}
	}
	var launch map[string]any
	data, err := ReadOwned(filepath.Join(s.RuntimeRoot, "launch.json"), s.RuntimeRoot)
	if err != nil || json.Unmarshal(data, &launch) != nil || launch["debug_transport"] != "pipe" || launch["debug_port"] != nil || launch["proxy_port"] != float64(32123) || launch["catalogue_revision"] != s.CatalogueRevision() {
		t.Fatalf("launch state %#v, %v", launch, err)
	}
	for _, name := range []string{"user-data", "codex-home", "venv"} {
		if _, err := os.Stat(filepath.Join(s.RuntimeRoot, name)); !os.IsNotExist(err) {
			t.Fatalf("unexpected native profile or Python state %s: %v", name, err)
		}
	}
}

func TestPrepareLaunchPreservedRemoteEnrollmentChallengeOrigin(t *testing.T) {
	_, s := preparedInstallationFixture(t)
	input, _, _ := launchFixtureEnvironment(t, s)
	// A relaunch may inherit the old adapter's loopback origin. It must not
	// change the origin to which the server binds its signed challenge.
	input = append(input, "CODEX_API_BASE_URL=https://localhost:8000/backend-api")
	_, env, err := prepareLaunch(s, "http://127.0.0.1:12345", "/stable/cq", input)
	if err != nil {
		t.Fatal(err)
	}
	base, err := url.Parse(environmentValue(env, "CODEX_API_BASE_URL") + "/")
	if err != nil {
		t.Fatal(err)
	}
	finish := base.ResolveReference(&url.URL{Path: "codex/remote/control/client/refresh/finish"})
	if finish.Scheme+"://"+finish.Host != "https://chatgpt.com" || finish.Path != "/backend-api/codex/remote/control/client/refresh/finish" {
		t.Fatalf("signed enrollment target cannot match desktop request: %s", finish)
	}
}

func TestPrepareLaunchPreservedRemoteHostTransportSelection(t *testing.T) {
	_, s := preparedInstallationFixture(t)
	input, _, _ := launchFixtureEnvironment(t, s)
	input = append(input, "CODEX_APP_SERVER_FORCE_CLI=1")
	_, env, err := prepareLaunch(s, "http://127.0.0.1:12345", "/stable/cq", input)
	if err != nil {
		t.Fatal(err)
	}
	if value := environmentValue(env, "CODEX_APP_SERVER_FORCE_CLI"); value != "" {
		t.Fatalf("remote hosts forced into a second local writer: %q", value)
	}
	want := filepath.Join(s.RuntimeRoot, "cloud-stdio-launch")
	if runtime.GOOS == "windows" {
		root := filepath.Dir(s.RuntimeRoot)
		want = WindowsCloudWrapperPath(root)
		if environmentValue(env, WindowsCloudRootEnv) != root {
			t.Fatal("cloud wrapper lost its private root")
		}
	}
	if value := environmentValue(env, "CODEX_CLI_PATH"); value != want {
		t.Fatalf("local app-server wrapper lost: %q", value)
	}
}

func TestPrepareLaunchRemovedLauncherApplicationIdentity(t *testing.T) {
	_, s := preparedInstallationFixture(t)
	input, _, _ := launchFixtureEnvironment(t, s)
	input = append(input, "__CFBundleIdentifier=dev.jacobcx.cq.chatgpt-launcher", "XPC_SERVICE_NAME=application.dev.jacobcx.cq.chatgpt-launcher.123", "XPC_FLAGS=0x0")
	before := slices.Clone(input)
	_, env, err := prepareLaunch(s, "http://127.0.0.1:12345", "/stable/cq", input)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(before, input) {
		t.Fatal("input environment mutated")
	}
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if slices.Contains([]string{"__CFBundleIdentifier", "XPC_SERVICE_NAME", "XPC_FLAGS"}, key) {
			t.Fatalf("launcher application identity inherited: %s", key)
		}
	}
}

func TestPrepareLaunchCloudHelperPreservedLiteralArgumentsWithoutPython(t *testing.T) {
	_, s := preparedInstallationFixture(t)
	input, _, _ := launchFixtureEnvironment(t, s)
	_, env, err := prepareLaunch(s, "http://127.0.0.1:12345", "/stable/cq", input)
	if err != nil {
		t.Fatal(err)
	}

	arguments := []string{"space value", "'quoted'", "$(touch should-not-exist)", "; literal", ""}
	launcher := environmentValue(env, "CODEX_CLI_PATH")
	if runtime.GOOS == "windows" {
		root := filepath.Dir(s.RuntimeRoot)
		stock, got, child, bridge, err := cloudInvocation(s, slices.Clone(arguments), env)
		if err != nil || launcher != WindowsCloudWrapperPath(root) || environmentValue(env, WindowsCloudRootEnv) != root || stock != filepath.Join(s.AppPath, "app", "resources", "codex.exe") || !slices.Equal(got, arguments) || bridge || environmentValue(child, WindowsCloudRootEnv) != "" {
			t.Fatalf("Windows helper lost literal arguments or leaked its marker: %q, %v", got, err)
		}
		return
	}
	if err := os.WriteFile(helperExecutable(s), []byte("#!/bin/sh\nprintf '%s\\000' \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := exec.Command(launcher, arguments...).Output()
	want := append([]string{"__dots", "cloud-stdio", filepath.Dir(s.RuntimeRoot)}, arguments...)
	if err != nil || !bytes.Equal(data, []byte(strings.Join(want, "\x00")+"\x00")) {
		t.Fatalf("helper arguments %q, %v", data, err)
	}
	script, err := os.ReadFile(launcher)
	if err != nil || bytes.Contains(script, []byte("python")) || !bytes.Contains(script, []byte("__dots cloud-stdio")) {
		t.Fatalf("launcher %q, %v", script, err)
	}
}

func TestPrepareLaunchRejectedNativeProfileOverrides(t *testing.T) {
	for _, variant := range []string{"foreign home", "relative home", "empty home", "profile", "empty profile", "missing proxy"} {
		t.Run(variant, func(t *testing.T) {
			_, s := preparedInstallationFixture(t)
			env, _, _ := launchFixtureEnvironment(t, s)
			baseURL := "http://127.0.0.1:12345"
			switch variant {
			case "foreign home":
				env = setEnvironment(env, "CODEX_HOME", t.TempDir())
			case "relative home":
				env = setEnvironment(env, "CODEX_HOME", "relative")
			case "empty home":
				env = setEnvironment(env, "CODEX_HOME", "")
			case "profile":
				env = append(env, "CODEX_ELECTRON_USER_DATA_PATH="+t.TempDir())
			case "empty profile":
				env = append(env, "CODEX_ELECTRON_USER_DATA_PATH=")
			case "missing proxy":
				baseURL = ""
			}
			if _, _, err := prepareLaunch(s, baseURL, "/stable/cq", env); err == nil {
				t.Fatal("unsafe native launch accepted")
			}
			if _, err := os.Stat(filepath.Join(s.RuntimeRoot, "launch.json")); !os.IsNotExist(err) {
				t.Fatalf("rejected launch wrote state: %v", err)
			}
		})
	}
}

func TestPrepareLaunchRejectedInvalidPortsCertificatesAndTrust(t *testing.T) {
	for _, variant := range []string{"port", "realtime-port", "leaf-cert.pem", "public trust", "node trust"} {
		t.Run(variant, func(t *testing.T) {
			_, s := preparedInstallationFixture(t)
			env, _, _ := launchFixtureEnvironment(t, s)
			path := filepath.Join(s.RuntimeRoot, variant)
			if variant == "public trust" {
				path = environmentValue(env, "SSL_CERT_FILE")
			} else if variant == "node trust" {
				path = environmentValue(env, "NODE_EXTRA_CA_CERTS")
			}
			if err := os.WriteFile(path, []byte("invalid"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, _, err := prepareLaunch(s, "http://127.0.0.1:12345", "/stable/cq", env); err == nil {
				t.Fatal("invalid launch input accepted")
			}
		})
	}
}
