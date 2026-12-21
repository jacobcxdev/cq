package antigravity

import (
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"testing"
)

func TestSessionActivityBoundaries(t *testing.T) {
	var events []string
	req := Request{OnActivity: func(a Activity) { events = append(events, a.Kind+" "+a.Status+a.Notice) }}
	if req.clientCapabilities()["session"] == nil || len((Request{}).clientCapabilities()) != 0 {
		t.Fatal("invalid capability offer")
	}
	msg := func(session, kind, extra string) message {
		var m message
		if err := json.Unmarshal([]byte(`{"method":"session/update","params":{"sessionId":"`+session+`","update":{"sessionUpdate":"`+kind+`",`+extra+`}}}`), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	in := make(chan message, 8)
	c := client{ctx: t.Context(), id: "s", incoming: in, in: probeWriteCloser{io.Discard}, onActivity: req.OnActivity, onUsage: func(u Usage) { events = append(events, "measurement") }}
	start := msg("s", "compaction_update", `"compactionId":"abc","status":"in_progress"`)
	end := msg("s", "compaction_update", `"compactionId":"abc","status":"completed"`)
	c.receive(start) // session/load replay
	c.prompting.Store(true)
	c.receive(msg("other", "compaction_update", `"compactionId":"abc","status":"completed"`))
	notice := strings.Repeat("界", 520)
	c.receive(msg("s", "notice", `"severity":"warning","title":"`+notice+`"`))
	c.receive(msg("s", "plan", `"entries":[{"content":"Read","status":"in_progress"}]`))
	c.receive(msg("s", "usage_update", `"used":920,"size":1000`))
	c.receive(start)
	c.receive(start)
	in <- end
	in <- msg("s", "agent_thought_chunk", `"content":{"text":"private"}`)
	in <- msg("s", "usage_update", `"used":200,"size":1000`)
	in <- end
	in <- start
	close(in)
	c.drainActivity()
	if c.usage.Used != 200 || !reflect.DeepEqual(events, []string{"notice " + notice, "plan ", "measurement", "compaction in_progress", "compaction completed", "measurement"}) {
		t.Fatalf("lifecycle %v, meter %d", events, c.usage.Used)
	}
}

type probeWriteCloser struct{ io.Writer }

func (probeWriteCloser) Close() error { return nil }
