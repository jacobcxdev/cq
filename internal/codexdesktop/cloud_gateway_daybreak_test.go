package codexdesktop

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestRemoteDaybreakCatalogue(t *testing.T) {
	d := remoteDaybreak{}
	eligible := func(model string) cloudMessage {
		return cloudHarnessObject(cloudHarnessRaw(map[string]any{
			"id": model, "model": model, "displayName": "Native", "isDefault": true,
			"supportedReasoningEfforts": []string{"low", "high"},
			"availableAccessPrograms":   map[string]any{"cyber": []string{"standard", "daybreakBlue", "daybreakRed", "daybreakBlue"}, "daybreakAvailability": "available"},
		}))
	}
	hidden := eligible("internal")
	hidden["hidden"] = cloudHarnessRaw(true)
	blocked := eligible("blocked")
	blocked["availableAccessPrograms"] = cloudHarnessRaw(map[string]any{"cyber": []string{"daybreakBlue"}, "daybreakAvailability": "enrollmentRequired"})
	list := cloudMessage{"data": cloudHarnessRaw([]cloudMessage{eligible("one"), hidden, blocked}), "nextCursor": cloudHarnessRaw("page2")}
	if !d.project(list, false) || len(d.aliases) != 2 {
		t.Fatal("wrong Daybreak variants")
	}
	var rows []cloudMessage
	if json.Unmarshal(list["data"], &rows) != nil || len(rows) != 5 || cloudHarnessString(list, "nextCursor") != "page2" || string(rows[0]["isDefault"]) != "true" {
		t.Fatal("lost native rows or pagination")
	}
	for i, name := range []string{"Blue", "Red"} {
		row := rows[3+i]
		if cloudHarnessString(row, "displayName") != "Native · Daybreak "+name || string(row["isDefault"]) != "false" || !bytes.Equal(row["supportedReasoningEfforts"], rows[0]["supportedReasoningEfforts"]) || !bytes.Equal(row["id"], row["model"]) {
			t.Fatal("wrong alias metadata")
		}
	}
	list["data"] = cloudHarnessRaw([]cloudMessage{eligible("two")})
	if !d.project(list, true) || len(d.aliases) != 4 {
		t.Fatal("lost first page")
	}
	list["data"] = cloudHarnessRaw([]cloudMessage{blocked})
	if d.project(list, false) || len(d.aliases) != 0 {
		t.Fatal("stale entitlement")
	}
}

func daybreakSender(t *testing.T, gw *cloudHarnessGateway, s *cloudHarnessGatewaySession) func(bool, int, string) cloudMessage {
	t.Helper()
	return func(native bool, n int, msg string) cloudMessage {
		t.Helper()
		reply, err := gw.message(s, !native, mobileFrame(native, "phone", n, msg))
		if err != nil {
			t.Fatal(err)
		}
		e, ok := decodeCloudGatewayEnvelope(reply)
		if !ok {
			t.Fatal("lost envelope")
		}
		return e.Message
	}
}

func TestRemoteDaybreakGateway(t *testing.T) {
	gw, _ := mobileFixture(t)
	gw.h.b.deps.gemini = nil
	s := &cloudHarnessGatewaySession{}
	send := daybreakSender(t, gw, s)
	send(false, 1, `{"id":1,"method":"model/list","params":{}}`)
	list := send(true, 1, `{"id":1,"result":{"data":[{"id":"one","model":"one","displayName":"One","availableAccessPrograms":{"cyber":["daybreakBlue"],"daybreakAvailability":"available"}}]}}`)
	if !bytes.Contains(list["result"], []byte("cq-daybreak-blue-one")) {
		t.Fatal("missing remote alias without ACP")
	}
	const start = `{"id":2,"method":"thread/start","params":{"model":"cq-daybreak-blue-one","config":{"model":"cq-daybreak-blue-one"}}}`
	if got := send(false, 2, start); bytes.Contains(got["params"], []byte("cq-daybreak-")) || string(cloudHarnessObject(got["params"])["daybreakEnabled"]) != "true" {
		t.Fatal("alias leaked into thread")
	}
	send(true, 2, `{"id":2,"result":{"thread":{"id":"t","model":"one","daybreakEnabled":true},"model":"one"}}`)
	const turn = `{"id":3,"method":"turn/start","params":{"threadId":"t","collaborationMode":{"settings":{"model":"cq-daybreak-blue-one","reasoning_effort":"high"}}}}`
	for range 2 {
		p := cloudHarnessObject(send(false, 3, turn)["params"])
		if cloudHarnessRequestedModel(p) != "one" || geminiEffort(p) != "high" || cloudHarnessString(p, "cyberAccessProgram") != "daybreakBlue" {
			t.Fatal("lost programme or effort on replay")
		}
	}
	if _, err := gw.message(s, true, mobileFrame(false, "other", 1, start)); err == nil {
		t.Fatal("another stream used unadvertised alias")
	}
	send(true, 3, `{"id":3,"result":{"turn":{"id":"turn"}}}`)
	settings := send(true, 4, `{"method":"thread/settings/updated","params":{"threadId":"t","threadSettings":{"model":"one"}}}`)
	if !bytes.Contains(settings["params"], []byte("cq-daybreak-blue-one")) {
		t.Error("native settings reset the remote picker")
	}
	p := cloudHarnessObject(send(false, 4, `{"id":4,"method":"turn/start","params":{"threadId":"t","cyberAccessProgram":"standard"}}`)["params"])
	if cloudHarnessString(p, "cyberAccessProgram") != "standard" {
		t.Fatal("overrode native programme")
	}
	p = cloudHarnessObject(send(false, 5, `{"id":5,"method":"turn/start","params":{"threadId":"t","model":"one","cyberAccessProgram":"daybreakRed"}}`)["params"])
	if cloudHarnessString(p, "cyberAccessProgram") != "daybreakRed" {
		t.Error("overrode explicit programme for native model")
	}
	send(false, 6, `{"id":6,"method":"thread/metadata/update","params":{"threadId":"t","daybreakEnabled":false}}`)
	send(true, 6, `{"id":6,"result":{"thread":{"id":"t","model":"one","daybreakEnabled":false}}}`)
	p = cloudHarnessObject(send(false, 7, `{"id":7,"method":"turn/start","params":{"threadId":"t"}}`)["params"])
	if cloudHarnessString(p, "cyberAccessProgram") == "daybreakBlue" {
		t.Error("ignored native toggle off")
	}
}

func TestRemoteDaybreakResumeBeforeDiscovery(t *testing.T) {
	gw, _ := mobileFixture(t)
	s := &cloudHarnessGatewaySession{}
	send := daybreakSender(t, gw, s)
	send(false, 1, `{"id":1,"method":"thread/resume","params":{"threadId":"t"}}`)
	send(true, 1, `{"id":1,"result":{"model":"one","thread":{"id":"t","model":"one","daybreakEnabled":true}}}`)
	send(false, 2, `{"id":2,"method":"model/list","params":{}}`)
	send(true, 2, `{"id":2,"result":{"data":[{"id":"one","model":"one","displayName":"One","availableAccessPrograms":{"cyber":["daybreakRed"],"daybreakAvailability":"available"}}]}}`)
	p := cloudHarnessObject(send(false, 3, `{"id":3,"method":"turn/start","params":{"threadId":"t"}}`)["params"])
	if cloudHarnessString(p, "cyberAccessProgram") != "daybreakRed" {
		t.Fatal("lost saved Daybreak after delayed catalogue")
	}
}
