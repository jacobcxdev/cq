package codexdesktop

import (
	"encoding/json"
	"strings"
)

// Native send_input does not pass through Desktop turn/steer. Accept only
// a successful app-server delivery from this child's direct parent. The
// child inherits the parent's metadata, so it has no per-message marker.
func (d *geminiDisplay) childSteer(parent string, item cloudMessage, started bool) bool {
	if cloudHarnessString(item, "tool") != "sendInput" {
		return false
	}
	if (!started && cloudHarnessString(item, "status") != "completed") || parent == "" || cloudHarnessString(item, "senderThreadId") != parent {
		return true
	}
	var targets []string
	callID, prompt := cloudHarnessString(item, "id"), cloudHarnessString(item, "prompt")
	if json.Unmarshal(item["receiverThreadIds"], &targets) != nil || len(targets) != 1 || targets[0] == "" || callID == "" || (!started && strings.TrimSpace(prompt) == "") {
		return true
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	binding, ok := d.children.active[targets[0]]
	if !ok || binding.parent != parent || binding.turn == "" || !strings.HasPrefix(binding.model, geminiPrefix) {
		return true
	}
	// An idle child may start a new turn before sendInput completes.
	// Deliver only to a turn that was already running when Codex began
	// the call. Otherwise its userMessage carries the assignment.
	if started {
		binding.steerCall = callID
		d.children.active[targets[0]] = binding
		return true
	}
	if binding.steerCall != callID {
		return true
	}
	d.acceptChildInput(targets[0], callID, prompt)
	return true
}

// Called with d.mu held after confirming native delivery to this child.
func (d *geminiDisplay) acceptChildInput(child, callID, prompt string) {
	binding := d.children.active[child]
	s, err := d.reserveSteer(binding.ticket, child, binding.turn, "sendInput/"+callID, geminiTask{Prompt: prompt})
	if err != nil {
		return
	}
	s.marker = ""
	s.accepted = true
	s.task.steering.advance()
	close(d.children.changed)
	d.children.changed = make(chan struct{})
}
