package codexdesktop

import (
	"bytes"
	"context"
	"encoding/gob"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	desktopBootstrapRoot    = "/private/tmp"
	desktopBootstrapPrefix  = "cq-desktop-"
	desktopBootstrapSocket  = "launch.sock"
	desktopBootstrapTimeout = 10 * time.Second
)

type desktopBrokerRequest struct {
	Args []string
	Env  []string
}

func desktopBootstrapPlist(label string, s *Settings, dir string) []byte {
	var plist bytes.Buffer
	plist.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>Label</key><string>`)
	_ = xml.EscapeText(&plist, []byte(label))
	plist.WriteString(`</string><key>ProcessType</key><string>Interactive</string>
<key>RunAtLoad</key><true/><key>ProgramArguments</key><array>`)
	for _, arg := range []string{helperExecutable(s), "__dots", desktopBrokerBootstrapRole, filepath.Dir(s.RuntimeRoot), dir} {
		plist.WriteString("<string>")
		_ = xml.EscapeText(&plist, []byte(arg))
		plist.WriteString("</string>")
	}
	plist.WriteString("</array></dict></plist>\n")
	return plist.Bytes()
}

func spawnDesktopBroker(ctx context.Context, s *Settings, args, env []string) error {
	if s.IntegrationMode != "native" {
		_, err := SpawnHelper(s, helperExecutable(s), "native-broker", args, env)
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// launchd starts the trampoline independently of the caller's inherited
	// QoS cap. It carries no launch data outside this private socket.
	dir, err := os.MkdirTemp(desktopBootstrapRoot, desktopBootstrapPrefix)
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, desktopBootstrapSocket)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		return err
	}
	defer listener.Close()
	label := "dev.jacobcx.cq." + filepath.Base(dir)
	plist := filepath.Join(dir, "bootstrap.plist")
	if err := launchWrite(plist, desktopBootstrapPlist(label, s, dir), 0o600); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Once submitted, finish the bounded hand-off even if the invoking CLI
	// cancels. Removing the one-shot job cannot stop the detached broker.
	launch, cancel := context.WithTimeout(context.WithoutCancel(ctx), desktopBootstrapTimeout)
	defer cancel()
	deadline, _ := launch.Deadline()
	if err := listener.SetDeadline(deadline); err != nil {
		return err
	}
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	defer removeDesktopBootstrap(domain + "/" + label)
	cmd := exec.CommandContext(launch, "/bin/launchctl", "bootstrap", domain, plist)
	cmd.Env = []string{}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("start interactive desktop runtime LaunchAgent: %w", err)
	}
	conn, err := listener.AcceptUnix()
	if err != nil {
		return fmt.Errorf("connect to desktop runtime bootstrap: %w", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	_, err = exchangeDesktopBrokerRequest(conn, desktopBrokerRequest{Args: args, Env: env})
	return err
}

func removeDesktopBootstrap(service string) {
	// Wait in the background so launchctl cannot delay the app startup.
	cmd := exec.Command("/bin/launchctl", "bootout", service)
	cmd.Env = []string{}
	if err := cmd.Start(); err == nil {
		go func() {
			defer func() { _ = recover() }()
			_ = cmd.Wait()
		}()
	}
}

func exchangeDesktopBrokerRequest(conn net.Conn, request desktopBrokerRequest) (int, error) {
	if err := gob.NewEncoder(conn).Encode(request); err != nil {
		return 0, fmt.Errorf("hand off desktop runtime launch: %w", err)
	}
	var pid int
	if err := gob.NewDecoder(io.LimitReader(conn, 1024)).Decode(&pid); err != nil {
		return 0, fmt.Errorf("read desktop runtime launch receipt: %w", err)
	}
	if pid <= 0 {
		return 0, errors.New("desktop runtime bootstrap could not start its broker")
	}
	return pid, nil
}

func startStagedDesktopBroker(s *Settings, args []string, spawn func(*Settings, string, string, []string, []string) (*os.Process, error)) error {
	if s.IntegrationMode != "native" || len(args) != 1 || !cleanAbsolute(args[0]) ||
		filepath.Dir(args[0]) != desktopBootstrapRoot || !strings.HasPrefix(filepath.Base(args[0]), desktopBootstrapPrefix) {
		return errors.New("invalid desktop runtime bootstrap directory")
	}
	if err := privateDirectory(args[0]); err != nil {
		return err
	}
	sock := filepath.Join(args[0], desktopBootstrapSocket)
	info, err := os.Lstat(sock)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 || !owned(info) {
		return errors.New("invalid desktop runtime bootstrap socket")
	}
	conn, err := net.DialTimeout("unix", sock, desktopBootstrapTimeout)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(desktopBootstrapTimeout)); err != nil {
		return err
	}
	var request desktopBrokerRequest
	if err := gob.NewDecoder(io.LimitReader(conn, 1<<20)).Decode(&request); err != nil {
		return errors.New("invalid desktop runtime launch request")
	}
	broker, err := spawn(s, helperExecutable(s), "native-broker", request.Args, request.Env)
	pid := 0
	if err == nil {
		pid = broker.Pid
	}
	return errors.Join(err, gob.NewEncoder(conn).Encode(pid))
}
