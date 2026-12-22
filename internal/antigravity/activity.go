package antigravity

import (
	"encoding/json"
	"time"
)

type PlanEntry struct{ Content, Status string }

// Activity carries public, structured session updates only. Provider summary
// chunks and thoughts are never treated as assistant messages.
type Activity struct {
	Kind, ID, Status, Notice string
	Plan                     []PlanEntry
}

func (r Request) clientCapabilities() fields {
	if r.OnActivity == nil {
		return fields{}
	}
	return activityCapabilities()
}

func activityCapabilities() fields {
	return fields{"session": fields{"notices": fields{}, "compaction": fields{}}}
}

func (c *client) activity(msg message) {
	u := msg.Params.Update
	if u.SessionUpdate == "usage_update" {
		c.updateUsage(u.Used, u.Size)
		return
	}
	if c.onActivity == nil {
		return
	}
	switch u.SessionUpdate {
	case "notice":
		if (u.Severity == "warning" || u.Severity == "error") && u.Title != "" {
			c.onActivity(Activity{Kind: "notice", Notice: u.Title})
		}
	case "plan":
		var entries []PlanEntry
		if json.Unmarshal(u.Entries, &entries) == nil && entries != nil {
			c.onActivity(Activity{Kind: "plan", Plan: entries})
		}
	case "compaction_update":
		id := u.CompactionID
		if id == "" {
			return
		}
		old := c.compactions[id]
		if old == u.Status || old != "" && old != "in_progress" {
			return
		}
		switch u.Status {
		case "completed":
			// A completed checkpoint invalidates the previous occupancy.
			// Only a fresh usage_update may restore it.
			c.usage = Usage{}
		case "in_progress", "failed", "cancelled":
		default:
			return
		}
		if c.compactions == nil {
			c.compactions = make(map[string]string)
		}
		c.compactions[id] = u.Status
		c.onActivity(Activity{Kind: "compaction", ID: id, Status: u.Status})
	}
}

// A one-shot ACP process serves one prompt, including its steers. After
// end_turn close input, then consume only trailing activity for this session.
// Never wait for another prompt or service a late tool/permission request.
func (c *client) drainActivity() {
	if c.onActivity == nil {
		return
	}
	_ = c.in.Close()
	timer := time.NewTimer(250 * time.Millisecond)
	defer timer.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-timer.C:
			return
		case msg, ok := <-c.incoming:
			if !ok {
				return
			}
			if msg.Method == "session/update" && len(msg.ID) == 0 && msg.Params.SessionID == c.id {
				c.activity(msg)
			}
		}
	}
}

const errUsageLimit = ToolError("Gemini reported a usage or rate limit. Check agy usage before retrying.")

// Never reflect arbitrary provider error text or arguments into Desktop.
func rpcFailure(raw json.RawMessage) error {
	var info struct {
		Code int
		Data struct{ Status string }
	}
	if json.Unmarshal(raw, &info) != nil {
		return errTurn
	}
	switch {
	case info.Code == 429 || info.Data.Status == "RESOURCE_EXHAUSTED":
		return errUsageLimit
	case info.Code == -32000 || info.Code == 401 || info.Data.Status == "UNAUTHENTICATED":
		return ToolError("Antigravity sign-in required. Run agy login and try again.")
	}
	return errTurn
}
