package harness

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"
)

// A descendant can retain stdout after the app server exits. Own the pipe
// so Wait can reap the server while the scanner drains the buffered replies.
type nativeAppServerPipes struct {
	command *exec.Cmd
	stdin   io.WriteCloser
	stdout  *os.File
	done    chan struct{}
	err     error
	drain   *time.Timer
	stop    func() bool
}

func startNativeAppServer(ctx context.Context, command *exec.Cmd) (*nativeAppServerPipes, error) {
	stdin, err := command.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, writer, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	defer writer.Close()
	command.Stdout = writer
	command.WaitDelay = time.Second
	if err := command.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, err
	}
	peer := &nativeAppServerPipes{command: command, stdin: stdin, stdout: stdout, done: make(chan struct{})}
	peer.stop = context.AfterFunc(ctx, func() {
		defer func() { _ = recover() }()
		// Let CommandContext stop the peer before Wait closes stdin.
		// Racing it with EOF can make TerminateProcess fail on Windows
		// and discard completed inventory replies at the detail deadline.
		_ = stdout.Close()
	})
	go func() {
		defer close(peer.done)
		defer func() {
			if recover() != nil {
				peer.err = fmt.Errorf("native inventory process wait failed")
				_ = stdout.Close()
			}
		}()
		peer.err = command.Wait()
		// The context already closes both pipes. A second timer due at or
		// after its deadline can win under load and hide the caller's timeout.
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= command.WaitDelay {
			return
		}
		// Normally the scanner sees EOF immediately. Bound only the drain
		// after process exit, never a live request or a cancelled read.
		peer.drain = time.AfterFunc(command.WaitDelay, func() { _ = stdout.Close() })
	}()
	return peer, nil
}

// A forced end to the drain is valid only after every reply arrived and
// the child exited successfully. Missing responses remain protocol errors.
func (peer *nativeAppServerPipes) drained(ctx context.Context, err error, complete bool) bool {
	if ctx.Err() != nil {
		return false
	}
	if err == nil {
		return true
	}
	if !complete || !errors.Is(err, os.ErrClosed) {
		return false
	}
	<-peer.done
	return peer.err == nil
}

func (peer *nativeAppServerPipes) wait() error {
	<-peer.done
	return peer.err
}

func (peer *nativeAppServerPipes) close() {
	peer.stop()
	_ = peer.stdin.Close()
	_ = peer.stdout.Close()
	select {
	case <-peer.done:
	default:
		_ = peer.command.Process.Kill()
		<-peer.done
	}
	if peer.drain != nil {
		peer.drain.Stop()
	}
}
