package proxy

import (
	"sync"
	"time"
)

// A transparent socket can interleave named lanes. Responses within one
// lane are ordered, so each lane keeps its own bounded queue of requests.
type codexWSRequestTraces struct {
	mu       sync.Mutex
	lanes    map[string][]*codexWSRequestTrace
	pending  int
	overflow bool
}

type codexWSRequestTrace struct {
	work        *workloadAttempt
	diagnostics *routeDiagnostics
	measurement codexResponseMeasurement
}

func (traces *codexWSRequestTraces) add(diagnostics *routeDiagnostics, stream string, work *workloadAttempt) *codexWSRequestTrace {
	if stream == "\x00" {
		work.finish(time.Now(), "failed")
		return nil
	}
	traces.mu.Lock()
	defer traces.mu.Unlock()
	if traces.pending == 64 {
		// After a dropped request a later response could be attributed to
		// the wrong request in that lane. Stop correlation for this socket.
		traces.overflow = true
		for _, lane := range traces.lanes {
			for _, pending := range lane {
				pending.work.finish(time.Now(), "failed")
			}
		}
		traces.lanes = nil
	}
	if traces.overflow {
		work.finish(time.Now(), "failed")
		return nil
	}
	if traces.lanes == nil {
		traces.lanes = make(map[string][]*codexWSRequestTrace)
	}
	entry := &codexWSRequestTrace{diagnostics: diagnostics, work: work}
	traces.lanes[stream] = append(traces.lanes[stream], entry)
	traces.pending++
	return entry
}

func (traces *codexWSRequestTraces) observe(event CodexSSEObservation, receivedAt time.Time) (*routeDiagnostics, *CodexResponseMetrics) {
	traces.mu.Lock()
	defer traces.mu.Unlock()
	queue := traces.lanes[event.StreamID]
	if len(queue) == 0 {
		return nil, nil
	}
	active := queue[0]
	trace := active.diagnostics.trace
	trace.observe(event, receivedAt)
	metrics := active.measurement.observe(event, receivedAt)
	if !trace.hasTerminal() {
		return nil, nil
	}
	outcome := "failed"
	if event.Kind == CodexSSECompleted {
		outcome = "served"
		if active.work != nil {
			// The trace retains the upstream tier from a matching created or completed frame.
			active.work.confirmSpeed(receivedAt, trace.snapshot(receivedAt, false).ResponseServiceTier)
		}
	} else if event.Error.HardUsageLimit {
		outcome = "blocked"
	}
	active.work.finish(receivedAt, outcome)
	queue[0] = nil
	if len(queue) == 1 {
		delete(traces.lanes, event.StreamID)
	} else {
		traces.lanes[event.StreamID] = queue[1:]
	}
	traces.pending--
	return active.diagnostics, metrics
}

func (traces *codexWSRequestTraces) disconnect() []*routeDiagnostics {
	traces.mu.Lock()
	defer traces.mu.Unlock()
	var outstanding []*routeDiagnostics
	for _, queue := range traces.lanes {
		for _, remaining := range queue {
			remaining.work.finish(time.Now(), "failed")
			remaining.diagnostics.trace.endWithoutResponse("disconnected")
			outstanding = append(outstanding, remaining.diagnostics)
		}
	}
	traces.lanes = nil
	traces.overflow = true
	return outstanding
}
