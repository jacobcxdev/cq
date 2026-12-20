package antigravity

import "encoding/json"

// Usage is a snapshot of the active ACP session. Used can fall after
// compaction. Turn is populated only on the completed prompt, never again
// for its (possibly repeated) usage_update notifications.
type Usage struct {
	Used, Size int64
	Turn       *TurnUsage
}

type TurnUsage struct {
	InputTokens, OutputTokens, CachedReadTokens, CachedWriteTokens, ThoughtTokens, TotalTokens int64
}

// Ignore malformed optional telemetry without losing the response.
func (c *client) updateUsage(used, size json.RawMessage) {
	if c.onUsage == nil {
		return
	}
	var u Usage
	if len(used) == 0 || string(used) == "null" || json.Unmarshal(used, &u.Used) != nil || json.Unmarshal(size, &u.Size) != nil || u.Size <= 0 || u.Size > 1<<40 || u.Used < 0 || u.Used > u.Size {
		return
	}
	c.usage = u
	c.onUsage(u)
}

func (c *client) finishUsage(raw json.RawMessage) {
	if c.onUsage == nil || c.usage.Size == 0 {
		return
	}
	var turn TurnUsage
	if json.Unmarshal(raw, &turn) != nil || turn.TotalTokens <= 0 || turn.TotalTokens > 1<<48 {
		return
	}
	for _, v := range []int64{turn.InputTokens, turn.OutputTokens, turn.CachedReadTokens, turn.CachedWriteTokens, turn.ThoughtTokens} {
		if v < 0 || v > turn.TotalTokens {
			return
		}
	}
	u := c.usage
	u.Turn = &turn
	c.onUsage(u)
}
