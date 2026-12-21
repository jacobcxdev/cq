package codexdesktop

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"sort"
	"sync"
	"time"
)

const nativeMaxFrame = 2 * 1024 * 1024
const nativeMaxRequest = 1024 * 1024
const nativeTimeout = 35 * time.Second

// NativeEvaluator invokes the stock renderer inside the verified app process.
type NativeEvaluator interface {
	EvaluateAll(context.Context, string) ([]any, error)
}

type nativePipe struct {
	read, write   *os.File
	writing       chan struct{}
	mu            sync.Mutex
	sequence      uint64
	pending       map[float64]chan map[string]any
	done          chan struct{}
	windowChanged chan struct{}
}

func newNativePipe(read, write *os.File) *nativePipe {
	p := &nativePipe{
		read: read, write: write, writing: make(chan struct{}, 1),
		done: make(chan struct{}), windowChanged: make(chan struct{}, 1),
		pending: make(map[float64]chan map[string]any),
	}
	go p.readLoop()
	return p
}

func (p *nativePipe) readLoop() {
	defer func() { _ = recover(); close(p.done) }()
	r := bufio.NewReaderSize(p.read, 65536)
	attached := make(map[string]bool)
	var frame []byte
	dropping := false
	for {
		fragment, err := r.ReadSlice(0)
		if !dropping {
			if len(frame)+len(fragment) > nativeMaxFrame {
				frame = nil
				dropping = true
			} else {
				frame = append(frame, fragment...)
			}
		}
		if err == nil {
			if !dropping {
				var value map[string]any
				if json.Unmarshal(frame[:len(frame)-1], &value) == nil {
					if pickerWindowChanged(attached, value) {
						// Never wait on the reader that delivers our own replies.
						select {
						case p.windowChanged <- struct{}{}:
						default:
						}
					}
					p.mu.Lock()
					if id, ok := value["id"].(float64); ok {
						select {
						case p.pending[id] <- value:
						default:
						}
					}
					p.mu.Unlock()
				}
			}
			frame = nil
			dropping = false
		} else if !errors.Is(err, bufio.ErrBufferFull) {
			return
		}
	}
}

// Serialise the bytes of each command, leaving replies independent. A relay
// evaluation can await the network for longer than a new window's deadline.
func (p *nativePipe) writeCommand(ctx context.Context, data []byte) error {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, nativeTimeout)
		defer cancel()
	}
	select {
	case p.writing <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		<-p.writing
		return err
	}
	// The writer keeps this slot until the frame finishes, even if the caller leaves.
	return p.writeFrame(ctx, data)
}

func (p *nativePipe) call(ctx context.Context, method string, params map[string]any, session string) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.sequence++
	id := float64(p.sequence) // JSON numbers in the reader are decoded as float64.
	reply := make(chan map[string]any, 1)
	p.pending[id] = reply
	p.mu.Unlock()
	defer func() { p.mu.Lock(); delete(p.pending, id); p.mu.Unlock() }()
	if params == nil {
		params = map[string]any{}
	}
	value := map[string]any{"id": id, "method": method, "params": params}
	if session != "" {
		value["sessionId"] = session
	}
	data, err := json.Marshal(value)
	if err != nil || len(data)+1 > nativeMaxRequest {
		return nil, errors.New("native debugger command too large")
	}
	data = append(data, 0)
	if err := p.writeCommand(ctx, data); err != nil {
		return nil, errors.New("native debugger pipe unavailable")
	}
	select {
	case response := <-reply:
		result, ok := response["result"].(map[string]any)
		if response["error"] != nil || !ok {
			return nil, errors.New("native debugger command failed")
		}
		return result, nil
	case <-ctx.Done():
		return nil, errors.New("native debugger command timed out")
	case <-p.done:
		return nil, errors.New("native debugger pipe unavailable")
	}
}

// Desktop may restore the previous route when reopening the main window.
// Keep the exact app origin and entry point, including for restored windows.
// Desktop wraps /local/<thread> in initialRoute when a chat opens in its
// own window. A remote host's colon is encoded once by each URLSearchParams.
// Match the complete renderer URL, never an arbitrary initialRoute or query.
var nativeChatRendererURL = regexp.MustCompile(
	`^app://-/index\.html\?initialRoute=%2Flocal%2F` +
		`[0-9a-fA-F]{8}(?:-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}` +
		`(?:%3FhostId%3D[A-Za-z0-9_.-]+(?:%253A[A-Za-z0-9_.-]+)*(?:%26threadAccess%3Dshared)?)?$`)

func nativeRendererURL(raw any) bool {
	switch raw {
	case "app://-/index.html", "app://-/index.html?restoreLastRoute=on-focus",
		"app://-/index.html?restoreLastRoute=true", "app://-/index.html?restoreLastRoute=false",
		"app://-/index.html?restoreLastRoute=1", "app://-/index.html?restoreLastRoute=0":
		return true
	}
	address, ok := raw.(string)
	return ok && nativeChatRendererURL.MatchString(address)
}

func (p *nativePipe) rendererTargets(ctx context.Context) ([]string, error) {
	response, err := p.call(ctx, "Target.getTargets", nil, "")
	if err != nil {
		return nil, err
	}
	infos, ok := response["targetInfos"].([]any)
	if !ok {
		return nil, errors.New("native renderer unavailable")
	}
	var targets []string
	for _, info := range infos {
		t, ok := info.(map[string]any)
		if !ok {
			continue
		}
		id, _ := t["targetId"].(string)
		if t["type"] == "page" && nativeRendererURL(t["url"]) && id != "" {
			targets = append(targets, id)
		}
	}
	sort.Strings(targets)
	if len(targets) == 0 {
		return nil, errors.New("native renderer unavailable")
	}
	return targets, nil
}

func (p *nativePipe) evaluate(ctx context.Context, expression string, all bool) ([]any, error) {
	if expression == "" {
		return nil, errors.New("native debugger expression invalid")
	}
	ctx, cancel := context.WithTimeout(ctx, nativeTimeout)
	defer cancel()
	targets, err := p.rendererTargets(ctx)
	if err != nil {
		return nil, err
	}
	if !all {
		targets = targets[:1]
	}
	values := make([]any, 0, len(targets))
	for _, target := range targets {
		value, e := p.evaluateTarget(ctx, target, expression)
		if e != nil {
			if !all {
				return nil, e
			}
			value = map[string]any{"installed": false}
		}
		values = append(values, value)
	}
	return values, nil
}

func (p *nativePipe) evaluateTarget(ctx context.Context, target, expression string) (any, error) {
	attached, err := p.call(ctx, "Target.attachToTarget", map[string]any{"targetId": target, "flatten": true}, "")
	if err != nil {
		return nil, err
	}
	session, _ := attached["sessionId"].(string)
	if session == "" {
		return nil, errors.New("native renderer session unavailable")
	}
	defer func() {
		// A timed-out evaluation still owns an attached renderer session.
		detach, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_, _ = p.call(detach, "Target.detachFromTarget", map[string]any{"sessionId": session}, "")
	}()
	result, err := p.call(ctx, "Runtime.evaluate", map[string]any{"expression": expression, "awaitPromise": true, "returnByValue": true}, session)
	if err != nil {
		return nil, err
	}
	remote, ok := result["result"].(map[string]any)
	if result["exceptionDetails"] != nil || !ok {
		return nil, errors.New("native API invocation failed")
	}
	return remote["value"], nil
}
