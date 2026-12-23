package proxy

import (
	"context"
	"sync"
	"time"

	zaiprov "github.com/jacobcxdev/cq/internal/provider/zai"
)

// The exception identifies exactly one peak by its UTC end, including after
// a worker restart. An expired exception can never suppress another peak.
type zaiPeakPolicy struct {
	enabled   bool
	skipUntil int64
}

func (c *Config) zaiPeakPolicy() zaiPeakPolicy {
	if c == nil {
		return zaiPeakPolicy{}
	}
	return zaiPeakPolicy{enabled: c.ZAIHoldDuringPeak, skipUntil: c.ZAIPeakHoldSkipUntil}
}

func (p zaiPeakPolicy) holds(peak bool, end time.Time) bool {
	return peak && p.enabled && p.skipUntil != end.Unix()
}

// ZAIPeakHoldEnabledAt reports the effective setting, including a current pause.
func (c *Config) ZAIPeakHoldEnabledAt(now time.Time) bool {
	peak, end := zaiprov.CodingPeakAt(now)
	policy := c.zaiPeakPolicy()
	return policy.enabled && (!peak || policy.holds(peak, end))
}

// ZAIPeakHold publishes policy and its change signal together, so a request
// cannot miss a change between checking the policy and starting its wait.
type ZAIPeakHold struct {
	mu      sync.Mutex
	policy  zaiPeakPolicy
	changed chan struct{}
}

func NewZAIPeakHold(cfg *Config) *ZAIPeakHold {
	return &ZAIPeakHold{policy: cfg.zaiPeakPolicy(), changed: make(chan struct{})}
}

func (h *ZAIPeakHold) Update(cfg *Config) {
	next := cfg.zaiPeakPolicy()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.policy == next {
		return
	}
	h.policy = next
	if h.changed != nil {
		close(h.changed)
	}
	h.changed = make(chan struct{})
}

func (h *ZAIPeakHold) snapshot() (zaiPeakPolicy, <-chan struct{}) {
	if h == nil {
		return zaiPeakPolicy{}, nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.policy, h.changed
}

type zaiPeakHoldPingKey struct{}

// waitForZAIOffPeak queues only this dispatch. The caller retains ownership
// of cancellation and upstream response semantics while the queue is idle.
func (s *Server) waitForZAIOffPeak(ctx context.Context) (held bool, err error) {
	peakAt := s.zaiPeakAt
	if peakAt == nil {
		peakAt = zaiprov.CodingPeakAt
	}
	ping, _ := ctx.Value(zaiPeakHoldPingKey{}).(func() error)
	const pingInterval = 20 * time.Second
	for {
		if err := ctx.Err(); err != nil {
			return held, err
		}
		policy, changed := s.ZAIPeakHold.snapshot()
		if s.ZAIPeakHold == nil {
			policy = s.Config.zaiPeakPolicy()
		}
		now := time.Now()
		peak, end := peakAt(now)
		if !policy.holds(peak, end) {
			return held, nil
		}
		held = true
		wait := end.Sub(now)
		keepalive := ping != nil && wait > pingInterval
		if keepalive {
			wait = pingInterval
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return held, ctx.Err()
		case <-changed:
			timer.Stop()
		case <-timer.C:
			if keepalive && ctx.Err() == nil {
				if err := ping(); err != nil {
					return held, err
				}
			}
		}
	}
}
