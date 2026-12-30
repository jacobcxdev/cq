//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/Microsoft/go-winio"
)

func TestWindowsMSIDrainLease(t *testing.T) {
	for _, scenario := range []string{"ready", "busy", "disconnect", "wrong PID", "bad request"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			pid := os.Getpid()
			if scenario == "wrong PID" {
				pid++
			}
			listener, err := listenWindowsMSIDrain(pid)
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			started := make(chan struct{})
			resumed := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				defer func() {
					if r := recover(); r != nil {
						done <- fmt.Errorf("pipe handler panicked: %v", r)
					}
				}()
				conn, err := listener.Accept()
				if err == nil {
					handleWindowsMSIDrain(ctx, conn, func(ctx context.Context) error {
						close(started)
						switch scenario {
						case "busy":
							return errors.New("active turn")
						case "disconnect":
							<-ctx.Done()
							return ctx.Err()
						}
						return nil
					}, func() { close(resumed) })
				}
				done <- err
			}()

			switch scenario {
			case "disconnect", "bad request":
				conn, err := winio.DialPipeContext(ctx, windowsMSIDrainPipe(pid))
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				request := msiDrainRequest
				if scenario == "bad request" {
					request = "invalid request\n"
				}
				if _, err := io.WriteString(conn, request); err != nil {
					t.Fatal(err)
				}
				if scenario == "disconnect" {
					select {
					case <-started:
					case <-ctx.Done():
						t.Fatal("proxy never began drain")
					}
				}
				conn.Close()
			default:
				conn, err := requestWindowsMSIDrain(ctx, pid)
				if scenario == "ready" {
					if err != nil {
						t.Fatal(err)
					}
					select {
					case <-resumed:
						t.Error("proxy resumed before installer released it")
					default:
					}
					conn.Close()
				} else if err == nil {
					conn.Close()
					t.Fatal("unsafe drain accepted")
				}
			}

			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("proxy did not release the installer connection")
			}
			select {
			case <-started:
				if scenario == "bad request" || scenario == "wrong PID" {
					t.Fatal("unverified request paused the proxy")
				}
			default:
				if scenario != "bad request" && scenario != "wrong PID" {
					t.Fatal("valid request did not reach pause")
				}
			}
			select {
			case <-resumed:
				if scenario != "ready" {
					t.Fatal("resumed without a successful pause")
				}
			default:
				if scenario == "ready" {
					t.Fatal("proxy stayed paused after installer release")
				}
			}
		})
	}
}

func TestWindowsMSILegacyListenerMustBeIdle(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer server.Close()
	addr := server.Listener.Addr().String()
	if err := checkWindowsProxyHTTPHealth(t.Context(), addr); err != nil {
		t.Fatal(err)
	}
	if err := checkLegacyWindowsMSIIdle(t.Context(), addr, os.Getpid()); err != nil {
		t.Fatalf("idle listener: %v", err)
	}
	if err := checkLegacyWindowsMSIIdle(t.Context(), addr, os.Getpid()+1); err == nil {
		t.Fatal("accepted listener belonging to another process")
	}
	client, err := net.DialTimeout("tcp4", addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := checkLegacyWindowsMSIIdle(t.Context(), addr, os.Getpid()); !errors.Is(err, errLegacyMSIProxyBusy) {
		t.Fatalf("busy legacy listener: %v", err)
	}
}
