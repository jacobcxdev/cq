//go:build windows

package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"time"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

const (
	msiDrainRequest = "cq-msi-drain-v1\n"
	msiDrainReady   = "drained\n"
	msiDrainWait    = time.Minute
)

func windowsMSIDrainPipe(pid int) string {
	return fmt.Sprintf(`\\.\pipe\cq-msi-drain-%d`, pid)
}

func listenWindowsMSIDrain(pid int) (net.Listener, error) {
	sid, err := currentWindowsServiceSID()
	if err != nil {
		return nil, err
	}
	return winio.ListenPipe(windowsMSIDrainPipe(pid), &winio.PipeConfig{
		SecurityDescriptor: "O:" + sid + "G:" + sid + "D:P(A;;GA;;;" + sid + ")",
		InputBufferSize:    64,
		OutputBufferSize:   64,
	})
}

// The local pipe grants only a temporary pause, never permission to stop the
// service. The installer retains its existing process and task ownership checks.
func serveWindowsMSIDrain(ctx context.Context, pid int, pause func(context.Context) error, resume func()) {
	listener, err := listenWindowsMSIDrain(pid)
	if err != nil {
		fmt.Fprintf(os.Stderr, "cq: MSI proxy drain listener: %v\n", err)
		return
	}
	defer listener.Close()
	stop := context.AfterFunc(ctx, func() {
		defer func() { _ = recover() }()
		_ = listener.Close()
	})
	defer stop()
	for ctx.Err() == nil {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() == nil {
				fmt.Fprintf(os.Stderr, "cq: MSI proxy drain accept: %v\n", err)
			}
			return
		}
		handleWindowsMSIDrain(ctx, conn, pause, resume)
	}
}

func handleWindowsMSIDrain(ctx context.Context, conn net.Conn, pause func(context.Context) error, resume func()) {
	defer conn.Close()
	pipe, ok := conn.(interface{ Fd() uintptr })
	var pid uint32
	if !ok || windows.GetNamedPipeClientProcessId(windows.Handle(pipe.Fd()), &pid) != nil {
		return
	}
	client, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return
	}
	defer windows.CloseHandle(client)
	if verifyWindowsMSIUserSession(client, pid) != nil || conn.SetReadDeadline(time.Now().Add(3*time.Second)) != nil {
		return
	}
	var request [len(msiDrainRequest)]byte
	if _, err := io.ReadFull(conn, request[:]); err != nil || string(request[:]) != msiDrainRequest {
		return
	}

	// A disconnected installer cancels even an in-progress drain. Allow more
	// time than the helper's request and stop budgets, but never pause forever.
	ctx, cancel := context.WithTimeout(ctx, msiDrainWait+2*windowsProxyStopBudget)
	defer cancel()
	deadline, _ := ctx.Deadline()
	if conn.SetDeadline(deadline) != nil {
		return
	}
	go func() {
		defer func() { _ = recover(); cancel() }()
		var extra [1]byte
		_, _ = conn.Read(extra[:])
	}()
	if err := pause(ctx); err != nil {
		return
	}
	defer resume()
	if _, err := io.WriteString(conn, msiDrainReady); err == nil {
		<-ctx.Done()
	}
}

// The acknowledgement is valid only on the same connection to the verified
// listener PID. Keep that connection open until the stop has completed.
func requestWindowsMSIDrain(ctx context.Context, pid int) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, msiDrainWait)
	defer cancel()
	conn, err := winio.DialPipeContext(ctx, windowsMSIDrainPipe(pid))
	if err != nil {
		return nil, err
	}
	pipe, ok := conn.(interface{ Fd() uintptr })
	var server uint32
	if !ok || windows.GetNamedPipeServerProcessId(windows.Handle(pipe.Fd()), &server) != nil || int(server) != pid {
		_ = conn.Close()
		return nil, errors.New("MSI drain endpoint differs from the verified CQ proxy")
	}
	stop := context.AfterFunc(ctx, func() {
		defer func() { _ = recover() }()
		_ = conn.Close()
	})
	var reply [len(msiDrainReady)]byte
	if _, err = io.WriteString(conn, msiDrainRequest); err == nil {
		_, err = io.ReadFull(conn, reply[:])
	}
	if !stop() || err != nil || string(reply[:]) != msiDrainReady || ctx.Err() != nil {
		_ = conn.Close()
		return nil, errors.Join(errors.New("CQ proxy did not confirm a complete drain"), err, ctx.Err())
	}
	return conn, nil
}

var errLegacyMSIProxyBusy = errors.New("legacy CQ proxy has open connections; finish active turns and close clients before upgrading")

// A predecessor without drain support cannot seal admission. During first
// adoption clients must be quiescent. Refuse to stop a proxy with open sockets,
// including idle WebSockets, even if its last health probe succeeded.
func checkLegacyWindowsMSIIdle(ctx context.Context, listener string, pid int) error {
	addr, err := netip.ParseAddrPort(listener)
	if err != nil || !addr.Addr().Is4() || !addr.Addr().IsLoopback() || addr.Port() == 0 || pid <= 0 {
		return errors.New("invalid legacy CQ listener")
	}
	// The MSI helper's own /health probes share the default transport. Go
	// may keep the connection idle even after closing an unread response.
	http.DefaultClient.CloseIdleConnections()
	if err := inspectLegacyMSISockets(addr, pid); !errors.Is(err, errLegacyMSIProxyBusy) {
		return err
	}
	// Give the predecessor a chance to observe the local FIN.
	if err := waitForServicePoll(ctx, windowsTaskStopInterval); err != nil {
		return err
	}
	return inspectLegacyMSISockets(addr, pid)
}

func inspectLegacyMSISockets(addr netip.AddrPort, pid int) error {
	const (
		tcpTableOwnerPIDAll = 5
		rowSize             = 24 // MIB_TCPROW_OWNER_PID
	)
	getTable := windows.NewLazySystemDLL("iphlpapi.dll").NewProc("GetExtendedTcpTable")
	table := make([]byte, 64<<10)
	size := uint32(len(table))
	result, _, _ := getTable.Call(uintptr(unsafe.Pointer(&table[0])), uintptr(unsafe.Pointer(&size)), 0, windows.AF_INET, tcpTableOwnerPIDAll, 0)
	if result == uintptr(windows.ERROR_INSUFFICIENT_BUFFER) && size > uint32(len(table)) && size <= 4<<20 {
		table = make([]byte, size)
		result, _, _ = getTable.Call(uintptr(unsafe.Pointer(&table[0])), uintptr(unsafe.Pointer(&size)), 0, windows.AF_INET, tcpTableOwnerPIDAll, 0)
	}
	if result != 0 || size < 4 || int(size) > len(table) {
		return errors.New("cannot inspect legacy CQ proxy connections")
	}
	count := int(binary.LittleEndian.Uint32(table[:4]))
	if count > (int(size)-4)/rowSize {
		return errors.New("invalid Windows TCP owner table")
	}
	found := false
	for i := range count {
		row := table[4+i*rowSize:][:rowSize]
		if netip.AddrFrom4([4]byte(row[4:8])) != addr.Addr() || binary.BigEndian.Uint16(row[8:10]) != addr.Port() {
			continue
		}
		switch binary.LittleEndian.Uint32(row[:4]) {
		case 2: // LISTEN
			if found || int(binary.LittleEndian.Uint32(row[20:24])) != pid {
				return errors.New("legacy CQ proxy listener changed during MSI handoff")
			}
			found = true
		case 1, 6, 7, 9, 10, 11, 12: // CLOSED, FIN_WAIT, CLOSING, LAST_ACK, TIME_WAIT, DELETE_TCB
		default:
			return errLegacyMSIProxyBusy
		}
	}
	if !found {
		return errors.New("legacy CQ proxy listener disappeared during MSI handoff")
	}
	return nil
}
