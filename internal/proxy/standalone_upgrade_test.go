package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"
)

func TestStandaloneUpgradeDrainsExistingStreamAndResumes(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel=%v", cancel), func(t *testing.T) {
			tcp, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
			type control struct {
				pid    int
				pause  func(context.Context) error
				resume func()
			}
			ready := make(chan control, 1)
			release := make(chan struct{})
			finish := sync.OnceFunc(func() { close(release) })
			next := make(chan struct{}, 1)
			s := &Server{Config: &Config{}, ServingAttestor: NewServingAttestor(), RuntimeNormalHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/next" {
					next <- struct{}{}
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "start\n")
				w.(http.Flusher).Flush()
				<-release
				_, _ = io.WriteString(w, "end\n")
			}), WatchUpgrade: func(lifetime context.Context, pid int, pause func(context.Context) error, resume func()) {
				ready <- control{pid, pause, resume}
				<-lifetime.Done()
			}}
			done := make(chan error, 1)
			go func() { done <- s.ServeAdoptedListener(ctx, tcp) }()
			defer func() {
				finish()
				stop()
				if err := <-done; err != nil {
					t.Error(err)
				}
			}()
			var ctl control
			select {
			case ctl = <-ready:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if ctl.pid != os.Getpid() {
				t.Fatal("watcher attached to wrong process")
			}
			client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
			url := "http://" + tcp.Addr().String()
			resp, err := client.Get(url + "/active")
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			pausing, abort := context.WithCancel(ctx)
			defer abort()
			signal := s.runtimeUpgrade.PauseSignal()
			drained := make(chan error, 1)
			go func() { drained <- ctl.pause(pausing) }()
			select {
			case <-signal:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			fresh := make(chan error, 1)
			go func() {
				r, e := client.Get(url + "/next")
				if e == nil {
					r.Body.Close()
				}
				fresh <- e
			}()
			select {
			case <-next:
				t.Fatal("new admission during drain")
			case err := <-drained:
				t.Fatalf("early acknowledgement: %v", err)
			case <-time.After(50 * time.Millisecond):
			}
			if cancel {
				abort()
				if err := <-drained; !errors.Is(err, context.Canceled) {
					t.Fatalf("cancel: %v", err)
				}
			}
			finish()
			if b, err := io.ReadAll(resp.Body); err != nil || string(b) != "start\nend\n" {
				t.Fatalf("stream interrupted: %q %v", b, err)
			}
			if !cancel {
				if err := <-drained; err != nil {
					t.Fatal(err)
				}
				select {
				case <-next:
					t.Fatal("new admission before resume")
				default:
				}
				ctl.resume()
			}
			if err := <-fresh; err != nil {
				t.Fatal(err)
			}
			select {
			case <-next:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}
