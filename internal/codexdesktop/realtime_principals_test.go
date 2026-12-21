package codexdesktop

import (
	"crypto/tls"
	"testing"
)

func TestRealtimeStartupWithUnavailableSecondary(t *testing.T) {
	settings := &Settings{
		IntegrationMode: "native",
		SystemAlias:     "system",
		Dots: map[string]Dot{
			"team": {OwnerAlias: "team", ProfileID: "profile", RootThreadID: "thread"},
		},
	}
	system := Account{Alias: "system", AccountID: "system-id"}
	team := Account{Alias: "team", AccountID: "team-id"}
	inventory := Inventory{System: system, Accounts: []Account{system}}
	dependencies := realtimeDependencies{
		publicTLS: &tls.Config{}, signallingTLS: &tls.Config{},
		inventory: func() (Inventory, error) { return inventory, nil },
	}
	proxy, err := newRealtimeProxy(settings, dependencies)
	if err != nil {
		t.Fatal(err)
	}
	available, err := proxy.accounts()
	if err != nil || len(available) != 1 || available["system"].AccountID != system.AccountID {
		t.Fatalf("expected just the verified system account, got %d accounts, err=%v", len(available), err)
	}
	inventory.Accounts = append(inventory.Accounts, team)
	available, err = proxy.accounts()
	if err != nil || len(available) != 2 || available["team"].AccountID != team.AccountID {
		t.Fatalf("expected recovered team account, got %d accounts, err=%v", len(available), err)
	}
	inventory.Accounts = []Account{team}
	if _, err := newRealtimeProxy(settings, dependencies); err == nil {
		t.Fatal("started without the system principal")
	}
	inventory.Accounts = []Account{system, team, {Alias: "team", AccountID: "conflicting"}}
	if _, err := proxy.accounts(); err == nil {
		t.Fatal("accepted a conflicting principal")
	}
}
