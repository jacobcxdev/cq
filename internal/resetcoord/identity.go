package resetcoord

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/jacobcxdev/cq/internal/provider/codex"
)

var ErrNoVerifiedIdentity = errors.New("reset coordination requires a verified workspace and user identity")

// IdentityMap links a device's inventory keys to the physical identities
// agreed by the portfolio. The key is shared by enrolled devices only.
type IdentityMap struct {
	secret              []byte
	localToShared       map[codex.AccountKey]string
	sharedToLocal       map[string]codex.AccountKey
	verifiedAll         bool
	incompleteInventory bool
}

func NewIdentityMap(secret []byte, accounts []codex.LogicalAccount) (*IdentityMap, error) {
	if len(secret) != sha256.Size {
		return nil, errors.New("reset coordination identity key must be 32 bytes")
	}
	m := &IdentityMap{
		secret:        bytes.Clone(secret),
		localToShared: make(map[codex.AccountKey]string),
		sharedToLocal: make(map[string]codex.AccountKey),
		verifiedAll:   true,
	}
	for _, a := range accounts {
		workspace, user := a.Identity.AccountID, a.Identity.UserID
		// System and external accounts can have generation-local keys even
		// when their provider identity is complete. Only the latter enters
		// the canonical digest.
		if a.Key == "" || !validIdentityPart(workspace) || !validIdentityPart(user) {
			m.verifiedAll = false
			continue
		}
		shared := m.digest("account", workspace, user)
		if known, exists := m.localToShared[a.Key]; exists && known != shared {
			return nil, errors.New("local reset account key resolves to different provider identities")
		}
		if known, exists := m.sharedToLocal[shared]; exists && known != a.Key {
			return nil, errors.New("shared reset account resolves to multiple local account keys")
		}
		m.localToShared[a.Key] = shared
		m.sharedToLocal[shared] = a.Key
	}
	if len(m.localToShared) == 0 {
		return nil, ErrNoVerifiedIdentity
	}
	return m, nil
}

// NewInventoryIdentityMap retains source quality for roster removal decisions.
func NewInventoryIdentityMap(secret []byte, inventory codex.Inventory) (*IdentityMap, error) {
	m, err := NewIdentityMap(secret, inventory.Accounts)
	if err != nil {
		return nil, err
	}
	m.incompleteInventory = slices.ContainsFunc(inventory.ExternalSources, func(source codex.ExternalSourceStatus) bool {
		return source.TopologyInvalid || source.ErrorCode != "" && !source.OptionalAbsent
	})
	return m, nil
}

// MatchesRoster requires the full local inventory, including accounts that
// could otherwise be silently excluded because their physical identity is unknown.
func (m *IdentityMap) MatchesRoster(accounts []string) bool {
	if m == nil || !m.verifiedAll || len(accounts) != len(m.sharedToLocal) {
		return false
	}
	for key := range m.sharedToLocal {
		if !slices.Contains(accounts, key) {
			return false
		}
	}
	return true
}

// ReducedRoster returns a fully verified, non-empty subset of the enrolled
// roster. Adding an account still requires explicit enrolment.
func (m *IdentityMap) ReducedRoster(enrolled []string) []string {
	if m == nil || !m.verifiedAll || m.incompleteInventory || len(m.sharedToLocal) == 0 || len(m.sharedToLocal) >= len(enrolled) {
		return nil
	}
	for key := range m.sharedToLocal {
		if !slices.Contains(enrolled, key) {
			return nil
		}
	}
	return slices.Sorted(maps.Keys(m.sharedToLocal))
}

func (m *IdentityMap) Account(local codex.AccountKey) (string, bool) {
	shared, ok := m.localToShared[local]
	return shared, ok
}

func (m *IdentityMap) LocalAccount(shared string) (codex.AccountKey, bool) {
	local, ok := m.sharedToLocal[shared]
	return local, ok
}

func (m *IdentityMap) Grant(local codex.AccountKey, grant string) (string, error) {
	account, ok := m.Account(local)
	if !ok || !validIdentityPart(grant) {
		return "", errors.New("reset grant requires a shared account and a provider grant ID")
	}
	return m.digest("grant", account, grant), nil
}

func (m *IdentityMap) LocalGrant(local codex.AccountKey, shared string, available []string) (string, bool) {
	for _, candidate := range available {
		ref, err := m.Grant(local, candidate)
		if err == nil && ref == shared {
			return candidate, true
		}
	}
	return "", false
}

func validIdentityPart(value string) bool {
	return len(value) > 0 && len(value) <= 512 && strings.TrimSpace(value) == value && !strings.ContainsAny(value, "\x00\r\n\t")
}

func (m *IdentityMap) digest(kind string, parts ...string) string {
	hash := hmac.New(sha256.New, m.secret)
	_, _ = hash.Write([]byte("cq/shared-resets/v1/" + kind))
	for _, part := range parts {
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(part)))
		_, _ = hash.Write(length[:])
		_, _ = hash.Write([]byte(part))
	}
	return hex.EncodeToString(hash.Sum(nil))
}
