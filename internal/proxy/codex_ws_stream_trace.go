package proxy

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// CodexTraceStream describes application progress and the associated local
// socket at an upstream read failure or during a long read.
type CodexTraceStream struct {
	FramesRead           int               `json:"frames_read"`
	FrameBytesRead       uint64            `json:"frame_bytes_read"`
	LastFrame            CodexSSEEventKind `json:"last_frame,omitempty"`
	LastFrameAt          *time.Time        `json:"last_frame_at,omitempty"`
	ResponseID           string            `json:"response_id,omitempty"`
	ReadWaitMS           int64             `json:"read_wait_ms,omitempty"`
	RelayBytesAtDispatch *uint64           `json:"relay_bytes_at_dispatch,omitempty"`
	RelayBytesRead       *uint64           `json:"relay_bytes_read,omitempty"`
	SocketAtDispatch     *CodexTraceSocket `json:"socket_at_dispatch,omitempty"`
	Socket               *CodexTraceSocket `json:"socket,omitempty"`
}

type codexWSStreamTrace struct {
	conn         websocketRelayConn
	mu           sync.Mutex
	progress     CodexTraceStream
	lastFrameAt  time.Time
	stage        string
	stageStarted time.Time
	sawDelta     bool
}

func newCodexWSStreamTrace(ctx context.Context, conn websocketRelayConn) *codexWSStreamTrace {
	if trace := codexTraceFromContext(ctx); trace == nil || trace.writer == nil {
		return nil
	}
	progress := CodexTraceStream{SocketAtDispatch: snapshotCodexWSSocket(conn)}
	if received, ok := codexWSEgressBytesRead(conn); ok {
		progress.RelayBytesAtDispatch = &received
	}
	return &codexWSStreamTrace{conn: conn, progress: progress}
}

func (trace *codexWSStreamTrace) received(read codexWSUpstreamRead) {
	if trace == nil {
		return
	}
	trace.mu.Lock()
	defer trace.mu.Unlock()
	trace.stage = "process"
	trace.stageStarted = read.readAt
	trace.progress.FramesRead++
	trace.progress.FrameBytesRead += uint64(len(read.payload))
	trace.progress.LastFrame = ""
	trace.lastFrameAt = read.readAt
}

func (trace *codexWSStreamTrace) processed(read codexWSUpstreamRead, result codexWSLifecycleResult) (*time.Time, string) {
	if trace == nil {
		return nil, ""
	}
	trace.mu.Lock()
	defer trace.mu.Unlock()
	trace.progress.LastFrame = result.Kind
	var responseID string
	if result.Kind == CodexSSECreated && codexTraceValidResponseID(result.ResponseID) {
		responseID = result.ResponseID
		trace.progress.ResponseID = responseID
	}
	firstDelta := result.Kind == CodexSSEDelta && !trace.sawDelta
	trace.sawDelta = trace.sawDelta || firstDelta
	if trace.progress.FramesRead == 1 || result.Kind == CodexSSECreated || firstDelta || time.Since(read.readAt) >= 100*time.Millisecond {
		at := read.readAt.UTC()
		return &at, responseID
	}
	return nil, responseID
}

func (trace *codexWSStreamTrace) progressLocked(readStarted time.Time) CodexTraceStream {
	progress := trace.progress
	if !trace.lastFrameAt.IsZero() {
		at := trace.lastFrameAt.UTC()
		progress.LastFrameAt = &at
	}
	if !readStarted.IsZero() {
		progress.ReadWaitMS = time.Since(readStarted).Milliseconds()
	}
	return progress
}

func (trace *codexWSStreamTrace) snapshot(readStarted time.Time) *CodexTraceStream {
	if trace == nil {
		return nil
	}
	trace.mu.Lock()
	progress := trace.progressLocked(readStarted)
	trace.mu.Unlock()
	trace.sampleTransport(&progress)
	return &progress
}

func (trace *codexWSStreamTrace) sampleTransport(progress *CodexTraceStream) {
	progress.Socket = snapshotCodexWSSocket(trace.conn)
	if received, ok := codexWSEgressBytesRead(trace.conn); ok {
		progress.RelayBytesRead = &received
	}
}

func codexTraceValidResponseID(id string) bool {
	suffix, ok := strings.CutPrefix(id, "resp_")
	if !ok || suffix == "" || len(id) > 128 {
		return false
	}
	for _, c := range suffix {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func (trace *codexWSStreamTrace) setStage(stage string, started time.Time) {
	if trace != nil {
		trace.mu.Lock()
		trace.stage = stage
		trace.stageStarted = started
		trace.mu.Unlock()
	}
}

// watch reports at most one prolonged stage per dispatched turn. It owns its
// timer and joins before the connection can be reused, without changing the
// application read deadline.
func (trace *codexWSStreamTrace) watch(ctx context.Context, peer *codexWSPeerProbe, after time.Duration) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = recover() }()
		timer := time.NewTimer(after)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			trace.mu.Lock()
			stage, started := trace.stage, trace.stageStarted
			remaining := after
			if !started.IsZero() {
				remaining = after - time.Since(started)
			}
			if remaining > 0 {
				trace.mu.Unlock()
				timer.Reset(remaining)
				continue
			}
			var readStarted time.Time
			if stage == "read" {
				readStarted = started
			}
			progress := trace.progressLocked(readStarted)
			trace.mu.Unlock()
			trace.sampleTransport(&progress)
			emitCodexTrace(ctx, CodexTraceEvent{
				Phase: "upstream_stall", Stage: stage, Outcome: "waiting",
				LatencyMS: time.Since(started).Milliseconds(), Stream: &progress,
			})
			if peer != nil && stage == "read" && ctx.Err() == nil {
				trace.mu.Lock()
				stillWaiting := trace.stage == stage && trace.stageStarted == started
				trace.mu.Unlock()
				if stillWaiting {
					peer.check(ctx)
				}
			}
			return
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

type codexWSPongConn interface {
	websocketRelayConn
	PongHandler() func(string) error
	SetPongHandler(func(string) error)
}

type codexWSPeerProbe struct {
	conn   codexWSPongConn
	active atomic.Pointer[codexWSPing]
}

type codexWSPing struct {
	token string
	pong  chan time.Time
}

func newCodexWSPeerProbe(upstreamID string, conn websocketRelayConn) *codexWSPeerProbe {
	ws, ok := conn.(codexWSPongConn)
	if !ok || upstreamID == "" {
		return nil
	}
	probe := &codexWSPeerProbe{conn: ws}
	previous := ws.PongHandler()
	ws.SetPongHandler(func(value string) error {
		if ping := probe.active.Load(); ping != nil && value == ping.token {
			select {
			case ping.pong <- time.Now():
			default:
			}
		}
		return previous(value)
	})
	return probe
}

func (probe *codexWSPeerProbe) check(ctx context.Context) {
	ping := &codexWSPing{token: newCodexTraceID("ping"), pong: make(chan time.Time, 1)}
	probe.active.Store(ping)
	defer probe.active.Store(nil)
	start := time.Now()
	if err := probe.conn.WriteControl(websocket.PingMessage, []byte(ping.token), start.Add(codexWSControlWriteTimeout)); err != nil {
		emitCodexTrace(ctx, CodexTraceEvent{Phase: "upstream_liveness", Outcome: "ping_write_error", LatencyMS: time.Since(start).Milliseconds()})
		return
	}
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case pongAt := <-ping.pong:
		emitCodexTrace(ctx, CodexTraceEvent{Phase: "upstream_liveness", Outcome: "pong", LatencyMS: pongAt.Sub(start).Milliseconds()})
	case <-timer.C:
		emitCodexTrace(ctx, CodexTraceEvent{Phase: "upstream_liveness", Outcome: "no_pong", LatencyMS: time.Since(start).Milliseconds()})
	case <-ctx.Done():
		// A completed read or shutdown can end observation before a Pong.
	}
}
