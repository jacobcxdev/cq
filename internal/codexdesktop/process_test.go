package codexdesktop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/httputil"
	"github.com/jacobcxdev/cq/internal/testutil"
)

func processSettings(t *testing.T) *Settings {
	t.Helper()
	root := testutil.PrivateRoot(t)
	testutil.SetPrivateDir(t, root)
	return &Settings{RuntimeRoot: root, AppPath: testutil.Abs("/Applications/Original app.app"), IntegrationMode: "native"}
}

type fakeProcess struct {
	uid  int
	args []string
	cwd  string
}

func fakeProcessOperations(rows map[int]fakeProcess) processOperations {
	return processOperations{
		list: func(context.Context) ([]int, error) {
			var pids []int
			for pid := range rows {
				pids = append(pids, pid)
			}
			slices.Sort(pids)
			return pids, nil
		},
		arguments: func(_ context.Context, pid int) (int, []string, error) {
			row, ok := rows[pid]
			if !ok {
				return 0, nil, os.ErrNotExist
			}
			return row.uid, row.args, nil
		},
		cwd: func(_ context.Context, pid int) (string, error) {
			row, ok := rows[pid]
			if !ok {
				return "", os.ErrNotExist
			}
			return row.cwd, nil
		},
		signal: func(pid int) error { delete(rows, pid); return nil },
	}
}

func fixtureAppArgs(marker string) []string {
	args := []string{marker, "--remote-debugging-pipe"}
	if runtime.GOOS == "windows" {
		args = append(args, "--remote-debugging-io-pipes=101,202")
	}
	return args
}

func TestNormalAppIdentityUsesExactOwnedArguments(t *testing.T) {
	s := processSettings(t)
	exe := nativeAppExecutable(s)
	for _, test := range []struct {
		name string
		uid  int
		args []string
		want bool
	}{
		{"ordinary", os.Getuid(), []string{exe}, true},
		{"native routed", os.Getuid(), []string{exe, "--cq-desktop-runtime=" + s.RuntimeRoot, "--remote-debugging-pipe"}, true},
		{"isolated equals", os.Getuid(), []string{exe, "--user-data-dir=/private/test"}, false},
		{"isolated separate", os.Getuid(), []string{exe, "--user-data-dir", "/private/test"}, false},
		{"other user", os.Getuid() + 1, []string{exe}, false},
		{"helper suffix", os.Getuid(), []string{exe + " Helper"}, false},
		{"argument contains app", os.Getuid(), []string{"/bin/echo", exe}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			rows := map[int]fakeProcess{42: {test.uid, test.args, ""}}
			got, err := normalAppRunning(context.Background(), s, fakeProcessOperations(rows))
			if err != nil || got != test.want {
				t.Fatalf("running %v, %v; want %v", got, err, test.want)
			}
		})
	}
}

func TestRuntimeExecutableRejectsSpoofedArguments(t *testing.T) {
	root := t.TempDir()
	executable := filepath.Join(root, helperFileName("cq-desktop-runtime"))
	for _, suffix := range []string{"", " (deleted)"} {
		if !runtimeExecutableMatches([]string{executable}, executable+suffix) {
			t.Fatal("staged executable rejected")
		}
	}
	if runtimeExecutableMatches([]string{executable}, "/usr/bin/python3") {
		t.Fatal("spoofed executable accepted")
	}
}

func TestRuntimeProcessesRequireOwnerRoleRootAndDirectory(t *testing.T) {
	s := processSettings(t)
	exe := filepath.Join(s.RuntimeRoot, helperFileName("cq-desktop-runtime"))
	args := []string{exe, "__dots", "relay", filepath.Dir(s.RuntimeRoot)}
	rows := map[int]fakeProcess{
		42: {os.Getuid(), args, s.RuntimeRoot},
		43: {os.Getuid() + 1, args, s.RuntimeRoot},
		44: {os.Getuid(), []string{exe, "__dots", "relay", "/other"}, s.RuntimeRoot},
		45: {os.Getuid(), args, "/other"},
		46: {os.Getuid(), []string{exe, "__dots", "unknown", filepath.Dir(s.RuntimeRoot)}, s.RuntimeRoot},
		47: {os.Getuid(), []string{exe, "__dots", "desktop-recover", filepath.Dir(s.RuntimeRoot)}, s.RuntimeRoot},
	}
	got, err := runtimeProcesses(context.Background(), s, fakeProcessOperations(rows))
	want := []RuntimeProcess{{42, "relay"}}
	// Windows binds a helper to its image and root argument. Its CWD is unavailable.
	if runtime.GOOS == "windows" {
		want = append(want, RuntimeProcess{45, "relay"})
	}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("processes %#v, %v", got, err)
	}
}

func TestRuntimeProcessesRetainLegacyWorkersWithoutPythonExecution(t *testing.T) {
	s := processSettings(t)
	python := filepath.Join(s.RuntimeRoot, "venv", "bin", "python")
	if err := os.WriteFile(filepath.Join(s.RuntimeRoot, "account_watch.py"), []byte("not executable"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("account_watch.py", filepath.Join(s.RuntimeRoot, "probe.py")); err != nil {
		t.Fatal(err)
	}
	rows := map[int]fakeProcess{
		42: {os.Getuid(), []string{python, "-u", "account_watch.py"}, s.RuntimeRoot},
		43: {os.Getuid(), []string{python, filepath.Join(s.RuntimeRoot, "account_watch.py")}, "/other"},
		44: {os.Getuid(), []string{python, "probe.py"}, s.RuntimeRoot},
		45: {os.Getuid(), []string{"/usr/bin/python3", "account_watch.py"}, s.RuntimeRoot},
	}
	got, err := runtimeProcesses(context.Background(), s, fakeProcessOperations(rows))
	want := []RuntimeProcess{{42, "account-watch"}}
	// The Windows process inventory only enumerates signed-app and CQ helper image names.
	if runtime.GOOS == "windows" {
		want = nil
	}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("processes %#v, %v", got, err)
	}
}

func TestStopRuntimeNeverSignalsWhileNormalAppRuns(t *testing.T) {
	s := processSettings(t)
	rows := map[int]fakeProcess{42: {os.Getuid(), []string{nativeAppExecutable(s)}, ""}, 43: {os.Getuid(), []string{filepath.Join(s.RuntimeRoot, helperFileName("cq-desktop-runtime")), "__dots", "native-broker", filepath.Dir(s.RuntimeRoot)}, s.RuntimeRoot}}
	ops := fakeProcessOperations(rows)
	signals := 0
	ops.signal = func(int) error { signals++; return nil }
	if err := stopRuntime(context.Background(), s, false, ops); err == nil {
		t.Fatal("normal app stop accepted")
	}
	if signals != 0 {
		t.Fatalf("sent %d signals", signals)
	}
}

func TestStopRuntimePreservesWatcherAndNeverEscalates(t *testing.T) {
	s := processSettings(t)
	exe := filepath.Join(s.RuntimeRoot, helperFileName("cq-desktop-runtime"))
	root := filepath.Dir(s.RuntimeRoot)
	rows := map[int]fakeProcess{42: {os.Getuid(), []string{exe, "__dots", "relay", root}, s.RuntimeRoot}, 43: {os.Getuid(), []string{exe, "__dots", "account-watch", root}, s.RuntimeRoot}}
	if err := stopRuntime(context.Background(), s, true, fakeProcessOperations(rows)); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[43].args == nil {
		t.Fatalf("remaining rows %#v", rows)
	}
	ops := fakeProcessOperations(rows)
	signals := 0
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Start the simulated grace period only once a signal has been delivered.
	ops.signal = func(int) error { signals++; time.AfterFunc(20*time.Millisecond, cancel); return nil }
	if err := stopRuntime(ctx, s, false, ops); err == nil {
		t.Fatal("stuck process accepted")
	}
	if signals != 1 {
		t.Fatalf("sent %d signals", signals)
	}
}

func TestStopRuntimeRechecksNewNormalAppBeforeHelperSignal(t *testing.T) {
	s := processSettings(t)
	exe := filepath.Join(s.RuntimeRoot, helperFileName("cq-desktop-runtime"))
	rows := map[int]fakeProcess{43: {os.Getuid(), []string{exe, "__dots", "native-broker", filepath.Dir(s.RuntimeRoot)}, s.RuntimeRoot}}
	ops := fakeProcessOperations(rows)
	list := ops.list
	calls := 0
	ops.list = func(ctx context.Context) ([]int, error) {
		calls++
		if calls == 3 {
			rows[44] = fakeProcess{os.Getuid(), []string{nativeAppExecutable(s)}, ""}
		}
		return list(ctx)
	}
	signals := 0
	ops.signal = func(int) error { signals++; return nil }
	if err := stopRuntime(context.Background(), s, false, ops); err == nil {
		t.Fatal("new app accepted")
	}
	if signals != 0 {
		t.Fatalf("sent %d signals", signals)
	}
}

func TestStageExecutableReusesIdenticalStagedFile(t *testing.T) {
	s := processSettings(t)
	source := filepath.Join(testutil.PrivateRoot(t), helperFileName("cq"))
	if err := os.WriteFile(source, []byte("current executable"), 0o700); err != nil {
		t.Fatal(err)
	}
	path, err := StageExecutable(source, s.RuntimeRoot)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := StageExecutable(source, s.RuntimeRoot); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("identical staged executable was replaced")
	}
}

func TestStageExecutablePreservesPreviouslyOpenedInode(t *testing.T) {
	s := processSettings(t)
	source := filepath.Join(testutil.PrivateRoot(t), helperFileName("cq"))
	if err := os.WriteFile(source, []byte("first executable"), 0o700); err != nil {
		t.Fatal(err)
	}
	path, err := StageExecutable(source, s.RuntimeRoot)
	if err != nil {
		t.Fatal(err)
	}
	old, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if err := os.WriteFile(source, []byte("other executable"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, stageErr := StageExecutable(source, s.RuntimeRoot)
	oldData, readErr := httputil.ReadBody(old)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if runtime.GOOS == "windows" {
		// os.Open holds a Windows handle without FILE_SHARE_DELETE. A staging
		// failure must preserve the existing executable until that handle closes.
		if !errors.Is(stageErr, errReplaceDotsHelper) {
			t.Fatalf("busy destination: %v", stageErr)
		}
		current, err := os.ReadFile(path)
		if err != nil || !slices.Equal(current, oldData) {
			t.Fatalf("busy destination changed: %q, %v", current, err)
		}
		if err := old.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := StageExecutable(source, s.RuntimeRoot); err != nil {
			t.Fatal(err)
		}
	} else if stageErr != nil {
		t.Fatal(stageErr)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(oldData) != "first executable" || string(data) != "other executable" {
		t.Fatalf("old %q, new %q, error %v", oldData, data, err)
	}
	if runtime.GOOS == "windows" {
		if err := privateFixtureFile(t, path); err != nil {
			t.Fatal(err)
		}
	} else if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("staged mode %v, %v", info, err)
	}
}

func TestStageExecutableRejectedUnsafeDestination(t *testing.T) {
	s := processSettings(t)
	source := filepath.Join(testutil.PrivateRoot(t), helperFileName("cq"))
	if err := os.WriteFile(source, []byte("executable"), 0o700); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(s.RuntimeRoot, helperFileName("cq-desktop-runtime"))
	if err := os.Symlink(source, destination); err != nil {
		t.Fatal(err)
	}
	if _, err := StageExecutable(source, s.RuntimeRoot); err == nil {
		t.Fatal("symlink accepted")
	}
	data, _ := os.ReadFile(source)
	if string(data) != "executable" {
		t.Fatal("source modified")
	}
	if err := os.Remove(destination); err != nil {
		t.Fatal(err)
	}
	testutil.SetMode(t, source, 0o666)
	if _, err := StageExecutable(source, s.RuntimeRoot); err == nil {
		t.Fatal("shared-writable source accepted")
	}
}

func TestProcessQueriesPreserveCancellationAndErrors(t *testing.T) {
	s := processSettings(t)
	ops := fakeProcessOperations(nil)
	failure := errors.New("query failed")
	ops.list = func(context.Context) ([]int, error) { return nil, failure }
	if _, err := runtimeProcesses(context.Background(), s, ops); !errors.Is(err, failure) {
		t.Fatalf("error %v", err)
	}
}

func TestDesktopRuntimeUpgradePreservesThePreviousExecutable(t *testing.T) {
	s := processSettings(t)
	legacy := filepath.Join(s.RuntimeRoot, helperFileName("cq-dots-runtime"))
	if err := os.WriteFile(legacy, []byte("previous runtime"), 0o700); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(testutil.PrivateRoot(t), helperFileName("cq"))
	if err := os.WriteFile(source, []byte("desktop runtime"), 0o700); err != nil {
		t.Fatal(err)
	}
	path, err := StageExecutable(source, s.RuntimeRoot)
	if err != nil || path != filepath.Join(s.RuntimeRoot, helperFileName("cq-desktop-runtime")) {
		t.Fatalf("staged %q, %v", path, err)
	}
	for file, want := range map[string]string{legacy: "previous runtime", path: "desktop runtime"} {
		data, err := os.ReadFile(file)
		if err != nil || string(data) != want {
			t.Fatalf("read %s: %q, %v; want %q", filepath.Base(file), data, err, want)
		}
	}
}

func TestDesktopRuntimeUpgradeRecognizesBothProcessIdentities(t *testing.T) {
	s := processSettings(t)
	root := s.RuntimeRoot
	legacy := filepath.Join(root, helperFileName("cq-dots-runtime"))
	current := filepath.Join(root, helperFileName("cq-desktop-runtime"))
	app := nativeAppExecutable(s)
	oldMarker := "--cq-dots-runtime=" + root
	newMarker := "--cq-desktop-runtime=" + root
	if err := SaveJSON(filepath.Join(root, nativeStateName), map[string]int{"app_pid": 42}); err != nil {
		t.Fatal(err)
	}
	rows := map[int]fakeProcess{
		42: {os.Getuid(), append([]string{app}, fixtureAppArgs(oldMarker)...), ""},
		43: {os.Getuid(), []string{legacy, "__dots", "native-broker", filepath.Dir(root)}, root},
		44: {os.Getuid(), []string{current, "__dots", "realtime", filepath.Dir(root)}, root},
		45: {os.Getuid(), []string{filepath.Join(root, "other", filepath.Base(legacy)), "__dots", "native-broker", filepath.Dir(root)}, root},
	}
	for _, marker := range []string{oldMarker, newMarker} {
		rows[42].args[1] = marker
		got, err := runtimeProcesses(context.Background(), s, fakeProcessOperations(rows))
		if want := []RuntimeProcess{{42, "app"}, {43, "native-broker"}, {44, "realtime"}}; err != nil || !slices.Equal(got, want) {
			t.Fatalf("owned processes %#v, %v; want %#v", got, err, want)
		}
	}
	appArgs := append(rows[42].args, oldMarker)
	if role := runtimeRole(s, 42, os.Getuid(), appArgs, "", nil); role != "" {
		t.Fatalf("mixed runtime markers accepted as %q", role)
	}
	if err := stopRuntime(context.Background(), s, false, fakeProcessOperations(rows)); err == nil {
		t.Fatal("upgrade interrupted the running desktop")
	}
	delete(rows, 42)
	if err := stopRuntime(context.Background(), s, false, fakeProcessOperations(rows)); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[45].args == nil {
		t.Fatalf("upgrade stopped unrelated processes or left owned workers: %#v", rows)
	}
	if runtimeExecutableMatches([]string{current}, "/usr/bin/python3") {
		t.Fatal("spoofed desktop executable accepted")
	}
}
