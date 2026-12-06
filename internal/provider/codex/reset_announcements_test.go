package codex

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/httputil"
)

func TestResetAnnouncementClientReturnsExplicitRegularReset(t *testing.T) {
	client := ResetAnnouncementClient{HTTP: resetDoerFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.URL.String() != "https://codex-resets.com/api/v1/status" {
			t.Fatalf("request = %s %s", req.Method, req.URL)
		}
		for _, name := range []string{"Authorization", "Cookie", "ChatGPT-Account-Id"} {
			if req.Header.Get(name) != "" {
				t.Fatalf("request unexpectedly carries %s", name)
			}
		}
		return resetJSONResponse(http.StatusOK, `{
			"data": {
				"scheduled_reset": {
					"id": "2127647342405054646",
					"status": "scheduled",
					"reset_type": "regular",
					"announced_at": "2026-12-01T06:13:50.000Z",
					"scheduled_for": "2026-12-01T16:00:00-08:00",
					"text": "Global reset tomorrow around 4pm PST",
					"source": {"type":"x_post","author":"thsottiaux","url":"https://x.com/thsottiaux/status/2127647342405054646"}
				},
				"active_watch": null,
				"latest_reset": null,
				"stats": {"total": 3}
			},
			"meta": {"api_version":"v1","generated_at":"2026-12-01T18:41:26.900Z"}
		}`), nil
	})}
	got, err := client.ScheduledGlobalReset(context.Background())
	want := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	if err != nil || got != want {
		t.Fatalf("scheduled reset = %v, %v, want %v", got, err, want)
	}
}

func TestResetAnnouncementClientIgnoresOtherResetData(t *testing.T) {
	for _, test := range []struct{ name, scheduled string }{
		{"no announcement", `null`},
		{"banked", `{"status":"scheduled","reset_type":"banked","scheduled_for":"2026-12-02T00:00:00Z"}`},
		{"observed", `{"status":"scheduled","reset_type":"regular","scheduled_for":"2026-12-02T00:00:00Z","source":{"type":"observed"}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := ResetAnnouncementClient{HTTP: resetDoerFunc(func(*http.Request) (*http.Response, error) {
				return resetJSONResponse(http.StatusOK, `{"data":{
					"scheduled_reset":`+test.scheduled+`,
					"active_watch":{"level":"strong","reset_chance_percent":99,"expires_at":"2026-12-02T00:00:00Z"},
					"latest_reset":{"reset_type":"regular","announced_at":"2026-12-02T00:00:00Z"}
				}}`), nil
			})}
			got, err := client.ScheduledGlobalReset(context.Background())
			if err != nil || !got.IsZero() {
				t.Fatalf("scheduled reset = %v, %v, want no announcement", got, err)
			}
		})
	}
}

func TestResetAnnouncementClientRejectsUnavailableOrInvalidFeed(t *testing.T) {
	for _, test := range []struct {
		name string
		code int
		body string
		want error
	}{
		{"rate limited", http.StatusTooManyRequests, "private body", nil},
		{"unavailable", http.StatusServiceUnavailable, "private body", nil},
		{"oversized", http.StatusOK, strings.Repeat(" ", httputil.MaxResponseBody+1), httputil.ErrBodyTooLarge},
		{"invalid JSON", http.StatusOK, `{"data":`, nil},
		{"missing data", http.StatusOK, `{"meta":{"api_version":"v1"}}`, nil},
		{"missing announcement field", http.StatusOK, `{"data":{"active_watch":null}}`, nil},
		{"unknown status", http.StatusOK, `{"data":{"scheduled_reset":{"status":"pending","reset_type":"regular"}}}`, nil},
		{"missing datetime", http.StatusOK, `{"data":{"scheduled_reset":{"status":"scheduled","reset_type":"regular","source":{"type":"x_post","author":"thsottiaux"}}}}`, nil},
		{"undated announcement", http.StatusOK, `{"data":{"scheduled_reset":{"status":"scheduled","reset_type":"regular","scheduled_for":null,"source":{"type":"x_post","author":"thsottiaux"}}}}`, nil},
		{"invalid datetime", http.StatusOK, `{"data":{"scheduled_reset":{"status":"scheduled","reset_type":"regular","scheduled_for":"private body","source":{"type":"x_post","author":"thsottiaux"}}}}`, nil},
		{"unrecognised author", http.StatusOK, `{"data":{"scheduled_reset":{"status":"scheduled","reset_type":"regular","scheduled_for":"2026-12-02T00:00:00Z","source":{"type":"x_post","author":"private body"}}}}`, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := ResetAnnouncementClient{HTTP: resetDoerFunc(func(*http.Request) (*http.Response, error) {
				return resetJSONResponse(test.code, test.body), nil
			})}
			got, err := client.ScheduledGlobalReset(context.Background())
			if err == nil || !got.IsZero() {
				t.Fatalf("scheduled reset = %v, %v, want error", got, err)
			}
			if strings.Contains(err.Error(), "private body") {
				t.Fatal("error exposes feed content")
			}
			if test.want != nil && !errors.Is(err, test.want) {
				t.Fatalf("error = %v, want %v", err, test.want)
			}
		})
	}
}

func TestResetAnnouncementClientRejectsRedirectedResponse(t *testing.T) {
	client := ResetAnnouncementClient{HTTP: resetDoerFunc(func(req *http.Request) (*http.Response, error) {
		resp := resetJSONResponse(http.StatusOK, `{"data":{"scheduled_reset":null}}`)
		resp.Request, _ = http.NewRequestWithContext(req.Context(), http.MethodGet, "https://example.com/status", nil)
		return resp, nil
	})}
	if _, err := client.ScheduledGlobalReset(context.Background()); err == nil {
		t.Fatal("redirected response accepted")
	}
}

func TestGlobalResetStatusReportsOnlyExecutedRegularReset(t *testing.T) {
	const source = `"source":{"type":"x_post","author":"thsottiaux"}`
	const announcedAt = `"announced_at":"2026-12-03T07:47:17Z"`
	for _, tc := range []struct {
		name, latest, id string
	}{
		{"confirmed", `{"id":"2128395632465576043","reset_type":"regular",` + announcedAt + "," + source + "}", "2128395632465576043"},
		{"observed", `{"id":"observed-xyz","reset_type":"regular",` + announcedAt + `,"source":{"type":"observed"}}`, "observed-xyz"},
		{"banked", `{"id":"2128395632465576043","reset_type":"banked",` + announcedAt + "," + source + "}", ""},
		{"scheduled", `{"id":"2128395632465576043","status":"scheduled","reset_type":"regular",` + announcedAt + "," + source + "}", ""},
		{"wrong source", `{"id":"123","reset_type":"regular",` + announcedAt + `,"source":{"type":"x_post","author":"other"}}`, ""},
		{"invalid ID", `{"id":"123 456","reset_type":"regular",` + announcedAt + "," + source + "}", ""},
		{"missing report time", `{"id":"123","reset_type":"regular",` + source + "}", ""},
		{"no executed reset", `null`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := ResetAnnouncementClient{HTTP: resetDoerFunc(func(*http.Request) (*http.Response, error) {
				return resetJSONResponse(http.StatusOK, `{"data":{"scheduled_reset":null,"latest_reset":`+tc.latest+`}}`), nil
			})}
			got, err := client.GlobalResetStatus(t.Context())
			if err != nil || !got.ScheduledAt.IsZero() {
				t.Fatalf("status = %+v, err = %v", got, err)
			}
			if tc.id == "" {
				if got.Executed != nil {
					t.Fatalf("unconfirmed reset = %+v", got.Executed)
				}
				return
			}
			wantTime := time.Date(2026, 12, 3, 7, 47, 17, 0, time.UTC)
			if got.Executed == nil || got.Executed.ID != tc.id || !got.Executed.ReportedAt.Equal(wantTime) {
				t.Fatalf("executed = %+v, want ID %s and time %v", got.Executed, tc.id, wantTime)
			}
		})
	}
}
