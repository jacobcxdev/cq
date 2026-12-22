package antigravity

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"sync"
)

// Runtime belongs to a single Desktop conversation. Selection can start
// the transport, but only an accepted turn can attach a session or tools.
type Runtime struct {
	once      sync.Once
	ctx       context.Context
	cancel    context.CancelFunc
	mu        sync.Mutex
	key       runtimeKey
	binding   [sha256.Size]byte
	stream    *orchestratorProcess
	meters    sync.WaitGroup
	stopMeter context.CancelFunc
	acp       *client
	stop      context.CancelFunc
}

type runtimeKey struct {
	binary, dir, model string
	profile            bool
	roles              OrchestratorVariant
}

func (r *Runtime) init() {
	r.once.Do(func() { r.ctx, r.cancel = context.WithCancel(context.Background()) })
}

func (r *Runtime) reset() {
	if r.stop != nil {
		r.stop()
		r.stop = nil
	}
	if r.acp != nil {
		r.acp.close()
		r.acp = nil
	}
	if r.stream != nil {
		r.stream.close()
		r.stream = nil
	}
	r.binding = [sha256.Size]byte{}
}

// Close also interrupts an active prompt or a stalled handshake.
func (r *Runtime) Close() error {
	r.init()
	r.cancel()
	r.mu.Lock()
	r.reset()
	r.mu.Unlock()
	r.meters.Wait()
	return nil
}

func (r *Runtime) Prewarm(ctx context.Context, binary string, req Request) error {
	_, err := r.run(ctx, binary, req, nil)
	return err
}

func (r *Runtime) Run(ctx context.Context, binary string, req Request, emit func(string) error) (string, error) {
	if err := validateTurn(req, emit); err != nil {
		return "", err
	}
	return r.run(ctx, binary, req, emit)
}

func (r *Runtime) run(ctx context.Context, binary string, req Request, emit func(string) error) (id string, err error) {
	r.init()
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.ctx.Err(); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !modelID.MatchString(req.Model) {
		return "", ErrModelUnavailable
	}
	key := runtimeKey{binary, req.Dir, req.Model, req.CodexProfile, req.Orchestrator}
	if r.key != key {
		r.reset()
		r.key = key
	}
	if emit != nil && r.stopMeter != nil {
		r.stopMeter()
		r.stopMeter = nil
	}
	// Compare only launch-time settings. Never cache user input, callbacks,
	// permission decisions or tool results.
	encoded, err := json.Marshal([]any{req.Instructions, req.MCPServers, req.ToolNames})
	if err != nil {
		return "", ErrUnavailable
	}
	binding := sha256.Sum256(encoded)
	if req.Orchestrator != (OrchestratorVariant{}) {
		return r.orchestrate(ctx, binary, req, emit, binding)
	}
	if emit != nil && r.acp != nil && r.acp.id != "" && (req.SessionID != r.acp.id || r.binding != binding) {
		r.reset()
	}
	if emit == nil && r.acp != nil {
		return "", nil
	}
	// Retry a dead idle transport only before sending any user input.
	for reused := r.acp != nil; ; reused = false {
		err = r.prepareACP(ctx, req, emit == nil)
		if err == nil {
			break
		}
		r.reset()
		if !reused || ctx.Err() != nil || r.ctx.Err() != nil || !(errors.Is(err, ErrDisconnected) || errors.Is(err, errTurn) || errors.Is(err, ErrModelUnavailable)) {
			return "", err
		}
	}
	if emit == nil {
		return "", nil
	}
	r.binding = binding
	c := r.acp
	stop := context.AfterFunc(ctx, r.stop)
	defer func() {
		if !stop() || err != nil {
			r.reset()
		}
		c.prompting.Store(false)
		c.emit, c.onUsage, c.onTool, c.onActivity, c.steer = nil, nil, nil, nil, nil
		c.onMessageBoundary, c.toolActive, c.permission = nil, nil, nil
		c.text, c.messageText, c.messageID, c.pendingWarning = false, false, "", ""
		c.tools, c.usage, c.ctx = nil, Usage{}, nil
	}()
	return c.prompt(req, emit)
}

func (r *Runtime) prepareACP(ctx context.Context, req Request, warm bool) error {
	fresh := r.acp == nil
	if fresh {
		life, cancel := context.WithCancel(r.ctx)
		r.stop = cancel
		c, err := start(life, r.key.binary, req.Dir, req.CodexProfile)
		if err != nil {
			return err
		}
		r.acp = c
	}
	c := r.acp
	c.ctx = ctx
	stop := context.AfterFunc(ctx, r.stop)
	defer stop()
	if fresh {
		// Desktop installs the activity handler when the turn is accepted.
		if err := c.handshake(activityCapabilities()); err != nil {
			return err
		}
	}
	if warm {
		return nil
	}
	if c.id == "" {
		if err := c.load(req); err != nil {
			return err
		}
	} else if c.config != nil {
		// A config-only agent normally skips unchanged selections. Reconfirm
		// the model before dispatch so a dead transport can still be replaced.
		if err := c.sendConfig("model", c.config["model"].current); err != nil {
			return err
		}
	}
	if len(req.Images) > 0 && !c.images {
		return ErrIncompatible
	}
	// A round trip drains old events with prompting disabled. Only after
	// this succeeds may the new callbacks receive output.
	return c.selectModel(req.Model)
}

func (r *Runtime) orchestrate(ctx context.Context, binary string, req Request, emit func(string) error, binding [sha256.Size]byte) (id string, err error) {
	if r.stream != nil {
		if emit == nil {
			return "", nil
		}
		if r.stream.session != req.SessionID || (r.stream.stream.initialised && r.binding != binding) {
			r.reset()
		}
	}
	reused := r.stream != nil
	if !reused {
		r.stream, err = startOrchestrator(r.ctx, binary, req)
		if err != nil {
			return "", err
		}
	} else if !r.stream.stream.initialised {
		// Print mode loads its MCP configuration when the first input arrives.
		// The initial process can start before any tools are authorised.
		if err := writeOrchestratorTools(r.stream.dir, req); err != nil {
			r.reset()
			return "", err
		}
	}
	if emit == nil {
		return "", nil
	}
	r.binding = binding
	p := r.stream
	stop := context.AfterFunc(ctx, p.cancel)
	id, totals, err := p.prompt(ctx, req, emit, false)
	if !stop() || err != nil {
		r.reset()
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if r.ctx.Err() != nil {
			return "", r.ctx.Err()
		}
		// Only a failed write of zero bytes proves that the prompt was
		// never delivered. A partial write, EOF or lost result is terminal.
		if err == errStreamUnsent {
			if reused {
				return r.orchestrate(ctx, binary, req, emit, binding)
			}
			return "", ErrDisconnected
		}
		return "", err
	}
	if send := req.OnDeferredUsage; send != nil {
		var meterCtx context.Context
		meterCtx, r.stopMeter = context.WithCancel(r.ctx)
		dir := req.Dir
		r.meters.Add(1)
		go func() {
			defer r.meters.Done()
			defer func() { _ = recover() }()
			readOrchestratorUsage(meterCtx, p.binary, dir, id, totals, send)
		}()
	} else if req.OnUsage != nil {
		readOrchestratorUsage(ctx, p.binary, req.Dir, id, totals, req.OnUsage)
	}
	return id, nil
}
