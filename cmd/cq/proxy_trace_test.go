package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/proxy"
)

func TestProxyTraceFollowCheckpointAttachesCurrentBeforeRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routes.jsonl")
	history := proxyTraceTestRecord("history")
	initial := proxyTraceTestRecord("initial")
	if err := os.WriteFile(path+".1", []byte(history), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	records, follower, err := readProxyTraceRecordsForFollowWithHook(path, proxyTraceFilter{}, func() {
		rotateProxyTraceTestLog(t, path, proxyTraceTestRecord("successor"))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer follower.Close()
	if got, want := proxyTraceIDs(records), []string{"trace:history", "trace:initial", "trace:successor"}; !slices.Equal(got, want) {
		t.Fatalf("trace IDs = %v, want %v", got, want)
	}
}

func TestProxyTraceFollowBridgeKeepsAttachedInodesAcrossRotations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routes.jsonl")
	initial := proxyTraceTestRecord("initial")
	if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	_, follower, err := readProxyTraceRecordsForFollow(path, proxyTraceFilter{})
	if err != nil {
		t.Fatal(err)
	}
	defer follower.Close()
	tail := proxyTraceTestRecord("tail")
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(tail); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	rotateProxyTraceTestLog(t, path, proxyTraceTestRecord("successor-one"))
	var output bytes.Buffer
	if err := follower.readAvailableWithHook(path, proxyTraceFilter{}, &output, true, func() {
		rotateProxyTraceTestLog(t, path, proxyTraceTestRecord("successor-two"))
		rotateProxyTraceTestLog(t, path, proxyTraceTestRecord("successor-three"))
	}); err != nil {
		t.Fatal(err)
	}
	if err := follower.ReadAvailable(path, proxyTraceFilter{}, &output, true); err != nil {
		t.Fatal(err)
	}
	if got, want := proxyTraceOutputIDs(t, output.Bytes()), []string{"trace:tail", "trace:successor-one", "trace:successor-two", "trace:successor-three"}; !slices.Equal(got, want) {
		t.Fatalf("trace IDs = %v, want %v", got, want)
	}
}

func TestProxyTraceFollowFirstPollAttachesRetainedHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routes.jsonl")
	records, follower, err := readProxyTraceRecordsForFollow(path, proxyTraceFilter{})
	if err != nil {
		t.Fatal(err)
	}
	defer follower.Close()
	if len(records) != 0 {
		t.Fatalf("initial records = %+v", records)
	}
	if err := os.WriteFile(path+".1", []byte(proxyTraceTestRecord("retained")), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(proxyTraceTestRecord("current")), 0o600); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if err := follower.ReadAvailable(path, proxyTraceFilter{}, &output, true); err != nil {
		t.Fatal(err)
	}
	if got, want := proxyTraceOutputIDs(t, output.Bytes()), []string{"trace:retained", "trace:current"}; !slices.Equal(got, want) {
		t.Fatalf("trace IDs = %v, want %v", got, want)
	}
}

func proxyTraceTestRecord(id string) string {
	return `{"time":"2026-09-02T10:00:00Z","event_type":"codex_trace","trace_id":"trace:` + id + `","sequence":1,"transport":"http","phase":"terminal","outcome":"success"}` + "\n"
}

func rotateProxyTraceTestLog(t *testing.T, path, current string) {
	t.Helper()
	for index := 3; index >= 1; index-- {
		from := fmt.Sprintf("%s.%d", path, index)
		to := fmt.Sprintf("%s.%d", path, index+1)
		if err := os.Rename(from, to); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	if err := os.Rename(path, path+".1"); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(current), 0o600); err != nil {
		t.Fatal(err)
	}
}

func proxyTraceIDs(records []proxyTraceRecord) []string {
	ids := make([]string, 0, len(records))
	for _, record := range records {
		ids = append(ids, record.TraceID)
	}
	return ids
}

func proxyTraceOutputIDs(t *testing.T, output []byte) []string {
	t.Helper()
	var ids []string
	for _, line := range bytes.Split(bytes.TrimSpace(output), []byte{'\n'}) {
		var record proxyTraceRecord
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, record.TraceID)
	}
	return ids
}

func TestProxyTraceFiltersUserFacingThreadSelector(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routes.jsonl")
	keys := proxy.CodexTraceSessionKeys("codex://threads/thread-one")
	threadKey := ""
	for _, key := range keys {
		if strings.HasPrefix(key, "codex-thread:") {
			threadKey = key
			break
		}
	}
	if threadKey == "" {
		t.Fatal("thread selector did not derive codex-thread correlation")
	}
	old := `{"time":"2026-09-02T10:00:00Z","event_type":"codex_trace","trace_id":"trace:00000000000000000000000000000001","sequence":1,"session_key":"codex-session:aaaaaaaaaaaa","thread_key":"` + threadKey + `","transport":"http","phase":"ingress","outcome":"accepted"}` + "\n"
	current := `{"time":"2026-09-02T10:00:01Z","event_type":"codex_trace","trace_id":"trace:00000000000000000000000000000001","sequence":2,"session_key":"codex-session:aaaaaaaaaaaa","thread_key":"` + threadKey + `","transport":"http","phase":"terminal","outcome":"error","status_code":503,"reason":"bound_unresolved"}` + "\n" +
		`{"time":"2026-09-02T10:00:02Z","event_type":"codex_trace","trace_id":"trace:00000000000000000000000000000002","sequence":1,"session_key":"codex-session:ffffffffffff","transport":"http","phase":"terminal","outcome":"success"}` + "\n"
	if err := os.WriteFile(path+".1", []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(current), 0o600); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	err := runProxyTraceWith([]string{"--session", "codex://threads/thread-one", "--json"}, &output, proxyTraceDependencies{
		LoadConfig: func() (*proxy.Config, error) { return &proxy.Config{DiagnosticsLog: path}, nil },
		Now:        func() time.Time { return time.Date(2026, 9, 2, 10, 1, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatal(err)
	}
	got := output.String()
	if strings.Count(got, `"trace_id"`) != 2 || !strings.Contains(got, `"status_code":503`) || strings.Contains(got, "ffffffffffff") {
		t.Fatalf("output = %s", got)
	}
}

func TestProxyTraceRequiresConfiguredLog(t *testing.T) {
	err := runProxyTraceWith(nil, &bytes.Buffer{}, proxyTraceDependencies{
		LoadConfig: func() (*proxy.Config, error) { return &proxy.Config{}, nil },
		Now:        time.Now,
	})
	if err == nil || !strings.Contains(err.Error(), "diagnostics log is not configured") {
		t.Fatalf("error = %v", err)
	}
}

func TestProxyTraceShowsUpstreamDiagnostics(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routes.jsonl")
	handshake := `{"time":"2026-09-02T10:00:00Z","event_type":"codex_trace","trace_id":"trace:one","sequence":1,"transport":"websocket","phase":"upstream_handshake","stage":"http_upgrade","outcome":"success","upstream_connection_id":"upstream:one","upstream_connection_use":"fresh","dial":{"egress":"direct","address_family":"ipv6","duration_us":18000,"first_response_us":17000,"phases":[{"stage":"dns","duration_us":4000,"outcome":"success"},{"stage":"tcp_connect","duration_us":5000,"outcome":"error","address_family":"ipv4"},{"stage":"tcp_connect","duration_us":6000,"outcome":"success","address_family":"ipv6"}],"request_id":"req_abc","edge_id":"abc-LHR"}}`
	frame := `{"time":"2026-09-02T10:00:01Z","event_type":"codex_trace","trace_id":"trace:one","sequence":2,"transport":"websocket","phase":"upstream_frame","event_name":"created","frame_read_at":"2026-09-02T10:00:00.9Z"}`
	write := `{"time":"2026-09-02T10:00:02Z","event_type":"codex_trace","trace_id":"trace:one","sequence":3,"transport":"websocket","phase":"downstream_write","latency_ms":1200}`
	stall := `{"time":"2026-09-02T10:00:32Z","event_type":"codex_trace","trace_id":"trace:one","sequence":4,"transport":"websocket","phase":"upstream_stall","stream":{"frames_read":2,"frame_bytes_read":1024,"last_frame":"created","last_frame_at":"2026-09-02T10:00:00.9Z","response_id":"resp_abc","read_wait_ms":30000,"socket_at_dispatch":{"scope":"local_tcp_socket","bytes_received":2048,"bytes_sent":1000,"bytes_retransmitted":17,"tcp_state":4},"socket":{"scope":"local_tcp_socket","bytes_received":2259,"bytes_sent":2000,"bytes_retransmitted":17,"tcp_state":4}}}`
	old := proxyTraceTestRecord("old")
	raw := strings.Join([]string{handshake, frame, write, stall, old}, "\n")
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	deps := proxyTraceDependencies{
		LoadConfig: func() (*proxy.Config, error) { return &proxy.Config{DiagnosticsLog: path}, nil },
		Now:        time.Now,
	}
	var output bytes.Buffer
	if err := runProxyTraceWith(nil, &output, deps); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	wants := [][]string{
		{"upstream_handshake success http_upgrade", "upstream_connection=upstream:one", "connection_use=fresh", "egress=direct", "family=ipv6", "dial_us=18000", "first_response_us=17000", "dns=4000us/success", "tcp_connect=5000us/error/ipv4", "tcp_connect=6000us/success/ipv6", "request_id=req_abc", "edge_id=abc-LHR"},
		{"upstream_frame created", "frame_read_at=2026-09-02T10:00:00.9Z"},
		{"downstream_write", "latency_ms=1200"},
		{"upstream_stall", "frames_read=2", "read_wait_ms=30000", "last_frame=created", "last_frame_at=2026-09-02T10:00:00.9Z", "response_id=resp_abc", "socket_scope=local_tcp_socket", "socket_rx_since_dispatch=211", "socket_retransmit_since_dispatch=0"},
		{"2026-09-02T10:00:00Z trace:old #1 http terminal success"},
	}
	if len(lines) != len(wants) {
		t.Fatalf("trace lines = %q", lines)
	}
	for index, fields := range wants {
		for _, want := range fields {
			if !strings.Contains(lines[index], want) {
				t.Errorf("line %d = %q, missing %q", index+1, lines[index], want)
			}
		}
	}
	output.Reset()
	if err := runProxyTraceWith([]string{"--trace", "trace:one", "--json"}, &output, deps); err != nil {
		t.Fatal(err)
	}
	if got, want := output.String(), strings.Join([]string{handshake, frame, write, stall}, "\n")+"\n"; got != want {
		t.Fatalf("raw JSON changed: %q", got)
	}
}

func TestProxyTraceShowsBrokerTimingAndRelayBytes(t *testing.T) {
	raw := `{"event_type":"codex_trace","trace_id":"trace:broker","dial":{"egress":"egress_broker","broker":{"stage":"dns","egress":"direct","duration_us":9200,"phases":[{"stage":"dns","duration_us":9000,"outcome":"error"}]}},"stream":{"relay_bytes_at_dispatch":91,"relay_bytes_read":116}}`
	record, ok := parseProxyTraceRecord([]byte(raw), proxyTraceFilter{})
	if !ok {
		t.Fatal("could not parse broker trace")
	}
	var output bytes.Buffer
	writeProxyTraceRecord(&output, record, false)
	for _, want := range []string{"egress=egress_broker", "broker_egress=direct", "broker_stage=dns", "broker_dns=9000us/error", "relay_rx_since_dispatch=25"} {
		if got := output.String(); !strings.Contains(got, want) {
			t.Errorf("trace = %q, missing %q", got, want)
		}
	}
}

func TestProxyTraceOmitsSocketDeltasWithoutCompatibleSnapshots(t *testing.T) {
	for _, socket := range []string{
		`{"scope":"local_tcp_socket","bytes_received":97,"bytes_retransmitted":17}`,
		`{"scope":"broker_tcp_socket","bytes_received":150,"bytes_retransmitted":17}`,
		`null`,
	} {
		raw := `{"event_type":"codex_trace","trace_id":"one","stream":{"socket_at_dispatch":{"scope":"local_tcp_socket","bytes_received":100,"bytes_retransmitted":17},"socket":` + socket + `}}`
		record, ok := parseProxyTraceRecord([]byte(raw), proxyTraceFilter{})
		if !ok {
			t.Fatalf("could not parse %s", raw)
		}
		var output bytes.Buffer
		writeProxyTraceRecord(&output, record, false)
		if strings.Contains(output.String(), "_since_dispatch=") {
			t.Errorf("trace emitted a misleading delta: %s", output.String())
		}
	}
}
