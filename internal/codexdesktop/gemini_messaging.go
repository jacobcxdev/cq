package codexdesktop

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"slices"
	"strings"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

const geminiAdapterSearch = "spawn_agent send_input wait_agent resume_agent close_agent list_agents send_message followup_task interrupt_agent send_message_to_thread"

type geminiHostSearch func(context.Context, string) ([]geminiOffer, error)

// Search through the current Codex turn. Only the result paired with this
// fresh call ID can add tools. The result remains scoped to this turn.
func (task *geminiDisplayTask) searchNative(ctx context.Context, query string) ([]geminiOffer, error) {
	args := cloudHarnessRaw(map[string]any{"query": query, "limit": 20})
	// Mark only the automatic adapter lookup. Destination providers
	// neither need its schemas nor have authority to reuse them.
	prefix := "call_"
	if query == geminiAdapterSearch {
		prefix = "call_cq_discovery_"
	}
	out, err := task.sendAction(ctx, &geminiAction{id: prefix + rand.Text(), kind: "tool_search_call", args: string(args), result: make(chan geminiToolOutput, 1)})
	if err != nil {
		return nil, err
	}
	var offers []geminiOffer
	if len(out) > 1<<20 || json.Unmarshal([]byte(out), &offers) != nil {
		return nil, antigravity.ToolError("Codex tool search failed. Try a more specific query.")
	}
	return offers, nil
}

func (n *geminiNative) hostTools(ctx context.Context, profile *cloudHarnessProfilePlan) ([]antigravity.Tool, error) {
	filter := func(offers []geminiOffer) []geminiOffer {
		return slices.DeleteFunc(slices.Clone(offers), func(offer geminiOffer) bool {
			if offer.Name == receiptNamespace || offer.Type == "function" && n.hasTool(offer.Name) {
				return true
			}
			server, ok := strings.CutPrefix(offer.Name, "mcp__")
			if profile == nil || !ok || server == cloudHarnessSearchApp {
				return false
			}
			return !cloudHarnessBool(profile.config, cloudHarnessMCPKey(server, "enabled"), profile.mcpDefault)
		})
	}
	var search geminiHostSearch
	if n.search != nil {
		search = func(ctx context.Context, query string) ([]geminiOffer, error) {
			offers, err := n.search(ctx, query)
			return filter(offers), err
		}
		// Delegation and the Desktop mailbox have direct adapters in ACP.
		// Ask for their schemas before advertising the per-turn MCP server.
		found, err := search(ctx, geminiAdapterSearch)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			// This lookup is optional. Keep direct offers and let the
			// model search again, without trusting partial results.
			found = nil
		}
		// A repeated Desktop function would invalidate its catalogue entry,
		// including the direct mailbox. Only merge newly discovered names.
		desktop := make(map[string]bool)
		for _, group := range n.offers {
			if group.Type == "namespace" && group.Name == "codex_app" {
				for _, tool := range group.Tools {
					desktop[tool.Name] = true
				}
			}
		}
		for _, group := range found {
			if group.Type != "namespace" {
				continue
			}
			switch group.Name {
			case "multi_agent_v1", "multi_agent_v2", "collaboration":
				for _, child := range group.Tools {
					n.addTool(group.Name, child)
				}
			case "codex_app":
				group.Tools = slices.DeleteFunc(slices.Clone(group.Tools), func(tool geminiOffer) bool {
					seen := desktop[tool.Name]
					desktop[tool.Name] = true
					return seen
				})
				n.register(group)
			}
		}
	}
	return geminiHostTools(filter(n.offers), n.task.callNative, search), nil
}
