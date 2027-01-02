package codexdesktop

import (
	"context"
	"crypto/rand"
	"errors"
	"slices"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

// Codex commits a steer when it continues the current Responses stream.
// Carry only an opaque receipt across that boundary. The user input comes
// from the original stdio request, never from the Responses transcript.
// The display mutex protects this state.
type geminiSteering struct {
	pending       []*geminiSteer
	seen          map[string]bool
	input         chan antigravity.Steer
	wake, changed chan struct{}
	handoff       chan struct{}
	finished      bool
}

type geminiSteer struct {
	display                  *geminiDisplay
	task                     *geminiDisplayTask
	turn, marker, clientID   string
	input                    antigravity.Steer
	accepted, received, sent bool
}

func (g *geminiDesktop) prepareSteer(b *cloudBridge, key, id string, thread geminiThread, msg, params cloudMessage) ([]byte, bool, error) {
	turn := cloudHarnessString(params, "expectedTurnId")
	if msg.method() == "turn/start" {
		turn = thread.turn
	}

	if g.display == nil || thread.compact != nil || thread.ticket == "" || turn == "" || thread.turn != turn || key == "" || key == "null" {
		return nil, true, errors.New("Gemini turn is no longer active. Send a new message")
	}
	input, err := geminiInput(params["input"])
	if err != nil {
		return nil, true, err
	}
	if len(input.skills) > 0 {
		t := geminiTurn{g: g, b: b, thread: id, turn: turn}
		skills, err := t.skills(b.ctx, thread.scope.cwd)
		if err != nil {
			return nil, true, err
		}
		input.Prompt, err = geminiSelectedSkillPrompt(skills, input.skills, input.Prompt)
		if err != nil {
			return nil, true, err
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, busy := g.pending[key]; busy {
		return nil, true, errors.New("duplicate Gemini request ID")
	}
	s, err := g.display.steer(thread.ticket, id, turn, cloudHarnessString(params, "clientUserMessageId"), input)
	if err != nil {
		return nil, true, err
	}
	if g.pending == nil {
		g.pending = make(map[string]geminiRPC)
	}
	g.pending[key] = geminiRPC{steer: s}
	meta := cloudHarnessObject(params["responsesapiClientMetadataPatch"])
	meta["cq_acp_task"] = cloudHarnessRaw(thread.ticket)
	meta["cq_acp_steer"] = cloudHarnessRaw(s.marker)
	params["responsesapiClientMetadataPatch"] = cloudHarnessRaw(meta)
	return geminiMessage(msg, params), true, nil
}

func (d *geminiDisplay) steer(ticket, thread, turn, clientID string, input geminiTask) (*geminiSteer, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.reserveSteer(ticket, thread, turn, clientID, input)
}

func (d *geminiDisplay) reserveSteer(ticket, thread, turn, clientID string, input geminiTask) (*geminiSteer, error) {
	task := d.tasks[ticket]
	if task == nil || task.thread != thread || task.ctx.Err() != nil || task.steering.finished {
		return nil, errors.New("Gemini turn has finished. Send a new message")
	}
	q := &task.steering
	if len(q.pending)+len(q.input) >= cap(q.input) {
		return nil, errors.New("Gemini is still processing previous messages. Try again shortly")
	}
	if clientID != "" {
		if q.seen[clientID] {
			return nil, errors.New("duplicate Gemini message")
		}
		if q.seen == nil {
			q.seen = make(map[string]bool)
		}
		q.seen[clientID] = true
	}
	s := &geminiSteer{display: d, task: task, turn: turn, marker: rand.Text(), clientID: clientID, input: antigravity.Steer{Prompt: input.Prompt, Images: input.images}}
	q.pending = append(q.pending, s)
	return s, nil
}

func (s *geminiSteer) ack(msg cloudMessage) {
	s.display.mu.Lock()
	defer s.display.mu.Unlock()
	if s.task.ctx.Err() != nil {
		return
	}
	q := &s.task.steering
	result := cloudHarnessObject(msg["result"])
	turn := cloudHarnessString(result, "turnId")
	if turn == "" {
		turn = cloudHarnessString(cloudHarnessObject(result["turn"]), "id")
	}
	if len(msg["error"]) != 0 || turn != s.turn {
		q.pending = slices.DeleteFunc(q.pending, func(p *geminiSteer) bool { return p == s })
		delete(q.seen, s.clientID)
	} else {
		s.accepted = true
	}
	q.advance()
}

// Codex can fold several steers into one continuation. Its last marker
// acknowledges the preceding inputs too. Match the exact turn on every hop.
func (q *geminiSteering) match(turn, marker string) int {
	for i := len(q.pending) - 1; i >= 0; i-- {
		if s := q.pending[i]; s.marker == marker && s.turn == turn {
			return i
		}
	}
	return -1
}

func (q *geminiSteering) receive(turn, marker string) bool {
	i := q.match(turn, marker)
	if i < 0 {
		return false
	}
	for _, s := range q.pending[:i+1] {
		s.received = true
	}
	q.advance()
	return true
}

func (q *geminiSteering) advance() {
	select {
	case q.changed <- struct{}{}:
	default:
	}
	for len(q.pending) > 0 {
		s := q.pending[0]
		if !s.accepted {
			return
		}
		// A running command has already ended its HTTP response. Deliver
		// the steer immediately so the command result cannot race ahead.
		if !s.sent && (s.received || s.task.waiting != nil) {
			q.input <- s.input
			s.sent = true
		}
		if !s.received {
			select {
			case q.wake <- struct{}{}:
			default:
			}
			return
		}
		q.pending[0] = nil
		q.pending = q.pending[1:]
	}
}

func (d *geminiDisplay) split(task *geminiDisplayTask) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	q := &task.steering
	return len(q.pending) > 0 && q.pending[0].accepted && !q.pending[0].received
}

// In a streaming reply, Codex can close the first HTTP request immediately
// on turn/steer, even before acknowledging it via stdio. Keep ACP alive only
// for a pending receipt. Cancellation still discards the task via turn/completed.
func (d *geminiDisplay) yieldSteer(task *geminiDisplayTask, offered *geminiAction, disconnected bool) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	// The replacement POST may already own the task when the original
	// writer notices the disconnect. It consumes the action, not handoff.
	if offered != nil {
		return task.waiting != offered || len(task.steering.pending) != 0
	}
	// In a child the native sendInput event can race the old stream closing.
	child := d.children.active[task.thread]
	awaitingChild := disconnected && (d.tasks[child.ticket] == task || task.streamTurn != "" && task.lastComment != "") && !task.steering.finished
	if task.waiting != nil || len(task.steering.pending) == 0 && !awaitingChild || task.ctx.Err() != nil {
		return false
	}
	close(task.steering.handoff)
	return true
}

// The agent can finish just before Codex acknowledges a steer. Continue
// that same saved session with only the unconsumed input in that case.
func (d *geminiDisplay) nextSteer(ctx context.Context, task *geminiDisplayTask) *antigravity.Steer {
	q := &task.steering
	for {
		d.mu.Lock()
		q.finished = len(q.pending) == 0 && len(q.input) == 0
		done := q.finished
		d.mu.Unlock()
		if done || ctx.Err() != nil {
			return nil
		}
		select {
		case input := <-q.input:
			return &input
		case <-q.changed:
		case <-ctx.Done():
			return nil
		}
	}
}
