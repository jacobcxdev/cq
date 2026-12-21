package dots

import (
	_ "embed"
	"encoding/json"
	"errors"
	"sort"
	"strings"
)

type SidebarOrder struct {
	Version int      `json:"version"`
	Handles []string `json:"handles"`
}

//go:embed native_sidebar_order.js
var nativeSidebarOrderJS string

// ResolveSidebarOrder prefers stable handles and loads display names only when needed.
func ResolveSidebarOrder(input string, configured map[string]Dot, names func() map[string]string) (SidebarOrder, error) {
	var references []string
	if len(input) > 64<<10 || json.Unmarshal([]byte(input), &references) != nil || len(references) == 0 || len(references) > 256 || len(references) > len(configured) {
		return SidebarOrder{}, errors.New("Choose one or more configured Dots in the desired order")
	}
	var labels map[string]string
	order := SidebarOrder{Version: 1, Handles: make([]string, 0, len(references))}
	seen := map[string]bool{}
	for _, reference := range references {
		handle := reference
		if _, ok := configured[handle]; !ok {
			if labels == nil {
				labels = names()
			}
			handle = ""
			for h, name := range labels {
				if name == reference {
					if handle != "" {
						return SidebarOrder{}, errors.New("Unknown or ambiguous Dot reference; use its stable handle")
					}
					handle = h
				}
			}
			if handle == "" {
				return SidebarOrder{}, errors.New("Unknown or ambiguous Dot reference; use its stable handle")
			}
		}
		if seen[handle] {
			return SidebarOrder{}, errors.New("Each Dot may appear only once in sidebar order")
		}
		seen[handle] = true
		order.Handles = append(order.Handles, handle)
	}
	return order, nil
}

func (order SidebarOrder) Script(configured map[string]Dot) string {
	profiles := make([]string, len(order.Handles))
	for i, handle := range order.Handles {
		profiles[i] = configured[handle].ProfileID
	}
	encoded, _ := json.Marshal(profiles)
	return strings.Replace(nativeSidebarOrderJS, "ORDERED_PROFILE_IDS", string(encoded), 1)
}

// Apply affects presentation only. Authentication, resource identities and the
// shared catalogue remain unchanged, including in concurrent requests.
func (order SidebarOrder) Apply(configured map[string]Dot, profiles []map[string]any) ([]map[string]any, error) {
	if order.Version != 1 || len(order.Handles) > 256 {
		return nil, errors.New("Invalid private sidebar order")
	}
	seen := map[string]bool{}
	for _, h := range order.Handles {
		if !ValidText(h, 128) || seen[h] {
			return nil, errors.New("Invalid private sidebar order")
		}
		seen[h] = true
	}
	ranks := make(map[string]int, len(order.Handles))
	for index, handle := range order.Handles {
		if dot, exists := configured[handle]; exists {
			ranks[dot.ProfileID] = index
		}
	}
	ordered := append([]map[string]any(nil), profiles...)
	sort.SliceStable(ordered, func(i, j int) bool {
		left, _ := ordered[i]["id"].(string)
		right, _ := ordered[j]["id"].(string)
		a, first := ranks[left]
		b, second := ranks[right]
		if first != second {
			return first
		}
		return first && a < b
	})
	return ordered, nil
}
