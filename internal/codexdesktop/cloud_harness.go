package codexdesktop

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/harness"
)

type cloudHarnessReceiptStore interface {
	Acquire(string) (fsutil.ExclusiveLock, error)
	Load(string) (harness.Receipt, error)
	Save(harness.Receipt) error
}

type cloudHarnessGatewayTransport interface {
	Write(string, []byte) error
	ResumeParams(string, string) cloudMessage
	ResumeSources(string) []string
}

// The launcher owns the native connection. Config is changed only at an idle
// boundary, by releasing and immediately resuming that same subscription.
type cloudHarness struct {
	b        *cloudBridge
	op       sync.Mutex
	receipts sync.Mutex
	mu       sync.Mutex
	threads  map[string]*cloudHarnessThread
	requests map[string]cloudHarnessRequest
	calls    map[string]chan cloudMessage
	prefix   string
	sequence uint64
	wake     chan struct{}
	gateway  cloudHarnessGatewayTransport
}

type cloudHarnessThread struct {
	route                *desktopRoute
	routeUnverified      bool
	switchClosed         chan struct{}
	appToolsTimedOut     bool
	appToolsRetried      bool
	boundModel           string
	selectedModel        string
	id, model, cwd       string
	baseline             cloudMessage
	settings             cloudMessage
	fullConfig           cloudMessage
	fullConfigCwd        string
	minimal              bool
	active, owned        bool
	subscriptions        map[string]bool
	desktopRefresh       chan struct{}
	sourceEpoch          uint64
	lastAttemptEpoch     uint64
	pendingTurns         int
	pendingSettings      int
	completedTurnID      string
	activeTurnID         string
	activityRevision     uint64
	awaitingRollout      bool
	ephemeral            bool
	selection            harness.Selection
	refresh              bool
	failureKey           string
	failure              *harness.ApplicationFailure
	attemptedContext     *harness.ApplicationContext
	retryNonce           string
	retryPending         bool
	reportedPending      string
	lease                fsutil.ExclusiveLock
	receiptState         string
	plugins              []string
	pluginsKnown         bool
	restorePlugins       bool
	diverged             bool
	handoffReceipt       *harness.Receipt
	profilePlan          *cloudHarnessProfilePlan
	profileManaged       bool
	profileFingerprint   string
	profileRefresh       bool
	profileNeedsSettings bool
	pendingProfile       *cloudHarnessProfilePlan
	appliedPlugins       []string
	runtimeIssues        []string
	runtimeConfig        cloudMessage
	goalHold             *harness.GoalHold
	goalHoldLoaded       bool
	goalHoldAttempt      string
	goalCreatedAt        int64
	goalHoldExternal     bool
	goalMutationPending  bool
	goalYieldResult      *bool
	goalAPIUnavailable   bool
}

type cloudHarnessRequest struct {
	nativeParent  *geminiRPC
	method        string
	params        cloudMessage
	selection     harness.Selection
	minimal       bool
	fullConfig    cloudMessage
	fullConfigCwd string
	profilePlan   *cloudHarnessProfilePlan
}

func newCloudHarness(b *cloudBridge) *cloudHarness {
	if b.deps.readHarnessPolicy == nil && b.deps.readHarnessContextPolicy == nil {
		return nil
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil
	}
	return &cloudHarness{b: b, threads: make(map[string]*cloudHarnessThread), requests: make(map[string]cloudHarnessRequest), calls: make(map[string]chan cloudMessage), prefix: "cq-harness/" + hex.EncodeToString(nonce[:]) + "/", wake: make(chan struct{}, 1)}
}

func (h *cloudHarness) run() {
	defer h.b.workers.Done()
	h.b.guard("harness", func() {
		interval := h.b.deps.statusInterval
		if interval <= 0 || interval > 2*time.Second {
			interval = 2 * time.Second
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-h.b.ctx.Done():
				return
			case <-ticker.C:
			case <-h.wake:
			}
			h.mu.Lock()
			ids := make([]string, 0, len(h.threads))
			for id, t := range h.threads {
				if t.owned || t.lease != nil {
					ids = append(ids, id)
				}
			}
			h.mu.Unlock()
			for _, id := range ids {
				if h.b.ctx.Err() != nil {
					break
				}
				h.refreshAndReconcile(id)
				h.recoverAppTools(id)
			}
		}
	})
}

func (h *cloudHarness) refreshAndReconcile(id string) {
	// A native status read can wait for the RPC deadline. Keep that wait
	// outside the operation lock used to prepare foreground requests.
	read, err := h.readActivity(id)
	h.op.Lock()
	defer h.op.Unlock()
	if h.b.ctx.Err() != nil || !h.applyActivity(id, read, true) {
		return
	}
	if err == nil {
		_ = h.reconcile(id, "", "")
		return
	}
	h.mu.Lock()
	held := h.threads[id] != nil && h.threads[id].goalHold != nil
	h.mu.Unlock()
	if held {
		// A failed activity probe cannot qualify a reload. Release
		// our verified hold so it does not block native goal work.
		restoreErr := h.finishGoalHold(id, true)
		h.mu.Lock()
		pending := h.threads[id] != nil && h.threads[id].goalHold != nil
		h.mu.Unlock()
		reason, code := cloudHarnessFailureReason(err)
		h.b.event(map[string]any{"harness_activity_read_failed": true, "thread_id": id, "reason": reason, "native_code": code, "goal_restore_failed": restoreErr != nil, "goal_restore_pending": pending})
	}
}

func (h *cloudHarness) signal() {
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

func (h *cloudHarness) goalYieldFinished(id string, success bool) error {
	h.mu.Lock()
	if thread := h.threads[id]; thread != nil {
		thread.goalYieldResult = &success
	}
	h.mu.Unlock()
	return h.retryGoalYield(id)
}

func (h *cloudHarness) retryGoalYield(id string) error {
	h.mu.Lock()
	thread := h.threads[id]
	var result *bool
	if thread != nil {
		result = thread.goalYieldResult
	}
	h.mu.Unlock()
	if result == nil {
		return nil
	}
	if err := h.completeGoalYield(id, *result); err != nil {
		return err
	}
	h.mu.Lock()
	if thread.goalYieldResult == result {
		thread.goalYieldResult = nil
		thread.goalMutationPending = false
		if thread.pendingSettings > 0 {
			thread.pendingSettings--
		}
	}
	h.mu.Unlock()
	return nil
}

func (h *cloudHarness) close() {
	if h == nil {
		return
	}
	h.mu.Lock()
	var leases []fsutil.ExclusiveLock
	for _, thread := range h.threads {
		if thread.lease != nil {
			leases = append(leases, thread.lease)
			thread.lease = nil
		}
	}
	h.mu.Unlock()
	for _, lease := range leases {
		_ = lease.Close()
	}
}

// Restore while the native reader is still available. Abrupt exits leave the
// durable receipt for the next controller holding this chat's lease.
func (h *cloudHarness) restoreGoalHolds() {
	if h == nil {
		return
	}
	h.op.Lock()
	defer h.op.Unlock()
	h.mu.Lock()
	var ids []string
	for id, thread := range h.threads {
		if thread.goalHold != nil {
			ids = append(ids, id)
		}
	}
	h.mu.Unlock()
	for _, id := range ids {
		if err := h.finishGoalHold(id, true); err != nil {
			h.b.event(map[string]any{"event": "harness_goal_restore_failed", "reason": "shutdown"})
		}
	}
}

func (h *cloudHarness) release(id string) {
	h.mu.Lock()
	thread := h.threads[id]
	var lease fsutil.ExclusiveLock
	if thread != nil {
		lease = thread.lease
		thread.lease = nil
	}
	h.mu.Unlock()
	if lease != nil {
		_ = lease.Close()
	}
}

func cloudHarnessPluginEqual(first, second []string) bool {
	first = slices.Clone(first)
	second = slices.Clone(second)
	slices.Sort(first)
	slices.Sort(second)
	return slices.Equal(first, second)
}

// The same per-chat lease is shared with the stock-Desktop plugin controller.
// A handoff may restore its baseline only while the observed values still match
// its last applied values; intervening user choices are never overwritten.
func (h *cloudHarness) acquire(id string) error {
	store := h.b.deps.harnessReceipts
	if store == nil {
		return nil
	}
	h.mu.Lock()
	thread := h.threads[id]
	if thread == nil || !thread.owned || thread.lease != nil {
		h.mu.Unlock()
		return nil
	}
	h.mu.Unlock()
	lease, err := store.Acquire(id)
	if err != nil {
		return errors.New("this chat's harness is owned by another controller")
	}
	receipt, err := store.Load(id)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		_ = lease.Close()
		return errors.New("native harness receipt unavailable")
	}
	h.mu.Lock()
	thread = h.threads[id]
	if thread == nil || !thread.owned {
		h.mu.Unlock()
		_ = lease.Close()
		return nil
	}
	thread.lease = lease
	thread.goalHold = receipt.GoalHold
	thread.goalAPIUnavailable = slices.Contains(receipt.Issues, "native_goal_api_unavailable")
	thread.goalHoldLoaded = true
	recoverable := receipt.State == "applied" || receipt.State == "partial" || receipt.State == "prepared" || receipt.State == "pending"
	// Full-mode plugin choices survive the broker. Even a failed assembly can
	// have applied exclusions before its cold resume failed.
	recoverable = recoverable || (receipt.Mode == "full" && receipt.State == "failed")
	if err == nil && (receipt.Mode == "plugins" || receipt.Mode == "full") && recoverable {
		matches := cloudHarnessPluginEqual(thread.plugins, receipt.AppliedPlugins) || cloudHarnessPluginEqual(thread.plugins, receipt.BaselinePlugins)
		if receipt.State == "prepared" || receipt.State == "pending" {
			matches = matches || cloudHarnessPluginEqual(thread.plugins, receipt.PendingPlugins)
		}
		if !thread.pluginsKnown || !matches {
			thread.diverged = true
			thread.handoffReceipt = &receipt
		} else {
			thread.baseline["disabledPluginIds"] = cloudHarnessRaw(receipt.BaselinePlugins)
			thread.restorePlugins = true
		}
	}
	h.mu.Unlock()
	return nil
}

func (h *cloudHarness) record(id string, selection harness.Selection, state string) error {
	h.receipts.Lock()
	defer h.receipts.Unlock()
	h.mu.Lock()
	thread := h.threads[id]
	if thread == nil {
		h.mu.Unlock()
		return nil
	}
	baseline := []string{}
	_ = json.Unmarshal(thread.baseline["disabledPluginIds"], &baseline)
	plugins := slices.Clone(thread.plugins)
	model, cwd := thread.model, thread.cwd
	var failure *harness.ApplicationFailure
	var attemptedContext *harness.ApplicationContext
	if thread.retryPending && (state == "pending" || state == "prepared") {
		attemptedContext = thread.attemptedContext
	}
	if state == "failed" {
		failure = thread.failure
		attemptedContext = thread.attemptedContext
	} else {
		thread.failure = nil
		if state != "pending" && state != "prepared" {
			thread.attemptedContext = nil
		}
	}
	if state == "prepared" {
		thread.retryPending = false
	}
	var unsupported []string
	issues := slices.Clone(thread.runtimeIssues)
	if thread.goalAPIUnavailable {
		issues = append(issues, "native_goal_api_unavailable")
		if state == "applied" {
			state = "partial"
		}
	}
	var goalHold *harness.GoalHold
	if thread.goalHold != nil {
		copy := *thread.goalHold
		goalHold = &copy
		if state == "applied" || state == "partial" {
			issue := "native_goal_resume_pending"
			if thread.goalHold.UpdatedAt == 0 {
				issue = "native_goal_restore_ambiguous"
			}
			issues = append(issues, issue)
			state = "partial"
		}
	}
	var pendingPlugins []string
	recordedPlan := thread.profilePlan
	if thread.pendingProfile != nil {
		recordedPlan = thread.pendingProfile
	}
	if recordedPlan != nil {
		unsupported = slices.Clone(recordedPlan.unsupported)
		issues = append(issues, recordedPlan.issues...)
		if state == "prepared" {
			pendingPlugins = slices.Clone(recordedPlan.plugins)
		}
	}
	if state == "applied" && len(thread.runtimeIssues) > 0 {
		state = "partial"
	}
	h.mu.Unlock()
	if store := h.b.deps.harnessReceipts; store != nil {
		receipt := harness.Receipt{Version: 1, ChatID: id, Mode: "full", Profile: selection.Profile, Source: selection.Source, State: state, BaselinePlugins: baseline, AppliedPlugins: plugins, PendingPlugins: pendingPlugins, UpdatedAt: time.Now().UTC(), Fingerprint: selection.Fingerprint, Model: model, Cwd: cwd, AttemptedContext: attemptedContext, Unsupported: unsupported, Issues: issues, Failure: failure, GoalHold: goalHold, RetrySupported: true}
		if err := store.Save(receipt); err != nil {
			h.event(id, selection, "failed")
			return errors.New("native harness receipt could not be saved")
		}
	}
	h.mu.Lock()
	if thread = h.threads[id]; thread != nil {
		thread.receiptState = state
		thread.selection = selection
	}
	h.mu.Unlock()
	if state != "prepared" {
		h.event(id, selection, state)
	}
	return nil
}

func cloudHarnessString(message cloudMessage, key string) string {
	var value string
	_ = json.Unmarshal(message[key], &value)
	return value
}
func cloudHarnessObject(raw json.RawMessage) cloudMessage {
	var value cloudMessage
	_ = json.Unmarshal(raw, &value)
	if value == nil {
		return make(cloudMessage)
	}
	return value
}
func cloudHarnessClone(value cloudMessage) cloudMessage {
	result := make(cloudMessage, len(value))
	for key, raw := range value {
		result[key] = bytes.Clone(raw)
	}
	return result
}
func cloudHarnessRaw(value any) json.RawMessage { raw, _ := json.Marshal(value); return raw }

func cloudHarnessID(raw json.RawMessage) string {
	var id any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&id) != nil {
		return string(raw)
	}
	return string(cloudHarnessRaw(id))
}

func cloudHarnessModel(params cloudMessage) string {
	if model := cloudHarnessString(params, "model"); model != "" {
		return model
	}
	if model := cloudHarnessString(cloudHarnessObject(params["config"]), "model"); model != "" {
		return model
	}
	mode := cloudHarnessObject(params["collaborationMode"])
	return cloudHarnessString(cloudHarnessObject(mode["settings"]), "model")
}

func cloudHarnessRequestedModel(params cloudMessage) string {
	mode := cloudHarnessObject(params["collaborationMode"])
	if model := cloudHarnessString(cloudHarnessObject(mode["settings"]), "model"); model != "" {
		return model
	}
	return cloudHarnessModel(params)
}

// prepare runs on the input goroutine, never on the native output reader. Native
// responses continue flowing while a private config/reload RPC is in flight.
func (h *cloudHarness) prepare(request cloudMessage, raw []byte) ([]byte, error) {
	return h.prepareFrom("stdio", request, raw)
}

// These requests can start work while an idle recovery is probing the
// thread. Track them through acknowledgement just like a direct prompt.
func cloudHarnessSubmission(method string) bool {
	return method == "turn/start" || method == "thread/queue/add" || method == "thread/queue/start" || method == "thread/compact/start"
}

// A remote-control client has its own native subscription and request-ID space.
func (h *cloudHarness) prepareFrom(source string, request cloudMessage, raw []byte) ([]byte, error) {
	if h == nil {
		return raw, nil
	}
	if source != "stdio" {
		request, raw = h.b.prepareDesktopRequest(request, raw)
		if g := h.b.deps.gemini; g != nil {
			forward, delegated, err := h.b.prepareDesktopModel(source, g, request, raw)
			if err != nil {
				return nil, err
			}
			if delegated {
				request = cloudHarnessObject(forward)
			}
			raw = forward
		}
	}
	forward, err := h.prepareProfile(source, request, raw)
	if err == nil && len(request["id"]) != 0 {
		switch request.method() {
		case "thread/start", "thread/resume", "thread/fork":
			// Only modify the wire copy. A subsequent model switch must
			// start from the caller's own namespace configuration.
			frame := cloudHarnessObject(forward)
			params := cloudHarnessObject(frame["params"])
			if h.directDesktopTools(params) {
				forward = geminiMessage(frame, params)
			}
		}
	}
	return forward, err
}

func (h *cloudHarness) prepareProfile(source string, request cloudMessage, raw []byte) ([]byte, error) {
	method := request.method()
	fork := method == "thread/fork" && desktopUsesACP(cloudHarnessModel(cloudHarnessObject(request["params"])))
	if !fork && method != "thread/start" && method != "thread/resume" && !cloudHarnessSubmission(method) && method != "thread/settings/update" && method != "thread/unsubscribe" && method != "thread/archive" && method != "thread/goal/set" && method != "thread/goal/clear" {
		return raw, nil
	}
	if len(request["id"]) == 0 {
		return raw, nil
	}
	h.op.Lock()
	defer h.op.Unlock()
	params := cloudHarnessObject(request["params"])
	id := cloudThreadID(request["params"])
	defer func() {
		// A background read can start while preparation is in progress.
		// Invalidate it before releasing the operation lock.
		h.mu.Lock()
		if thread := h.threads[id]; thread != nil {
			thread.activityRevision++
		}
		h.mu.Unlock()
	}()
	if method == "thread/goal/set" || method == "thread/goal/clear" {
		h.mu.Lock()
		thread := h.threads[id]
		busy := thread != nil && thread.goalMutationPending
		h.mu.Unlock()
		if busy {
			return nil, errors.New("native goal mutation already pending")
		}
		status := cloudHarnessString(params, "status")
		if err := h.beginGoalYield(id, method == "thread/goal/clear" || status != "" && status != "active"); err != nil {
			return nil, err
		}
	}
	if method == "thread/unsubscribe" || method == "thread/archive" {
		h.mu.Lock()
		thread := h.threads[id]
		last := thread != nil && (method == "thread/archive" || len(thread.subscriptions) <= 1)
		h.mu.Unlock()
		if last {
			if err := h.finishGoalHold(id, true); err != nil {
				return nil, err
			}
		}
	}
	pending := cloudHarnessRequest{method: method}
	if source != "stdio" && h.b != nil && h.b.deps.gemini != nil {
		pending.nativeParent = h.gatewayParent(method, id, params)
		if pending.nativeParent != nil && method != "turn/start" {
			raw = geminiMessage(request, params)
		}
	}
	pending.params = cloudHarnessClone(params)
	if method == "thread/start" || fork {
		model, cwd := cloudHarnessModel(params), cloudHarnessString(params, "cwd")
		if cwd == "" {
			if current, err := os.Getwd(); err == nil {
				cwd = current
			}
		}
		policy, err := h.readPolicy(cwd)
		if model != "" && !strings.HasPrefix(strings.ToLower(model), "glm-") && (err != nil || policy.Version != 2) {
			pending.selection = harness.Selection{Profile: harness.Full, Source: "model"}
			h.mu.Lock()
			h.requests[cloudHarnessRequestKey(source, request["id"])] = pending
			h.mu.Unlock()
			return raw, nil
		}
		if err != nil {
			return nil, errors.New("harness policy unavailable")
		}
		var native cloudMessage
		if policy.Enabled && model == "" {
			native, err = h.config(cwd)
			if err != nil {
				return nil, err
			}
			model = cloudHarnessString(cloudHarnessObject(native["config"]), "model")
		}
		pending.selection = policy.Resolve(model, cwd, "")
		if policy.Version == 2 && pending.selection.Managed {
			if native == nil {
				native, err = h.config(cwd)
				if err != nil {
					return nil, err
				}
			}
			snapshot := cloudHarnessThread{model: model, cwd: cwd, baseline: cloudHarnessClone(params)}
			plan, baseline, err := h.profilePlan(policy.ResolveEffective(model, cwd, ""), native, snapshot)
			if err != nil {
				return nil, err
			}
			pending.fullConfig = baseline
			pending.fullConfigCwd = cwd
			pending.profilePlan = &plan
			updated := cloudHarnessClone(params)
			updated["config"] = cloudHarnessRaw(plan.config)
			message := cloudHarnessClone(request)
			message["params"] = cloudHarnessRaw(updated)
			raw = append(cloudHarnessRaw(message), '\n')
		} else if pending.selection.Managed && pending.selection.Profile == harness.Minimal {
			if native == nil {
				native, err = h.config(cwd)
				if err != nil {
					return nil, err
				}
			}
			pending.fullConfig, err = h.baselineConfig(native, params["config"], "")
			if err != nil {
				return nil, err
			}
			pending.fullConfigCwd = cwd
			updated := cloudHarnessClone(params)
			updated["config"] = cloudHarnessRaw(cloudHarnessMinimalConfig(native, cloudHarnessRaw(pending.fullConfig)))
			message := cloudHarnessClone(request)
			message["params"] = cloudHarnessRaw(updated)
			raw = append(cloudHarnessRaw(message), '\n')
			pending.minimal = true
		}
	} else if method == "turn/start" {
		h.mu.Lock()
		if thread := h.threads[id]; thread != nil {
			if thread.routeUnverified {
				h.mu.Unlock()
				return nil, errDesktopSwitch
			}
			thread.profileRefresh = true
			// A new turn can arrive before the previous completion notice.
			// Recheck pending policy against native state before dispatch.
			if thread.owned && thread.active && thread.receiptState == "pending" && thread.pendingTurns == 0 && thread.pendingSettings == 0 {
				thread.refresh = true
			}
		}
		h.mu.Unlock()
		// A completion from another subscribed source can invalidate a read
		// while it is in flight. Bound retries before admitting the next turn.
		stale := false
		for range 3 {
			if err := h.refresh(id); err != nil {
				return nil, errors.New("native harness current model unavailable")
			}
			h.mu.Lock()
			stale = h.threads[id] != nil && h.threads[id].refresh
			h.mu.Unlock()
			if !stale {
				break
			}
		}
		if !stale {
			if err := h.reconcile(id, cloudHarnessRequestedModel(params), cloudHarnessString(params, "cwd")); err != nil {
				return nil, err
			}
		}
	}
	h.mu.Lock()
	if cloudHarnessSubmission(method) {
		if thread := h.threads[cloudThreadID(request["params"])]; thread != nil {
			thread.pendingTurns++
		}
	}
	h.requests[cloudHarnessRequestKey(source, request["id"])] = pending
	if method == "thread/settings/update" || method == "thread/goal/set" || method == "thread/goal/clear" {
		if thread := h.threads[cloudThreadID(request["params"])]; thread != nil {
			thread.pendingSettings++
			if method != "thread/settings/update" {
				thread.goalMutationPending = true
			}
		}
	}
	h.mu.Unlock()
	return raw, nil
}

func (h *cloudHarness) config(cwd string) (cloudMessage, error) {
	params := map[string]any{"includeLayers": true}
	if cwd != "" {
		params["cwd"] = cwd
	}
	result, err := h.call("config/read", params)
	if err != nil {
		return nil, err
	}
	var config cloudMessage
	var layers []cloudMessage
	if json.Unmarshal(result["config"], &config) != nil || config == nil || json.Unmarshal(result["layers"], &layers) != nil || layers == nil {
		return nil, errors.New("native harness configuration layers unavailable")
	}
	return result, nil
}

func cloudHarnessConfigValue(object cloudMessage, path []string) json.RawMessage {
	if len(path) >= 2 && path[0] == "mcp_servers" {
		field := strings.Join(path[2:], ".")
		quoted, literal := "mcp_servers."+string(cloudHarnessRaw(path[1])), "mcp_servers.'"+path[1]+"'"
		if field != "" {
			quoted += "." + field
			literal += "." + field
		}
		for _, key := range []string{cloudHarnessMCPKey(path[1], field), quoted, literal} {
			if value, ok := object[key]; ok {
				return value
			}
		}
		for key, value := range object {
			if name, property, ok := cloudHarnessMCPPath(key); ok && name == path[1] && property == field {
				return value
			}
		}
	} else if value, ok := object[strings.Join(path, ".")]; ok {
		return value
	}
	current := object
	for index, key := range path {
		value, ok := current[key]
		if !ok {
			return nil
		}
		if index == len(path)-1 {
			return value
		}
		current = cloudHarnessObject(value)
	}
	return nil
}

// Only the server segment of a dotted override needs decoding. Native
// config/read still supplies the configuration; this is not a TOML parser.
func cloudHarnessMCPPath(key string) (name, property string, ok bool) {
	if !strings.HasPrefix(key, "mcp_servers.") {
		return "", "", false
	}
	tail := strings.TrimPrefix(key, "mcp_servers.")
	if tail == "" {
		return "", "", false
	}
	var rest string
	switch tail[0] {
	case '"':
		quoted, err := strconv.QuotedPrefix(tail)
		if err != nil {
			return "", "", false
		}
		name, err = strconv.Unquote(quoted)
		if err != nil {
			return "", "", false
		}
		rest = tail[len(quoted):]
	case '\'':
		end := strings.IndexByte(tail[1:], '\'')
		if end < 0 {
			return "", "", false
		}
		name = tail[1 : end+1]
		rest = tail[end+2:]
	default:
		if dot := strings.IndexByte(tail, '.'); dot >= 0 {
			name, rest = tail[:dot], tail[dot:]
		} else {
			name = tail
		}
	}
	if name == "" || (rest != "" && !strings.HasPrefix(rest, ".")) {
		return "", "", false
	}
	return name, strings.TrimPrefix(rest, "."), true
}

func cloudHarnessMCPKey(name, property string) string {
	bare := name != ""
	for _, character := range name {
		if !(character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' || character >= '0' && character <= '9' || character == '_' || character == '-') {
			bare = false
			break
		}
	}
	if !bare {
		name = string(cloudHarnessRaw(name))
	}
	key := "mcp_servers." + name
	if property != "" {
		key += "." + property
	}
	return key
}

// Desktop can supply a whole-server table in the same override map. Keep its
// enabled flag consistent with the leaf override, irrespective of native map order.
func cloudHarnessSetMCPEnabled(config cloudMessage, name string, enabled bool) {
	for key, raw := range config {
		if key == "mcp_servers" {
			servers := cloudHarnessObject(raw)
			if server, present := servers[name]; present {
				definition := cloudHarnessObject(server)
				definition["enabled"] = cloudHarnessRaw(enabled)
				servers[name] = cloudHarnessRaw(definition)
				config[key] = cloudHarnessRaw(servers)
			}
			continue
		}
		server, property, ok := cloudHarnessMCPPath(key)
		if !ok || server != name {
			continue
		}
		if property == "" {
			definition := cloudHarnessObject(raw)
			definition["enabled"] = cloudHarnessRaw(enabled)
			config[key] = cloudHarnessRaw(definition)
		} else if property == "enabled" {
			delete(config, key)
		}
	}
	config[cloudHarnessMCPKey(name, "enabled")] = cloudHarnessRaw(enabled)
}

// The merged native values include effective MCP enabled defaults. Raw layers
// cover additional server definitions; origins select the winning layer when
// typed config omits a setting. Conflicting un-attributed values fail closed.
func cloudHarnessBaselineBool(native cloudMessage, original cloudMessage, path []string) (bool, bool, error) {
	decode := func(raw json.RawMessage) (bool, bool, error) {
		if len(raw) == 0 {
			return false, false, nil
		}
		var value bool
		if json.Unmarshal(raw, &value) != nil {
			return false, false, errors.New("native harness baseline setting is not boolean")
		}
		return value, true, nil
	}
	if raw := cloudHarnessConfigValue(original, path); len(raw) > 0 {
		return decode(raw)
	}
	if raw := cloudHarnessConfigValue(cloudHarnessObject(native["config"]), path); len(raw) > 0 {
		return decode(raw)
	}
	var layers []cloudMessage
	_ = json.Unmarshal(native["layers"], &layers)
	origins := cloudHarnessObject(native["origins"])
	for length := len(path); length > 0; length-- {
		origin := cloudHarnessObject(cloudHarnessConfigValue(origins, path[:length]))
		version := cloudHarnessString(origin, "version")
		if version != "" {
			for _, layer := range layers {
				if cloudHarnessString(layer, "disabledReason") == "" && cloudHarnessString(layer, "version") == version {
					if raw := cloudHarnessConfigValue(cloudHarnessObject(layer["config"]), path); len(raw) > 0 {
						return decode(raw)
					}
				}
			}
		}
	}
	var value bool
	found := false
	for _, layer := range layers {
		if cloudHarnessString(layer, "disabledReason") != "" {
			continue
		}
		next, ok, err := decode(cloudHarnessConfigValue(cloudHarnessObject(layer["config"]), path))
		if err != nil {
			return false, false, err
		}
		if ok {
			if found && next != value {
				return false, false, errors.New("native harness baseline layer precedence unavailable")
			}
			value, found = next, true
		}
	}
	return value, found, nil
}

func (h *cloudHarness) baselineConfig(native cloudMessage, originalRaw json.RawMessage, threadID string) (cloudMessage, error) {
	original := cloudHarnessObject(originalRaw)
	restore := cloudHarnessClone(original)
	minimal := cloudHarnessMinimalConfig(native, originalRaw)
	for key := range minimal {
		if key != "skills.include_instructions" && key != "features.plugins" && !(strings.HasPrefix(key, "mcp_servers.") && strings.HasSuffix(key, ".enabled")) {
			continue
		}
		var path []string
		switch key {
		case "skills.include_instructions":
			path = []string{"skills", "include_instructions"}
		case "features.plugins":
			path = []string{"features", "plugins"}
		default:
			name := strings.TrimSuffix(strings.TrimPrefix(key, "mcp_servers."), ".enabled")
			if strings.HasPrefix(name, "\"") {
				_ = json.Unmarshal([]byte(name), &name)
			}
			path = []string{"mcp_servers", name, "enabled"}
		}
		value, found, err := cloudHarnessBaselineBool(native, original, path)
		if err != nil {
			return nil, err
		}
		if !found && key == "features.plugins" {
			params := map[string]any{"limit": 1000}
			if threadID != "" {
				params["threadId"] = threadID
			}
			features, err := h.call("experimentalFeature/list", params)
			if err != nil {
				return nil, err
			}
			var rows []struct {
				Name    string
				Enabled bool
			}
			_ = json.Unmarshal(features["data"], &rows)
			for _, feature := range rows {
				if feature.Name == "plugins" {
					value, found = feature.Enabled, true
					break
				}
			}
			if !found {
				return nil, errors.New("native harness plugin baseline unavailable")
			}
		}
		if !found {
			value = true
		} // Native skills/MCP enabled defaults.
		if len(path) == 3 && path[0] == "mcp_servers" {
			cloudHarnessSetMCPEnabled(restore, path[1], value)
		} else {
			restore[key] = cloudHarnessRaw(value)
		}
	}
	if err := cloudHarnessBaselineApps(native, original, restore); err != nil {
		return nil, err
	}
	return restore, nil
}

type cloudHarnessActivityRead struct {
	thread   *cloudHarnessThread
	revision uint64
	result   cloudMessage
}

func (h *cloudHarness) readActivity(id string) (cloudHarnessActivityRead, error) {
	h.mu.Lock()
	thread := h.threads[id]
	read := cloudHarnessActivityRead{thread: thread}
	needed := thread != nil && thread.owned && (thread.refresh || thread.goalHold != nil)
	if thread != nil {
		read.revision = thread.activityRevision
	}
	h.mu.Unlock()
	if !needed {
		return read, nil
	}
	result, err := h.call("thread/read", map[string]any{"threadId": id, "includeTurns": false})
	if err != nil {
		return read, err
	}
	if cloudThreadID(cloudHarnessRaw(result)) != id {
		return read, errors.New("native harness read a different chat")
	}
	if cloudHarnessModel(cloudHarnessObject(result["thread"])) == "" {
		return read, errors.New("native harness current model unavailable")
	}
	read.result = result
	return read, nil
}

func (h *cloudHarness) applyActivity(id string, read cloudHarnessActivityRead, background bool) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	thread := h.threads[id]
	if thread != read.thread {
		return false
	}
	if thread != nil {
		current := thread.activityRevision == read.revision
		if background && !current {
			return false
		}
		if read.result == nil {
			return true
		}
		if current && cloudHarnessString(cloudHarnessObject(cloudHarnessObject(read.result["thread"])["status"]), "type") == "idle" {
			if thread.activeTurnID != "" {
				thread.completedTurnID = thread.activeTurnID
				thread.activeTurnID = ""
				thread.activityRevision++
			}
		}
		cloudHarnessActualWithActivity(thread, read.result, current)
		thread.refresh = !current
	}
	return true
}

func (h *cloudHarness) refresh(id string) error {
	read, err := h.readActivity(id)
	if err == nil {
		h.applyActivity(id, read, false)
	}
	return err
}

// Native config/read is the authority for server names, including raw project
// layers which the merged serialised config can omit. No TOML is parsed here.
func cloudHarnessMinimalConfig(native cloudMessage, original json.RawMessage) cloudMessage {
	config := cloudHarnessClone(cloudHarnessObject(original))
	names := make(map[string]bool)
	collect := func(raw json.RawMessage) {
		object := cloudHarnessObject(raw)
		for name := range cloudHarnessObject(object["mcp_servers"]) {
			names[name] = true
		}
		for key := range object {
			if name, property, ok := cloudHarnessMCPPath(key); ok {
				names[name] = true
				if property == "enabled" {
					delete(config, key)
				}
			}
		}
	}
	collect(native["config"])
	collect(original)
	var layers []cloudMessage
	_ = json.Unmarshal(native["layers"], &layers)
	for _, layer := range layers {
		if cloudHarnessString(layer, "disabledReason") == "" {
			collect(layer["config"])
		}
	}
	config["skills.include_instructions"] = json.RawMessage("false")
	config["features.plugins"] = json.RawMessage("false")
	cloudHarnessCompileApps(harness.Effective{Changes: harness.Changes{Default: harness.Disabled}}, harness.Inventory{}, harness.CapabilitySelection{}, config, config)
	for name := range names {
		// Config overrides use TOML dotted paths. Quote each server name so a
		// name containing a dot cannot select a different configuration path.
		cloudHarnessSetMCPEnabled(config, name, false)
	}
	return config
}

func (h *cloudHarness) call(method string, params any) (cloudMessage, error) {
	return h.callOn("stdio", method, params)
}

func (h *cloudHarness) callOn(source, method string, params any) (cloudMessage, error) {
	timeout := h.b.deps.harnessTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
		// Rebinding a model can cold-start the native session. Allow that
		// work to finish before rolling back the route on either transport.
		if method == "thread/resume" {
			timeout = 30 * time.Second
		}
	}
	return h.callContext(h.b.ctx, source, method, params, timeout)
}

func (h *cloudHarness) callContext(ctx context.Context, source, method string, params any, timeout time.Duration) (cloudMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := h.b.ctx.Err(); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(timeout)
	if limit, ok := ctx.Deadline(); ok && limit.Before(deadline) {
		deadline = limit
	}
	h.mu.Lock()
	h.sequence++
	id := h.prefix + fmt.Sprint(h.sequence)
	key := string(cloudHarnessRaw(id))
	reply := make(chan cloudMessage, 1)
	h.calls[key] = reply
	h.mu.Unlock()
	// The nonce plus issued sequence identifies late replies without retaining
	// an ever-growing table of completed calls.
	defer func() { h.mu.Lock(); delete(h.calls, key); h.mu.Unlock() }()
	if method == "thread/resume" {
		// excludeTurns does not suppress a requested initial history page.
		// Private resumes restore subscriptions without replaying history.
		metadata := cloudHarnessObject(cloudHarnessRaw(params))
		metadata["excludeTurns"] = cloudHarnessRaw(true)
		for _, field := range []string{"initialTurnsPage", "history", "path"} {
			delete(metadata, field)
		}
		h.b.setThreadChatGPTOrigin(metadata)
		h.directDesktopTools(metadata)
		params = metadata
	}
	raw := append(cloudHarnessRaw(map[string]any{"id": id, "method": method, "params": params}), '\n')
	err := func() error {
		if source != "stdio" {
			if h.gateway == nil {
				return errors.New("native gateway unavailable")
			}
			return h.gateway.Write(source, raw)
		}
		h.b.localWrite.Lock()
		defer h.b.localWrite.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		if writer, ok := h.b.local.input.(interface{ SetWriteDeadline(time.Time) error }); ok {
			if writer.SetWriteDeadline(deadline) == nil {
				defer writer.SetWriteDeadline(time.Time{})
			}
		}
		_, err := h.b.local.input.Write(raw)
		return err
	}()
	if err != nil {
		return nil, &cloudHarnessRPCError{reason: "transport"}
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, &cloudHarnessRPCError{reason: "cancelled"}
	case <-h.b.ctx.Done():
		return nil, &cloudHarnessRPCError{reason: "cancelled"}
	case <-timer.C:
		return nil, &cloudHarnessRPCError{reason: "rpc_timeout"}
	case response := <-reply:
		if failure := bytes.TrimSpace(response["error"]); len(failure) > 0 && !bytes.Equal(failure, []byte("null")) {
			var detail struct {
				Code *int `json:"code"`
			}
			_ = json.Unmarshal(failure, &detail)
			return nil, &cloudHarnessRPCError{reason: "rpc_rejected", code: detail.Code}
		}
		return cloudHarnessObject(response["result"]), nil
	}
}

func (h *cloudHarness) event(threadID string, selection harness.Selection, state string) {
	event := map[string]any{"harness_profile": string(selection.Profile), "source": selection.Source, "thread_id": threadID, "scope": "full", "state": state}
	if state == "failed" {
		h.mu.Lock()
		if thread := h.threads[threadID]; thread != nil && thread.failure != nil {
			copy := *thread.failure
			event["failure"] = copy
		}
		h.mu.Unlock()
	}
	if state == "pending" {
		h.mu.Lock()
		if thread := h.threads[threadID]; thread != nil {
			event["active"] = thread.active
			event["pending_turns"] = thread.pendingTurns
			event["pending_settings"] = thread.pendingSettings
			event["awaiting_rollout"] = thread.awaitingRollout
			event["ephemeral"] = thread.ephemeral
			event["refresh"] = thread.refresh
		}
		h.mu.Unlock()
	}
	h.b.event(event)
}

func (h *cloudHarness) reconcile(id, model, cwd string) (resultErr error) {
	defer func() {
		if err := h.finishGoalHold(id, resultErr != nil); err != nil && resultErr == nil {
			resultErr = err
		}
	}()
	if err := h.retryGoalYield(id); err != nil {
		return err
	}
	if err := h.loadGoalHold(id); err != nil {
		return err
	}
	requestedModel, requestedCwd := model, cwd
	newBaseline := false
	h.mu.Lock()
	thread := h.threads[id]
	if thread == nil || !thread.owned {
		h.mu.Unlock()
		if err := h.finishGoalHold(id, true); err != nil {
			return err
		}
		h.mu.Lock()
		held := thread != nil && thread.goalHold != nil
		h.mu.Unlock()
		if held {
			return nil // Keep recovery ownership until the pending mutation settles.
		}
		h.release(id)
		return nil
	}
	snapshot := *thread
	snapshot.baseline = cloudHarnessClone(thread.baseline)
	snapshot.settings = cloudHarnessClone(thread.settings)
	h.mu.Unlock()
	retryRuntime := len(snapshot.runtimeIssues) > 0 && snapshot.sourceEpoch != snapshot.lastAttemptEpoch
	if model == "" {
		model = snapshot.model
	}
	if cwd == "" {
		cwd = snapshot.cwd
	}
	var retryObserved *harness.ApplicationContext
	// A failed switch leaves the observed native model/project rolled back.
	// Preserve that truth while matching the failed attempt and its retry intent.
	// Explicit new context and observed native changes supersede the old attempt.
	if requestedModel == "" && requestedCwd == "" && snapshot.attemptedContext != nil && (snapshot.receiptState == "failed" || snapshot.retryPending) && h.b.deps.harnessReceipts != nil {
		receipt, err := h.b.deps.harnessReceipts.Load(id)
		if err != nil {
			return errors.New("native harness failed application receipt unavailable")
		}
		if receipt.Model == snapshot.model && receipt.Cwd == snapshot.cwd {
			retryObserved = &harness.ApplicationContext{Model: snapshot.model, Cwd: snapshot.cwd}
			model, cwd = snapshot.attemptedContext.Model, snapshot.attemptedContext.Cwd
			requestedModel, requestedCwd = model, cwd
		}
	}
	retrySuperseded := func(observed cloudHarnessThread) bool {
		if retryObserved == nil || observed.model == retryObserved.Model && observed.cwd == retryObserved.Cwd {
			return false
		}
		h.mu.Lock()
		if current := h.threads[id]; current != nil {
			current.retryPending = false
			current.attemptedContext = nil
			current.pendingProfile = nil
		}
		h.mu.Unlock()
		return true
	}
	policy, err := h.readPolicy(cwd)
	if err != nil {
		if !snapshot.minimal && !snapshot.profileManaged && !snapshot.restorePlugins && !strings.HasPrefix(strings.ToLower(model), "glm-") {
			return nil
		}
		h.event(id, snapshot.selection, "failed")
		return errors.New("harness policy unavailable")
	}
	if policy.Version != 2 && !snapshot.minimal && !snapshot.profileManaged && !snapshot.restorePlugins && !strings.HasPrefix(strings.ToLower(model), "glm-") && !retryRuntime {
		return nil
	}
	selection := policy.Resolve(model, cwd, id)
	if !selection.Managed && !snapshot.profileManaged && !snapshot.minimal && !snapshot.restorePlugins && !retryRuntime {
		return nil
	}
	contextChanged := snapshot.fullConfig != nil && snapshot.fullConfigCwd != cwd
	if !policy.Enabled && !snapshot.minimal && !snapshot.profileManaged && !snapshot.restorePlugins && !retryRuntime {
		return nil
	}
	if err := h.acquire(id); err != nil {
		return err
	}
	h.mu.Lock()
	snapshot = *h.threads[id]
	snapshot.baseline = cloudHarnessClone(h.threads[id].baseline)
	snapshot.settings = cloudHarnessClone(h.threads[id].settings)
	h.mu.Unlock()
	if retrySuperseded(snapshot) {
		return nil
	}
	retryRuntime = len(snapshot.runtimeIssues) > 0 && snapshot.sourceEpoch != snapshot.lastAttemptEpoch
	if snapshot.diverged {
		if snapshot.receiptState != "diverged" && snapshot.handoffReceipt != nil {
			receipt := *snapshot.handoffReceipt
			receipt.State = "diverged"
			if h.b.deps.harnessReceipts.Save(receipt) == nil {
				h.mu.Lock()
				h.threads[id].receiptState = "diverged"
				h.mu.Unlock()
			}
			h.event(id, selection, "failed")
		}
		return errors.New("chat plugin choices changed; harness baseline was left untouched")
	}
	minimal := selection.Managed && selection.Profile == harness.Minimal
	if retries, ok := h.b.deps.harnessReceipts.(interface {
		LoadRetry(string) (harness.RetryRequest, error)
	}); ok && snapshot.receiptState == "failed" {
		request, retryErr := retries.LoadRetry(id)
		if retryErr == nil && request.Nonce != snapshot.retryNonce && request.Fingerprint == selection.Fingerprint && request.Model == model && request.Cwd == cwd {
			if receipt, err := h.b.deps.harnessReceipts.Load(id); err == nil && request.Matches(receipt) {
				h.mu.Lock()
				if current := h.threads[id]; current != nil {
					current.retryNonce, current.retryPending = request.Nonce, true
				}
				h.mu.Unlock()
				snapshot.retryNonce, snapshot.retryPending = request.Nonce, true
			}
		}
	}
	key := string(cloudHarnessRaw(policy)) + "\n" + model + "\n" + cwd + "\n" + string(cloudHarnessRaw(selection)) + "\n" + strconv.FormatUint(snapshot.sourceEpoch, 10) + "\n" + snapshot.retryNonce
	legacyChange := policy.Version != 2 && minimal != snapshot.minimal
	if snapshot.goalAPIUnavailable && (legacyChange || snapshot.retryPending) {
		if snapshot.reportedPending != key {
			if err := h.record(id, selection, "pending"); err != nil {
				return err
			}
			h.mu.Lock()
			if current := h.threads[id]; current != nil {
				current.reportedPending = key
			}
			h.mu.Unlock()
		}
		// A valid goal read must precede another idle-boundary attempt. Refresh
		// activity on the next tick before using a newly available native API.
		return h.holdGoal(id, key)
	}
	if snapshot.failureKey == key {
		return errors.New("native harness reload previously failed; profile was not applied")
	}
	if policy.Version != 2 && !snapshot.profileManaged && minimal == snapshot.minimal && !snapshot.restorePlugins && !contextChanged && !retryRuntime && !snapshot.retryPending {
		state := cloudHarnessProfileState(nil, snapshot.runtimeIssues...)
		if state == "applied" && snapshot.goalHold != nil {
			state = "partial"
		}
		if selection.Managed && (snapshot.receiptState != state || snapshot.selection != selection) {
			return h.record(id, selection, state)
		}
		return nil
	}
	if policy.Version == 2 && snapshot.profilePlan != nil && snapshot.profileFingerprint == selection.Fingerprint && !snapshot.profileRefresh && !snapshot.profileNeedsSettings && !snapshot.restorePlugins && !contextChanged && !retryRuntime && !snapshot.retryPending {
		if err := h.finishGoalHold(id, true); err != nil {
			return err
		}
		state := cloudHarnessProfileState(snapshot.profilePlan, snapshot.runtimeIssues...)
		if snapshot.receiptState != state || snapshot.selection != selection {
			return h.record(id, selection, state)
		}
		return nil
	}
	// A recovered receipt preserves the plugin baseline, but does not attest
	// the running configuration. Without a plan to compare, wait for idle.
	// An explicit retry already identifies a failed application to perform.
	inFlight := snapshot.pendingTurns > 0 || snapshot.pendingSettings > 0
	if inFlight || snapshot.active && (policy.Version != 2 || snapshot.profilePlan == nil || snapshot.retryPending) {
		if snapshot.reportedPending != key {
			h.mu.Lock()
			if current := h.threads[id]; current != nil {
				current.reportedPending = key
			}
			h.mu.Unlock()
			if err := h.record(id, selection, "pending"); err != nil {
				return err
			}
		}
		if inFlight {
			return nil
		}
		if !snapshot.ephemeral && (legacyChange || snapshot.retryPending) {
			return h.holdGoal(id, key)
		}
		return h.finishGoalHold(id, true)
	}
	var native cloudMessage
	var desiredPlan *cloudHarnessProfilePlan
	var legacyFullConfig cloudMessage
	compiledPlugins := bytes.Clone(snapshot.baseline["disabledPluginIds"])
	if policy.Version == 2 && snapshot.profilePlan != nil && snapshot.profileFingerprint == selection.Fingerprint && !snapshot.profileRefresh && !contextChanged {
		desiredPlan = snapshot.profilePlan
	} else if policy.Version == 2 {
		native, err = h.config(cwd)
		if err != nil {
			return err
		}
		profileSnapshot := snapshot
		profileSnapshot.model, profileSnapshot.cwd = model, cwd
		plan, baseline, err := h.profilePlan(policy.ResolveEffective(model, cwd, id), native, profileSnapshot)
		if err != nil {
			return err
		}
		desiredPlan = &plan
		newBaseline = snapshot.fullConfig == nil || contextChanged
		h.mu.Lock()
		h.threads[id].fullConfig = baseline
		h.threads[id].fullConfigCwd = cwd
		h.mu.Unlock()
	} else if minimal || contextChanged {
		native, err = h.config(cwd)
		if err != nil {
			h.event(id, selection, "failed")
			return err
		}
		if snapshot.fullConfig == nil || contextChanged {
			baselineThread := id
			if !minimal {
				// The old thread can still be running CQ's Minimal overrides.
				baselineThread = ""
			}
			baseline, err := h.baselineConfig(native, snapshot.baseline["config"], baselineThread)
			if err != nil {
				return err
			}
			if minimal {
				snapshot.fullConfig = baseline
				h.mu.Lock()
				h.threads[id].fullConfig = baseline
				h.threads[id].fullConfigCwd = cwd
				newBaseline = true
				h.mu.Unlock()
			} else {
				// Preserve the previous workspace baseline for rollback.
				legacyFullConfig = baseline
			}
		}
	}
	if desiredPlan != nil {
		h.mu.Lock()
		h.threads[id].pendingProfile = desiredPlan
		latest := *h.threads[id]
		latest.baseline = cloudHarnessClone(latest.baseline)
		latest.settings = cloudHarnessClone(latest.settings)
		h.mu.Unlock()
		if retrySuperseded(latest) {
			return nil
		}
		if !bytes.Equal(compiledPlugins, latest.baseline["disabledPluginIds"]) || (requestedModel == "" && model != latest.model) || (requestedCwd == "" && cwd != latest.cwd) {
			if newBaseline {
				h.mu.Lock()
				h.threads[id].fullConfig = nil
				h.mu.Unlock()
			}
			return h.reconcile(id, requestedModel, requestedCwd)
		}
		snapshot = latest
		retryRuntime = len(snapshot.runtimeIssues) > 0 && snapshot.sourceEpoch != snapshot.lastAttemptEpoch
		configChanged := snapshot.profilePlan != nil && !maps.EqualFunc(snapshot.profilePlan.config, desiredPlan.config, func(applied, desired json.RawMessage) bool {
			return bytes.Equal(applied, desired)
		})
		pluginsChanged := snapshot.pluginsKnown && !cloudHarnessPluginEqual(snapshot.plugins, desiredPlan.plugins)
		confirmedChange := configChanged || pluginsChanged
		unchanged := snapshot.profilePlan != nil && !configChanged && cloudHarnessPluginEqual(snapshot.profilePlan.plugins, desiredPlan.plugins) && !snapshot.restorePlugins && !retryRuntime
		inFlight = snapshot.pendingTurns > 0 || snapshot.pendingSettings > 0
		if (snapshot.active || inFlight) && (!unchanged || snapshot.profileNeedsSettings) || snapshot.goalAPIUnavailable && confirmedChange {
			if err := h.record(id, selection, "pending"); err != nil {
				return err
			}
			if inFlight {
				return nil
			}
			if !snapshot.ephemeral && confirmedChange {
				return h.holdGoal(id, key+"\n"+desiredPlan.key)
			}
			return h.finishGoalHold(id, true)
		}
		if unchanged {
			if snapshot.profileNeedsSettings {
				if err := h.record(id, selection, "prepared"); err != nil {
					return err
				}
				if _, err := h.call("thread/settings/update", map[string]any{"threadId": id, "disabledPluginIds": desiredPlan.plugins}); err != nil {
					h.mu.Lock()
					if current := h.threads[id]; current != nil {
						current.failureKey = key
					}
					h.mu.Unlock()
					h.recordFailure(id, selection, "settings", err, "not_needed", "", nil, harness.ApplicationContext{Model: model, Cwd: cwd})
					return err
				}
			}
			h.mu.Lock()
			if current := h.threads[id]; current != nil {
				current.profileNeedsSettings = false
				current.appliedPlugins = nil
				current.profileRefresh = false
				current.profileManaged = selection.Managed
				current.profileFingerprint = selection.Fingerprint
				current.profilePlan = desiredPlan
				current.pendingProfile = nil
				current.plugins = slices.Clone(desiredPlan.plugins)
				current.pluginsKnown = true
			}
			h.mu.Unlock()
			if err := h.finishGoalHold(id, true); err != nil {
				return err
			}
			state := cloudHarnessProfileState(desiredPlan, snapshot.runtimeIssues...)
			if snapshot.receiptState != state || snapshot.selection != selection || snapshot.profileRefresh || snapshot.profileNeedsSettings {
				return h.record(id, selection, state)
			}
			return nil
		}
	}
	// Native thread/start has no durable rollout until its first turn finishes.
	// Releasing that subscription would make both resume and rollback impossible.
	// Ephemeral chats never acquire a durable rollout.
	if snapshot.awaitingRollout || snapshot.ephemeral {
		pluginsUpdated := false
		// Plugin settings do not require a reload. Apply them before admitting
		// the turn, even if policy changed before initial exclusions were sent.
		if desiredPlan != nil && (!snapshot.pluginsKnown || !cloudHarnessPluginEqual(snapshot.plugins, desiredPlan.plugins)) {
			if err := h.record(id, selection, "prepared"); err != nil {
				return err
			}
			if _, err := h.call("thread/settings/update", map[string]any{"threadId": id, "disabledPluginIds": desiredPlan.plugins}); err != nil {
				h.mu.Lock()
				if current := h.threads[id]; current != nil {
					current.failureKey = key
				}
				h.mu.Unlock()
				h.recordFailure(id, selection, "settings", err, "not_needed", "", nil, harness.ApplicationContext{Model: model, Cwd: cwd})
				return err
			}
			h.mu.Lock()
			if current := h.threads[id]; current != nil {
				current.plugins = slices.Clone(desiredPlan.plugins)
				current.pluginsKnown = true
				current.profileNeedsSettings = true
				current.appliedPlugins = append([]string{}, desiredPlan.plugins...)
			}
			h.mu.Unlock()
			pluginsUpdated = true
		}
		if pluginsUpdated || snapshot.reportedPending != key || snapshot.receiptState != "pending" {
			h.mu.Lock()
			if current := h.threads[id]; current != nil {
				current.reportedPending = key
			}
			h.mu.Unlock()
			return h.record(id, selection, "pending")
		}
		return nil
	}
	if err := h.record(id, selection, "prepared"); err != nil {
		return err
	}
	previousConfig := snapshot.runtimeConfig
	if previousConfig == nil {
		previousConfig = snapshot.fullConfig
	}
	attemptedConfig := previousConfig
	if snapshot.profilePlan != nil {
		attemptedConfig = snapshot.profilePlan.config
	} else if snapshot.minimal {
		attemptedConfig = cloudHarnessMinimalConfig(nil, cloudHarnessRaw(snapshot.fullConfig))
	}
	desiredConfig := cloudHarnessObject(snapshot.baseline["config"])
	if snapshot.fullConfig != nil {
		desiredConfig = snapshot.fullConfig
	}
	if desiredPlan != nil {
		desiredConfig = desiredPlan.config
	} else if legacyFullConfig != nil {
		desiredConfig = legacyFullConfig
	} else if minimal {
		desiredConfig = cloudHarnessMinimalConfig(native, cloudHarnessRaw(snapshot.fullConfig))
	}
	// Read only changing MCPs through their selected thread connections. Broad
	// discovery can start unrelated servers and does not attest this assembly.
	var beforeRuntime map[string]cloudHarnessMCPRuntime
	if targets, valid := cloudHarnessMCPVerificationTargets(desiredConfig, attemptedConfig); valid {
		beforeRuntime, _ = h.readMCPRuntime(id, targets)
	}
	beforePlugins, beforePluginsErr := h.readPluginRuntime(id)
	beforeApps, beforeAppsErr := h.readAppsRuntime(id)
	// A native notification or an already forwarded turn can arrive while
	// config/read is in flight. Recheck before releasing the subscription.
	h.mu.Lock()
	current := h.threads[id]
	becameActive := current != nil && (current.active || current.pendingTurns > 0 || current.pendingSettings > 0)
	if current != nil {
		snapshot = *current
		snapshot.baseline = cloudHarnessClone(current.baseline)
		snapshot.settings = cloudHarnessClone(current.settings)
	}
	h.mu.Unlock()
	if retrySuperseded(snapshot) {
		return nil
	}
	if becameActive {
		_ = h.record(id, selection, "pending")
		return nil
	}
	if (requestedModel == "" && model != snapshot.model) || (requestedCwd == "" && cwd != snapshot.cwd) {
		if newBaseline {
			h.mu.Lock()
			h.threads[id].fullConfig = nil
			h.mu.Unlock()
		}
		return h.reconcile(id, requestedModel, requestedCwd)
	}
	params := cloudHarnessResumeParams(snapshot, model, cwd)
	if desiredPlan != nil || legacyFullConfig != nil || minimal {
		params["config"] = cloudHarnessRaw(desiredConfig)
	}
	if snapshot.route != nil {
		snapshot.route.apply(params)
	}
	attemptEpoch := snapshot.sourceEpoch
	primary, restoreSubscriptions, err := h.suspendSubscriptions(id)
	if err != nil {
		h.mu.Lock()
		if current := h.threads[id]; current != nil {
			current.failureKey = key
		}
		h.mu.Unlock()
		rollback, rollbackStage := "restored", ""
		var rollbackErr error
		var subscription *cloudHarnessSubscriptionError
		if errors.As(err, &subscription) && subscription.rollback != nil {
			rollback, rollbackStage, rollbackErr = "failed", "restore_subscriptions", subscription.rollback
		}
		h.recordFailure(id, selection, "release_subscriptions", err, rollback, rollbackStage, rollbackErr, harness.ApplicationContext{Model: model, Cwd: cwd})
		return errors.New("native harness could not release this chat subscription")
	}
	defer func() { _ = restoreSubscriptions(primary) }()
	stage := "resume"
	result, err := h.callOn(primary, "thread/resume", params)
	if err == nil && cloudThreadID(cloudHarnessRaw(result)) != id {
		err = &cloudHarnessRPCError{reason: "invalid_response"}
	}
	var resumedPlugins bool
	var resumedPluginsErr error
	var resumedApps bool
	var resumedAppsErr error
	if err == nil {
		// Observe the resumed assembly before replaying hot plugin settings.
		resumedPlugins, resumedPluginsErr = h.readPluginRuntime(id)
		resumedApps, resumedAppsErr = h.readAppsRuntime(id)
	}
	if err == nil {
		replay := cloudHarnessReplaySettings(snapshot, model, cwd)
		if desiredPlan != nil {
			replay["disabledPluginIds"] = cloudHarnessRaw(desiredPlan.plugins)
		}
		stage = "settings"
		_, err = h.call("thread/settings/update", replay)
	}
	if err == nil {
		stage = "restore_subscriptions"
		err = restoreSubscriptions(primary)
	}
	if err != nil {
		rollback := cloudHarnessResumeParams(snapshot, snapshot.model, snapshot.cwd)
		if snapshot.route != nil {
			snapshot.route.apply(rollback)
		}
		// Rollback must also release background owners of the attempted config.
		rollbackStage := "release_subscriptions"
		rollbackPrimary, rollbackRestore, rollbackErr := h.suspendSubscriptions(id)
		var rollbackResult cloudMessage
		if rollbackErr == nil {
			primary, restoreSubscriptions = rollbackPrimary, rollbackRestore
			rollbackStage = "resume"
			rollbackResult, rollbackErr = h.callOn(primary, "thread/resume", rollback)
		}
		if rollbackErr == nil && cloudThreadID(cloudHarnessRaw(rollbackResult)) != id {
			rollbackErr = &cloudHarnessRPCError{reason: "invalid_response"}
		}
		if rollbackErr == nil {
			rollbackStage = "settings"
			_, rollbackErr = h.call("thread/settings/update", cloudHarnessReplaySettings(snapshot, snapshot.model, snapshot.cwd))
		}
		if rollbackErr == nil {
			rollbackStage = "restore_subscriptions"
			rollbackErr = restoreSubscriptions(primary)
		}
		h.mu.Lock()
		if current := h.threads[id]; current != nil {
			current.minimal = false
			current.profileManaged = false
			current.profileFingerprint = ""
			current.profilePlan = nil
			current.profileNeedsSettings = false
			current.appliedPlugins = nil
			current.selection = harness.Selection{Profile: harness.Full, Source: "rollback"}
			current.failureKey = key
			if rollbackErr != nil {
				current.owned = false
			}
		}
		h.mu.Unlock()
		outcome := "restored"
		if rollbackErr != nil {
			outcome = "failed"
		} else {
			rollbackStage = ""
		}
		h.recordFailure(id, selection, stage, err, outcome, rollbackStage, rollbackErr, harness.ApplicationContext{Model: model, Cwd: cwd})
		return errors.New("native harness reload failed; profile was not applied")
	}
	runtimeIssues, reassembled := h.verifyMCPRuntime(id, desiredConfig, attemptedConfig, beforeRuntime)
	pluginsEnabled, pluginsErr := h.readPluginRuntime(id)
	if pluginsErr != nil {
		runtimeIssues = append(runtimeIssues, "native_plugin_runtime_unverified")
	} else if pluginsEnabled != cloudHarnessBool(desiredConfig, "features.plugins", true) {
		runtimeIssues = append(runtimeIssues, "native_plugin_runtime_retained")
	} else if beforePluginsErr == nil && resumedPluginsErr == nil && beforePlugins != resumedPlugins && resumedPlugins == pluginsEnabled {
		reassembled = true
	}
	appsEnabled, appsErr := h.readAppsRuntime(id)
	if appsErr != nil {
		runtimeIssues = append(runtimeIssues, "native_app_runtime_unverified")
	} else if appsEnabled != cloudHarnessBool(desiredConfig, "features.apps", true) {
		runtimeIssues = append(runtimeIssues, "native_app_runtime_retained")
	} else if beforeAppsErr == nil && resumedAppsErr == nil && beforeApps != resumedApps && resumedApps == appsEnabled {
		reassembled = true
	}
	if appsErr == nil && appsEnabled && (cloudHarnessAppsChanged(previousConfig, desiredConfig) || cloudHarnessAppsChanged(attemptedConfig, desiredConfig) || slices.Contains(snapshot.runtimeIssues, "native_app_selection_unverified")) && !reassembled {
		runtimeIssues = append(runtimeIssues, "native_app_selection_unverified")
	}
	if (cloudHarnessSkillsChanged(previousConfig, desiredConfig) || cloudHarnessSkillsChanged(attemptedConfig, desiredConfig) || slices.Contains(snapshot.runtimeIssues, "native_skill_runtime_unverified")) && !reassembled {
		runtimeIssues = append(runtimeIssues, "native_skill_runtime_unverified")
	}
	h.mu.Lock()
	if current := h.threads[id]; current != nil {
		current.minimal = minimal
		current.selection = selection
		current.model = model
		current.cwd = cwd
		current.failureKey = ""
		current.reportedPending = ""
		current.restorePlugins = false
		current.profileManaged = policy.Version == 2 && selection.Managed
		current.profileFingerprint = selection.Fingerprint
		current.profilePlan = desiredPlan
		current.pendingProfile = nil
		current.profileRefresh = false
		current.profileNeedsSettings = false
		current.appliedPlugins = nil
		current.runtimeIssues = runtimeIssues
		current.lastAttemptEpoch = attemptEpoch
		if legacyFullConfig != nil {
			current.fullConfig = legacyFullConfig
			current.fullConfigCwd = cwd
		}
		if len(runtimeIssues) == 0 {
			current.runtimeConfig = cloudHarnessClone(desiredConfig)
		}
		cloudHarnessActual(current, result)
		if desiredPlan != nil {
			current.plugins = slices.Clone(desiredPlan.plugins)
			current.pluginsKnown = true
		} else if !minimal || snapshot.restorePlugins {
			var plugins []string
			if json.Unmarshal(snapshot.baseline["disabledPluginIds"], &plugins) == nil {
				current.plugins = slices.Clone(plugins)
				current.pluginsKnown = true
			}
		}
	}
	h.mu.Unlock()
	return h.record(id, selection, cloudHarnessProfileState(desiredPlan, runtimeIssues...))
}

// Skills have no thread-scoped readback API. A changed MCP runtime can witness
// the same configuration reassembly; otherwise the skill edit is unverified.
func cloudHarnessSkillsChanged(previous, desired cloudMessage) bool {
	if cloudHarnessBool(previous, "skills.include_instructions", true) != cloudHarnessBool(desired, "skills.include_instructions", true) {
		return true
	}
	before, after := cloudHarnessSkillSettings(previous["skills.config"]), cloudHarnessSkillSettings(desired["skills.config"])
	for path, setting := range after {
		if cloudHarnessBool(setting, "enabled", true) != cloudHarnessBool(before[path], "enabled", true) {
			return true
		}
	}
	for path, setting := range before {
		if _, exists := after[path]; !exists && !cloudHarnessBool(setting, "enabled", true) {
			return true
		}
	}
	return false
}

func cloudHarnessActual(thread *cloudHarnessThread, result cloudMessage) {
	cloudHarnessActualWithActivity(thread, result, true)
}

func cloudHarnessObserved(thread *cloudHarnessThread, result cloudMessage, source string) {
	primary := cloudHarnessActivitySource(thread, source)
	if !primary && thread.subscriptions[source] {
		status := cloudHarnessString(cloudHarnessObject(cloudHarnessObject(result["thread"])["status"]), "type")
		if status == "active" {
			cloudHarnessStatus(thread, status)
			thread.refresh = true
		}
	}
	cloudHarnessActualWithActivity(thread, result, primary)
}

func cloudHarnessActualWithActivity(thread *cloudHarnessThread, result cloudMessage, activity bool) {
	if plugins, ok := result["disabledPluginIds"]; ok {
		var decoded []string
		if json.Unmarshal(plugins, &decoded) == nil {
			thread.plugins = slices.Clone(decoded)
			thread.pluginsKnown = true
		}
	}
	if model := cloudHarnessModel(result); model != "" {
		thread.model = model
	}
	if cwd := cloudHarnessString(result, "cwd"); cwd != "" {
		thread.cwd = cwd
	}
	returned := cloudHarnessObject(result["thread"])
	if raw, ok := returned["ephemeral"]; ok {
		_ = json.Unmarshal(raw, &thread.ephemeral)
	}
	if model := cloudHarnessModel(returned); model != "" {
		thread.model = model
	}
	if cwd := cloudHarnessString(returned, "cwd"); cwd != "" {
		thread.cwd = cwd
	}
	status := cloudHarnessString(cloudHarnessObject(returned["status"]), "type")
	if !activity {
		return
	}
	cloudHarnessStatus(thread, status)
}

// Current settings are distinct from the original harness config. Only accepted
// requests and authoritative native snapshots may update this replay state.
func cloudHarnessCaptureSettings(thread *cloudHarnessThread, source cloudMessage, actual bool) {
	if thread.settings == nil {
		thread.settings = make(cloudMessage)
	}
	for _, key := range []string{"approvalPolicy", "approvalsReviewer", "collaborationMode", "effort", "multiAgentMode", "permissions", "personality", "sandboxPolicy", "serviceTier", "summary", "runtimeWorkspaceRoots", "modelProvider"} {
		if value, ok := source[key]; ok {
			if !actual && key != "serviceTier" && bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
				continue
			}
			thread.settings[key] = bytes.Clone(value)
		}
	}
	if value, ok := source["permissions"]; ok && !bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
		delete(thread.settings, "sandboxPolicy")
	}
	if value, ok := source["sandboxPolicy"]; ok && !bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
		delete(thread.settings, "permissions")
	}
	if actual {
		if effort, ok := source["reasoningEffort"]; ok {
			thread.settings["effort"] = bytes.Clone(effort)
		}
		profile := cloudHarnessObject(source["activePermissionProfile"])
		if id := cloudHarnessString(profile, "id"); id != "" {
			thread.settings["permissions"] = cloudHarnessRaw(id)
			delete(thread.settings, "sandboxPolicy")
		} else if policy := cloudHarnessObject(source["sandbox"]); len(policy) > 0 {
			thread.settings["sandboxPolicy"] = cloudHarnessRaw(policy)
			delete(thread.settings, "permissions")
		}
	}
}

func cloudHarnessResumeParams(snapshot cloudHarnessThread, model, cwd string) cloudMessage {
	params := cloudHarnessClone(snapshot.baseline)
	if snapshot.fullConfig != nil {
		params["config"] = cloudHarnessRaw(snapshot.fullConfig)
	}
	for _, key := range []string{"approvalPolicy", "approvalsReviewer", "permissions", "personality", "serviceTier", "runtimeWorkspaceRoots", "modelProvider", "sandbox"} {
		delete(params, key)
	}
	for _, key := range []string{"approvalPolicy", "approvalsReviewer", "permissions", "personality", "serviceTier", "runtimeWorkspaceRoots", "modelProvider"} {
		if value, ok := snapshot.settings[key]; ok {
			params[key] = bytes.Clone(value)
		}
	}
	if _, named := params["permissions"]; !named {
		policy := cloudHarnessObject(snapshot.settings["sandboxPolicy"])
		if mode := map[string]string{"dangerFullAccess": "danger-full-access", "readOnly": "read-only", "workspaceWrite": "workspace-write"}[cloudHarnessString(policy, "type")]; mode != "" {
			params["sandbox"] = cloudHarnessRaw(mode)
		}
	}
	params["threadId"] = cloudHarnessRaw(snapshot.id)
	if model != "" {
		params["model"] = cloudHarnessRaw(model)
	}
	if cwd != "" {
		params["cwd"] = cloudHarnessRaw(cwd)
	}
	return params
}

func cloudHarnessReplaySettings(snapshot cloudHarnessThread, model, cwd string) cloudMessage {
	params := make(cloudMessage)
	for _, key := range []string{"approvalPolicy", "approvalsReviewer", "collaborationMode", "effort", "multiAgentMode", "permissions", "personality", "sandboxPolicy", "serviceTier", "summary"} {
		if value, ok := snapshot.settings[key]; ok {
			params[key] = bytes.Clone(value)
		}
	}
	if mode := cloudHarnessObject(params["collaborationMode"]); len(mode) > 0 {
		settings := cloudHarnessObject(mode["settings"])
		if model != "" {
			settings["model"] = cloudHarnessRaw(model)
		}
		if effort, ok := snapshot.settings["effort"]; ok {
			settings["reasoning_effort"] = bytes.Clone(effort)
		}
		mode["settings"] = cloudHarnessRaw(settings)
		params["collaborationMode"] = cloudHarnessRaw(mode)
	}
	params["threadId"] = cloudHarnessRaw(snapshot.id)
	if model != "" {
		params["model"] = cloudHarnessRaw(model)
	}
	if cwd != "" {
		params["cwd"] = cloudHarnessRaw(cwd)
	}
	if plugins, ok := snapshot.baseline["disabledPluginIds"]; ok {
		params["disabledPluginIds"] = bytes.Clone(plugins)
	}
	return params
}

func (h *cloudHarness) observe(raw []byte) bool {
	return h.observeFrom("stdio", raw)
}

func cloudHarnessRequestKey(source string, id json.RawMessage) string {
	if source == "stdio" {
		return cloudHarnessID(id)
	}
	return source + "\x00" + cloudHarnessID(id)
}

// The caller holds h.mu. An existing unlabelled owner is the stdio connection.
func cloudHarnessSubscription(thread *cloudHarnessThread, source string, subscribed bool) {
	if thread.subscriptions == nil {
		thread.subscriptions = make(map[string]bool)
		if thread.owned {
			thread.subscriptions["stdio"] = true
		}
	}
	if thread.subscriptions[source] != subscribed {
		thread.sourceEpoch++
		thread.activityRevision++
		if thread.active || len(thread.runtimeIssues) != 0 || thread.failureKey != "" {
			thread.refresh = true
		}
	}
	if subscribed {
		thread.subscriptions[source] = true
	} else {
		delete(thread.subscriptions, source)
	}
	thread.owned = len(thread.subscriptions) != 0
}

// A retained native subscription survives relay disconnects. Retry failed
// assembly only after its existing source has a concrete writer again.
func (h *cloudHarness) gatewayRecovered(source string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	changed := false
	for _, thread := range h.threads {
		candidate := h.gateway != nil && slices.Contains(h.gateway.ResumeSources(thread.id), source)
		if thread.subscriptions[source] || candidate {
			thread.sourceEpoch++
			thread.activityRevision++
			thread.refresh = true
			changed = true
		}
	}
	h.mu.Unlock()
	if changed {
		h.signal()
	}
}

// A large resume response can be chunked and remain opaque. Its original
// request still identifies a possible owner; unsubscribe verifies membership.
func (h *cloudHarness) gatewayCandidateChanged(id string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	thread := h.threads[id]
	changed := thread != nil && thread.owned
	if changed {
		thread.sourceEpoch++
		if len(thread.runtimeIssues) != 0 || thread.failureKey != "" {
			thread.refresh = true
		}
	}
	h.mu.Unlock()
	if changed {
		h.signal()
	}
}

func (h *cloudHarness) observeFrom(source string, raw []byte) bool {
	if h == nil {
		return false
	}
	var message cloudMessage
	if json.Unmarshal(raw, &message) != nil {
		return false
	}
	id := cloudHarnessID(message["id"])
	h.mu.Lock()
	// This close belongs to the private unsubscribe/resume pair. Keep
	// the Desktop subscription and its ACP history cursor intact.
	if message.method() == "thread/closed" {
		if thread := h.threads[cloudThreadID(message["params"])]; thread != nil && thread.switchClosed != nil && cloudHarnessActivitySource(thread, source) {
			close(thread.switchClosed)
			thread.switchClosed = nil
			h.mu.Unlock()
			return true
		}
	}
	var internalID string
	_ = json.Unmarshal(message["id"], &internalID)
	issued := false
	if strings.HasPrefix(internalID, h.prefix) {
		suffix := strings.TrimPrefix(internalID, h.prefix)
		sequence, err := strconv.ParseUint(suffix, 10, 64)
		issued = err == nil && sequence > 0 && sequence <= h.sequence && strconv.FormatUint(sequence, 10) == suffix
	}
	_, hasResult := message["result"]
	_, hasError := message["error"]
	if message.method() == "" && (hasResult || hasError) && issued {
		reply := h.calls[id]
		if reply != nil {
			select {
			case reply <- message:
			default:
			}
		}
		h.mu.Unlock()
		return true
	}
	requestKey := cloudHarnessRequestKey(source, message["id"])
	var pending cloudHarnessRequest
	found := false
	if message.method() == "" && (hasResult || hasError) {
		pending, found = h.requests[requestKey]
	}
	if found {
		delete(h.requests, requestKey)
	}
	failed := len(message["error"]) > 0 && !bytes.Equal(bytes.TrimSpace(message["error"]), []byte("null"))
	if found && cloudHarnessSubmission(pending.method) {
		if thread := h.threads[cloudThreadID(cloudHarnessRaw(pending.params))]; thread != nil && thread.pendingTurns > 0 {
			thread.pendingTurns--
		}
	}
	if found && pending.method == "thread/settings/update" {
		if thread := h.threads[cloudThreadID(cloudHarnessRaw(pending.params))]; thread != nil && thread.pendingSettings > 0 {
			thread.pendingSettings--
		}
	}
	if found && !failed {
		result := cloudHarnessObject(message["result"])
		threadID := cloudThreadID(message["result"])
		if pending.method == "thread/fork" {
			if h.threads[threadID] != nil || !validDesktopFork(result, cloudHarnessString(pending.params, "threadId"), threadID, cloudHarnessString(pending.params, "modelProvider"), cloudHarnessModel(pending.params)) {
				h.mu.Unlock()
				return false
			}
			for _, key := range []string{"threadId", "path", "beforeTurnId", "lastTurnId", "attachToSource", "excludeTurns", "deferGoalContinuation"} {
				delete(pending.params, key)
			}
		} else if threadID == "" {
			threadID = cloudThreadID(cloudHarnessRaw(pending.params))
		}
		thread := h.threads[threadID]
		if thread != nil {
			thread.activityRevision++
		}
		switch pending.method {
		case "thread/start", "thread/resume", "thread/fork":
			if threadID != "" {
				if thread != nil && thread.routeUnverified {
					// A gateway subscription alone cannot verify the desktop endpoint.
					pending.nativeParent = nil
					requested := cloudHarnessModel(pending.params)
					if source != "stdio" || pending.method != "thread/resume" ||
						cloudThreadID(message["result"]) != cloudThreadID(cloudHarnessRaw(pending.params)) ||
						cloudHarnessString(result, "modelProvider") != cloudHarnessString(thread.settings, "modelProvider") ||
						cloudHarnessModel(result) == "" || requested != "" && cloudHarnessModel(result) != requested {
						break
					}
					thread.routeUnverified = false
				}
				if thread == nil {
					thread = &cloudHarnessThread{id: threadID, baseline: cloudHarnessClone(pending.params)}
					h.threads[threadID] = thread
				} else if !thread.owned {
					thread.route = nil
					for key, value := range pending.params {
						thread.baseline[key] = bytes.Clone(value)
					}
				}
				if !thread.owned || thread.boundModel == "" {
					thread.boundModel = cloudHarnessModel(result)
					thread.selectedModel = thread.boundModel
				}
				cloudHarnessSubscription(thread, source, true)
				if !cloudHarnessActivitySource(thread, source) {
					// A second subscription does not replace the live parent's scope.
					pending.nativeParent = nil
				}
				if pending.method == "thread/start" || pending.method == "thread/fork" {
					thread.awaitingRollout = pending.method == "thread/start"
					_ = json.Unmarshal(pending.params["ephemeral"], &thread.ephemeral)
					thread.minimal = pending.minimal
					thread.selection = pending.selection
					thread.fullConfig = pending.fullConfig
					thread.fullConfigCwd = pending.fullConfigCwd
					thread.profilePlan = pending.profilePlan
					thread.profileManaged = pending.profilePlan != nil
					thread.profileFingerprint = pending.selection.Fingerprint
					if pending.profilePlan != nil {
						thread.runtimeConfig = cloudHarnessClone(pending.profilePlan.config)
					} else if pending.minimal {
						thread.runtimeConfig = cloudHarnessMinimalConfig(nil, cloudHarnessRaw(pending.fullConfig))
					}
				}
				cloudHarnessObserved(thread, result, source)
				cloudHarnessCaptureSettings(thread, pending.params, false)
				cloudHarnessCaptureSettings(thread, result, true)
				if plugin, ok := result["disabledPluginIds"]; ok {
					if pending.method == "thread/resume" && thread.profileManaged {
						cloudHarnessManualPlugins(thread, plugin)
					} else {
						thread.baseline["disabledPluginIds"] = bytes.Clone(plugin)
					}
				}
				if pending.profilePlan != nil {
					thread.profileNeedsSettings = !cloudHarnessPluginEqual(thread.plugins, pending.profilePlan.plugins)
				}
			}
		case "turn/start":
			if thread != nil {
				if model := cloudHarnessRequestedModel(pending.params); model != "" {
					thread.selectedModel = model
				}
				thread.boundModel = thread.selectedModel
				turn := cloudHarnessObject(result["turn"])
				turnID := cloudHarnessString(turn, "id")
				status := cloudHarnessString(turn, "status")
				if cloudHarnessActivitySource(thread, source) || (status != "completed" && status != "interrupted" && status != "failed") {
					if thread.activeTurnID != "" && thread.activeTurnID != turnID {
						thread.activityRevision++
						thread.refresh = true
					} else if status == "completed" || status == "interrupted" || status == "failed" {
						cloudHarnessTurnCompleted(thread, turnID)
					} else {
						cloudHarnessTurnStarted(thread, turnID)
						if !cloudHarnessActivitySource(thread, source) {
							thread.refresh = true
						}
					}
				}
				cloudHarnessObserved(thread, result, source)
				cloudHarnessCaptureSettings(thread, pending.params, false)
				cloudHarnessCaptureSettings(thread, result, true)
				if cloudHarnessModel(result) == "" && (thread.profileManaged || thread.minimal || strings.HasPrefix(strings.ToLower(thread.model), "glm-") || strings.HasPrefix(strings.ToLower(cloudHarnessRequestedModel(pending.params)), "glm-")) {
					thread.refresh = true
				}
				if plugin, ok := pending.params["disabledPluginIds"]; ok {
					cloudHarnessManualPlugins(thread, plugin)
				}
			}
		case "thread/settings/update":
			if thread != nil {
				if model := cloudHarnessRequestedModel(pending.params); model != "" {
					thread.selectedModel = model
				}
				cloudHarnessObserved(thread, result, source)
				cloudHarnessCaptureSettings(thread, pending.params, false)
				cloudHarnessCaptureSettings(thread, result, true)
				thread.refresh = true
				if plugin, ok := pending.params["disabledPluginIds"]; ok {
					cloudHarnessManualPlugins(thread, plugin)
				}
			}
		case "thread/unsubscribe":
			if thread != nil {
				cloudHarnessSubscription(thread, source, false)
			}
		case "thread/archive":
			if thread != nil {
				thread.subscriptions = nil
				thread.owned = false
			}
		}
	}
	params := cloudHarnessObject(message["params"])
	threadID := cloudThreadID(message["params"])
	gatewayEvent := false
	if thread := h.threads[threadID]; thread != nil {
		gatewayEvent = source != "stdio" && cloudHarnessActivitySource(thread, source)
		if gatewayEvent && len(message["id"]) == 0 && (message.method() == "turn/started" || message.method() == "turn/completed") {
			h.refreshDesktopTurn(thread, threadID, cloudHarnessString(cloudHarnessObject(params["turn"]), "id"), message.method() == "turn/started")
		}
		switch message.method() {
		case "mcpServer/startupStatus/updated":
			if source == "stdio" && thread.subscriptions[source] && cloudHarnessString(params, "name") == "codex_app" {
				status := cloudHarnessString(params, "status")
				if status == "ready" {
					thread.appToolsRetried = false
				}
				thread.appToolsTimedOut = status == "failed" && !thread.appToolsRetried &&
					cloudHarnessString(params, "failureReason") == "" && strings.Contains(cloudHarnessString(params, "error"), "timed out")
				if thread.appToolsTimedOut {
					h.signal()
				}
			}
		case "turn/started":
			if cloudHarnessActivitySource(thread, source) {
				cloudHarnessTurnStarted(thread, cloudHarnessString(cloudHarnessObject(params["turn"]), "id"))
			} else if thread.subscriptions[source] {
				turnID := cloudHarnessString(cloudHarnessObject(params["turn"]), "id")
				thread.activityRevision++
				if thread.activeTurnID == "" || thread.activeTurnID == turnID {
					cloudHarnessTurnStarted(thread, turnID)
				}
				thread.refresh = true
			}
		case "turn/completed":
			if cloudHarnessActivitySource(thread, source) {
				cloudHarnessTurnCompleted(thread, cloudHarnessString(cloudHarnessObject(params["turn"]), "id"))
			} else if thread.subscriptions[source] {
				// Secondary completion can follow the last active read. Keep
				// the guard until native readback confirms this chat is idle.
				thread.activityRevision++
				thread.refresh = true
			}
		case "thread/status/changed":
			status := cloudHarnessObject(params["status"])
			kind := cloudHarnessString(status, "type")
			if cloudHarnessActivitySource(thread, source) {
				cloudHarnessStatus(thread, kind)
			} else if thread.subscriptions[source] && kind == "active" {
				cloudHarnessStatus(thread, kind)
				thread.refresh = true
			} else if thread.subscriptions[source] && kind == "idle" {
				thread.activityRevision++
				thread.refresh = true
			}
		case "thread/goal/updated":
			// Native accounts the active turn before applying CQ's own pause.
			// That turn-attributed active update does not yield the hold.
			if thread.goalHold != nil && cloudHarnessString(params, "turnId") != "" && cloudHarnessString(cloudHarnessObject(params["goal"]), "status") == "paused" {
				thread.goalHoldExternal = true
			}
			var goal struct{ CreatedAt int64 }
			if json.Unmarshal(params["goal"], &goal) == nil && goal.CreatedAt > thread.goalCreatedAt {
				thread.goalCreatedAt = goal.CreatedAt
				thread.goalHoldAttempt = ""
			}
			if thread.goalHold == nil && cloudHarnessString(cloudHarnessObject(params["goal"]), "status") == "active" {
				thread.goalHoldAttempt = ""
			}
		}
		cloudHarnessObserved(thread, params, source)
		if message.method() == "thread/settings/updated" {
			thread.activityRevision++
			cloudHarnessActual(thread, cloudHarnessObject(params["threadSettings"]))
			cloudHarnessCaptureSettings(thread, cloudHarnessObject(params["threadSettings"]), true)
			if plugin, ok := cloudHarnessObject(params["threadSettings"])["disabledPluginIds"]; ok && thread.profileManaged {
				cloudHarnessManualPlugins(thread, plugin)
			}
		}
	}
	h.mu.Unlock()
	if source != "stdio" && h.b != nil && h.b.deps.gemini != nil {
		g := h.b.deps.gemini
		if found && !failed && pending.nativeParent != nil {
			g.mu.Lock()
			g.acceptNativeParent(*pending.nativeParent, message["result"])
			g.mu.Unlock()
		}
		if gatewayEvent && len(message["id"]) == 0 {
			switch message.method() {
			case "turn/started", "turn/completed", "thread/closed", "thread/settings/updated", "item/started", "item/completed", "thread/reverted":
				g.observeFrom(source, raw)
			}
		}
	}
	if found && (pending.method == "thread/goal/set" || pending.method == "thread/goal/clear") {
		id := cloudThreadID(cloudHarnessRaw(pending.params))
		accepted := !failed
		if accepted {
			result := cloudHarnessObject(message["result"])
			if pending.method == "thread/goal/set" {
				goal, err := cloudHarnessGoalResult(id, result)
				accepted = err == nil && goal != nil
				if status := cloudHarnessString(pending.params, "status"); accepted && status != "" {
					accepted = goal.Status == status
				}
				if objective := cloudHarnessString(pending.params, "objective"); accepted && objective != "" {
					accepted = goal.Objective == strings.TrimSpace(objective)
				}
				if budget := pending.params["tokenBudget"]; accepted && len(budget) > 0 && !bytes.Equal(bytes.TrimSpace(budget), []byte("null")) {
					var requested int64
					accepted = json.Unmarshal(budget, &requested) == nil && goal.Budget != nil && *goal.Budget == requested
				}
			} else {
				var cleared *bool
				accepted = json.Unmarshal(result["cleared"], &cleared) == nil && cleared != nil
			}
		}
		if !failed && !accepted {
			h.b.event(map[string]any{"harness_goal_handoff_unverified": true, "thread_id": id})
		}
		// Keep reconciliation blocked until the user mutation's journal is saved.
		if err := h.goalYieldFinished(id, accepted); err != nil {
			h.b.event(map[string]any{"event": "harness_goal_handoff_failed", "reason": "receipt"})
		}
	}
	if found || message.method() == "turn/completed" || message.method() == "thread/status/changed" || message.method() == "thread/settings/updated" || message.method() == "thread/goal/updated" {
		h.signal()
	}
	return false
}
