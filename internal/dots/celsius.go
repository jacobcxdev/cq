package dots

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
)

// CelsiusAliases lists verified owners with the primary first.
func CelsiusAliases(primary string, owners map[string]Account) []string {
	set := map[string]bool{primary: true}
	for _, owner := range owners {
		set[owner.Alias] = true
	}
	secondary := make([]string, 0, len(set))
	for alias := range set {
		if alias != primary {
			secondary = append(secondary, alias)
		}
	}
	slices.Sort(secondary)
	return append([]string{primary}, secondary...)
}

// DecodeCelsiusFrame decodes a single JSON frame without rounding numeric IDs.
func DecodeCelsiusFrame(data []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("Invalid Celsius JSON frame")
	}
	return value, nil
}

func celsiusTargets(command map[string]any, primary string, owners map[string]Account) ([]string, error) {
	kind, _ := command["type"].(string)
	topic, _ := command["topic_id"].(string)
	if kind == "connect" || kind == "presence" || ((kind == "subscribe" || kind == "unsubscribe") && celsiusTopic(topic)) {
		return CelsiusAliases(primary, owners), nil
	}
	if (kind == "subscribe" || kind == "unsubscribe") && strings.HasPrefix(topic, "calpico-room-live:") {
		owner, ok := owners[strings.TrimPrefix(topic, "calpico-room-live:")]
		if !ok {
			return nil, errors.New("Unknown live room")
		}
		return []string{owner.Alias}, nil
	}
	return []string{primary}, nil
}

func celsiusTopic(topic string) bool {
	return topic == "calpico-chatgpt-messaging" || topic == "calpico-chatgpt-messaging-all"
}

func celsiusClone(value map[string]any) map[string]any {
	data, _ := json.Marshal(value)
	cloned, _ := DecodeCelsiusFrame(data)
	return cloned.(map[string]any)
}

// SecondaryFrame projects only events belonging to the verified sender.
func (s *CelsiusSession) SecondaryFrame(frame map[string]any, source string) map[string]any {
	owners := s.owners
	if frame["type"] != "message" {
		return nil
	}
	payload, ok := frame["payload"].(map[string]any)
	if !ok {
		return nil
	}
	kind, _ := payload["type"].(string)
	switch kind {
	case "calpico-room-read-receipt", "calpico-is-responding-heartbeat", "calpico-message-update", "calpico-room-update", "calpico-message-add", "calpico-room-read", "calpico-room-metadata-update", "calpico-room-leave", "calpico-room-live":
	default:
		return nil
	}
	value, ok := payload["payload"].(map[string]any)
	if !ok {
		return nil
	}
	room, _ := value["room_id"].(string)
	if room == "" {
		if nested, ok := value["room"].(map[string]any); ok {
			room, _ = nested["id"].(string)
		}
	}
	owner, ok := owners[room]
	if !ok || owner.Alias != source {
		return nil
	}
	topic, _ := frame["topic_id"].(string)
	if !celsiusTopic(topic) && topic != "calpico-room-live:"+room {
		return nil
	}
	if celsiusConflicting(payload, owners, source) {
		return nil
	}
	result := celsiusClone(frame)
	delete(result, "offset")
	projected := result["payload"].(map[string]any)["payload"].(map[string]any)
	if message, ok := projected["message"].(map[string]any); ok {
		celsiusProjectMessage(message, owner.ViewerIDs)
	}
	if envelope, ok := projected["room"].(map[string]any); ok {
		celsiusProjectEnvelope(envelope, owner.ViewerIDs)
	}
	return result
}

func celsiusConflicting(value any, owners map[string]Account, source string) bool {
	switch value := value.(type) {
	case map[string]any:
		for key, item := range value {
			if key == "room_id" || key == "thread_id" || key == "aeon_id" {
				if resource, ok := item.(string); ok {
					if owner, known := owners[resource]; known && owner.Alias != source {
						return true
					}
				}
			}
			if celsiusConflicting(item, owners, source) {
				return true
			}
		}
	case []any:
		for _, item := range value {
			if celsiusConflicting(item, owners, source) {
				return true
			}
		}
	}
	return false
}

func celsiusProjectMessage(message map[string]any, viewers map[string]bool) {
	_, raw := message["raw_messages"]
	role, exists := message["role"]
	viewer, _ := message["account_user_id"].(string)
	if !raw && (!exists || role == "user") && viewers[viewer] {
		message["is_self"] = true
	}
	if reply, ok := message["reply_to"].(map[string]any); ok {
		if nested, ok := reply["message"].(map[string]any); ok {
			celsiusProjectMessage(nested, viewers)
		}
	}
}

func celsiusProjectEnvelope(envelope map[string]any, viewers map[string]bool) {
	for _, key := range []string{"items", "latest_messages"} {
		if messages, ok := envelope[key].([]any); ok {
			for _, value := range messages {
				if message, ok := value.(map[string]any); ok {
					celsiusProjectMessage(message, viewers)
				}
			}
		}
	}
}
