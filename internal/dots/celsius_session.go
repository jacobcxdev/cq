package dots

import (
	"errors"
	"maps"
	"slices"
	"time"
)

// CelsiusSession correlates one client's commands with the replies of its
// verified owners. The desktop broker serialises calls and owns all sockets.
type CelsiusSession struct {
	primary  string
	owners   map[string]Account
	native   bool
	nextID   int64
	pending  map[celsiusPendingKey]int64
	awaiting map[int64]*celsiusAwaiting
	desired  map[string]map[celsiusDesiredKey]CelsiusWire
}

// CelsiusWire is a single owner dispatch. A limit violation retires that
// owner instead of sending the command.
type CelsiusWire struct {
	Alias        string
	ID           int64
	Command      map[string]any
	Required     bool
	RetireReason string
}

// CelsiusAck restores the client's ID after all required owners have replied.
type CelsiusAck struct {
	ID         int64
	Reply      any
	Command    map[string]any
	OwnerCount int
}

type celsiusPendingKey struct {
	alias string
	id    int64
}
type celsiusDesiredKey struct{ kind, topic string }
type celsiusAwaiting struct {
	remaining  map[string]bool
	replies    map[string]any
	command    map[string]any
	ownerCount int
	deadline   time.Time
}

// NewCelsiusSession starts with the fixed owner snapshot from a validated grant.
func NewCelsiusSession(primary string, owners map[string]Account, native bool) *CelsiusSession {
	return &CelsiusSession{
		primary: primary, owners: owners, native: native, nextID: 1,
		pending:  make(map[celsiusPendingKey]int64),
		awaiting: make(map[int64]*celsiusAwaiting),
		desired:  make(map[string]map[celsiusDesiredKey]CelsiusWire),
	}
}

// Route assigns wire IDs and records the desired subscriptions even when
// an owner is offline. Native fan-out needs only the primary's reply.
func (s *CelsiusSession) Route(nativeID int64, command map[string]any) ([]CelsiusWire, error) {
	if s.awaiting[nativeID] != nil {
		return nil, errors.New("duplicate Celsius command ID")
	}
	destinations, err := celsiusTargets(command, s.primary, s.owners)
	if err != nil {
		return nil, err
	}
	required := map[string]bool{}
	for _, alias := range destinations {
		required[alias] = true
	}
	if s.native && required[s.primary] {
		required = map[string]bool{s.primary: true}
	}
	s.awaiting[nativeID] = &celsiusAwaiting{remaining: required, replies: map[string]any{}, command: command, ownerCount: len(destinations)}
	wires := make([]CelsiusWire, 0, len(destinations))
	for _, alias := range destinations {
		wire := CelsiusWire{Alias: alias, ID: s.nextID, Command: celsiusClone(command), Required: required[alias]}
		s.nextID++
		s.pending[celsiusPendingKey{alias, wire.ID}] = nativeID
		if alias != s.primary {
			delete(wire.Command, "offset")
			if s.native {
				wire.RetireReason = s.remember(wire)
			}
		}
		wires = append(wires, wire)
	}
	return wires, nil
}

func (s *CelsiusSession) remember(wire CelsiusWire) string {
	count := 0
	for _, state := range s.awaiting {
		if state.remaining[wire.Alias] {
			count++
		}
	}
	if count > 128 {
		return "pending_limit"
	}
	desired := s.desired[wire.Alias]
	if desired == nil {
		desired = make(map[celsiusDesiredKey]CelsiusWire)
		s.desired[wire.Alias] = desired
	}
	kind, _ := wire.Command["type"].(string)
	topic, _ := wire.Command["topic_id"].(string)
	key := celsiusDesiredKey{kind, topic}
	if kind == "unsubscribe" {
		delete(desired, celsiusDesiredKey{"subscribe", topic})
	} else if _, known := desired[key]; !known && len(desired) >= 128 {
		return "subscription_limit"
	} else {
		desired[key] = wire
	}
	return ""
}

// Replay combines desired subscriptions and unacknowledged commands in
// their original wire order. A completed replay cannot generate another ACK.
func (s *CelsiusSession) Replay(alias string) []CelsiusWire {
	replay := make(map[int64]CelsiusWire)
	for _, wire := range s.desired[alias] {
		replay[wire.ID] = wire
	}
	for key, nativeID := range s.pending {
		if key.alias == alias {
			state := s.awaiting[nativeID]
			command := celsiusClone(state.command)
			delete(command, "offset")
			replay[key.id] = CelsiusWire{Alias: alias, ID: key.id, Command: command, Required: state.remaining[alias]}
		}
	}
	wires := make([]CelsiusWire, 0, len(replay))
	for _, id := range slices.Sorted(maps.Keys(replay)) {
		wires = append(wires, replay[id])
	}
	return wires
}

// Sent starts the secondary ACK deadline only after a successful write.
func (s *CelsiusSession) Sent(wire CelsiusWire, deadline time.Time) {
	if nativeID, ok := s.pending[celsiusPendingKey{wire.Alias, wire.ID}]; ok {
		if state := s.awaiting[nativeID]; state != nil && state.remaining[wire.Alias] {
			state.deadline = deadline
		}
	}
}

// Expired returns owners with outstanding commands past their deadline.
func (s *CelsiusSession) Expired(now time.Time) []string {
	var aliases []string
	for _, state := range s.awaiting {
		if !state.deadline.IsZero() && !state.deadline.After(now) {
			for alias := range state.remaining {
				if !slices.Contains(aliases, alias) {
					aliases = append(aliases, alias)
				}
			}
		}
	}
	return aliases
}

// Retire fails pending commands for one owner but keeps its subscriptions.
func (s *CelsiusSession) Retire(alias string) []CelsiusAck {
	var replies []CelsiusAck
	for id, state := range s.awaiting {
		if state.remaining[alias] {
			replies = append(replies, s.complete(id, map[string]any{"type": "error", "code": "cq_owner_unavailable"}))
		}
	}
	for key := range s.pending {
		if key.alias == alias {
			delete(s.pending, key)
		}
	}
	return replies
}

// Reply ignores stale IDs and replies arriving on the wrong owner's socket.
func (s *CelsiusSession) Reply(source string, id int64, reply any) (CelsiusAck, bool) {
	key := celsiusPendingKey{source, id}
	nativeID, exists := s.pending[key]
	delete(s.pending, key)
	state := s.awaiting[nativeID]
	if !exists || state == nil {
		return CelsiusAck{}, false
	}
	delete(state.remaining, source)
	state.replies[source] = reply
	if len(state.remaining) > 0 {
		return CelsiusAck{}, false
	}
	if primary, ok := state.replies[s.primary]; ok {
		reply = primary
	}
	return s.complete(nativeID, reply), true
}

func (s *CelsiusSession) complete(nativeID int64, reply any) CelsiusAck {
	state := s.awaiting[nativeID]
	delete(s.awaiting, nativeID)
	for key, value := range s.pending {
		if value == nativeID {
			delete(s.pending, key)
		}
	}
	if object, ok := reply.(map[string]any); ok && state.command["type"] == "subscribe" && (len(state.replies) > 1 || (s.native && state.ownerCount > 1)) {
		object = celsiusClone(object)
		object["recovered"] = false
		object["catchups"] = []any{}
		reply = object
	}
	return CelsiusAck{ID: nativeID, Reply: reply, Command: state.command, OwnerCount: len(state.replies)}
}
