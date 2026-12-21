package codexdesktop

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/jacobcxdev/cq/internal/dots"
	"github.com/jacobcxdev/cq/internal/testutil"
)

func TestProbeNativeUnavailableSecondary(t *testing.T) {
	c := catalogueTestClient(t)
	c.Settings.IntegrationMode = "native"
	c.Settings.RuntimeRoot = testutil.PrivateRoot(t)
	testutil.SetPrivateDir(t, c.Settings.RuntimeRoot)
	for _, owner := range []string{"system", "one", "two"} {
		if owner != "system" {
			catalogueTestWrite(t, filepath.Join(c.Settings.CQAccounts, owner+".auth.json"), catalogueTestDocument(owner, c.now().Unix()+3600))
		}
		c.Settings.Dots[owner] = Dot{OwnerAlias: dots.AccountAlias(owner), ProfileID: "profile-" + owner, RootThreadID: "root-" + owner}
	}
	profile := func(owner string) map[string]any {
		return map[string]any{"id": "profile-" + owner, "display_name": owner, "active_root_thread_id": "root-" + owner, "messaging_room_id": "room-" + owner}
	}
	status := http.StatusOK
	c.HTTP = catalogueTestDoer(func(r *http.Request) (*http.Response, error) {
		owner := r.Header.Get("ChatGPT-Account-Id")
		if owner == "one" && status != http.StatusOK {
			return catalogueTestResponse(status, nil), nil
		}
		row := profile(owner)
		if owner == "one" {
			row["active_root_thread_id"] = "rotated-root"
		}
		return catalogueTestResponse(200, map[string]any{"items": []any{row}}), nil
	})
	p, err := NewProbe(*c.Settings, ProbeOptions{Catalogue: c, Event: func(map[string]any) {}})
	if err != nil {
		t.Fatal(err)
	}
	upstream, _ := json.Marshal(map[string]any{"items": []any{profile("system")}, "cq_unavailable_profiles": []string{"spoof"}})
	project := func(missing ...string) {
		want := len(c.Settings.Dots) - len(missing)
		t.Helper()
		data, err := p.transform(probeRequest("GET", "/backend-api/tbo", ""), &http.Response{StatusCode: 200}, upstream, nil, p.fixture, p.generation, false, true)
		if err != nil {
			t.Fatal(err)
		}
		var out struct {
			Items   []map[string]any
			Missing []string `json:"cq_unavailable_profiles"`
		}
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatal(err)
		}
		if len(out.Items) != want || !reflect.DeepEqual(out.Missing, missing) {
			t.Fatalf("got %s, want %d profiles", data, want)
		}
		data, err = os.ReadFile(filepath.Join(c.Settings.RuntimeRoot, "native-roots.json"))
		if err != nil {
			t.Fatal(err)
		}
		var roots struct {
			Roots   []map[string]string
			Missing []string `json:"unavailable_profiles"`
		}
		if err := json.Unmarshal(data, &roots); err != nil || len(roots.Roots) != want || !reflect.DeepEqual(roots.Missing, missing) {
			t.Fatalf("unexpected roots %s (%v)", data, err)
		}
	}
	project()
	status = http.StatusUnauthorized
	project("profile-one")
	status = http.StatusServiceUnavailable
	project("profile-one")
	if owner, err := p.resourceOwner("/backend-api/messaging/rooms/unrelated/messages", p.fixture); owner != nil || err != nil {
		t.Fatal("unrelated primary traffic blocked")
	}
	for _, path := range []string{"/backend-api/tbo/profile-one", "/backend-api/tbo/by-thread/root-one", "/backend-api/tbo/by-thread/rotated-root", "/backend-api/messaging/rooms/room-one/messages"} {
		if _, err := p.resourceOwner(path, p.fixture); err == nil {
			t.Fatalf("unavailable path %s fell through", path)
		}
	}
	if owner, err := p.resourceOwner("/backend-api/tbo/profile-two", p.fixture); err != nil || owner == nil || owner.AccountID != "two" {
		t.Fatalf("healthy secondary lost: %v", err)
	}
	status = http.StatusOK
	project()
	if err := os.Remove(filepath.Join(c.Settings.CQAccounts, "one.auth.json")); err != nil {
		t.Fatal(err)
	}
	project("profile-one")
}

func TestProbePartialFixtureRequiresExactNativePartition(t *testing.T) {
	p, system, owner := probeFixtureForTest(t)
	previous := p.fixture
	partial := &CatalogueFixture{System: system, Profiles: previous.Profiles[:1], Owners: map[string]Account{"profile-system": system, "root-system": system, "room-system": system}}
	p.fixture = partial
	for _, ids := range [][]string{nil, {"unknown"}, {"profile-system"}, {"profile-owner", "profile-owner"}} {
		partial.UnavailableProfiles = ids
		if _, err := p.validateFixture(partial); err == nil {
			t.Fatalf("accepted invalid missing profile set %v", ids)
		}
	}
	partial.UnavailableProfiles = []string{"profile-owner"}
	partial.rememberUnavailable(previous)
	for resource, account := range map[string]Account{"profile-owner": system, "root-owner": system, "room-owner": system, "unknown": owner} {
		partial.Owners[resource] = account
		if _, err := p.validateFixture(partial); err == nil {
			t.Fatalf("accepted owner of %s", resource)
		}
		delete(partial.Owners, resource)
	}
	p.settings.IntegrationMode = "isolated"
	if _, err := p.validateFixture(partial); err == nil {
		t.Fatal("isolated probe accepted incomplete fixture")
	}
	p.settings.IntegrationMode = "native"
	if accounts, err := p.validateFixture(partial); err != nil || len(accounts) != 1 {
		t.Fatalf("invalid available principal count %d, err %v", len(accounts), err)
	}
	p.options.Catalogue.HTTP = probeDoer(func(*http.Request) (*http.Response, error) {
		return probeSuccess(`{"computers":[{"environment_id":"computer","kind":"user","can_delete":true}]}`), nil
	})
	if _, err := p.computerRemovalOwner(t.Context(), "/backend-api/computers/computer", nil, partial); err == nil {
		t.Fatal("computer removal authorised without checking every owner")
	}
}
