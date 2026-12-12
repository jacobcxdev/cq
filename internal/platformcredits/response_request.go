package platformcredits

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"net/http"
	"slices"
	"strings"
)

var ErrResponseNotEligible = errors.New("request is not eligible for OpenAI Platform credit fallback")

const (
	platformRequestLimit = 10 << 20
	platformInputLimit   = 922_000
	platformOutputLimit  = 128_000
	platformLongContext  = 272_000
)

// The model pages document rates in USD per million tokens, which is also
// microdollars per token. Charge every input token at the higher 30-minute
// cache-write rate. None of the forms below can request longer retention,
// explicit cache breakpoints, higher service tiers, or separately billed tools.
// https://developers.openai.com/api/docs/models/gpt-6.2-sol
// https://developers.openai.com/api/docs/models/gpt-6.2-astra
// https://developers.openai.com/api/docs/models/gpt-6.3-astra
type responsePrice struct {
	shortWriteTwice int64 // Sol's $2.50/M requires half-microdollar precision.
	shortOutput     int64
	longWrite       int64
	longOutput      int64
}

func platformResponsePrice(model string) (responsePrice, bool) {
	switch model {
	case "gpt-5.6-sol":
		return responsePrice{shortWriteTwice: 13, shortOutput: 30, longWrite: 13, longOutput: 45}, true
	case "gpt-5.6-terra":
		return responsePrice{shortWriteTwice: 5, shortOutput: 15, longWrite: 5, longOutput: 23}, true
	case "gpt-5.6-luna", "gpt-6-luna", "gpt-6.1-terra":
		return responsePrice{shortWriteTwice: 3, shortOutput: 5, longWrite: 3, longOutput: 8}, true
	case "gpt-6-sol", "gpt-6.1-sol", "gpt-6.2-sol":
		return responsePrice{shortWriteTwice: 5, shortOutput: 10, longWrite: 5, longOutput: 15}, true
	case "gpt-6-astra", "gpt-6.2-astra", "gpt-6.3-astra":
		return responsePrice{shortWriteTwice: 20, shortOutput: 40, longWrite: 20, longOutput: 60}, true
	default:
		return responsePrice{}, false
	}
}

type responseObject map[string]json.RawMessage

// PrepareResponse projects a portable Codex turn into a public Responses
// request and returns a conservative cost ceiling in microdollars. The caller
// can narrow the input part of that ceiling using the public counting endpoint.
func PrepareResponse(body []byte) ([]byte, int64, error) {
	if len(body) > platformRequestLimit || !jsontext.Value(body).IsValid() {
		return nil, 0, ErrResponseNotEligible
	}
	input, ok := responseMap(body)
	if !ok {
		return nil, 0, ErrResponseNotEligible
	}
	model, ok := responseString(input["model"])
	price, supported := platformResponsePrice(model)
	if !ok || !supported {
		return nil, 0, ErrResponseNotEligible
	}
	output := responseObject{
		"model":        input["model"],
		"service_tier": json.RawMessage(`"default"`),
		"store":        json.RawMessage(`false`),
	}
	reasoning, ok := standardResponseReasoning(input["reasoning"])
	if !ok {
		return nil, 0, ErrResponseNotEligible
	}
	output["reasoning"] = reasoning
	outputCap := int64(platformOutputLimit)
	for key, value := range input {
		switch key {
		case "model", "reasoning", "store", "service_tier", "include", "prompt_cache_key", "prompt_cache_retention", "client_metadata", "stream_options", "request_country":
			// These are either replaced by the fixed public request settings or
			// omitted from both generation and token-counting requests.
		case "type":
			if !responseOneOf(value, "response.create") {
				return nil, 0, ErrResponseNotEligible
			}
		case "generate":
			if !responseNull(value) && string(value) != "true" {
				return nil, 0, ErrResponseNotEligible
			}
		case "background":
			if !responseNull(value) && string(value) != "false" {
				return nil, 0, ErrResponseNotEligible
			}
		case "prompt_cache_options":
			cache, valid := responseFields(value, "comparison_response_id", "mode", "prewarm", "ttl")
			if !responseNull(value) && (!valid || (!responseNull(cache["prewarm"]) && string(cache["prewarm"]) != "false")) {
				return nil, 0, ErrResponseNotEligible
			}
		case "previous_response_id":
			if !responseNull(value) && !responseOneOf(value, "") {
				return nil, 0, ErrResponseNotEligible
			}
		case "conversation":
			if !responseNull(value) {
				return nil, 0, ErrResponseNotEligible
			}
		case "access_programs":
			program, valid := responseFields(value, "cyber")
			if !responseNull(value) && (!valid || (program["cyber"] != nil && !responseOneOf(program["cyber"], "standard"))) {
				return nil, 0, ErrResponseNotEligible
			}
		case "max_output_tokens":
			if !responseNull(value) && (json.Unmarshal(value, &outputCap) != nil || outputCap < 16 || outputCap > platformOutputLimit) {
				return nil, 0, ErrResponseNotEligible
			}
		case "input":
			projected, err := portableResponseInput(value)
			if err != nil {
				return nil, 0, err
			}
			output[key] = projected
		case "tools":
			if !responseNull(value) {
				tools, err := portableResponseTools(value, input["tool_choice"])
				if err != nil {
					return nil, 0, err
				}
				output[key] = tools
			}
		case "instructions", "tool_choice", "parallel_tool_calls", "stream", "text":
			if !responseNull(value) {
				if !validResponseOption(key, value) {
					return nil, 0, ErrResponseNotEligible
				}
				output[key] = value
			}
		default:
			return nil, 0, ErrResponseNotEligible
		}
	}
	if output["input"] == nil {
		return nil, 0, ErrResponseNotEligible
	}
	output["max_output_tokens"], _ = json.Marshal(outputCap)
	prepared, err := json.Marshal(output)
	if err != nil || len(prepared) > platformRequestLimit {
		return nil, 0, ErrResponseNotEligible
	}
	return prepared, price.cost(platformInputLimit, outputCap), nil
}

// CountResponseInput projects an already prepared request onto exactly the
// fields both public endpoints use to render the model input.
// https://developers.openai.com/api/reference/resources/responses/subresources/input_tokens/methods/count
func CountResponseInput(prepared []byte) ([]byte, error) {
	input, ok := responseMap(prepared)
	if !ok || input["model"] == nil || input["input"] == nil {
		return nil, ErrResponseNotEligible
	}
	output := responseObject{}
	for _, key := range []string{"model", "input", "instructions", "tools", "tool_choice", "parallel_tool_calls", "reasoning", "text"} {
		if value := input[key]; value != nil {
			output[key] = value
		}
	}
	return json.Marshal(output)
}

// QuoteResponse returns the maximum cost at a measured input token count.
func QuoteResponse(prepared []byte, inputTokens int64) (int64, error) {
	price, cap, err := preparedResponsePrice(prepared)
	if err != nil || inputTokens <= 0 || inputTokens > platformInputLimit {
		return 0, ErrResponseNotEligible
	}
	return price.cost(inputTokens, cap), nil
}

// ResponseCost conservatively prices measured terminal usage. It uses the
// maximum applicable input rate so cache accounting cannot understate a debit.
func ResponseCost(prepared []byte, inputTokens, outputTokens int64) (int64, error) {
	price, cap, err := preparedResponsePrice(prepared)
	if err != nil || inputTokens <= 0 || inputTokens > platformInputLimit || outputTokens < 0 || outputTokens > cap {
		return 0, ErrResponseNotEligible
	}
	return price.cost(inputTokens, outputTokens), nil
}

func preparedResponsePrice(prepared []byte) (responsePrice, int64, error) {
	var shape struct {
		Model       string `json:"model"`
		Tier        string `json:"service_tier"`
		OutputLimit int64  `json:"max_output_tokens"`
	}
	if json.Unmarshal(prepared, &shape) != nil || shape.Tier != "default" || shape.OutputLimit < 16 || shape.OutputLimit > platformOutputLimit {
		return responsePrice{}, 0, ErrResponseNotEligible
	}
	price, ok := platformResponsePrice(shape.Model)
	if !ok {
		return responsePrice{}, 0, ErrResponseNotEligible
	}
	return price, shape.OutputLimit, nil
}

func (p responsePrice) cost(input, output int64) int64 {
	if input > platformLongContext {
		return input*p.longWrite + output*p.longOutput
	}
	return (input*p.shortWriteTwice+1)/2 + output*p.shortOutput
}

func standardResponseReasoning(value json.RawMessage) (json.RawMessage, bool) {
	reasoning := responseObject{}
	if !responseNull(value) {
		var ok bool
		reasoning, ok = responseFields(value, "effort", "summary", "generate_summary", "context", "mode")
		if !ok || !optionalResponseEnum(reasoning["effort"], "low", "medium", "high", "xhigh", "max") ||
			!optionalResponseEnum(reasoning["summary"], "auto", "concise", "detailed") ||
			!optionalResponseEnum(reasoning["generate_summary"], "auto", "concise", "detailed") ||
			!optionalResponseEnum(reasoning["context"], "auto", "current_turn", "all_turns") ||
			!optionalResponseEnum(reasoning["mode"], "standard") {
			return nil, false
		}
	}
	reasoning["mode"] = json.RawMessage(`"standard"`)
	encoded, err := json.Marshal(reasoning)
	return encoded, err == nil
}

func validResponseOption(key string, value json.RawMessage) bool {
	switch key {
	case "instructions":
		_, ok := responseString(value)
		return ok
	case "parallel_tool_calls", "stream":
		return bytes.Equal(value, []byte("true")) || bytes.Equal(value, []byte("false"))
	case "tool_choice":
		if responseOneOf(value, "auto", "none", "required") {
			return true
		}
		choice, ok := responseFields(value, "type", "name")
		return ok && responseOneOf(choice["type"], "function", "custom") && nonemptyResponseString(choice["name"])
	case "text":
		options, ok := responseFields(value, "format", "verbosity")
		if !ok || !optionalResponseEnum(options["verbosity"], "low", "medium", "high") {
			return false
		}
		if responseNull(options["format"]) {
			return true
		}
		format, ok := responseFields(options["format"], "type", "name", "description", "schema", "strict")
		return ok && responseOneOf(format["type"], "text", "json_object", "json_schema")
	default:
		return false
	}
}

func portableResponseTools(value, choice json.RawMessage) (json.RawMessage, error) {
	var tools []json.RawMessage
	if json.Unmarshal(value, &tools) != nil || tools == nil {
		return nil, ErrResponseNotEligible
	}
	local := make([]json.RawMessage, 0, len(tools))
	for _, raw := range tools {
		tool, ok := responseMap(raw)
		if !ok {
			return nil, ErrResponseNotEligible
		}
		switch {
		case responseOneOf(tool["type"], "web_search"):
			// Codex offers cached search by default. Omit the optional offer
			// so that the fallback has no separately billed hosted tools.
			if string(tool["external_web_access"]) != "false" || !responseNull(tool["indexed_web_access"]) ||
				(!responseNull(choice) && !responseOneOf(choice, "auto", "none")) {
				return nil, ErrResponseNotEligible
			}
			continue
		case responseOneOf(tool["type"], "tool_search"):
			// A client search returns a tool call and ends generation. The
			// client performs the lookup and posts a separately quoted request.
			if !responseOneOf(tool["execution"], "client") || !onlyResponseFields(tool, "type", "execution", "description", "parameters") {
				return nil, ErrResponseNotEligible
			}
		default:
			if !validResponseLocalTool(tool) {
				return nil, ErrResponseNotEligible
			}
		}
		local = append(local, raw)
	}
	return json.Marshal(local)
}

func validResponseLocalTool(tool responseObject) bool {
	if !responseOneOf(tool["type"], "namespace") {
		return validResponseLocalToolLeaf(tool)
	}
	return nonemptyResponseString(tool["name"]) && onlyResponseFields(tool, "type", "name", "description", "tools") &&
		validResponseLocalToolList(tool["tools"], true)
}

func validResponseLocalToolList(value json.RawMessage, namespaceMembers bool) bool {
	var tools []json.RawMessage
	if json.Unmarshal(value, &tools) != nil || tools == nil || (namespaceMembers && len(tools) == 0) {
		return false
	}
	for _, raw := range tools {
		tool, ok := responseMap(raw)
		if !ok || (namespaceMembers && !validResponseLocalToolLeaf(tool)) || (!namespaceMembers && !validResponseLocalTool(tool)) {
			return false
		}
	}
	return true
}

func validResponseLocalToolLeaf(tool responseObject) bool {
	if !nonemptyResponseString(tool["name"]) || !optionalResponseBoolean(tool["defer_loading"]) {
		return false
	}
	switch {
	case responseOneOf(tool["type"], "function"):
		return onlyResponseFields(tool, "type", "name", "description", "parameters", "strict", "defer_loading")
	case responseOneOf(tool["type"], "custom"):
		if !onlyResponseFields(tool, "type", "name", "description", "format", "defer_loading") {
			return false
		}
		if responseNull(tool["format"]) {
			return true
		}
		format, ok := responseFields(tool["format"], "type", "syntax", "definition")
		return ok && responseOneOf(format["type"], "text", "grammar")
	default:
		return false
	}
}

const foreignCompactionNotice = "Earlier conversation history was compacted by another provider and is unreadable here. Continuing from the remaining readable messages."

func portableResponseInput(value json.RawMessage) (json.RawMessage, error) {
	if _, ok := responseString(value); ok {
		return value, nil
	}
	var items []json.RawMessage
	if json.Unmarshal(value, &items) != nil || items == nil {
		return nil, ErrResponseNotEligible
	}
	projected := make([]responseObject, 0, len(items))
	insertedNotice := false
	readableItems := 0
	for _, raw := range items {
		item, ok := responseMap(raw)
		if !ok || !responseNull(item["encrypted_arguments"]) || !responseNull(item["encrypted_function_args"]) {
			return nil, ErrResponseNotEligible
		}
		if responseOneOf(item["type"], "compaction") {
			if !responseNull(item["encrypted_content"]) {
				if !insertedNotice {
					notice, _ := json.Marshal([]responseObject{
						{"type": json.RawMessage(`"input_text"`), "text": json.RawMessage(`"` + foreignCompactionNotice + `"`)},
					})
					projected = append(projected, responseObject{
						"type":    json.RawMessage(`"message"`),
						"role":    json.RawMessage(`"assistant"`),
						"phase":   json.RawMessage(`"commentary"`),
						"content": notice,
					})
					insertedNotice = true
				}
				continue
			}
			return nil, ErrResponseNotEligible
		}
		// Some Codex items carry an opaque annotation alongside complete
		// readable input. Never treat the annotation itself as a payload.
		annotated := !responseNull(item["encrypted_content"])
		if annotated && (!nonemptyResponseString(item["encrypted_content"]) ||
			!responseOneOf(item["type"], "reasoning", "message", "agent_message", "function_call", "custom_tool_call")) {
			return nil, ErrResponseNotEligible
		}
		delete(item, "id")
		delete(item, "encrypted_content")
		delete(item, "encrypted_arguments")
		delete(item, "encrypted_function_args")
		delete(item, "internal_chat_message_metadata_passthrough")
		if !portableResponseItem(item, annotated) {
			return nil, ErrResponseNotEligible
		}
		if len(item) > 0 {
			projected = append(projected, item)
			readableItems++
		}
	}
	if len(items) > 0 && readableItems == 0 {
		return nil, ErrResponseNotEligible
	}
	return json.Marshal(projected)
}

func portableResponseItem(item responseObject, annotated bool) bool {
	switch {
	case responseOneOf(item["type"], "agent_message"):
		if !onlyResponseFields(item, "type", "author", "recipient", "content", "status") ||
			!setResponseParts(item, "content", true, "input_text") {
			return false
		}
		// As on the subscription adapters, agent deliveries are user input.
		delete(item, "author")
		delete(item, "recipient")
		item["type"] = json.RawMessage(`"message"`)
		item["role"] = json.RawMessage(`"user"`)
		return true
	case responseOneOf(item["type"], "message") || (item["type"] == nil && item["role"] != nil):
		if responseOneOf(item["phase"], "partial_answer") {
			item["phase"] = json.RawMessage(`"commentary"`)
		}
		if !onlyResponseFields(item, "type", "role", "content", "phase", "status") ||
			!responseOneOf(item["role"], "assistant", "developer", "system", "user") ||
			!optionalResponseEnum(item["phase"], "commentary", "final_answer") {
			return false
		}
		return setResponseParts(item, "content", annotated, "input_text", "output_text", "input_image")
	case responseOneOf(item["type"], "reasoning"):
		if !onlyResponseFields(item, "type", "summary", "content", "status") {
			return false
		}
		// Public reasoning IDs and encrypted reasoning are provider-specific.
		// Retell only the readable summary/content as an assistant message.
		summary, ok := responseParts(item["summary"], "summary_text")
		content, valid := responseParts(item["content"], "reasoning_text", "text")
		if !ok || !valid {
			return false
		}
		clear(item)
		if len(summary) == 0 && len(content) == 0 {
			return true
		}
		item["type"] = json.RawMessage(`"message"`)
		item["role"] = json.RawMessage(`"assistant"`)
		item["phase"] = json.RawMessage(`"commentary"`)
		item["content"], _ = json.Marshal(append(summary, content...))
		return true
	case responseOneOf(item["type"], "function_call", "custom_tool_call"):
		field := "arguments"
		if responseOneOf(item["type"], "custom_tool_call") {
			field = "input"
		}
		text, ok := responseString(item[field])
		return ok && (!annotated || strings.TrimSpace(text) != "") && nonemptyResponseString(item["name"]) && nonemptyResponseString(item["call_id"]) &&
			onlyResponseFields(item, "type", "call_id", "name", "namespace", field, "status")
	case responseOneOf(item["type"], "function_call_output", "custom_tool_call_output"):
		if responseOneOf(item["type"], "custom_tool_call_output") {
			// Custom outputs use call_id without the optional native name.
			delete(item, "name")
		}
		return nonemptyResponseString(item["call_id"]) && onlyResponseFields(item, "type", "call_id", "name", "namespace", "output", "status") &&
			setResponseParts(item, "output", false, "input_text", "input_image")
	case responseOneOf(item["type"], "additional_tools"):
		return responseOneOf(item["role"], "developer") && onlyResponseFields(item, "type", "role", "tools") &&
			validResponseLocalToolList(item["tools"], false)
	case responseOneOf(item["type"], "tool_search_call"):
		return responseOneOf(item["execution"], "client") && nonemptyResponseString(item["call_id"]) &&
			onlyResponseFields(item, "type", "call_id", "execution", "arguments", "status")
	case responseOneOf(item["type"], "tool_search_output"):
		return responseOneOf(item["execution"], "client") && nonemptyResponseString(item["call_id"]) &&
			onlyResponseFields(item, "type", "call_id", "execution", "tools", "status") && validResponseLocalToolList(item["tools"], false)
	default:
		return false
	}
}

func setResponseParts(item responseObject, field string, requireContent bool, types ...string) bool {
	value := item[field]
	if text, ok := responseString(value); ok {
		return !requireContent || strings.TrimSpace(text) != ""
	}
	parts, ok := responseParts(value, types...)
	if !ok || responseNull(value) {
		return false
	}
	if requireContent && !slices.ContainsFunc(parts, func(part responseObject) bool {
		text, _ := responseString(part["text"])
		return part["image_url"] != nil || strings.TrimSpace(text) != ""
	}) {
		return false
	}
	item[field], _ = json.Marshal(parts)
	return true
}

func responseParts(value json.RawMessage, types ...string) ([]responseObject, bool) {
	parts := []responseObject{}
	if responseNull(value) {
		return parts, true
	}
	var rawParts []json.RawMessage
	if json.Unmarshal(value, &rawParts) != nil || rawParts == nil {
		return nil, false
	}
	for _, raw := range rawParts {
		part, ok := responseMap(raw)
		if !ok || !responseOneOf(part["type"], types...) {
			return nil, false
		}
		if responseOneOf(part["type"], "input_image") {
			if !validResponseImage(part) {
				return nil, false
			}
			parts = append(parts, part)
			continue
		}
		if _, ok := responseString(part["text"]); !ok || !onlyResponseFields(part, "type", "text", "annotations", "logprobs") {
			return nil, false
		}
		parts = append(parts, responseObject{"type": json.RawMessage(`"input_text"`), "text": part["text"]})
	}
	return parts, true
}

// Only inline images are stable between input_tokens and generation. A
// remote URL can change after quoting, and file IDs belong to another project.
func validResponseImage(part responseObject) bool {
	if !onlyResponseFields(part, "type", "image_url", "detail") ||
		!optionalResponseEnum(part["detail"], "low", "high", "auto", "original") {
		return false
	}
	url, ok := responseString(part["image_url"])
	prefix, payload, found := strings.Cut(url, ";base64,")
	if !ok || !found || !slices.Contains([]string{"data:image/png", "data:image/jpeg", "data:image/webp", "data:image/gif"}, prefix) {
		return false
	}
	data, err := base64.StdEncoding.Strict().DecodeString(payload)
	return err == nil && "data:"+http.DetectContentType(data) == prefix
}

func responseFields(raw json.RawMessage, fields ...string) (responseObject, bool) {
	object, ok := responseMap(raw)
	return object, ok && onlyResponseFields(object, fields...)
}

func onlyResponseFields(object responseObject, fields ...string) bool {
	for key := range object {
		if !slices.Contains(fields, key) {
			return false
		}
	}
	return true
}

func responseMap(raw json.RawMessage) (responseObject, bool) {
	var object responseObject
	err := json.Unmarshal(raw, &object)
	return object, err == nil && object != nil
}

func responseString(raw json.RawMessage) (string, bool) {
	var text string
	if responseNull(raw) || json.Unmarshal(raw, &text) != nil {
		return "", false
	}
	return text, true
}

func nonemptyResponseString(raw json.RawMessage) bool {
	text, ok := responseString(raw)
	return ok && text != ""
}

func responseOneOf(raw json.RawMessage, values ...string) bool {
	text, ok := responseString(raw)
	return ok && slices.Contains(values, text)
}

func optionalResponseEnum(raw json.RawMessage, values ...string) bool {
	return responseNull(raw) || responseOneOf(raw, values...)
}

func optionalResponseBoolean(raw json.RawMessage) bool {
	return responseNull(raw) || string(raw) == "true" || string(raw) == "false"
}

func responseNull(raw json.RawMessage) bool {
	return len(raw) == 0 || bytes.Equal(raw, []byte("null"))
}
