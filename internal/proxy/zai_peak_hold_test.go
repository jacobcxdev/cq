package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
	zaiprov "github.com/jacobcxdev/cq/internal/provider/zai"
	"github.com/jacobcxdev/cq/internal/provider/zai/zcode"
	"github.com/jacobcxdev/cq/internal/quota"
)

func TestZAIPeakHoldHTTP(t *testing.T) {
	const body = `{"model":"glm-5.3-flash","stream":true,"input":"Continue the fixture"}`
	for _, tc := range []struct {
		name   string
		hold   bool
		cancel bool
	}{
		{"deferred until off-peak with fresh account and quota", true, false},
		{"caller cancelled", true, true},
		{"disabled", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				until := time.Now().Add(3 * time.Hour)
				var dispatched atomic.Int32
				server := &Server{
					Config: &Config{ZAIHoldDuringPeak: tc.hold}, Catalog: zaiTestCatalog(),
					zaiPeakAt: func(now time.Time) (bool, time.Time) { return now.Before(until), until },
					ZAIAccounts: func() ([]zaiprov.Account, error) {
						accounts := []zaiprov.Account{{ID: "a", APIKey: "first"}, {ID: "b", APIKey: "old-key"}}
						if !time.Now().Before(until) {
							accounts[1].APIKey = "renewed-key"
						}
						return accounts, nil
					},
					ZAIQuota: func() []quota.Result {
						if time.Now().Before(until) {
							return nil
						}
						return []quota.Result{{AccountID: "a", Status: quota.StatusOK, Windows: map[quota.WindowName]quota.Window{
							quota.Window7Day: {RemainingPct: 0, ResetAtUnix: until.Add(time.Hour).Unix()},
						}}}
					},
					ZAITransport: codexTransportRoundTripFunc(func(r *http.Request) (*http.Response, error) {
						dispatched.Add(1)
						if tc.hold && time.Now().Before(until) {
							t.Error("peak request dispatched early")
						}
						wantKey := "Bearer first"
						if tc.hold {
							wantKey = "Bearer renewed-key"
						}
						if got := r.Header.Get("Authorization"); got != wantKey {
							t.Errorf("upstream credential = %q, want %q", got, wantKey)
						}
						w := httptest.NewRecorder()
						writeZAITestSSE(w, "off-peak", nil)
						return w.Result(), nil
					}),
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/responses", strings.NewReader(body))
				response := httptest.NewRecorder()
				finished := make(chan struct{})
				go func() {
					defer close(finished)
					server.handleLegacyCodexResponsesRoute(response, request)
				}()
				synctest.Wait()

				if tc.cancel {
					cancel()
					<-finished
					if dispatched.Load() != 0 {
						t.Fatal("cancelled request dispatched upstream")
					}
					return
				}
				<-finished
				if dispatched.Load() != 1 || response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "off-peak") {
					t.Fatalf("dispatches=%d HTTP=%d body=%q", dispatched.Load(), response.Code, response.Body)
				}
			})
		})
	}
}

func TestZAIPeakHoldWebSocket(t *testing.T) {
	t.Run("off peak", func(t *testing.T) { testZAIPeakHoldWebSocket(t, false) })
	t.Run("disable current while waiting", func(t *testing.T) { testZAIPeakHoldWebSocket(t, true) })
}

func testZAIPeakHoldWebSocket(t *testing.T, pause bool) {
	end := time.Now().Add(time.Hour)
	hold := NewZAIPeakHold(&Config{ZAIHoldDuringPeak: true})
	started := make(chan struct{})
	var release atomic.Bool
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		writeZAITestSSE(w, "off-peak", nil)
	}))
	defer upstream.Close()
	server := &Server{
		Config: &Config{ZAIHoldDuringPeak: true, ClaudeUpstream: upstream.URL}, Catalog: zaiTestCatalog(),
		ZAIPeakHold: hold,
		ZAIAPIKey:   func() (string, error) { return "test-key", nil }, ZAIUpstream: upstream.URL,
		zaiPeakAt: func(now time.Time) (bool, time.Time) {
			select {
			case <-started:
			default:
				close(started)
			}
			if pause {
				return true, end
			}
			return !release.Load(), now.Add(100 * time.Millisecond)
		},
	}
	c := openZAITestWebSocket(t, server, nil)
	if err := c.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"glm-5.3-flash","input":"Continue the fixture"}`)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("request did not enter the peak hold")
	}
	if calls.Load() != 0 {
		t.Fatal("peak WebSocket request dispatched early")
	}
	// A held request remains a connected WebSocket and accepts control frames.
	c.SetPongHandler(func(data string) error {
		if data != "peak-hold" || calls.Load() != 0 {
			t.Error("unexpected pong or early upstream dispatch")
		}
		if pause {
			hold.Update(&Config{ZAIHoldDuringPeak: true, ZAIPeakHoldSkipUntil: end.Unix()})
		} else {
			release.Store(true)
		}
		return nil
	})
	if err := c.WriteControl(websocket.PingMessage, []byte("peak-hold"), time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if got := readZAITestCompletion(t, c); got.Response.ID != "off-peak" || calls.Load() != 1 {
		t.Fatalf("unexpected completion %s, calls=%d", got.Response.ID, calls.Load())
	}
}

func TestZAIPeakHoldKeepsWebSocketAliveUntilCancelled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		until := time.Now().Add(4 * time.Hour)
		s := &Server{
			Config:    &Config{ZAIHoldDuringPeak: true},
			zaiPeakAt: func(now time.Time) (bool, time.Time) { return now.Before(until), until },
		}
		ctx, cancel := context.WithCancel(t.Context())
		pinged := false
		ctx = context.WithValue(ctx, zaiPeakHoldPingKey{}, func() error {
			pinged = true
			cancel()
			return nil
		})
		if held, err := s.waitForZAIOffPeak(ctx); !held || err != context.Canceled || !pinged || !time.Now().Before(until) {
			t.Fatalf("held=%t err=%v pinged=%t now=%v", held, err, pinged, time.Now())
		}
	})
}

func TestZAIPeakHoldDefersPaidFallbackAcrossBoundary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var offPeak time.Time
		attempts := 0
		accounts := []zaiprov.Account{{ID: "one", APIKey: "first"}, {ID: "two", APIKey: "removed"}, {ID: "three", APIKey: "depleted"}, {ID: "four", APIKey: "old"}}
		server := &Server{
			Config: &Config{ZAIHoldDuringPeak: true},
			zaiPeakAt: func(now time.Time) (bool, time.Time) {
				return now.Before(offPeak), offPeak
			},
			ZAIAccounts: func() ([]zaiprov.Account, error) {
				return []zaiprov.Account{{ID: "one", APIKey: "first"}, {ID: "three", APIKey: "depleted"}, {ID: "four", APIKey: "renewed"}}, nil
			},
			ZAIQuota: func() []quota.Result {
				if offPeak.IsZero() {
					return nil
				}
				return []quota.Result{{AccountID: "three", Status: quota.StatusOK, Windows: map[quota.WindowName]quota.Window{
					quota.Window7Day: {RemainingPct: 0, ResetAtUnix: offPeak.Add(time.Hour).Unix()},
				}}}
			},
			ZAITransport: codexTransportRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				attempts++
				if attempts == 1 {
					offPeak = time.Now().Add(time.Hour)
					return &http.Response{StatusCode: http.StatusTooManyRequests, Body: http.NoBody}, nil
				}
				if time.Now().Before(offPeak) {
					t.Error("paid fallback dispatched during peak")
				}
				if got := r.Header.Get("Authorization"); got != "Bearer renewed" {
					t.Errorf("fallback used %q, want the renewed credential for the remaining eligible account", got)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			}),
		}
		body := []byte(`{"model":"glm-5.3-flash","input":"Continue"}`)
		response, err := server.doZAIRequest(t.Context(), "https://zai.test/responses", http.Header{}, body, body, false, accounts)
		if err != nil || response == nil || response.StatusCode != http.StatusOK || attempts != 2 {
			t.Fatalf("attempts=%d, response=%v, error=%v", attempts, response, err)
		}
		response.Body.Close()
	})
}

func TestZAIPeakHoldDefersPaidContextOverflowRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const signingFixture = `{"code":200,"data":{"privateCipher":"AAECAwQFBgcICQoL1gnsLrlYxd5MjOmaq8dWfVv9tDIkLsDx9F1ECw3j4N68H5WZFZ6p4JyM3/UEoWXFjTxZTjjjBwqM2jwcS7vHrA7wco7WjGGLnE0TSt1Peko="}}`
		accounts := []zaiprov.Account{{ID: "one", APIKey: "fixture-id.fixture-secret", Transport: "zcode"}}
		var offPeak time.Time
		attempts := 0
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/client") {
				return makeResponse(http.StatusOK, signingFixture), nil
			}
			attempts++
			if attempts == 1 {
				offPeak = time.Now().Add(time.Hour)
				return makeResponse(http.StatusBadRequest, `{"error":{"code":"1261"}}`), nil
			}
			if time.Now().Before(offPeak) {
				t.Error("paid context overflow retry dispatched during peak")
			}
			if r.ContentLength >= 4<<20 {
				t.Error("context overflow retry did not remove the oversized history")
			}
			response := makeResponse(http.StatusOK, `{"id":"answer","type":"message","role":"assistant","model":"glm-5.3-flash","content":[{"type":"text","text":"continued"}],"stop_reason":"end_turn","usage":{"input_tokens":8,"output_tokens":1}}`)
			response.Header.Set("Content-Type", "application/json")
			return response, nil
		})}
		server := &Server{
			Config:      &Config{ZAIHoldDuringPeak: true},
			zaiPeakAt:   func(now time.Time) (bool, time.Time) { return now.Before(offPeak), offPeak },
			ZAIAccounts: func() ([]zaiprov.Account, error) { return accounts, nil },
			ZAIGateway:  &zcode.Gateway{Version: zcode.ClientVersion, HTTP: client, Signer: &zcode.Signer{Version: zcode.ClientVersion, HTTP: client}},
		}
		body := []byte(`{"model":"glm-5.3-flash","input":[{"role":"user","content":"` + strings.Repeat("x", 5<<20) + `"},{"role":"user","content":"continue"}]}`)
		response, err := server.doZAIRequest(t.Context(), "https://zai.test/responses", http.Header{}, body, body, false, accounts)
		if err != nil || response == nil || response.StatusCode != http.StatusOK || attempts != 2 {
			t.Fatalf("attempts=%d, response=%v, error=%v", attempts, response, err)
		}
		response.Body.Close()
	})
}

func TestZAIPeakHoldReloadWakesAllHTTPRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// synctest starts on Saturday 2000-01-01 UTC.
		time.Sleep(2*24*time.Hour + 7*time.Hour)
		now := time.Now()
		peak, end := zaiprov.CodingPeakAt(now)
		if !peak {
			t.Fatal("test needs an active peak")
		}
		cfg := &Config{ZAIHoldDuringPeak: true}
		hold := NewZAIPeakHold(cfg)
		var calls atomic.Int32
		s := &Server{
			Config: cfg, ZAIPeakHold: hold, Catalog: zaiTestCatalog(),
			ZAIAccounts: func() ([]zaiprov.Account, error) { return []zaiprov.Account{{ID: "one", APIKey: "renewed"}}, nil },
			ZAITransport: codexTransportRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Header.Get("Authorization") != "Bearer renewed" {
					t.Error("used stale credential")
				}
				calls.Add(1)
				return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
			}),
		}
		body := []byte(`{"model":"glm-5.3-flash","input":"synthetic"}`)
		const requests = 5
		done := make(chan error, requests)
		for range requests {
			go func() {
				response, err := s.doZAIRequest(t.Context(), "https://zai.test/responses", http.Header{}, body, body, false, []zaiprov.Account{{ID: "one", APIKey: "old"}})
				if response != nil {
					response.Body.Close()
				}
				done <- err
			}()
		}
		synctest.Wait()
		hold.Update(cfg)
		synctest.Wait()
		if calls.Load() != 0 || len(done) != 0 {
			t.Fatal("unchanged policy released requests")
		}
		paused := &Config{ZAIHoldDuringPeak: true, ZAIPeakHoldSkipUntil: end.Unix()}
		hold.Update(paused)
		synctest.Wait()
		if len(done) != requests || calls.Load() != requests || !time.Now().Equal(now) {
			t.Fatalf("%d completed, %d dispatched at %v", len(done), calls.Load(), time.Now())
		}
		for range requests {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
		s.ZAIPeakHold = NewZAIPeakHold(paused)
		if held, err := s.waitForZAIOffPeak(t.Context()); err != nil || held {
			t.Fatalf("pause lost on restart: %t %v", held, err)
		}
		time.Sleep(24 * time.Hour)
		if held, err := s.waitForZAIOffPeak(t.Context()); err != nil || !held || !time.Now().Equal(end.Add(24*time.Hour)) {
			t.Fatalf("next peak not held: %t %v at %v", held, err, time.Now())
		}
	})
}
