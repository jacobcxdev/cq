package dots

import (
	"encoding/json"
	"testing"
)

func celsiusTestOwners() map[string]Account {
	return map[string]Account{
		"main-room":   {Alias: "primary", ViewerIDs: map[string]bool{"main-user": true}},
		"worker-room": {Alias: "worker", ViewerIDs: map[string]bool{"worker-user": true}},
		"main-root":   {Alias: "primary"},
	}
}

func TestCelsiusTargetsAreOwnerPinned(t *testing.T) {
	owners := celsiusTestOwners()
	for _, test := range []struct {
		command map[string]any
		want    []string
		failure bool
	}{
		{map[string]any{"type": "connect"}, []string{"primary", "worker"}, false},
		{map[string]any{"type": "presence"}, []string{"primary", "worker"}, false},
		{map[string]any{"type": "subscribe", "topic_id": "calpico-chatgpt-messaging"}, []string{"primary", "worker"}, false},
		{map[string]any{"type": "subscribe", "topic_id": "calpico-room-live:worker-room"}, []string{"worker"}, false},
		{map[string]any{"type": "unsubscribe", "topic_id": "calpico-room-live:main-room"}, []string{"primary"}, false},
		{map[string]any{"type": "subscribe", "topic_id": "calpico-room-live:unknown"}, nil, true},
		{map[string]any{"type": "future/mutation", "topic_id": "worker-room"}, []string{"primary"}, false},
	} {
		session := NewCelsiusSession("primary", owners, true)
		wires, err := session.Route(9, test.command)
		var got []string
		for _, wire := range wires {
			got = append(got, wire.Alias)
			if wire.Required != (wire.Alias == "primary" || len(wires) == 1) {
				t.Fatal("unexpected reply dependency")
			}
		}
		if (err != nil) != test.failure {
			t.Fatalf("targets error = %v", err)
		}
		data, _ := json.Marshal(got)
		want, _ := json.Marshal(test.want)
		if string(data) != string(want) {
			t.Fatalf("targets = %s, want %s", data, want)
		}
	}

	// Outside native mode the client waits for both owners, then receives
	// the primary reply without either owner's replay cursor.
	session := NewCelsiusSession("primary", owners, false)
	command := map[string]any{"type": "subscribe", "topic_id": "calpico-chatgpt-messaging", "offset": "primary-cursor"}
	wires, err := session.Route(7, command)
	if err != nil || len(wires) != 2 || wires[0].Command["offset"] != "primary-cursor" || wires[1].Command["offset"] != nil {
		t.Fatal("shared subscription lost its primary cursor boundary")
	}
	if _, ok := session.Reply("worker", wires[0].ID, nil); ok {
		t.Fatal("accepted a reply from the wrong owner")
	}
	if _, ok := session.Reply("primary", wires[0].ID, map[string]any{"recovered": true, "catchups": []any{"old"}}); ok {
		t.Fatal("completed before both owners replied")
	}
	ack, ok := session.Reply("worker", wires[1].ID, nil)
	reply, _ := ack.Reply.(map[string]any)
	if !ok || ack.ID != 7 || ack.OwnerCount != 2 || reply["recovered"] != false || len(reply["catchups"].([]any)) != 0 {
		t.Fatal("failed to combine the two owner replies")
	}
}

func TestCelsiusSecondaryEventsPreserveOwnerAndPrimaryCursor(t *testing.T) {
	original := map[string]any{"type": "message", "topic_id": "calpico-chatgpt-messaging", "offset": "secondary-cursor", "payload": map[string]any{"type": "calpico-message-add", "payload": map[string]any{"room_id": "worker-room", "message": map[string]any{"account_user_id": "worker-user", "content": map[string]any{"text": "synthetic"}}}}}
	session := NewCelsiusSession("primary", celsiusTestOwners(), true)
	got := session.SecondaryFrame(original, "worker")
	if got == nil {
		t.Fatal("owned event dropped")
	}
	if _, ok := got["offset"]; ok {
		t.Fatal("secondary cursor escaped")
	}
	message := got["payload"].(map[string]any)["payload"].(map[string]any)["message"].(map[string]any)
	if message["is_self"] != true {
		t.Fatal("viewer presentation missing")
	}
	precise := celsiusClone(map[string]any{"value": json.Number("9007199254740993")})
	if precise["value"] != json.Number("9007199254740993") {
		t.Fatal("cloning changed an exact JSON integer")
	}
	before := original["payload"].(map[string]any)["payload"].(map[string]any)["message"].(map[string]any)
	if _, exists := before["is_self"]; exists {
		t.Fatal("source event mutated")
	}
	if session.SecondaryFrame(original, "other") != nil {
		t.Fatal("cross-owner event accepted")
	}
	conflict := celsiusClone(original)
	conflict["payload"].(map[string]any)["payload"].(map[string]any)["thread_id"] = "main-root"
	if session.SecondaryFrame(conflict, "worker") != nil {
		t.Fatal("conflicting nested resource accepted")
	}
}
