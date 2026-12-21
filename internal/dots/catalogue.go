package dots

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"sort"
)

type CatalogueHTTPError struct{ Status int }

func (e *CatalogueHTTPError) Error() string { return fmt.Sprintf("catalog HTTP status %d", e.Status) }

type DiscoveredDot struct {
	Dot
	Handle string `json:"handle"`
}

type Discovery struct {
	Dots     []DiscoveredDot  `json:"dots"`
	Accounts []AccountOutcome `json:"accounts"`
}

type RootOwner struct {
	OwnerAlias string
	ProfileID  string
}

// Discover checks each primary profile in inventory order. Availability
// failures belong to one owner, but ambiguous ownership invalidates the result.
func Discover(inventory Inventory, primary func(Account) (map[string]any, error)) (Discovery, error) {
	result := Discovery{Dots: []DiscoveredDot{}, Accounts: []AccountOutcome{}}
	profiles, roots, healthy := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, account := range inventory.Accounts {
		healthy[account.AccountID] = true
		outcome := AccountOutcome{OwnerAlias: account.Alias, OwnerAccountID: account.AccountID, System: account.AccountID == inventory.System.AccountID}
		value, fetchErr := primary(account)
		if fetchErr == nil {
			selection, selectionOK := value["selection"].(map[string]any)
			profile, profileOK := value["profile"].(map[string]any)
			if value["selection"] == nil || selectionOK && selection["available"] == false {
				outcome.Status = "no_dot"
			} else if !selectionOK || selection["available"] != true || !profileOK {
				fetchErr = fmt.Errorf("invalid owner primary response")
			} else {
				id, idOK := profile["id"].(string)
				root, rootOK := profile["active_root_thread_id"].(string)
				name, nameOK := profile["display_name"].(string)
				if !idOK || !ValidText(id, 128) || !rootOK || !ValidText(root, 128) || selection["thread_id"] != root || !nameOK || !ValidText(name, 80) {
					fetchErr = fmt.Errorf("invalid owner primary identity")
				} else if profile["status"] == "deleting" {
					outcome.Status = "no_dot"
				} else {
					if profiles[id] || roots[root] {
						return Discovery{}, &IdentityCollision{"native profile ownership collision"}
					}
					profiles[id], roots[root] = true, true
					handle := StableHandle(account.AccountID, id)
					result.Dots = append(result.Dots, DiscoveredDot{Dot: Dot{OwnerAlias: account.Alias, OwnerAccountID: account.AccountID, ProfileID: id, RootThreadID: root, DisplayName: name}, Handle: handle})
					outcome.Status, outcome.Handle = "ready", handle
				}
			}
		}
		if fetchErr != nil {
			outcome.Status, outcome.FailureType = "unavailable", "ValueError"
			var httpErr *CatalogueHTTPError
			if errors.As(fetchErr, &httpErr) {
				outcome.FailureType, outcome.HTTPStatus = "CatalogHTTPError", httpErr.Status
			}
		}
		result.Accounts = append(result.Accounts, outcome)
	}
	for _, failure := range inventory.Failures {
		if !healthy[failure.OwnerAccountID] {
			result.Accounts = append(result.Accounts, failure)
		}
	}
	return result, nil
}

// PrimaryRoots verifies that every configured owner still has the expected
// primary profile and a unique active root.
func PrimaryRoots(profiles map[string]string, accounts map[string]Account, primary func(Account) (map[string]any, error)) (map[string]RootOwner, error) {
	aliases := make([]string, 0, len(profiles))
	for alias := range profiles {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)
	roots := map[string]RootOwner{}
	for _, alias := range aliases {
		account, exists := accounts[alias]
		if !exists || account.Alias != alias {
			return nil, fmt.Errorf("primary principal mismatch")
		}
		value, err := primary(account)
		if err != nil {
			return nil, err
		}
		selection, _ := value["selection"].(map[string]any)
		profile, _ := value["profile"].(map[string]any)
		if selection["available"] != true || profile["id"] != profiles[alias] {
			return nil, fmt.Errorf("primary profile outside proof scope")
		}
		root, ok := profile["active_root_thread_id"].(string)
		if !ok || !ValidText(root, 128) || selection["thread_id"] != root {
			return nil, fmt.Errorf("primary root mismatch")
		}
		if _, exists := roots[root]; exists {
			return nil, fmt.Errorf("primary root ownership collision")
		}
		roots[root] = RootOwner{OwnerAlias: alias, ProfileID: profiles[alias]}
	}
	return roots, nil
}

// OwnerCatalogue holds one owner's fetch result in inventory order.
type OwnerCatalogue struct {
	Account Account
	Items   []map[string]any
	Err     error
}

type CatalogueSelection struct {
	UnavailableProfiles []string
	System              Account
	Profiles            []map[string]any
	Owners              map[string]Account
	Summary             []map[string]any
}

// SelectCatalogue restricts native profiles and their resources to the
// configured owners. Completion order must never determine ownership.
func SelectCatalogue(system Account, profiles map[string]string, owners []OwnerCatalogue, native bool) (*CatalogueSelection, error) {
	result := &CatalogueSelection{System: system, Profiles: []map[string]any{}, Owners: map[string]Account{}, Summary: []map[string]any{}}
	profiles = maps.Clone(profiles)
	for _, owner := range owners {
		account := owner.Account
		profileID, exists := profiles[account.Alias]
		if !exists {
			continue
		}
		items := owner.Items
		isSystem := account.AccountID == system.AccountID
		if owner.Err != nil {
			var status *CatalogueHTTPError
			if native && !isSystem && errors.As(owner.Err, &status) {
				switch status.Status {
				case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
					continue
				}
			}
			return nil, owner.Err
		}
		// A successful fetch must still contain the configured profile. Only
		// absent credentials and explicit availability failures can be omitted.
		delete(profiles, account.Alias)
		summary := []map[string]any{}
		for _, profile := range items {
			if profile["id"] != profileID {
				continue
			}
			name, ok := profile["display_name"].(string)
			if !ok {
				return nil, fmt.Errorf("invalid catalog profile name")
			}
			summary = append(summary, map[string]any{"name": name, "root_present": profile["active_root_thread_id"] != nil, "room_present": profile["messaging_room_id"] != nil, "status": profile["status"]})
			if profile["status"] == "deleting" {
				continue
			}
			for _, field := range []string{"id", "active_root_thread_id", "messaging_room_id"} {
				if profile[field] == nil {
					continue
				}
				key, ok := profile[field].(string)
				if !ok || key == "" {
					return nil, fmt.Errorf("invalid catalog resource identity")
				}
				if previous, exists := result.Owners[key]; exists && previous.AccountID != account.AccountID {
					return nil, fmt.Errorf("resource ownership collision")
				}
				result.Owners[key] = account
			}
			result.Profiles = append(result.Profiles, profile)
		}
		result.Summary = append(result.Summary, map[string]any{"owner_alias": account.Alias, "system": isSystem, "requested_secondary": !isSystem, "profiles": summary})
	}
	if native {
		for _, id := range profiles {
			result.UnavailableProfiles = append(result.UnavailableProfiles, id)
		}
		sort.Strings(result.UnavailableProfiles)
	}
	return result, nil
}
