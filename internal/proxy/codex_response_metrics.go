package proxy

import (
	"context"
	"io"
	"mime"
	"net/http"
	"time"
)

// CodexResponseMetrics describes one Responses stream as observed by the proxy.
type CodexResponseMetrics struct {
	OutputTokens          int64   `json:"output_tokens"`
	DurationMS            float64 `json:"duration_ms"`
	OutputTokensPerSecond float64 `json:"output_tokens_per_second"`
}

type codexResponseMeasurement struct {
	createdAt  time.Time
	responseID string
}

func (measurement *codexResponseMeasurement) observe(event CodexSSEObservation, at time.Time) *CodexResponseMetrics {
	switch event.Kind {
	case CodexSSECreated:
		*measurement = codexResponseMeasurement{}
		if len(event.ResponseID) <= codexTurnIDMaxBytes {
			*measurement = codexResponseMeasurement{createdAt: at, responseID: event.ResponseID}
		}
	case CodexSSEError, CodexSSEMalformed, CodexSSEDone:
		*measurement = codexResponseMeasurement{}
	case CodexSSECompleted:
		if measurement.responseID != "" && event.ResponseID != "" && measurement.responseID != event.ResponseID {
			return nil
		}
		createdAt := measurement.createdAt
		*measurement = codexResponseMeasurement{}
		if createdAt.IsZero() || !at.After(createdAt) || event.OutputTokens == nil {
			return nil
		}
		duration := at.Sub(createdAt)
		return &CodexResponseMetrics{
			OutputTokens:          *event.OutputTokens,
			DurationMS:            float64(duration) / float64(time.Millisecond),
			OutputTokensPerSecond: float64(*event.OutputTokens) / duration.Seconds(),
		}
	}
	return nil
}

type codexMetricsBody struct {
	io.ReadCloser
	parser      *CodexSSEParser
	measurement codexResponseMeasurement
	diagnostics *routeDiagnostics
	workload    *workloadAttempt
	metrics     *CodexResponseMetrics
}

func codexResponseMetricsDiagnostics(ctx context.Context) *routeDiagnostics {
	diag, _ := ctx.Value(routeDiagnosticsContextKey{}).(*routeDiagnostics)
	if diag == nil || !diag.captureResponseMetrics {
		return nil
	}
	return diag
}

func captureCodexHTTPResponseMetrics(ctx context.Context, response *http.Response, workload *workloadAttempt) *codexMetricsBody {
	diag := codexResponseMetricsDiagnostics(ctx)
	if (diag == nil && workload == nil) || response == nil || response.Body == nil ||
		response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return nil
	}
	if contentType := response.Header.Get("Content-Type"); contentType != "" {
		mediaType, _, err := mime.ParseMediaType(contentType)
		if err != nil || mediaType != "text/event-stream" {
			return nil
		}
	}
	body := &codexMetricsBody{ReadCloser: response.Body, parser: NewCodexSSEParser(0), diagnostics: diag, workload: workload}
	response.Body = body
	return body
}

func (body *codexMetricsBody) Read(buffer []byte) (int, error) {
	n, err := body.ReadCloser.Read(buffer)
	if n == 0 || body.parser == nil {
		return n, err
	}
	// All events in one transport read share a timestamp. The proxy cannot
	// resolve a generation interval when creation and completion arrive together.
	at := time.Now()
	events, parseErr := body.parser.Feed(buffer[:n])
	for _, event := range events {
		body.workload.confirmSpeed(at, event.ServiceTier)
		switch event.Kind {
		case CodexSSECompleted:
			body.workload.finish(at, "served")
		case CodexSSEError:
			body.workload.finish(at, subscriptionFailureOutcome(event))
		}
		if body.diagnostics == nil {
			continue
		}
		if trace := body.diagnostics.trace; trace != nil {
			trace.observe(event, at)
		}
		if metrics := body.measurement.observe(event, at); metrics != nil {
			body.metrics = metrics
			body.parser = nil
			break
		}
	}
	if parseErr != nil {
		body.parser = nil
	}
	return n, err
}

func (body *codexMetricsBody) record(relayErr error) {
	if body == nil || body.diagnostics == nil || relayErr != nil {
		return
	}
	body.diagnostics.recordResponseMetrics(body.metrics)
}

type codexWSResponseMetricsSinkKey struct{}

type codexWSResponseMetricsSink func(*routeDiagnostics, *CodexResponseMetrics)

func withCodexWSResponseMetricsSink(ctx context.Context, sink codexWSResponseMetricsSink) context.Context {
	return context.WithValue(ctx, codexWSResponseMetricsSinkKey{}, sink)
}
