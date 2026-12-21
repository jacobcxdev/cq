package dots

import (
	"errors"
	"slices"
	"testing"
)

func cataloguePrimary(id, root string) map[string]any {
	return map[string]any{
		"selection": map[string]any{"available": true, "thread_id": root},
		"profile":   map[string]any{"id": id, "active_root_thread_id": root, "display_name": "Same name"},
	}
}

func TestDiscoverPrimaryOutcomes(t *testing.T) {
	system := Account{Alias: "first", AccountID: "one"}
	inventory := Inventory{
		System:   system,
		Accounts: []Account{system, {AccountID: "missing"}, {AccountID: "invalid"}, {AccountID: "offline"}},
		Failures: []AccountOutcome{{OwnerAccountID: "one"}, {OwnerAccountID: "expired", Status: "unavailable"}},
	}
	got, err := Discover(inventory, func(a Account) (map[string]any, error) {
		switch a.AccountID {
		case "missing":
			return map[string]any{"selection": nil}, nil
		case "invalid":
			return cataloguePrimary("bad\nprofile", "root"), nil
		case "offline":
			return nil, &CatalogueHTTPError{Status: 429}
		}
		return cataloguePrimary("profile", "root"), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Dots) != 1 || got.Dots[0].Handle != StableHandle("one", "profile") || len(got.Accounts) != 5 {
		t.Fatalf("unexpected discovery: %+v", got)
	}
	if !got.Accounts[0].System || got.Accounts[0].Handle != got.Dots[0].Handle || got.Accounts[1].Status != "no_dot" ||
		got.Accounts[2].FailureType != "ValueError" || got.Accounts[3].HTTPStatus != 429 || got.Accounts[4].OwnerAccountID != "expired" {
		t.Fatalf("unexpected outcomes: %+v", got.Accounts)
	}
}

func TestCataloguePrimaryOwnership(t *testing.T) {
	a, b := Account{Alias: "a", AccountID: "one"}, Account{Alias: "b", AccountID: "two"}
	profiles := map[string]string{"a": "profile-a", "b": "profile-b"}
	accounts := map[string]Account{"a": a, "b": b}
	primary := func(a Account) (map[string]any, error) {
		return cataloguePrimary(profiles[a.Alias], "root-"+a.Alias), nil
	}
	roots, err := PrimaryRoots(profiles, accounts, primary)
	if err != nil || len(roots) != 2 || roots["root-b"].OwnerAlias != "b" {
		t.Fatalf("unexpected roots: %v %v", roots, err)
	}
	collision := func(a Account) (map[string]any, error) {
		return cataloguePrimary(profiles[a.Alias], "shared"), nil
	}
	if _, err := PrimaryRoots(profiles, accounts, collision); err == nil {
		t.Fatal("accepted shared root")
	}
	var ownership *IdentityCollision
	if _, err := Discover(Inventory{System: a, Accounts: []Account{a, b}}, collision); !errors.As(err, &ownership) {
		t.Fatal("discovery did not reject shared root")
	}
}

func TestSelectCatalogueAvailabilityAndCollisions(t *testing.T) {
	system := Account{Alias: "a", AccountID: "one"}
	profiles := map[string]string{"a": "profile-a", "b": "profile-b", "c": "profile-c"}
	offline := &CatalogueHTTPError{Status: 503}
	owners := []OwnerCatalogue{
		{Account: system, Items: []map[string]any{
			{"id": "unselected"},
			{"id": "profile-a", "display_name": "System", "active_root_thread_id": "root"},
		}},
		{Account: Account{Alias: "c", AccountID: "three"}, Err: offline},
	}
	got, err := SelectCatalogue(system, profiles, owners, true)
	if err != nil || len(got.Profiles) != 1 || got.Owners["root"].AccountID != "one" ||
		!slices.Equal(got.UnavailableProfiles, []string{"profile-b", "profile-c"}) || len(profiles) != 3 {
		t.Fatalf("unexpected native selection: %+v %v", got, err)
	}
	if _, err := SelectCatalogue(system, profiles, owners, false); !errors.Is(err, offline) {
		t.Fatal("ignored a secondary failure outside native mode")
	}
	owners[1].Err = nil
	owners[1].Items = []map[string]any{{"id": "profile-c", "display_name": "Other", "messaging_room_id": "root"}}
	if _, err := SelectCatalogue(system, profiles, owners, true); err == nil {
		t.Fatal("another owner claimed the system root as a room")
	}
	owners[0].Err = offline
	if _, err := SelectCatalogue(system, profiles, owners, true); !errors.Is(err, offline) {
		t.Fatal("ignored system failure in native mode")
	}
}
