// Package dots owns account-bound Dot identities, discovery, and delivery.
// It has no dependency on the Desktop launcher or the Codex app server.
package dots

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"unicode/utf8"
)

// Dot is the persisted owner/profile binding. Display names are never identities.
type Dot struct {
	OwnerAlias     string `json:"owner_alias"`
	OwnerAccountID string `json:"owner_account_id,omitempty"`
	ProfileID      string `json:"profile_id"`
	RootThreadID   string `json:"root_thread_id"`
	DisplayName    string `json:"display_name,omitempty"`
	legacy         bool
}

// Account credentials stay in memory and are never part of persisted JSON.
type Account struct {
	Alias        string          `json:"alias"`
	AccountID    string          `json:"account_id"`
	Token        string          `json:"-"`
	ViewerIDs    map[string]bool `json:"-"`
	Email        string          `json:"email,omitempty"`
	AccessExpiry float64         `json:"-"`
}

type AccountOutcome struct {
	OwnerAlias     string `json:"owner_alias,omitempty"`
	OwnerAccountID string `json:"owner_account_id,omitempty"`
	System         bool   `json:"system"`
	Status         string `json:"status"`
	Source         string `json:"source,omitempty"`
	FailureType    string `json:"failure_type,omitempty"`
	HTTPStatus     int    `json:"http_status,omitempty"`
	Handle         string `json:"handle,omitempty"`
}

type Inventory struct {
	System   Account
	Accounts []Account
	Failures []AccountOutcome
}

type IdentityCollision struct{ Message string }

func (e *IdentityCollision) Error() string { return e.Message }

// StableHandle survives display-name and root-thread changes.
func StableHandle(accountID, profileID string) string {
	digest := sha256.Sum256([]byte(accountID + "\x00" + profileID))
	return "dot-" + hex.EncodeToString(digest[:])[:24]
}

func AccountAlias(accountID string) string {
	digest := sha256.Sum256([]byte(accountID))
	return hex.EncodeToString(digest[:])[:8]
}

var aliasPattern = regexp.MustCompile(`^[0-9a-f]{8}$`)

func ValidAlias(alias string) bool { return aliasPattern.MatchString(alias) }

func ValidText(value string, limit int) bool {
	if value == "" || !utf8.ValidString(value) || utf8.RuneCountInString(value) > limit {
		return false
	}
	for _, char := range value {
		if char < 32 {
			return false
		}
	}
	return true
}

// ValidateBindings checks owner and profile uniqueness and restores the
// display names of legacy entries without changing the persisted schema.
func ValidateBindings(bindings map[string]Dot) error {
	aliases, profiles, roots := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for handle, dot := range bindings {
		if !ValidText(handle, 80) || handle == "directory" || handle == "board" || !aliasPattern.MatchString(dot.OwnerAlias) || !ValidText(dot.ProfileID, 128) || !ValidText(dot.RootThreadID, 128) {
			return fmt.Errorf("invalid Dots profile configuration")
		}
		if aliases[dot.OwnerAlias] || profiles[dot.ProfileID] || roots[dot.RootThreadID] {
			return fmt.Errorf("Dots profile ownership must be unique")
		}
		if dot.DisplayName == "" {
			dot.DisplayName = handle
			dot.legacy = dot.OwnerAccountID == ""
		}
		if dot.OwnerAccountID != "" || dot.DisplayName != "" && !dot.legacy {
			if !ValidText(dot.DisplayName, 80) || !ValidText(dot.OwnerAccountID, 256) || AccountAlias(dot.OwnerAccountID) != dot.OwnerAlias || StableHandle(dot.OwnerAccountID, dot.ProfileID) != handle {
				return fmt.Errorf("Dots stable identity mismatch")
			}
		}
		aliases[dot.OwnerAlias], profiles[dot.ProfileID], roots[dot.RootThreadID] = true, true, true
		bindings[handle] = dot
	}
	return nil
}
