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
	"sync"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
)

// ServeAdoptedListenerWithCallerAuthority applies the supervised runtime's
// caller admission checks when the normal proxy serves its listener directly.
func (s *Server) ServeAdoptedListenerWithCallerAuthority(ctx context.Context, listener net.Listener, stateDir string, source NormalCallerCredentialSource) (returnErr error) {
	var admissions *NormalCallerAdmissionStore
	defer func() { returnErr = errors.Join(returnErr, admissions.Close()) }()
	return s.serveWithIngress(ctx, listener, func(next http.Handler) (http.Handler, error) {
		if stateDir == "" {
			return nil, ErrNormalCallerAuthUnavailable
		}
		var err error
		admissions, err = OpenNormalCallerAdmissionStore(fsutil.OSFileSystem{}, NormalCallerAdmissionPath(stateDir))
		if err != nil {
			return nil, err
		}
		var key [sha256.Size]byte
		if _, err := rand.Read(key[:]); err != nil {
			return nil, ErrNormalCallerAuthUnavailable
		}
		defer clear(key[:])
		return newStandaloneCallerIngress(next, NewNormalCallerBranchClassifier(s.Catalog), source, admissions, key[:])
	})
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
