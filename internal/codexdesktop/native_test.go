package codexdesktop

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/testutil"
)

func testNativePipe(t *testing.T, handler func(map[string]any) map[string]any) (*nativePipe, func() []map[string]any) {
	t.Helper()
	peerRead, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	read, peerWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	p := newNativePipe(read, write)
	var requests []map[string]any
	var mu sync.Mutex
	done := make(chan struct{})
	go func() {
		defer func() { _ = recover(); peerRead.Close(); peerWrite.Close(); close(done) }()
		reader := bufio.NewReader(peerRead)
		for {
			data, e := reader.ReadBytes(0)
			if e != nil {
				return
			}
			var request map[string]any
			if json.Unmarshal(data[:len(data)-1], &request) != nil {
				return
			}
			mu.Lock()
			requests = append(requests, request)
			mu.Unlock()
			response := handler(request)
			if response == nil {
				continue
			}
			data, _ = json.Marshal(response)
			event := `{"method":"event"}`
			if request["method"] == "Target.setDiscoverTargets" && request["params"].(map[string]any)["discover"] == true {
				// Chromium reports existing pages before acknowledging discovery.
				event = `{"method":"Target.targetCreated","params":{"targetInfo":{"targetId":"a","type":"page","url":"app://-/index.html","attached":false}}}`
			}
			_, _ = peerWrite.Write(append([]byte(event), 0))
			_, _ = peerWrite.Write(data[:3])
			_, _ = peerWrite.Write(append(data[3:], 0))
		}
	}()
	t.Cleanup(func() { write.Close(); read.Close(); <-done; <-p.done })
	return p, func() []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return append([]map[string]any(nil), requests...)
	}
}
func nativeFixtureReply(request map[string]any) map[string]any {
	var result map[string]any
	switch request["method"] {
	case "Target.getTargets":
		result = map[string]any{"targetInfos": []any{map[string]any{"type": "page", "url": "https://foreign.invalid", "targetId": "0"}, map[string]any{"type": "page", "url": "app://-/index.html?restoreLastRoute=true", "targetId": "b"}, map[string]any{"type": "page", "url": "app://-/index.html", "targetId": "a"}}}
	case "Target.attachToTarget":
		result = map[string]any{"sessionId": request["params"].(map[string]any)["targetId"]}
	case "Runtime.evaluate":
		if request["sessionId"] == "a" {
			result = map[string]any{"exceptionDetails": map[string]any{"text": "private failure"}}
		} else {
			result = map[string]any{"result": map[string]any{"value": map[string]any{"installed": true}}}
		}
	default:
		result = map[string]any{}
	}
	return map[string]any{"id": request["id"], "result": result}
}
func TestNativePipeAllWindowsAndSessionDetach(t *testing.T) {
	p, requests := testNativePipe(t, nativeFixtureReply)
	values, err := p.evaluate(context.Background(), "guard()", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(values) != 2 || values[0].(map[string]any)["installed"] != false || values[1].(map[string]any)["installed"] != true {
		t.Fatalf("unexpected values: %#v", values)
	}
	attached, detached := 0, 0
	for _, r := range requests() {
		if r["method"] == "Target.attachToTarget" {
			attached++
			if r["params"].(map[string]any)["flatten"] != true {
				t.Fatal("session not flattened")
			}
		}
		if r["method"] == "Target.detachFromTarget" {
			detached++
		}
	}
	if attached != 2 || detached != 2 {
		t.Fatalf("attach %d detach %d", attached, detached)
	}
}
func TestNativePipeDetachedAfterEvaluationDeadline(t *testing.T) {
	p, requests := testNativePipe(t, func(r map[string]any) map[string]any {
		if r["method"] == "Runtime.evaluate" && r["sessionId"] == "a" {
			return nil
		}
		return nativeFixtureReply(r)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	if _, err := p.evaluateTarget(ctx, "a", "pending()"); err == nil || ctx.Err() != context.DeadlineExceeded {
		t.Fatalf("expected a timed-out evaluation, got %v", err)
	}
	if _, err := p.evaluateTarget(t.Context(), "b", "ready()"); err != nil {
		t.Fatal(err)
	}
	var detached []string
	for _, r := range requests() {
		if r["method"] == "Target.detachFromTarget" {
			detached = append(detached, r["params"].(map[string]any)["sessionId"].(string))
		}
	}
	if strings.Join(detached, ",") != "a,b" {
		t.Fatalf("detached %v, want both sessions in order", detached)
	}
}

func TestNativePipeFailureGenericAndTimeoutPreservesDescriptors(t *testing.T) {
	p, _ := testNativePipe(t, func(r map[string]any) map[string]any {
		return map[string]any{"id": r["id"], "error": map[string]any{"message": "private token"}}
	})
	if _, err := p.call(context.Background(), "bad", nil, ""); err == nil || strings.Contains(err.Error(), "private") {
		t.Fatal("expected generic failure")
	}
	p, _ = testNativePipe(t, func(map[string]any) map[string]any { return nil })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, err := p.call(ctx, "wait", nil, ""); err == nil {
		t.Fatal("expected timeout")
	}
	if _, err := p.write.Stat(); err != nil {
		t.Fatal("timeout closed pipe")
	}
}
func TestNativePipeRejectsForeignTargetsAndLargeCommands(t *testing.T) {
	p, _ := testNativePipe(t, func(r map[string]any) map[string]any {
		return map[string]any{"id": r["id"], "result": map[string]any{"targetInfos": []any{map[string]any{"type": "page", "url": "https://foreign.invalid", "targetId": "x"}}}}
	})
	if _, err := p.evaluate(context.Background(), "one()", true); err == nil {
		t.Fatal("foreign target accepted")
	}
	if _, err := p.call(context.Background(), "large", map[string]any{"large": strings.Repeat("x", nativeMaxRequest)}, ""); err == nil {
		t.Fatal("large command accepted")
	}
}
func TestNativePipeDropsOversizedUnsolicitedFrame(t *testing.T) {
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	p := newNativePipe(r, pw)
	done := make(chan struct{})
	go func() {
		defer func() { _ = recover(); pr.Close(); w.Close(); close(done) }()
		data, _ := bufio.NewReader(pr).ReadBytes(0)
		var request map[string]any
		_ = json.Unmarshal(data[:len(data)-1], &request)
		_, _ = w.Write(append([]byte(strings.Repeat("x", nativeMaxFrame+100)), 0))
		reply, _ := json.Marshal(map[string]any{"id": request["id"], "result": map[string]any{"ready": true}})
		_, _ = w.Write(append(reply, 0))
	}()
	defer func() { pw.Close(); r.Close(); <-done; <-p.done }()
	value, err := p.call(context.Background(), "target", nil, "")
	if err != nil || value["ready"] != true {
		t.Fatalf("lost reply: %v", err)
	}
}
func nativeTestRoot(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		root := testutil.PrivateRoot(t)
		testutil.SetPrivateDir(t, root)
		return root
	}
	// Unix domain socket paths are limited to 103 bytes on macOS.
	root, err := os.MkdirTemp("", "cqd-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	return root
}
func TestNativeBrokerPrivateSocketIdentityAndRejectsWrongPID(t *testing.T) {
	root := nativeTestRoot(t)
	b, err := newNativeBroker(root)
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	b.appPID = 12345
	s := &Settings{RuntimeRoot: root}
	request := func(v map[string]any) (map[string]any, error) {
		t.Helper()
		done := make(chan error, 1)
		go func() {
			defer func() {
				if recover() != nil {
					done <- errors.New("panic")
				}
			}()
			done <- b.once(context.Background())
		}()
		reply, e := nativeRequest(context.Background(), s, v)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		return reply, e
	}
	identity, err := request(map[string]any{"operation": "identity"})
	if err != nil || identity["app_pid"] != float64(12345) {
		t.Fatalf("identity: %v", err)
	}
	if _, err = request(map[string]any{"operation": "evaluate", "app_pid": 12346, "expression": "one()"}); err == nil {
		t.Fatal("wrong pid accepted")
	}
	if _, err = request(map[string]any{"operation": "identity", "extra": true}); err == nil {
		t.Fatal("unexpected fields accepted")
	}
	makeNativeEndpointPublic(t, root)
	if _, err = nativeRequest(context.Background(), s, map[string]any{"operation": "identity"}); err == nil {
		t.Fatal("public socket accepted")
	}
}
func TestNativeBrokerNeverReplacesExistingPath(t *testing.T) {
	root := nativeTestRoot(t)
	path := nativeBrokerTestPath(root)
	if err := os.Symlink(filepath.Join(root, "elsewhere"), path); err != nil {
		t.Fatal(err)
	}
	if _, err := newNativeBroker(root); err == nil {
		t.Fatal("existing symlink accepted")
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatal("existing path removed")
	}
	testutil.SetMode(t, root, 0o755)
	if err := nativeRoot(root); err == nil {
		t.Fatal("public root accepted")
	}
}

func TestNativeBrokerRecoversAbandonedSocket(t *testing.T) {
	root := nativeTestRoot(t)
	abandonedNativeSocket(t, root)
	b, err := newNativeBroker(root)
	if err != nil {
		t.Fatalf("could not recover abandoned socket: %v", err)
	}
	defer b.close()
	checkNativeBrokerIdentity(t, root, b)
}

func checkNativeBrokerIdentity(t *testing.T, root string, b *nativeBroker) {
	t.Helper()
	b.appPID = 12345
	done := make(chan error, 1)
	go func() {
		defer func() {
			if recover() != nil {
				done <- errors.New("broker panic")
			}
		}()
		done <- b.once(context.Background())
	}()
	identity, err := NativeIdentity(context.Background(), &Settings{RuntimeRoot: root})
	if err != nil || identity["app_pid"] != 12345 {
		t.Fatalf("recovered identity %v: %v", identity, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestNativeBrokerRejectsUnsafeAbandonedPaths(t *testing.T) {
	for _, kind := range []string{"file", "directory", "symlink", "public-socket"} {
		t.Run(kind, func(t *testing.T) {
			root := nativeTestRoot(t)
			path := nativeBrokerTestPath(root)
			var err error
			switch kind {
			case "file":
				err = os.WriteFile(path, []byte("keep"), 0o600)
				// A private regular file is a valid Windows lock.
				if err == nil && runtime.GOOS == "windows" {
					testutil.SetMode(t, path, 0o644)
				}
			case "directory":
				err = os.Mkdir(path, 0o700)
			case "symlink":
				err = os.Symlink(filepath.Join(root, "elsewhere"), path)
			case "public-socket":
				abandonedNativeSocket(t, root)
				testutil.SetMode(t, path, 0o666)
			}
			if err != nil {
				t.Fatal(err)
			}
			before, _ := os.Lstat(path)
			if b, err := newNativeBroker(root); err == nil {
				b.close()
				t.Fatal("unsafe path accepted")
			}
			after, err := os.Lstat(path)
			if err != nil || !os.SameFile(before, after) {
				t.Fatal("unsafe existing path changed")
			}
		})
	}
}

func TestNativeBrokerConcurrentRecoveryKeepsOneOwner(t *testing.T) {
	root := nativeTestRoot(t)
	abandonedNativeSocket(t, root)
	const attempts = 12
	start := make(chan struct{})
	results := make(chan *nativeBroker, attempts)
	for range attempts {
		go func() {
			defer func() {
				if recover() != nil {
					results <- nil
				}
			}()
			<-start
			b, _ := newNativeBroker(root)
			results <- b
		}()
	}
	close(start)
	var owners []*nativeBroker
	for range attempts {
		if b := <-results; b != nil {
			owners = append(owners, b)
		}
	}
	defer func() {
		for _, b := range owners {
			b.close()
		}
	}()
	if len(owners) != 1 {
		t.Fatalf("concurrent recovery started %d brokers", len(owners))
	}
}

func TestNativeBrokerCloseReleasesOwnershipOnlyOnce(t *testing.T) {
	root := nativeTestRoot(t)
	first, err := newNativeBroker(root)
	if err != nil {
		t.Fatal(err)
	}
	first.close()
	second, err := newNativeBroker(root)
	if err != nil {
		t.Fatalf("closed broker kept its lock: %v", err)
	}
	defer second.close()
	before, _ := os.Lstat(nativeBrokerTestPath(root))
	first.close()
	after, err := os.Lstat(nativeBrokerTestPath(root))
	if err != nil || !os.SameFile(before, after) {
		t.Fatal("repeated close removed the next broker's endpoint")
	}
	checkNativeBrokerIdentity(t, root, second)
}

func TestNativeDebuggerURLRejectsRemoteOrAmbiguousAuthority(t *testing.T) {
	for _, v := range []string{"ws://evil.test:9999/devtools/page/x", "ws://127.0.0.1:9998/devtools/page/x", "ws://user@127.0.0.1:9999/devtools/page/x", "wss://127.0.0.1:9999/devtools/page/x", "ws://127.0.0.1:9999/devtools/browser/x"} {
		if _, err := debuggerURL(v, 9999); err == nil {
			t.Fatalf("accepted %s", v)
		}
	}
	if _, err := debuggerURL("ws://127.0.0.1:9999/devtools/page/x", 9999); err != nil {
		t.Fatal(err)
	}
}
func TestNativeGateCachesOnlyVerifiedPrincipal(t *testing.T) {
	now := time.Unix(0, 0)
	calls := 0
	loads := 0
	settings := &Settings{SystemAlias: "system", IntegrationMode: "native"}
	g := &NativeGate{settings: settings, now: func() time.Time { return now }, load: func() (Account, error) {
		loads++
		return Account{Alias: "system", AccountID: "account", Token: "stored-token"}, nil
	}, get: func(context.Context, Account, string, http.Header) (map[string]any, error) { calls++; return nil, nil }}
	if err := g.Require(context.Background(), http.Header{}); err == nil || loads != 0 {
		t.Fatal("unauthenticated request read credentials")
	}
	headers := http.Header{"Authorization": {"Bearer wrong-token"}, "Chatgpt-Account-Id": {"account"}}
	if err := g.Require(context.Background(), headers); err == nil {
		t.Fatal("wrong bearer accepted")
	}
	headers.Set("Authorization", "Bearer stored-token")
	if err := g.Require(context.Background(), headers); err != nil {
		t.Fatal(err)
	}
	before := loads
	if err := g.Require(context.Background(), headers); err != nil || loads != before {
		t.Fatal("cache miss")
	}
	now = now.Add(61 * time.Second)
	if err := g.Require(context.Background(), headers); err != nil || loads != before+1 {
		t.Fatal("cache did not expire")
	}
	if calls != 0 {
		t.Fatal("native mode made upstream call")
	}
}
func TestNativeProjectionPreservesIdentitiesAndAggregates(t *testing.T) {
	msg := map[string]any{"account_user_id": "viewer", "id": "message", "reply_to": map[string]any{"message": map[string]any{"account_user_id": "viewer"}}}
	raw := map[string]any{"account_user_id": "viewer", "raw_messages": []any{}}
	value := map[string]any{"items": []any{msg, raw}}
	if count := ProjectNativeResponse(value, map[string]bool{"viewer": true}, false); count != 2 {
		t.Fatalf("count %d", count)
	}
	if msg["id"] != "message" || msg["account_user_id"] != "viewer" || raw["is_self"] != nil {
		t.Fatal("identity or raw aggregate changed")
	}
}

func TestNativeGateIsolatedVerifiesIncomingTokenAndNeverCachesFailure(t *testing.T) {
	settings := &Settings{SystemAlias: "system", IntegrationMode: "isolated", Dots: map[string]Dot{"one": {OwnerAlias: "system", ProfileID: "profile"}}}
	calls := 0
	valid := false
	g := &NativeGate{settings: settings, now: time.Now, load: func() (Account, error) {
		return Account{Alias: "system", AccountID: "account", Token: "stored-token"}, nil
	}, get: func(_ context.Context, a Account, path string, _ http.Header) (map[string]any, error) {
		calls++
		if a.Token != "native-token" || path != "/backend-api/tbo/primary" {
			t.Fatal("verified stored credential instead of native bearer")
		}
		if !valid {
			return map[string]any{}, nil
		}
		return map[string]any{"profile": map[string]any{"id": "profile", "active_root_thread_id": "root"}, "selection": map[string]any{"available": true, "thread_id": "root"}}, nil
	}}
	headers := http.Header{}
	headers.Set("Authorization", "Bearer native-token")
	headers.Set("ChatGPT-Account-Id", "account")
	for range 2 {
		if err := g.Require(context.Background(), headers); err == nil {
			t.Fatal("invalid remote identity accepted")
		}
	}
	if calls != 2 {
		t.Fatal("failed identity cached")
	}
	valid = true
	if err := g.Require(context.Background(), headers); err != nil {
		t.Fatal(err)
	}
	if err := g.Require(context.Background(), headers); err != nil || calls != 3 {
		t.Fatal("verified identity not cached")
	}
}
func TestValidateNativeRegistrationRejectsForeignOrExpandedIdentity(t *testing.T) {
	s := &Settings{SystemAlias: "primary", SecondaryAlias: "secondary"}
	system := Account{Alias: "primary", AccountID: "main", Token: "stored-token"}
	headers := http.Header{}
	headers.Set("Authorization", "Bearer stored-token")
	headers.Set("ChatGPT-Account-Id", "main")
	proof := map[string]any{"owner_alias": "secondary", "registration_accepted": true, "root_thread_id": "root", "environment_id": "existing"}
	body := []byte(`{"displayName":"Mac","installation_id":"5403b4ce-fdb9-4818-afe5-c936b63b7e8d","selected_capability_roots":[]}`)
	if _, err := ValidateNativeRegistration(s, headers, body, system, proof, "root"); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateNativeRegistration(s, headers, body, system, proof, "stale"); err == nil {
		t.Fatal("stale root accepted")
	}
	headers.Set("Authorization", "Bearer wrong")
	if _, err := ValidateNativeRegistration(s, headers, body, system, proof, "root"); err == nil {
		t.Fatal("foreign credential accepted")
	}
	headers.Set("Authorization", "Bearer stored-token")
	for _, bad := range []string{`{"displayName":"Mac","installation_id":"invalid","selected_capability_roots":[]}`, `{"displayName":"Mac","installation_id":"5403b4ce-fdb9-4818-afe5-c936b63b7e8d","selected_capability_roots":[],"newGrant":true}`, `{"displayName":"Mac","installation_id":"5403b4ce-fdb9-4818-afe5-c936b63b7e8d","selected_capability_roots":null}`} {
		if _, err := ValidateNativeRegistration(s, headers, []byte(bad), system, proof, "root"); err == nil {
			t.Fatal("invalid registration body accepted")
		}
	}
}

func TestNativeIPCFramingRejectsOversizedAndMultipleFrames(t *testing.T) {
	for _, data := range []string{"{\"ok\":true}\n{}\n", strings.Repeat("x", 128) + "\n", "not-json\n"} {
		client, server := net.Pipe()
		done := make(chan struct{})
		go func() {
			defer func() { _ = recover(); close(done) }()
			_, _ = client.Write([]byte(data))
			_ = client.Close()
		}()
		_ = server.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := nativeReceive(server, 64); err == nil {
			t.Fatal("invalid IPC frame accepted")
		}
		_ = server.Close()
		<-done
	}
}

func TestNativeBrokerIdentitySupportsExactLegacyBrokerDuringMigration(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &Settings{RuntimeRoot: filepath.Join(root, "runtime")}
	version := filepath.Join(root, "Cellar", "python@3.14", "3.14.8", "Frameworks", "Python.framework", "Versions", "3.14")
	interpreter := filepath.Join(version, "bin", "python3.14")
	framework := filepath.Join(version, "Resources", "Python.app", "Contents", "MacOS", "Python")
	for _, path := range []string{interpreter, framework} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("synthetic Python fixture"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	configured := filepath.Join(s.RuntimeRoot, "venv", "bin", "python")
	if err := os.MkdirAll(filepath.Dir(configured), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(interpreter, configured); err != nil {
		t.Fatal(err)
	}
	for _, executable := range []string{configured, framework} {
		args := []string{executable, "-u", filepath.Join(s.RuntimeRoot, "native_debug.py"), "--cq-dots-runtime=" + s.RuntimeRoot}
		if !nativeBrokerMatches(s, os.Getuid(), args, s.RuntimeRoot) {
			t.Fatalf("configured legacy broker rejected: %s", executable)
		}
		if nativeBrokerMatches(s, os.Getuid()+1, args, s.RuntimeRoot) {
			t.Fatal("foreign uid accepted")
		}
		// Windows process inspection supplies the image and arguments but no cwd.
		if nativeBrokerMatches(s, os.Getuid(), args, root) != (runtime.GOOS == "windows") {
			t.Fatal("unexpected working directory requirement")
		}
		args[2] = filepath.Join(root, "native_debug.py")
		if nativeBrokerMatches(s, os.Getuid(), args, s.RuntimeRoot) {
			t.Fatal("foreign legacy script accepted")
		}
	}
	for _, args := range [][]string{{"/other/Python", "-u", filepath.Join(s.RuntimeRoot, "native_debug.py")}, {framework, "-c", filepath.Join(s.RuntimeRoot, "native_debug.py")}, {framework, "-u"}} {
		if nativeBrokerMatches(s, os.Getuid(), args, s.RuntimeRoot) {
			t.Fatal("unqualified legacy process accepted")
		}
	}
	goArgs := []string{filepath.Join(s.RuntimeRoot, helperFileName("cq-desktop-runtime")), "__dots", "native-broker", filepath.Dir(s.RuntimeRoot)}
	if !nativeBrokerMatches(s, os.Getuid(), goArgs, s.RuntimeRoot) {
		t.Fatal("Go broker rejected")
	}
	goArgs[2] = "probe"
	if nativeBrokerMatches(s, os.Getuid(), goArgs, s.RuntimeRoot) {
		t.Fatal("other helper accepted")
	}
}

const nativeChatWindow = "app://-/index.html?initialRoute=%2Flocal%2F01234567-89ab-cdef-0123-456789abcdef"

func TestNativePipeIncludesChatWindows(t *testing.T) {
	p, requests := testNativePipe(t, func(request map[string]any) map[string]any {
		if request["method"] != "Target.getTargets" {
			return nativeFixtureReply(request)
		}
		return map[string]any{"id": request["id"], "result": map[string]any{"targetInfos": []any{
			map[string]any{"type": "page", "url": "app://-/index.html", "targetId": "main"},
			map[string]any{"type": "page", "url": nativeChatWindow, "targetId": "chat"},
			map[string]any{"type": "page", "url": nativeChatWindow + "&other=1", "targetId": "other"},
			map[string]any{"type": "worker", "url": nativeChatWindow, "targetId": "worker"},
		}}}
	})
	values, err := p.evaluate(t.Context(), "guard()", true)
	if err != nil || len(values) != 2 {
		t.Fatalf("evaluated %d windows, want main and chat: %v", len(values), err)
	}
	var sessions []string
	for _, r := range requests() {
		if r["method"] == "Runtime.evaluate" {
			sessions = append(sessions, r["sessionId"].(string))
		}
	}
	if strings.Join(sessions, ",") != "chat,main" {
		t.Fatalf("unexpected sessions %v", sessions)
	}
}

func TestNativeChatWindowURL(t *testing.T) {
	for _, raw := range []string{
		nativeChatWindow,
		nativeChatWindow + "%3FhostId%3Dremote-control%253Aenv_1234",
		nativeChatWindow + "%3FhostId%3Dlocal%26threadAccess%3Dshared",
		"app://-/index.html?restoreLastRoute=on-focus",
	} {
		if !nativeRendererURL(raw) {
			t.Errorf("rejected chat window %q", raw)
		}
	}
	for _, raw := range []string{
		"app://-/index.html?initialRoute=%2Fsettings",
		"app://-/index.html?initialRoute=%2Flocal%2Fbad-id",
		strings.Replace(nativeChatWindow, "app://-", "app://other", 1),
		strings.ReplaceAll(nativeChatWindow, "%2F", "%252F"),
		nativeChatWindow + "#other",
		nativeChatWindow + "&initialRoute=%2Fother",
		nativeChatWindow + "%2Fextra",
		nativeChatWindow + "%3FhostId%3D",
		nativeChatWindow + "%3FhostId%3Dlocal%26other%3D1",
		nativeChatWindow + "%3FhostId%3Dhttps%253A%252F%252Fother",
	} {
		if nativeRendererURL(raw) {
			t.Errorf("accepted unexpected target %q", raw)
		}
	}
}

func TestNativeRendererURL(t *testing.T) {
	for _, raw := range []string{"app://-/index.html", "app://-/index.html?restoreLastRoute=true", "app://-/index.html?restoreLastRoute=1"} {
		if !nativeRendererURL(raw) {
			t.Errorf("rejected main window %q", raw)
		}
	}
	for _, raw := range []any{nil, []any{}, "https://-/index.html?restoreLastRoute=true", "app://-/index.html.bak", "app://-/index.html?restoreLastRoute=true&other=true", "app://-/index.html?restoreLastRoute=1#other", "app://-/index.html?window=other"} {
		if nativeRendererURL(raw) {
			t.Errorf("accepted unexpected target %v", raw)
		}
	}
}
