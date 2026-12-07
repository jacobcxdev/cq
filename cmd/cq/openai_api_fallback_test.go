package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/platformcredits"
	"github.com/jacobcxdev/cq/internal/proxy"
	"github.com/jacobcxdev/cq/internal/resetcoord"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

type fallbackTestHTTP func(*http.Request) (*http.Response, error)

func (fn fallbackTestHTTP) Do(req *http.Request) (*http.Response, error) { return fn(req) }

type fallbackTestLedger struct {
	reserve func(resetcoord.APICreditReserveRequest) error
	settle  func(resetcoord.APICreditSettleRequest) error
}

func (l fallbackTestLedger) ReserveAPICredit(_ context.Context, request resetcoord.APICreditReserveRequest) error {
	return l.reserve(request)
}

func (l fallbackTestLedger) SettleAPICredit(_ context.Context, request resetcoord.APICreditSettleRequest) error {
	return l.settle(request)
}

func TestOpenAIAPIFallbackReservesBeforeDispatch(t *testing.T) {
	now := time.Unix(1_795_000_000, 0)
	for _, test := range []struct {
		name                        string
		balance                     int64
		age                         time.Duration
		reject, badCount, ambiguous bool
		want                        string
		status                      int
	}{
		{name: "success", balance: 1000, want: "count,reserve,dispatch,settle", status: 200},
		{name: "shared credit unavailable", balance: 1000, reject: true, want: "count,reserve"},
		{name: "input count unavailable", balance: 1000, badCount: true, want: "count"},
		{name: "credit insufficient", balance: 100, want: "count"},
		{name: "no credit"},
		{name: "balance stale", balance: 1000, age: time.Minute + time.Second},
		{name: "ambiguous charge", balance: 1000, ambiguous: true, want: "count,reserve,dispatch", status: 502},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls []string
			var reservation resetcoord.APICreditReserveRequest
			const instance = "instance-test"
			fallback := openAIAPIFallback{
				accounts: []openAIAPIFallbackAccount{{Profile: "personal", ProjectID: "proj_a"}},
				readKey:  func(string) (string, error) { return "sk-proj-test", nil },
				readBalance: func(context.Context, string) (platformcredits.Reading, error) {
					return platformcredits.Reading{
						Organization: "org-test", AvailableMicros: test.balance, ObservedAt: now.Add(-test.age), ExpiresAt: now.Add(time.Hour),
					}, nil
				},
				now: func() time.Time { return now },
				authority: func() (openAIAPICreditLedger, string, error) {
					return fallbackTestLedger{
						reserve: func(request resetcoord.APICreditReserveRequest) error {
							calls = append(calls, "reserve")
							reservation = request
							if request.Organisation != resetcoord.APICreditOrganisation(instance, "org-test") || request.CostMicros != 410 || request.AvailableMicros != test.balance || len(request.RequestID) != 32 || !strings.HasPrefix(request.RequestID, fmt.Sprintf("%012x", now.Unix())) || request.ObservedAt != now.Unix() || request.ExpiresAt != now.Add(time.Hour).Unix() {
								t.Fatalf("reservation = %+v", request)
							}
							if test.reject {
								return errors.New("concurrent reservation")
							}
							return nil
						},
						settle: func(request resetcoord.APICreditSettleRequest) error {
							calls = append(calls, "settle")
							if request.RequestID != reservation.RequestID || request.Organisation != reservation.Organisation || request.CostMicros != 130 {
								t.Fatalf("settlement = %+v", request)
							}
							return nil
						},
					}, instance, nil
				},
				client: fallbackTestHTTP(func(req *http.Request) (*http.Response, error) {
					if req.Method != "POST" || req.URL.Host != "api.openai.com" || req.Header.Get("Authorization") != "Bearer sk-proj-test" || req.Header.Get("OpenAI-Organization") != "org-test" || req.Header.Get("OpenAI-Project") != "proj_a" || req.GetBody != nil {
						t.Fatal("unscoped public API request")
					}
					var body string
					switch req.URL.Path {
					case "/v1/responses/input_tokens":
						calls = append(calls, "count")
						body = `{"object":"response.input_tokens","input_tokens":100}`
						if test.badCount {
							body = `{"input_tokens":100}`
						}
					case "/v1/responses":
						calls = append(calls, "dispatch")
						if test.ambiguous {
							return nil, errors.New("upstream disconnected")
						}
						body = `{"status":"completed","model":"gpt-6.2-sol","service_tier":"default","usage":{"input_tokens":40,"output_tokens":3}}`
					default:
						t.Fatalf("unexpected public path %s", req.URL.Path)
					}
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
				}),
			}
			response, err := fallback.send(context.Background(), []byte(`{"model":"gpt-6.2-sol","input":"hello","max_output_tokens":16}`))
			if test.status == 0 {
				if response != nil || err == nil {
					t.Fatal("uncertain credit must decline paid fallback")
				}
			} else {
				if response == nil || response.StatusCode != test.status || err != nil {
					t.Fatalf("response=%v err=%v", response, err)
				}
				if _, err := io.Copy(io.Discard, response.Body); err != nil {
					t.Fatal(err)
				}
				if err := response.Body.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if got := strings.Join(calls, ","); got != test.want {
				t.Fatalf("calls = %q, want %q", got, test.want)
			}
		})
	}
}

func TestOpenAIAPIFallbackStreamingSettlement(t *testing.T) {
	completed := `{"type":"response.completed","response":{"status":"completed","model":"gpt-6.2-sol","service_tier":"default","usage":{"input_tokens":40,"output_tokens":3}}}`
	for _, test := range []struct {
		name, stream string
		settle       bool
	}{
		{"completed", "data: " + completed + "\n\n", true},
		{"truncated", "data: " + completed + "\n", false},
		{"duplicate", "data: " + completed + "\n\ndata: " + completed + "\n\n", false},
		{"errored", "data: {\"type\":\"error\",\"code\":\"server_error\"}\n\n", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			settled := 0
			body := &openAIAPIFallbackBody{
				source: io.NopCloser(strings.NewReader(test.stream)),
				model:  "gpt-6.2-sol",
				parser: proxy.NewCodexSSEParser(0),
				onUsage: func(input, output int64) {
					settled++
					if input != 40 || output != 3 {
						t.Fatalf("usage = %d input and %d output", input, output)
					}
				},
			}
			if _, err := io.Copy(io.Discard, body); err != nil {
				t.Fatal(err)
			}
			if err := body.Close(); err != nil {
				t.Fatal(err)
			}
			if err := body.Close(); err != nil {
				t.Fatal(err)
			}
			if (settled == 1) != test.settle || settled > 1 {
				t.Fatalf("settled %d times, expected settlement %v", settled, test.settle)
			}
		})
	}
}

func TestOpenAIAPIFallbackConfiguration(t *testing.T) {
	for _, test := range []struct {
		name, settings      string
		configured, invalid bool
	}{
		{name: "absent"},
		{name: "disabled", settings: `{"accounts":[]}`},
		{name: "configured", settings: `{"accounts":[{"profile":"personal","project_id":"proj_personal"},{"profile":"other","project_id":"proj_other"}]}`, configured: true},
		{name: "traversal", settings: `{"accounts":[{"profile":"../key","project_id":"proj_personal"}]}`, invalid: true},
		{name: "duplicate", settings: `{"accounts":[{"profile":"personal","project_id":"proj_personal"},{"profile":"personal","project_id":"proj_other"}]}`, invalid: true},
		{name: "inline key", settings: `{"accounts":[{"profile":"personal","project_id":"proj_personal","key":"placeholder"}]}`, invalid: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := filepath.Join(t.TempDir(), "config")
			fsys := testPlatformCreditFS(t, config)
			if err := fsutil.EnsureSecureDirectory(fsys, config); err != nil {
				t.Fatal(err)
			}
			if test.settings != "" {
				if err := fsutil.SecureAtomicWrite(fsys, filepath.Join(config, "openai-api-fallback.json"), []byte(test.settings)); err != nil {
					t.Fatal(err)
				}
			}
			fallback, err := configuredOpenAIAPIFallback(fsys, userdirs.Roots{Config: config}, "test")
			if (fallback != nil) != test.configured || (err != nil) != test.invalid {
				t.Fatalf("configured=%v err=%v", fallback != nil, err)
			}
		})
	}
}
