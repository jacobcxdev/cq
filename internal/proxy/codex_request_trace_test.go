package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestCodexRequestTraceResetsFinalAttemptAndSeparatesPhaseDurations(t *testing.T) {
	start := time.Now()
	trace := newCodexRequestTrace(start, "")
	trace.setRequestedTier("fast")
	trace.dispatch(start.Add(20 * time.Millisecond))
	trace.observe(classifyCodexSSEData([]byte(`{"type":"error","status":429,"error":{"type":"usage_limit_reached"}}`)), start.Add(100*time.Millisecond))
	trace.dispatch(start.Add(300 * time.Millisecond))
	trace.observe(classifyCodexSSEData([]byte(`{"type":"response.created","response":{"id":"r","service_tier":"default"}}`)), start.Add(325*time.Millisecond))
	trace.observe(classifyCodexSSEData([]byte(`{"type":"response.output_text.delta","delta":""}`)), start.Add(340*time.Millisecond))
	trace.observe(classifyCodexSSEData([]byte(`{"type":"response.function_call_arguments.delta","delta":"{"}`)), start.Add(350*time.Millisecond))
	trace.observe(classifyCodexSSEData([]byte(`{"type":"response.output_text.delta","delta":"ready"}`)), start.Add(400*time.Millisecond))
	trace.observe(classifyCodexSSEData([]byte(`{"type":"response.completed","response":{"id":"r","service_tier":"priority"}}`)), start.Add(600*time.Millisecond))
	got := trace.snapshot(start.Add(615*time.Millisecond), true)
	if got.UpstreamAttempts != 2 || got.RequestedServiceTier != "fast" || got.ResponseServiceTier != "priority" || got.Outcome != "completed" {
		t.Fatalf("trace = %+v", got)
	}
	for _, check := range []struct {
		name string
		got  *float64
		want float64
	}{
		{"proxy before upstream", got.ProxyBeforeUpstream, 20},
		{"before last attempt", got.BeforeLastAttempt, 300},
		{"upstream created", got.UpstreamCreated, 25},
		{"upstream first output", got.UpstreamFirstOutput, 50},
		{"upstream first text", got.UpstreamFirstText, 100},
		{"upstream completion", got.UpstreamCompletion, 300},
		{"proxy after upstream", got.ProxyAfterUpstream, 15},
		{"proxy total", got.ProxyTotal, 615},
	} {
		if check.got == nil || *check.got != check.want {
			t.Errorf("%s = %v, want %.0f ms", check.name, check.got, check.want)
		}
	}
}

func TestCodexWSRequestTracesKeepInterleavedTiersOnTheirOwnLanes(t *testing.T) {
	var traces codexWSRequestTraces
	start := time.Now()
	add := func(request string) string {
		diagnostics := &routeDiagnostics{}
		diagnostics.startCodexTrace(start)
		tier, lane := codexRequestTierAndStream([]byte(request))
		diagnostics.trace.setRequestedTier(tier)
		diagnostics.trace.dispatch(start.Add(time.Millisecond))
		traces.add(diagnostics, lane, nil)
		return diagnostics.trace.snapshot(start, false).ID
	}
	priority := add(`{"type":"response.create","stream_id":"private-lane-a","service_tier":"fast"}`)
	flex := add(`{"method":"response/create","params":{"stream_id":"private-lane-b","service_tier":"flex"}}`)
	queued := add(`{"type":"response.create","stream_id":"private-lane-a","service_tier":"secret-tier"}`)
	for _, event := range []string{
		`{"type":"response.created","stream_id":"private-lane-a","response":{"id":"a"}}`,
		`{"type":"response.created","stream_id":"private-lane-b","response":{"id":"b"}}`,
	} {
		if diag, _ := traces.observe(classifyCodexSSEData([]byte(event)), start.Add(3*time.Millisecond)); diag != nil {
			t.Fatal("creation ended a request trace")
		}
	}
	for _, tc := range []struct{ event, id, wanted, served string }{
		{`{"type":"response.completed","stream_id":"private-lane-b","response":{"id":"b","service_tier":"flex"}}`, flex, "flex", "flex"},
		{`{"type":"response.completed","stream_id":"private-lane-a","response":{"id":"a","service_tier":"priority"}}`, priority, "fast", "priority"},
		{`{"type":"response.failed","stream_id":"private-lane-a","response":{"id":"c","service_tier":"secret-tier"}}`, queued, "unknown", "unknown"},
	} {
		diag, metrics := traces.observe(classifyCodexSSEData([]byte(tc.event)), start.Add(15*time.Millisecond))
		if diag == nil || metrics != nil {
			t.Fatalf("trace completion = (%v, %v), want terminal trace without TPS", diag, metrics)
		}
		trace := diag.trace.snapshot(start.Add(16*time.Millisecond), true)
		if trace.ID != tc.id || trace.RequestedServiceTier != tc.wanted || trace.ResponseServiceTier != tc.served {
			t.Fatalf("trace = %+v, want %s with tiers %s and %s", trace, tc.id, tc.wanted, tc.served)
		}
	}
}

func TestCodexHTTPTraceMeasuresConnectionAndWaitAfterRequestWrite(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Openai-Processing-Ms", "NaN")
		writer.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	request := httptest.NewRequest(http.MethodPost, upstream.URL, nil)
	request.RequestURI = ""
	ctx, diag := withRouteDiagnostics(request.Context())
	diag.startCodexTrace(time.Now())
	response, err := roundTripCodexWithTrace(upstream.Client().Transport, request.WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	trace := diag.trace.snapshot(time.Now(), true)
	if trace.UpstreamConnection == nil || trace.ConnectionReused == nil || *trace.ConnectionReused || trace.HeadersAfterWrite == nil || trace.OpenAIProcessing != nil {
		t.Fatalf("trace = %+v, want a fresh connection, header wait, and no invalid backend timing", trace)
	}
}
