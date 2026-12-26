package codexdesktop

import (
	"encoding/json"
	"strconv"
	"strings"
)

// Virtual IDs exist only on the remote side of the gateway. The native
// app-server owns model discovery, thread metadata and turn authorisation.
type remoteDaybreak struct {
	aliases map[string]daybreakChoice
	threads map[string]daybreakChoice
	pending map[string]daybreakRequest
}
type daybreakChoice struct{ model, program string }

// An enabled native toggle can arrive before its model catalogue. In that
// case we know the model but cannot yet name the authorised programme.
func (c daybreakChoice) savedToggle() bool { return c.model != "" && c.program != "standard" }

func (c daybreakChoice) enabled() bool {
	return c.program == "daybreakBlue" || c.program == "daybreakRed"
}

// Native metadata stores a toggle. Restore only an unambiguous programme.
func (d *remoteDaybreak) saved(model string) daybreakChoice {
	var selected daybreakChoice
	for _, c := range d.aliases {
		if c.model != model {
			continue
		}
		if selected.enabled() {
			return daybreakChoice{}
		}
		selected = c
	}
	return selected
}

type daybreakRequest struct {
	method, thread string
	choice         daybreakChoice
	next           bool
}

func (c daybreakChoice) alias() string {
	return "cq-daybreak-" + strings.ToLower(strings.TrimPrefix(c.program, "daybreak")) + "-" + c.model
}

func (d *remoteDaybreak) project(result cloudMessage, next bool) bool {
	var rows []json.RawMessage
	if json.Unmarshal(result["data"], &rows) != nil {
		return false
	}
	if !next || d.aliases == nil {
		d.aliases = make(map[string]daybreakChoice)
	}
	var extra []json.RawMessage
	for _, row := range rows {
		item := cloudHarnessObject(row)
		model := cloudHarnessString(item, "model")
		access := cloudHarnessObject(item["availableAccessPrograms"])
		var programs []string
		if model == "" || string(item["hidden"]) == "true" || cloudHarnessString(access, "daybreakAvailability") != "available" || json.Unmarshal(access["cyber"], &programs) != nil {
			continue
		}
		for _, program := range programs {
			if program != "daybreakBlue" && program != "daybreakRed" {
				continue
			}
			choice := daybreakChoice{model, program}
			alias := choice.alias()
			if _, ok := d.aliases[alias]; ok {
				continue
			}
			d.aliases[alias] = choice
			clone := cloudHarnessClone(item)
			clone["id"], clone["model"] = cloudHarnessRaw(alias), cloudHarnessRaw(alias)
			clone["isDefault"] = cloudHarnessRaw(false)
			clone["displayName"] = cloudHarnessRaw(cloudHarnessString(item, "displayName") + " · Daybreak " + strings.TrimPrefix(program, "daybreak"))
			extra = append(extra, cloudHarnessRaw(clone))
		}
	}
	if len(extra) == 0 {
		return false
	}
	result["data"] = cloudHarnessRaw(append(rows, extra...))
	return true
}

func replaceDaybreakModel(p cloudMessage, from, to string) {
	if cloudHarnessString(p, "model") == from {
		p["model"] = cloudHarnessRaw(to)
	}
	for _, key := range []string{"config", "collaborationMode"} {
		nested := cloudHarnessObject(p[key])
		settings := nested
		if key == "collaborationMode" {
			settings = cloudHarnessObject(nested["settings"])
		}
		if cloudHarnessString(settings, "model") != from {
			continue
		}
		settings["model"] = cloudHarnessRaw(to)
		if key == "collaborationMode" {
			nested["settings"] = cloudHarnessRaw(settings)
		}
		p[key] = cloudHarnessRaw(nested)
	}
}

func (g *cloudHarnessGateway) prepareDaybreak(source string, e cloudGatewayEnvelope, raw []byte) (cloudMessage, []byte, error) {
	method := e.Method
	switch method {
	case "model/list", "thread/start", "thread/resume", "thread/fork", "thread/settings/update", "thread/metadata/update", "turn/start":
	default:
		return e.Message, raw, nil
	}
	p := cloudHarnessObject(e.Message["params"])
	if provider := cloudHarnessString(p, "modelProvider"); len(e.ID) == 0 || provider != "" && provider != "openai" {
		return e.Message, raw, nil
	}
	g.mu.Lock()
	stream := g.streams[source]
	if stream == nil {
		g.mu.Unlock()
		return e.Message, raw, nil
	}
	d := &stream.daybreak
	model := cloudHarnessRequestedModel(p)
	// The phone may send a cached alias before requesting a catalogue on a
	// new stream. Ask its own native connection rather than trusting the slug.
	if d.aliases == nil && strings.HasPrefix(model, "cq-daybreak-") {
		g.mu.Unlock()
		result, err := g.h.callOn(source, "model/list", map[string]any{})
		if err != nil {
			return nil, nil, err
		}
		g.mu.Lock()
		if g.streams[source] != stream {
			g.mu.Unlock()
			return nil, nil, errDesktopSwitch
		}
		if d.aliases == nil {
			d.project(result, false)
		}
	}
	prev := d.threads[e.ThreadID]
	choice, selected := d.aliases[model]
	if model == "" && method != "thread/resume" {
		choice = prev
		if choice.savedToggle() && !choice.enabled() {
			choice = d.saved(choice.model)
			if !choice.enabled() {
				g.mu.Unlock()
				return e.Message, raw, nil
			}
		}
	}
	if method == "turn/start" && !selected && cloudHarnessString(p, "cyberAccessProgram") != "" {
		// A native explicit per-turn override does not change the saved picker choice.
		g.mu.Unlock()
		return e.Message, raw, nil
	}
	if direct := cloudHarnessModel(p); direct != model && (selected || strings.HasPrefix(direct, "cq-daybreak-")) && direct != choice.model {
		g.mu.Unlock()
		return nil, nil, errDesktopSwitch
	}
	if !selected && strings.HasPrefix(model, "cq-daybreak-") {
		g.mu.Unlock()
		return nil, nil, errDesktopSwitch
	}
	if method == "thread/metadata/update" {
		switch string(p["daybreakEnabled"]) {
		case "false":
			choice = daybreakChoice{}
		case "true":
			// Resolve the persisted model from the native response.
		default:
			g.mu.Unlock()
			return e.Message, raw, nil
		}
	}
	if !selected && prev == (daybreakChoice{}) && (method == "turn/start" || method == "thread/settings/update") {
		g.mu.Unlock()
		return e.Message, raw, nil
	}
	if choice.enabled() && d.aliases[choice.alias()] != choice {
		g.mu.Unlock()
		return e.Message, raw, nil
	}
	// A settings-only change must clear the proxy binding on the next turn.
	if method == "thread/settings/update" && !choice.enabled() {
		choice = daybreakChoice{model, "standard"}
	}
	if d.pending == nil {
		d.pending = make(map[string]daybreakRequest)
	}
	d.pending[cloudHarnessID(e.ID)] = daybreakRequest{method, e.ThreadID, choice, cloudHarnessString(p, "cursor") != ""}
	g.mu.Unlock()
	if method == "model/list" || method == "thread/metadata/update" || !selected && prev == (daybreakChoice{}) {
		return e.Message, raw, nil
	}
	if selected {
		replaceDaybreakModel(p, model, choice.model)
	}
	enabled := choice.enabled()
	switch method {
	case "thread/start":
		if string(p["ephemeral"]) != "true" {
			p["daybreakEnabled"] = cloudHarnessRaw(enabled)
		}
	case "turn/start":
		program := choice.program
		if !enabled {
			program = "standard"
		}
		p["cyberAccessProgram"] = cloudHarnessRaw(program)
	}
	updated := geminiMessage(e.Message, p)
	return cloudHarnessObject(updated), updated, nil
}

func (g *cloudHarnessGateway) daybreakReply(source string, id json.RawMessage, raw []byte) []byte {
	var saveThread string
	var enabled bool
	// Only persist after native acceptance. Release the gateway lock before
	// writing and never wait for a private reply on its own reader.
	defer func() {
		if saveThread == "" {
			return
		}
		h := g.h
		h.mu.Lock()
		h.sequence++
		id := h.prefix + strconv.FormatUint(h.sequence, 10)
		h.mu.Unlock()
		if err := g.Write(source, cloudHarnessRaw(map[string]any{"id": id, "method": "thread/metadata/update", "params": map[string]any{"threadId": saveThread, "daybreakEnabled": enabled}})); err != nil {
			g.mu.Lock()
			if current := g.streams[source]; current != nil {
				delete(current.daybreak.threads, saveThread)
			}
			g.mu.Unlock()
		}
	}()
	g.mu.Lock()
	defer g.mu.Unlock()
	stream := g.streams[source]
	if stream == nil {
		return raw
	}
	d := &stream.daybreak
	key := cloudHarnessID(id)
	request, ok := d.pending[key]
	if !ok {
		return raw
	}
	delete(d.pending, key)
	msg := cloudHarnessObject(raw)
	result := cloudHarnessObject(msg["result"])
	if len(msg["error"]) != 0 || msg["result"] == nil {
		return raw
	}
	if request.method == "model/list" {
		if !d.project(result, request.next) {
			return raw
		}
	} else {
		thread := cloudHarnessObject(result["thread"])
		tid := request.thread
		choice := request.choice
		model := cloudHarnessString(result, "model")
		if threadID := cloudHarnessString(thread, "id"); threadID != "" {
			tid = threadID
			if model == "" {
				model = cloudHarnessString(thread, "model")
			}
			if (request.method == "thread/resume" || request.method == "thread/fork") &&
				choice.enabled() && model == choice.model && string(thread["daybreakEnabled"]) != "true" && string(thread["ephemeral"]) != "true" {
				// An explicit alias can be the first selection on a standard
				// chat. Unlike thread/start, resume and fork take no toggle.
				saveThread, enabled = tid, true
			}
			if string(thread["daybreakEnabled"]) == "true" && !choice.enabled() {
				choice = d.saved(model)
				if !choice.enabled() && model != "" {
					// Resume may precede discovery on a fresh remote stream.
					choice = daybreakChoice{model: model}
				}
			}
		}
		if tid == "" {
			return raw
		}
		if (request.method == "thread/settings/update" || request.method == "turn/start") && choice.savedToggle() != d.threads[tid].savedToggle() {
			saveThread, enabled = tid, choice.savedToggle()
		}
		if choice == (daybreakChoice{}) || choice.program == "standard" && request.method != "thread/settings/update" {
			delete(d.threads, tid)
			return raw
		}
		if d.threads == nil {
			d.threads = make(map[string]daybreakChoice)
		}
		d.threads[tid] = choice
		if !choice.enabled() || model != choice.model {
			return raw
		}
		replaceDaybreakModel(result, model, choice.alias())
		if len(thread) != 0 {
			replaceDaybreakModel(thread, model, choice.alias())
			result["thread"] = cloudHarnessRaw(thread)
		}
	}
	msg["result"] = cloudHarnessRaw(result)
	return cloudHarnessRaw(msg)
}

// Codex can publish settings before acknowledging the corresponding picker
// change. Only change the remote display, never the native harness binding.
func (g *cloudHarnessGateway) daybreakSettings(source string, e cloudGatewayEnvelope, raw []byte) []byte {
	g.mu.Lock()
	stream := g.streams[source]
	if stream == nil {
		g.mu.Unlock()
		return raw
	}
	d := &stream.daybreak
	c := d.threads[e.ThreadID]
	for _, r := range d.pending {
		if r.thread == e.ThreadID && (r.method == "thread/settings/update" || r.method == "turn/start") {
			c = r.choice
			break
		}
	}
	valid := c.enabled() && d.aliases[c.alias()] == c
	g.mu.Unlock()
	if !valid {
		return raw
	}
	p := cloudHarnessObject(e.Message["params"])
	settings := cloudHarnessObject(p["threadSettings"])
	if cloudHarnessString(settings, "model") != c.model {
		return raw
	}
	replaceDaybreakModel(settings, c.model, c.alias())
	p["threadSettings"] = cloudHarnessRaw(settings)
	return geminiMessage(e.Message, p)
}
