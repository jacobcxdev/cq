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
	diagnostics *routeDiagnostics
	measurement codexResponseMeasurement
}

func (traces *codexWSRequestTraces) add(diagnostics *routeDiagnostics, stream string) {
	if stream == "\x00" {
		return
	}
	traces.mu.Lock()
	defer traces.mu.Unlock()
	if traces.pending == 64 {
		// After a dropped request a later response could be attributed to
		// the wrong request in that lane. Stop correlation for this socket.
		traces.overflow = true
		traces.lanes = nil
	}
	if traces.overflow {
		return
	}
	if traces.lanes == nil {
		traces.lanes = make(map[string][]*codexWSRequestTrace)
	}
	traces.lanes[stream] = append(traces.lanes[stream], &codexWSRequestTrace{diagnostics: diagnostics})
	traces.pending++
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
			remaining.diagnostics.trace.endWithoutResponse("disconnected")
			outstanding = append(outstanding, remaining.diagnostics)
		}
	}
	return outstanding
}
