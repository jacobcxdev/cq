package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// ServeAdoptedListenerWithCallerAuthority applies the supervised runtime's
// caller admission checks when the normal proxy serves its listener directly.
func (s *Server) ServeAdoptedListenerWithCallerAuthority(ctx context.Context, listener net.Listener, admissions *NormalCallerAdmissionStore, source NormalCallerCredentialSource, mode RuntimeModeEvidenceStore, credits rescueCreditPolicy) error {
	var stop func()
	defer func() {
		if stop != nil {
			stop()
		}
	}()
	return s.serveWithIngress(ctx, listener, func(next http.Handler) (http.Handler, error) {
		if admissions == nil {
			return nil, ErrNormalCallerAuthUnavailable
		}
		var key [sha256.Size]byte
		if _, err := rand.Read(key[:]); err != nil {
			return nil, ErrNormalCallerAuthUnavailable
		}
		defer clear(key[:])
		normal, err := newStandaloneCallerIngress(next, NewNormalCallerBranchClassifier(s.Catalog), source, admissions, key[:])
		if err != nil || s.Config.ResolvedProxyResilienceStateDir() == "" {
			return normal, err
		}
		lifetime, cancel := context.WithCancel(ctx)
		supervisor, err := s.newStandaloneRescue(lifetime, normal, admissions, key[:], mode, credits)
		if err != nil {
			cancel()
			return nil, err
		}
		stop = func() { supervisor.stopStandalone(cancel) }
		return supervisor, nil
	})
}

func (supervisor *RuntimeSupervisor) stopStandalone(cancel context.CancelFunc) {
	// Entry and exit register their transitions under this same lock.
	// Seal admission before waiting and releasing the mode selector.
	supervisor.mu.Lock()
	supervisor.trafficMode = TrafficModeDrain
	supervisor.mu.Unlock()
	cancel()
	supervisor.rescueTransitions.Wait()
}

// The standalone listener already owns normal caller admission, the mode
// selector, and Codex egress. Reuse them without creating a worker process.
func (s *Server) newStandaloneRescue(ctx context.Context, normal http.Handler, admissions NormalCallerAdmissionConsumer, key []byte, mode RuntimeModeEvidenceStore, credits rescueCreditPolicy) (*RuntimeSupervisor, error) {
	if s.CodexModelsTransport == nil || credits == nil {
		return nil, ErrRuntimeSupervisorUnavailable
	}
	authority, err := NewNormalCallerAuthority(key, 1, []NormalCallerCredentialV1{{
		Domain: NormalCallerLocal, Bearer: s.Config.LocalToken, SubjectID: "local-control",
	}}, admissions, time.Now, rand.Reader)
	if err != nil {
		return nil, err
	}
	origin, err := url.Parse(DefaultCodexUpstream)
	if err != nil {
		return nil, err
	}
	relay := &RescueRelay{Origin: origin, Transport: s.CodexModelsTransport, ExtraCredits: credits}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Control credentials and private routes never belong on the Codex relay.
		if strings.HasPrefix(r.URL.Path, "/_cq/") || normalCallerPolicy(r) == normalCallerRouteLocal {
			http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
			return
		}
		for name := range r.Header {
			switch http.CanonicalHeaderKey(name) {
			case "Authorization":
				bearer, err := exactBearer(r)
				if name != "Authorization" || err != nil || authority.DeniesBearer([]byte(bearer)) {
					http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
					return
				}
			case "Proxy-Authorization", "X-Api-Key", "X-Cq-Token", runtimeCallerAuthorityHeader:
				delete(r.Header, name)
			}
		}
		relay.ServeHTTP(w, r)
	})
	supervisor := newRuntimeIngress(ctx)
	supervisor.standalone = normal
	supervisor.callerAuthority = authority
	if err := supervisor.ConfigureRescue(ctx, handler, mode); err != nil {
		return nil, err
	}
	if err := supervisor.ReconcileRescue(ctx, WorkerManifestV1{}); err != nil {
		return nil, err
	}
	return supervisor, nil
}

func newStandaloneCallerIngress(next http.Handler, classifier NormalCallerBranchClassifier, source NormalCallerCredentialSource, consumer NormalCallerAdmissionConsumer, key []byte) (http.Handler, error) {
	if next == nil || classifier == nil || consumer == nil {
		return nil, ErrNormalCallerAuthUnavailable
	}
	state, err := newRuntimeCallerCredentialState(key, source)
	if err != nil {
		return nil, err
	}
	var mu sync.Mutex
	var authority *NormalCallerAuthority
	authenticate := func(request *http.Request, policy normalCallerRoutePolicy) (*NormalCallerAuthority, normalCallerAuthentication, string, error) {
		mu.Lock()
		defer mu.Unlock()
		credentials, index, err := state.snapshot(request.Context())
		if err != nil {
			return nil, normalCallerAuthentication{}, "", err
		}
		if authority == nil {
			authority, err = NewNormalCallerAuthorityFromIndex(state.key, index, consumer, time.Now, rand.Reader)
		} else {
			err = authority.UpdateFromIndex(index)
		}
		if err != nil {
			return nil, normalCallerAuthentication{}, "", err
		}
		authentication, err := authority.authenticate(request, policy)
		if err != nil {
			return nil, normalCallerAuthentication{}, "", err
		}
		bearer, _ := exactBearer(request) // authenticate already validated the header.
		for _, credential := range credentials {
			if credential.Domain == authentication.domain && credential.SubjectID == authentication.subjectID && credential.Bearer == bearer {
				return authority, authentication, credential.identity, nil
			}
		}
		return nil, normalCallerAuthentication{}, "", ErrNormalCallerAuthScope
	}
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		request.Header.Del(runtimeCallerAuthorityHeader)
		policy := normalCallerPolicy(request)
		if policy == normalCallerRoutePublic {
			next.ServeHTTP(writer, request)
			return
		}
		authority, authentication, identity, err := authenticate(request, policy)
		if err != nil {
			status := http.StatusServiceUnavailable
			if errors.Is(err, ErrNormalCallerAuthRequired) {
				status = http.StatusUnauthorized
			} else if errors.Is(err, ErrNormalCallerAuthScope) {
				status = http.StatusForbidden
			}
			http.Error(writer, http.StatusText(status), status)
			return
		}
		if policy == normalCallerRouteClassified {
			defer request.Body.Close()
			body, err := io.ReadAll(io.LimitReader(request.Body, RuntimeHTTPBodyLimit+1))
			if err != nil || len(body) > RuntimeHTTPBodyLimit {
				http.Error(writer, "runtime request exceeds limit", http.StatusRequestEntityTooLarge)
				return
			}
			request.Body = io.NopCloser(bytes.NewReader(body))
			branch, err := classifier(request.Method, request.URL.RequestURI(), body)
			if err != nil || !normalCallerAllowsBranch(authentication.domain, branch) {
				http.Error(writer, http.StatusText(http.StatusForbidden), http.StatusForbidden)
				return
			}
		}
		caller, err := authority.consume(request.Context(), authentication, request)
		if err != nil {
			http.Error(writer, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
			return
		}
		request.Header.Del("Proxy-Authorization")
		ctx := withRuntimeCallerIdentity(withRuntimeCallerAuthority(request.Context(), caller), identity)
		next.ServeHTTP(writer, request.WithContext(ctx))
	}), nil
}
