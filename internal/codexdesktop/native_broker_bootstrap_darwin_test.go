package codexdesktop

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

type desktopFixtureReport struct {
	PID          int
	BasePriority int32
}

func init() {
	if len(os.Args) == 3 && os.Args[1] == "--cq-test-desktop-app" {
		runtime.LockOSThread()
		priority, err := desktopFixtureBasePriority()
		if err != nil {
			os.Exit(4)
		}
		report := desktopFixtureReport{PID: os.Getpid(), BasePriority: priority}
		if err := SaveJSON(filepath.Join(os.Args[2], "fixture-app.json"), report); err != nil {
			os.Exit(5)
		}
		time.Sleep(8 * time.Second)
		os.Exit(0)
	}
	if len(os.Args) < 4 || os.Args[1] != "__dots" {
		return
	}
	s := &Settings{RuntimeRoot: filepath.Join(os.Args[3], "runtime"), IntegrationMode: "native"}
	switch os.Args[2] {
	case desktopBrokerBootstrapRole:
		if err := startStagedDesktopBroker(s, os.Args[4:], SpawnHelper); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	case "native-broker":
		if os.Getenv("CQ_TEST_BOOTSTRAP_BROKER") != "fixture" {
			return
		}
		pipe, err := os.Open(os.DevNull)
		if err != nil {
			os.Exit(2)
		}
		app, err := startNativeApp(helperExecutable(s), []string{"--cq-test-desktop-app", s.RuntimeRoot}, os.Environ(), pipe, pipe)
		_ = pipe.Close()
		if err != nil {
			os.Exit(3)
		}
		_, _ = app.Wait()
		os.Exit(0)
	}
}

func desktopFixtureBasePriority() (int32, error) {
	lib, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		return 0, err
	}
	defer purego.Dlclose(lib)
	// Layout of thread_extended_info_data_t from <mach/thread_info.h>.
	type extendedThreadInfo struct {
		UserTime, SystemTime              uint64
		CPUUsage, Policy, RunState, Flags int32
		SleepTime, CurrentPriority        int32
		BasePriority, MaxPriority         int32
		Name                              [64]byte
	}
	var threadSelf func() uint32
	var setQoS func(uint32, int32) int32
	var threadInfo func(uint32, int32, *extendedThreadInfo, *uint32) int32
	purego.RegisterLibFunc(&threadSelf, lib, "mach_thread_self")
	purego.RegisterLibFunc(&setQoS, lib, "pthread_set_qos_class_self_np")
	purego.RegisterLibFunc(&threadInfo, lib, "thread_info")
	const (
		qosClassUserInteractive = 0x21
		threadExtendedInfo      = 5
		threadExtendedInfoCount = 28
	)
	if setQoS(qosClassUserInteractive, 0) != 0 {
		return 0, errors.New("could not request user-interactive thread QoS")
	}
	var info extendedThreadInfo
	count := uint32(threadExtendedInfoCount)
	if threadInfo(threadSelf(), threadExtendedInfo, &info, &count) != 0 || count != threadExtendedInfoCount {
		return 0, errors.New("could not read Mach thread base priority")
	}
	return info.BasePriority, nil
}

func TestDesktopBrokerBootstrapHandsOffPrivateEnvironment(t *testing.T) {
	settings := &Settings{RuntimeRoot: t.TempDir(), IntegrationMode: "native"}
	dir, err := os.MkdirTemp(desktopBootstrapRoot, desktopBootstrapPrefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "launch.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := listener.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	request := desktopBrokerRequest{Args: []string{"argument with spaces<&"}, Env: []string{"FIXTURE=value with spaces<&\xff", "PATH=/usr/bin"}}
	plist := string(desktopBootstrapPlist("dev.cq.fixture", settings, dir))
	if !strings.Contains(plist, "<key>ProcessType</key><string>Interactive</string>") ||
		strings.Contains(plist, request.Env[0]) || strings.Contains(plist, request.Args[0]) {
		t.Fatal("LaunchAgent must be Interactive and omit private request values")
	}
	worker := make(chan error, 1)
	go func() {
		defer func() {
			if recover() != nil {
				worker <- os.ErrInvalid
			}
		}()
		worker <- startStagedDesktopBroker(settings, []string{dir}, func(s *Settings, executable, role string, args, env []string) (*os.Process, error) {
			if s != settings || executable != helperExecutable(s) || role != "native-broker" ||
				!slices.Equal(args, request.Args) || !slices.Equal(env, request.Env) {
				return nil, os.ErrInvalid
			}
			return &os.Process{Pid: 42}, nil
		})
	}()
	conn, err := listener.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	pid, err := exchangeDesktopBrokerRequest(conn, request)
	if err != nil || pid != 42 {
		t.Fatalf("bootstrap did not acknowledge the detached process: pid %d, %v", pid, err)
	}
	if err := <-worker; err != nil {
		t.Fatal(err)
	}
}

func TestDesktopBrokerBootstrapRejectsDirectoryOutsidePrivateTemp(t *testing.T) {
	s := &Settings{RuntimeRoot: t.TempDir(), IntegrationMode: "native"}
	if err := startStagedDesktopBroker(s, []string{s.RuntimeRoot}, nil); err == nil {
		t.Fatal("bootstrap accepted a directory outside its private temp area")
	}
}

func TestDesktopBrokerSurvivesLaunchAgentCleanup(t *testing.T) {
	if os.Getenv("CQ_TEST_GUI_LAUNCHD") != "1" {
		t.Skip("requires an interactive macOS user session")
	}
	root, err := CanonicalPath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &Settings{RuntimeRoot: filepath.Join(root, "runtime"), IntegrationMode: "native"}
	if err := PrivateDirectory(s.RuntimeRoot); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := StageExecutable(executable, s.RuntimeRoot); err != nil {
		t.Fatal(err)
	}
	if err := spawnDesktopBroker(t.Context(), s, nil, []string{"CQ_TEST_BOOTSTRAP_BROKER=fixture"}); err != nil {
		t.Fatal(err)
	}
	receipt := filepath.Join(s.RuntimeRoot, "fixture-app.json")
	deadline := time.Now().Add(3 * time.Second)
	var data []byte
	for {
		data, err = ReadOwned(receipt, s.RuntimeRoot)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrNotExist) || time.Now().After(deadline) {
			t.Fatalf("detached fixture did not start its child: %v", err)
		}
		time.Sleep(25 * time.Millisecond)
	}
	var report desktopFixtureReport
	if err := json.Unmarshal(data, &report); err != nil || report.PID <= 0 {
		t.Fatalf("invalid fixture report: %q", data)
	}
	defer unix.Kill(report.PID, unix.SIGTERM)
	time.Sleep(250 * time.Millisecond)
	role, err := unix.Getpriority(darwinPriorityRole, report.PID)
	if err != nil || role != darwinRoleUINonFocal {
		t.Fatalf("detached app did not survive cleanup with its UI role: role %d, %v", role, err)
	}
	const userInteractiveBasePriority = 46
	if report.BasePriority != userInteractiveBasePriority {
		t.Fatalf("detached app QoS: base priority %d, want user-interactive %d", report.BasePriority, userInteractiveBasePriority)
	}
}
