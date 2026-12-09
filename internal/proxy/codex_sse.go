package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

const codexSSEDefaultMaxEventBytes = 256 << 10

var (
	ErrCodexSSETruncated   = fmt.Errorf("Codex SSE stream ended before blank-line termination: %w", io.ErrUnexpectedEOF)
	errCodexSSEEventTooBig = errors.New("Codex SSE event exceeds limit")
)

type CodexSSEEventKind string

const (
	CodexSSEMetadata   CodexSSEEventKind = "metadata"
	CodexSSECreated    CodexSSEEventKind = "created"
	CodexSSEDelta      CodexSSEEventKind = "delta"
	CodexSSEIgnored    CodexSSEEventKind = "ignored"
	CodexSSECompleted  CodexSSEEventKind = "completed"
	CodexSSEError      CodexSSEEventKind = "error"
	CodexSSERateLimits CodexSSEEventKind = "rate_limits"
	CodexSSEDone       CodexSSEEventKind = "done"
	CodexSSEUnknown    CodexSSEEventKind = "unknown"
	CodexSSEMalformed  CodexSSEEventKind = "malformed"
)

type CodexSSEObservation struct {
	Kind                 CodexSSEEventKind
	Type                 string
	Data                 []byte
	Admits               bool
	EndTurn              *bool
	TurnState            string
	ResponseID           string
	OutputTokens         *int64
	StreamID             string
	ServiceTier          string
	HasOutputDelta       bool
	diagnosticResponseID string
	HasEncryptedState    bool
	Error                CodexWrappedError
	ParseError           error
}

type CodexSSEParser struct {
	maxEvent    int
	buffer      []byte
	data        []byte
	hasData     bool
	eventSize   int
	terminalErr error
}

func NewCodexSSEParser(maxEvent int) *CodexSSEParser {
	if maxEvent <= 0 {
		maxEvent = codexSSEDefaultMaxEventBytes
	}
	return &CodexSSEParser{maxEvent: maxEvent}
}

func (p *CodexSSEParser) Feed(chunk []byte) ([]CodexSSEObservation, error) {
	if p.terminalErr != nil {
		return nil, p.terminalErr
	}
	var observations []CodexSSEObservation
	for len(chunk) != 0 {
		index := bytes.IndexByte(chunk, '\n')
		if index < 0 {
			if err := p.appendBuffer(chunk); err != nil {
				return observations, p.fail(err)
			}
			break
		}

		fragment := chunk[:index]
		bufferLen := len(p.buffer)
		if len(fragment) > 0 && fragment[len(fragment)-1] == '\r' {
			fragment = fragment[:len(fragment)-1]
		} else if len(fragment) == 0 && bufferLen > 0 && p.buffer[bufferLen-1] == '\r' {
			bufferLen--
		}
		lineLen := bufferLen + len(fragment)
		additional := 0
		if lineLen != 0 {
			additional = lineLen + 1
		}
		if additional > p.maxEvent-p.eventSize {
			return observations, p.fail(errCodexSSEEventTooBig)
		}

		var line []byte
		if len(p.buffer) == 0 {
			line = fragment
		} else {
			p.buffer = p.buffer[:bufferLen]
			if err := p.appendBuffer(fragment); err != nil {
				return observations, p.fail(err)
			}
			line = p.buffer
			p.buffer = nil
		}
		observation, ready, err := p.consumeLine(line)
		if err != nil {
			return observations, p.fail(err)
		}
		if ready {
			observations = append(observations, observation)
		}
		chunk = chunk[index+1:]
	}
	return observations, nil
}

func (p *CodexSSEParser) appendBuffer(fragment []byte) error {
	needed := len(p.buffer) + len(fragment)
	if needed > p.maxEvent-p.eventSize {
		return errCodexSSEEventTooBig
	}
	if needed > cap(p.buffer) {
		if cap(p.data)+needed > p.maxEvent {
			data := make([]byte, len(p.data))
			copy(data, p.data)
			p.data = data
		}
		available := p.maxEvent - cap(p.data)
		if needed > available {
			return errCodexSSEEventTooBig
		}
		capacity := cap(p.buffer) * 2
		if capacity < 64 {
			capacity = 64
		}
		if capacity < needed {
			capacity = needed
		}
		if capacity > available {
			capacity = available
		}
		buffer := make([]byte, len(p.buffer), capacity)
		copy(buffer, p.buffer)
		p.buffer = buffer
	}
	p.buffer = append(p.buffer, fragment...)
	return nil
}

func (p *CodexSSEParser) Finish() ([]CodexSSEObservation, error) {
	if p.terminalErr != nil {
		return nil, p.terminalErr
	}
	if len(p.buffer) != 0 || p.hasData || p.eventSize != 0 {
		return nil, p.fail(ErrCodexSSETruncated)
	}
	return nil, nil
}

func (p *CodexSSEParser) fail(err error) error {
	if p.terminalErr != nil {
		return p.terminalErr
	}
	p.buffer = nil
	p.data = nil
	p.hasData = false
	p.eventSize = 0
	p.terminalErr = err
	return err
}

func (p *CodexSSEParser) consumeLine(line []byte) (CodexSSEObservation, bool, error) {
	if len(line) == 0 {
		if !p.hasData {
			p.eventSize = 0
			return CodexSSEObservation{}, false, nil
		}
		observation, err := p.dispatch()
		return observation, true, err
	}
	p.eventSize += len(line) + 1
	if p.eventSize > p.maxEvent {
		return CodexSSEObservation{}, false, errCodexSSEEventTooBig
	}
	if line[0] == ':' {
		return CodexSSEObservation{}, false, nil
	}
	field, value, found := bytes.Cut(line, []byte{':'})
	if !found {
		value = nil
	}
	if len(value) > 0 && value[0] == ' ' {
		value = value[1:]
	}
	if string(field) == "data" {
		if err := p.appendDataLine(value); err != nil {
			return CodexSSEObservation{}, false, err
		}
	}
	return CodexSSEObservation{}, false, nil
}

func (p *CodexSSEParser) appendDataLine(value []byte) error {
	needed := len(p.data) + len(value)
	if p.hasData {
		needed++
	}
	if needed > p.maxEvent {
		return errCodexSSEEventTooBig
	}
	if needed > cap(p.data) {
		capacity := cap(p.data) * 2
		if capacity < 64 {
			capacity = 64
		}
		if capacity < needed {
			capacity = needed
		}
		if capacity > p.maxEvent {
			capacity = p.maxEvent
		}
		data := make([]byte, len(p.data), capacity)
		copy(data, p.data)
		p.data = data
	}
	if p.hasData {
		p.data = append(p.data, '\n')
	}
	p.data = append(p.data, value...)
	p.hasData = true
	return nil
}

func (p *CodexSSEParser) dispatch() (CodexSSEObservation, error) {
	data := p.data
	p.data = nil
	p.hasData = false
	p.eventSize = 0
	return classifyCodexSSEData(data), nil
}

func classifyCodexSSEData(data []byte) CodexSSEObservation {
	return classifyCodexSSEDataWithInterruptedResponse(data, "")
}

func classifyCodexSSEDataWithInterruptedResponse(data []byte, interruptedResponseID string) CodexSSEObservation {
	observation := CodexSSEObservation{
		Data: append([]byte(nil), data...),
	}
	if bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
		observation.Kind = CodexSSEDone
		return observation
	}
	if err := validateCodexLifecycleAuthority(data); err != nil {
		observation.Kind = CodexSSEMalformed
		observation.ParseError = err
		return observation
	}
	observation.HasEncryptedState = jsonContainsKey(data, "encrypted_content")
	var envelope struct {
		Type     string          `json:"type"`
		Response json.RawMessage `json:"response"`
		EndTurn  json.RawMessage `json:"end_turn"`
		StreamID json.RawMessage `json:"stream_id"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		observation.Kind = CodexSSEMalformed
		observation.ParseError = err
		return observation
	}
	observation.Type = envelope.Type
	observation.StreamID = decodeCodexTraceStream(envelope.StreamID)
	interrupted := envelope.Type == "response.incomplete" &&
		codexWSInterruptedResponseMatches(envelope.Response, interruptedResponseID)
	switch {
	case envelope.Type == "response.metadata" || envelope.Type == "codex.response.metadata":
		observation.Kind = CodexSSEMetadata
		state, _, err := parseCodexTurnStateObject(data)
		if err != nil {
			observation.Kind = CodexSSEMalformed
			observation.ParseError = err
		} else {
			observation.TurnState = state
		}
	case envelope.Type == "response.created":
		var response map[string]json.RawMessage
		if len(envelope.Response) == 0 || json.Unmarshal(envelope.Response, &response) != nil || response == nil {
			observation.Kind = CodexSSEMalformed
			observation.ParseError = errors.New("response.created requires response object")
			return observation
		}
		observation.Kind = CodexSSECreated
		observation.Admits = true
		observation.ServiceTier = decodeCodexServiceTier(response["service_tier"])
		if rawID, ok := codexJSONRawField(response, "id"); ok {
			if bytes.Equal(bytes.TrimSpace(rawID), []byte("null")) || json.Unmarshal(rawID, &observation.ResponseID) != nil {
				observation.Kind = CodexSSEMalformed
				observation.Admits = false
				observation.ParseError = errors.New("response.created id must be a string")
				return observation
			}
		}
	case strings.HasSuffix(envelope.Type, ".delta"):
		observation.Kind = CodexSSEDelta
		switch envelope.Type {
		case "response.output_text.delta", "response.refusal.delta", "response.function_call_arguments.delta", "response.custom_tool_call_input.delta", "response.reasoning_summary_text.delta":
			var delta struct {
				Value string `json:"delta"`
			}
			observation.HasOutputDelta = json.Unmarshal(data, &delta) == nil && delta.Value != ""
		}
	case envelope.Type == "keepalive" ||
		envelope.Type == "response.compaction.compacting" ||
		envelope.Type == "response.content_part.added" ||
		envelope.Type == "response.content_part.done" ||
		envelope.Type == "response.custom_tool_call_input.done" ||
		envelope.Type == "response.function_call_arguments.done" ||
		envelope.Type == "response.in_progress" ||
		envelope.Type == "response.output_item.added" ||
		envelope.Type == "response.output_item.done" ||
		envelope.Type == "response.output_text.done" ||
		envelope.Type == "response.reasoning_summary_part.added" ||
		envelope.Type == "response.reasoning_summary_part.done" ||
		envelope.Type == "response.reasoning_summary_text.done" ||
		envelope.Type == "responsesapi.websocket_timing":
		observation.Kind = CodexSSEIgnored
	case envelope.Type == "response.completed" || interrupted:
		var response map[string]json.RawMessage
		if len(envelope.Response) == 0 || json.Unmarshal(envelope.Response, &response) != nil || response == nil {
			observation.Kind = CodexSSEMalformed
			observation.ParseError = errors.New("response.completed requires response object")
			return observation
		}
		observation.Kind = CodexSSECompleted
		observation.ServiceTier = decodeCodexServiceTier(response["service_tier"])
		if rawID, ok := codexJSONRawField(response, "id"); ok {
			if bytes.Equal(bytes.TrimSpace(rawID), []byte("null")) || json.Unmarshal(rawID, &observation.ResponseID) != nil {
				observation.Kind = CodexSSEMalformed
				observation.ParseError = errors.New("response.completed id must be a string")
				return observation
			}
		}
		endTurn, hasEndTurn := codexJSONRawField(response, "end_turn")
		if hasEndTurn && len(envelope.EndTurn) != 0 {
			observation.Kind = CodexSSEMalformed
			observation.ParseError = errors.New("response.completed has conflicting end_turn authority")
			return observation
		}
		if !hasEndTurn {
			endTurn = envelope.EndTurn
		}
		if len(endTurn) != 0 {
			var value bool
			if bytes.Equal(bytes.TrimSpace(endTurn), []byte("null")) || json.Unmarshal(endTurn, &value) != nil {
				observation.Kind = CodexSSEMalformed
				observation.ParseError = errors.New("response.completed end_turn must be boolean")
				return observation
			}
			observation.EndTurn = &value
		}
		if interrupted {
			ended := false
			observation.EndTurn = &ended
		}
		if rawUsage, ok := codexJSONRawField(response, "usage"); ok {
			var usage struct {
				OutputTokens *int64 `json:"output_tokens"`
			}
			if json.Unmarshal(rawUsage, &usage) == nil && usage.OutputTokens != nil && *usage.OutputTokens >= 0 {
				observation.OutputTokens = usage.OutputTokens
			}
		}
	case envelope.Type == "error":
		observation.Kind = CodexSSEError
		wrapped, err := ParseCodexWrappedError(data)
		if err != nil {
			observation.Kind = CodexSSEMalformed
			observation.ParseError = err
		} else {
			observation.Error = wrapped
		}
	case envelope.Type == "response.failed":
		observation.Kind = CodexSSEError
		wrapped, err := parseCodexResponseFailure(envelope.Response)
		if err != nil {
			observation.Kind = CodexSSEMalformed
			observation.ParseError = err
		} else {
			observation.Error = wrapped
		}
	case envelope.Type == "response.incomplete":
		observation.Kind = CodexSSEError
	case envelope.Type == "codex.rate_limits":
		observation.Kind = CodexSSERateLimits
	default:
		observation.Kind = CodexSSEUnknown
	}
	if observation.Kind == CodexSSEError && len(envelope.Response) != 0 {
		var response struct {
			ID   string          `json:"id"`
			Tier json.RawMessage `json:"service_tier"`
		}
		if json.Unmarshal(envelope.Response, &response) == nil {
			observation.diagnosticResponseID = response.ID
			observation.ServiceTier = decodeCodexServiceTier(response.Tier)
		}
	}
	return observation
}

func parseCodexResponseFailure(raw json.RawMessage) (CodexWrappedError, error) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return CodexWrappedError{}, nil
	}
	var response map[string]json.RawMessage
	if err := json.Unmarshal(raw, &response); err != nil || response == nil {
		return CodexWrappedError{}, errors.New("response.failed requires response object")
	}
	errorPayload, found := codexJSONRawField(response, "error")
	if !found || bytes.Equal(bytes.TrimSpace(errorPayload), []byte("null")) {
		return CodexWrappedError{}, nil
	}
	var nested map[string]json.RawMessage
	if err := json.Unmarshal(errorPayload, &nested); err != nil || nested == nil {
		return CodexWrappedError{}, errors.New("response.failed error must be an object")
	}
	errorType, errorTypePresent, errorTypeValid, err := parseCodexErrorString(nested["type"])
	if err != nil {
		return CodexWrappedError{}, errors.New("response.failed error type must be a string")
	}
	code, codePresent, codeValid, err := parseCodexErrorString(nested["code"])
	if err != nil {
		return CodexWrappedError{}, errors.New("response.failed error code must be a string")
	}
	message, _, _, err := parseCodexErrorString(nested["message"])
	if err != nil {
		return CodexWrappedError{}, errors.New("response.failed error message must be a string")
	}
	return CodexWrappedError{
		Found:     errorTypePresent && errorTypeValid || codePresent && codeValid,
		ErrorType: errorType,
		Code:      code,
		Message:   message,
		HardUsageLimit: errorTypePresent && errorTypeValid && errorType == "usage_limit_reached" ||
			codePresent && codeValid && code == "insufficient_quota",
	}, nil
}

func ParseCodexSSE(body []byte, maxEvent int) ([]CodexSSEObservation, error) {
	parser := NewCodexSSEParser(maxEvent)
	observations, err := parser.Feed(body)
	if err != nil {
		return nil, fmt.Errorf("parse Codex SSE: %w", err)
	}
	final, err := parser.Finish()
	if err != nil {
		return nil, fmt.Errorf("finish Codex SSE: %w", err)
	}
	return append(observations, final...), nil
}
