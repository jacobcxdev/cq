package proxy

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/provider/grok"
	"github.com/jacobcxdev/cq/internal/quota"
)

type grokPriorityAuthority struct {
	*grokTestAuthority
	ends    map[grok.AccountID]time.Time
	hidden  grok.AccountID
	checked []grok.AccountID
}

func (a *grokPriorityAuthority) Do(ctx context.Context, id grok.AccountID, req *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	switch req.URL.Path {
	case "/v1/models":
		a.checked = append(a.checked, id)
		if id == a.hidden {
			fmt.Fprint(w, `{"data":[{"id":"other","apiBackend":"responses","contextWindow":500000}]}`)
			return w.Result(), nil
		}
	case "/v1/billing":
		end := a.ends[id]
		fmt.Fprintf(w, `{"config":{"creditUsagePercent":%g,"currentPeriod":{"start":%q,"end":%q}}}`, a.used[id], end.Add(-5*time.Hour).Format(time.RFC3339), end.Format(time.RFC3339))
		return w.Result(), nil
	}
	return a.grokTestAuthority.Do(ctx, id, req)
}

func TestGrokSpendPriority(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	early, late := now.Add(time.Hour), now.Add(3*time.Hour)
	for _, tc := range []struct {
		name                 string
		cachedB, liveB       time.Time
		usedB                float64
		hidden, pinned, want grok.AccountID
		checked              []grok.AccountID
	}{
		{"earliest", early, early, 0, "", "", "b", []grok.AccountID{"b"}},
		{"tie", late, late, 0, "", "", "a", []grok.AccountID{"a"}},
		{"expired observation", now, early, 0, "", "", "a", []grok.AccountID{"a"}},
		{"model unavailable", early, early, 0, "b", "", "a", []grok.AccountID{"b", "a"}},
		{"live depletion", early, early, 100, "", "", "a", []grok.AccountID{"b", "a"}},
		{"live rollover", early, now.Add(4 * time.Hour), 0, "", "", "a", []grok.AccountID{"b", "a"}},
		{"pinned", early, early, 0, "", "a", "a", []grok.AccountID{"a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &grokPriorityAuthority{
				grokTestAuthority: &grokTestAuthority{
					accounts: []grok.Account{{ID: "a", UserID: "user-a"}, {ID: "b", UserID: "user-b"}},
					used:     map[grok.AccountID]float64{"b": tc.usedB},
				},
				ends:   map[grok.AccountID]time.Time{"a": late, "b": tc.liveB},
				hidden: tc.hidden,
			}
			s := grokTestServer(a.grokTestAuthority)
			s.GrokAuthority = a
			s.GrokQuota = func() []quota.Result {
				if tc.pinned != "" {
					t.Fatal("pinned selection requested ranking")
				}
				row := func(id string, end time.Time) quota.Result {
					return quota.Result{Status: quota.StatusOK, AccountID: id, Windows: map[quota.WindowName]quota.Window{
						quota.Window5Hour: {RemainingPct: 99, ResetAtUnix: end.Unix()},
					}}
				}
				return []quota.Result{row("a", late), row("b", tc.cachedB)}
			}
			ctx := t.Context()
			if tc.pinned != "" {
				ctx = context.WithValue(ctx, grokPinnedAccountContextKey{}, grokBoundState{Account: tc.pinned, Model: "grok-test"})
			}
			state, err := s.selectGrokAccount(ctx, []byte(`{"model":"grok-test","input":"hello"}`), "grok-test")
			if err != nil || state.Account != tc.want || !slices.Equal(tc.checked, a.checked) {
				t.Fatalf("account=%q, checks=%v err=%v", state.Account, a.checked, err)
			}
		})
	}
}
