package proxy

import (
	"context"
	"time"

	zaiprov "github.com/jacobcxdev/cq/internal/provider/zai"
)

type zaiPeakHoldPingKey struct{}

// waitForZAIOffPeak queues only this dispatch. The caller retains ownership
// of cancellation and upstream response semantics while the queue is idle.
func (s *Server) waitForZAIOffPeak(ctx context.Context) (held bool, err error) {
	if s.Config == nil || !s.Config.ZAIHoldDuringPeak {
		return false, nil
	}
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
		now := time.Now()
		peak, end := peakAt(now)
		if !peak {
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
		case <-timer.C:
			if keepalive && ctx.Err() == nil {
				if err := ping(); err != nil {
					return held, err
				}
			}
		}
	}
}
