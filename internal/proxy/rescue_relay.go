package proxy

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	stdhttputil "net/http/httputil"
	"net/url"
	"strings"
)

type RescueRelay struct {
	LocalToken string
	Transport  http.RoundTripper
	Origin     *url.URL
	// Unavailable refuses rather than running a competing VPN identity while
	// a separate normal worker drains or recovers.
	Unavailable bool
}

func (relay *RescueRelay) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if relay == nil || relay.Unavailable || request == nil || !validRescueOrigin(relay.Origin) {
		writeRescueError(writer, http.StatusServiceUnavailable, "rescue_unavailable")
		return
	}
	// Explicit rescue bypasses worker routing and spending policy. Only
	// upstream credentials may cross this boundary, even without a worker.
	if strings.HasPrefix(request.URL.Path, "/_cq/") || normalCallerPolicy(request) == normalCallerRouteLocal {
		http.Error(writer, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return
	}
	for name := range request.Header {
		key := http.CanonicalHeaderKey(name)
		switch {
		case key == "Authorization":
			bearer, err := exactBearer(request)
			if name != "Authorization" || err != nil || subtle.ConstantTimeCompare([]byte(bearer), []byte(relay.LocalToken)) == 1 {
				http.Error(writer, http.StatusText(http.StatusForbidden), http.StatusForbidden)
				return
			}
		case key == "Proxy-Authorization", key == "X-Api-Key", strings.HasPrefix(key, "X-Cq-"):
			delete(request.Header, name)
		}
	}

	proxy := &stdhttputil.ReverseProxy{
		Rewrite: func(proxyRequest *stdhttputil.ProxyRequest) {
			proxyRequest.SetURL(relay.Origin)
			proxyRequest.Out.URL.RawQuery = proxyRequest.In.URL.RawQuery
		},
		Transport:     relay.Transport,
		FlushInterval: -1,
		ErrorHandler: func(writer http.ResponseWriter, _ *http.Request, _ error) {
			writeRescueError(writer, http.StatusBadGateway, "rescue_upstream_unavailable")
		},
	}
	proxy.ServeHTTP(writer, request)
}

func validRescueOrigin(origin *url.URL) bool {
	return origin != nil && origin.Scheme == "https" && origin.Host == "chatgpt.com" && origin.Path == "/backend-api/codex" && origin.RawQuery == "" && origin.Fragment == "" && origin.User == nil
}

func writeRescueError(writer http.ResponseWriter, status int, code string) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(map[string]any{"error": map[string]string{"type": "rescue_error", "code": code}})
}
