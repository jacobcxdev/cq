package proxy

import (
	"context"
	"crypto/subtle"
	"fmt"
	"io"
	"net/http"

	codex "github.com/jacobcxdev/cq/internal/provider/codex"
)

func (s *Server) doCodexRequest(ctx context.Context, requestedModel string, req *http.Request, additionalModels ...string) (*http.Response, RouteChoice, CandidateAttempt, error) {
	return s.doCodexRequestExcluding(ctx, requestedModel, req, nil, additionalModels...)
}

func (s *Server) doCodexRequestExcluding(ctx context.Context, requestedModel string, req *http.Request, exclusions []codex.SelectionExclusion, additionalModels ...string) (*http.Response, RouteChoice, CandidateAttempt, error) {
	if s == nil {
		return nil, RouteChoice{}, CandidateAttempt{}, fmt.Errorf("no Codex accounts configured")
	}
	// Compatibility seam for embedders supplying an already-authenticated
	// transport. CQ production always uses CodexRequests.
	if s.CodexRequests == nil {
		if len(exclusions) != 0 {
			return nil, RouteChoice{}, CandidateAttempt{}, ErrSessionPolicyUnavailable
		}
		if s.CodexTransport == nil {
			return nil, RouteChoice{}, CandidateAttempt{}, fmt.Errorf("no Codex accounts configured")
		}
		response, err := roundTripCodexWithTrace(s.CodexTransport, req)
		return response, RouteChoice{}, CandidateAttempt{}, err
	}
	return s.CodexRequests.do(ctx, CodexRouteRequirements{
		RequestedModel: requestedModel,
		RequiredModels: additionalModels,
	}, req, exclusions)
}

func (s *Server) codexHTTPAvailable() bool {
	return s != nil && (s.CodexRequests != nil || s.CodexTransport != nil)
}

const codexRoutingAuthenticationUnavailable = "codex_routing_authentication_unavailable"
const codexRoutedAuthErrorEvent = `{"type":"error","status":502,"error":{"type":"` + codexRoutingAuthenticationUnavailable + `","message":"Codex routing account authentication unavailable"}}`

// Only the outbound credential can establish whether a provider rejection is
// about the caller. Retained responses can lack this provenance.
func codexSameCallerCredential(callerRequest, upstreamRequest *http.Request) bool {
	caller, callerErr := exactBearer(callerRequest)
	upstream, upstreamErr := exactBearer(upstreamRequest)
	return callerErr == nil && upstreamErr == nil &&
		subtle.ConstantTimeCompare([]byte(caller), []byte(upstream)) == 1 &&
		callerRequest.Header.Get("ChatGPT-Account-ID") == upstreamRequest.Header.Get("ChatGPT-Account-ID")
}

func relayCodexHTTPResponse(w http.ResponseWriter, request *http.Request, response *http.Response, flush bool) (int, error) {
	status := response.StatusCode
	if (status == http.StatusUnauthorized || status == http.StatusForbidden) && !codexSameCallerCredential(request, response.Request) {
		authRejected := status == http.StatusUnauthorized
		if status == http.StatusForbidden {
			payload, complete, err := inspectAttemptResponseForClassification(response)
			if err != nil {
				writeError(w, http.StatusBadGateway, "api_error", "Codex upstream response unavailable")
				return http.StatusBadGateway, err
			}
			if complete {
				wrapped, err := parseCodexHTTPError(payload, status)
				authRejected = err == nil && wrapped.AuthFailure
			}
		}
		if authRejected {
			writeError(w, http.StatusBadGateway, codexRoutingAuthenticationUnavailable, "Codex routing account authentication unavailable")
			return http.StatusBadGateway, nil
		}
	}
	for key, values := range response.Header {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	w.WriteHeader(status)
	if !flush {
		_, err := io.Copy(w, response.Body)
		return status, err
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		_, err := io.Copy(w, response.Body)
		return status, err
	}
	buffer := make([]byte, 4096)
	for {
		read, err := response.Body.Read(buffer)
		if read > 0 {
			if _, writeErr := w.Write(buffer[:read]); writeErr != nil {
				return status, writeErr
			}
			flusher.Flush()
		}
		if err != nil {
			if err == io.EOF {
				return status, nil
			}
			return status, err
		}
	}
}
