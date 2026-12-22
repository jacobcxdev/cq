package codexdesktop

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"regexp"
)

//go:embed desktop_submission.js
var desktopSubmissionJS string

var remoteControlHost = regexp.MustCompile(`^remote-control:env_[a-zA-Z0-9_-]{1,128}$`)

// Resolve the registered Desktop manager lazily. A page without this service
// must never fall back to local app-server calls for a remote conversation.
func desktopSubmissionScript(s *Settings, target string) string {
	return desktopManagerScript(s, desktopSubmissionJS, target)
}

func desktopManagerScript(s *Settings, script, target string) string {
	if s == nil || s.NativeBindings == nil || s.NativeBindings.Rspack == nil || s.NativeBindings.BusAsset == "" {
		return ""
	}
	return "(" + script + ")(async()=>{const r=(await import(" + nativeJSON("app://-/assets/"+s.NativeBindings.BusAsset) + ")).__webpack_require__;" +
		`const ids=Object.keys(r.m).filter(k=>{const f=String(r.m[k]);return f.includes('appServices:')&&f.includes('setAppServices:')});if(ids.length===1)return r(ids[0]).appServices},` + target + ")"
}

// A failed Desktop tool call has no composer toast when its destination
// is in the background. Pass only routing IDs to the originating renderer.
// The renderer independently verifies a terminal connection loss.
func failedHandoffScript(s *Settings, raw []byte) string {
	if s == nil || s.IntegrationMode != "native" || !bytes.Contains(raw, []byte("send_message_to_thread")) {
		return ""
	}
	var event struct {
		Method string
		Params struct {
			Item struct {
				Type, Tool, Server, Namespace, Status string
				Arguments                             struct{ HostID, ThreadID string }
			}
		}
	}
	if json.Unmarshal(raw, &event) != nil || event.Method != "item/completed" {
		return ""
	}
	item := event.Params.Item
	if item.Tool != "send_message_to_thread" || item.Status != "failed" ||
		!(item.Type == "mcpToolCall" && item.Server == "codex_app" ||
			item.Type == "dynamicToolCall" && item.Namespace == "codex_app") {
		return ""
	}
	args := item.Arguments
	if !remoteControlHost.MatchString(args.HostID) || !boardThreadPattern.MatchString(args.ThreadID) {
		return ""
	}
	return desktopSubmissionScript(s, nativeJSON(map[string]any{
		"hostId": args.HostID, "threadId": args.ThreadID, "automatic": true,
	}))
}

// RecoverSubmission refreshes only a saved idle chat selected by the caller.
// It never retries a message whose original delivery could not be confirmed.
func (c Controller) RecoverSubmission(ctx context.Context, hostID, threadID string) (string, error) {
	if !remoteControlHost.MatchString(hostID) || !boardThreadPattern.MatchString(threadID) {
		return "", errors.New("expected a remote Codex chat link")
	}
	s, err := c.settings()
	if err != nil {
		return "", err
	}
	script := desktopSubmissionScript(s, nativeJSON(map[string]string{"hostId": hostID, "threadId": threadID}))
	if s.IntegrationMode != "native" || script == "" {
		return "", errors.New("desktop submission recovery is unavailable on this build")
	}
	native := c.Native
	if native == nil {
		native = NewNativeEvaluator(s)
	}
	value, err := nativeOne(ctx, native, script)
	if err == nil {
		if status, ok := value.(string); ok {
			switch status {
			case "refreshed", "clear":
				return status, nil
			case "busy":
				return "", errors.New("chat has active or queued work, or changed during recovery")
			case "reload-failed":
				return "", errors.New("reopen the saved chat to check delivery before sending again")
			case "unverified":
				return "", errors.New("could not verify a single disconnected submission in this chat")
			}
		}
	}
	return "", errors.New("could not confirm recovery with the connected desktop app")
}

// Attach recovery to every CQ window independently of the available models.
// The window handles visible errors even without a tool call.
func desktopWindowScript(s *Settings, picker string) string {
	if recovery := desktopSubmissionScript(s, "null"); recovery != "" {
		return recovery + ".catch(()=>{});\n" + picker
	}
	return picker
}
