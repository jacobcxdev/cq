package proxy

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"
)

type codexRuntimeSupervisorAcceptanceWorker struct {
	holder  LifecycleHolderProof
	handler http.Handler
	exited  chan struct{}
}

type codexRuntimeSupervisorAcceptanceRefreshingWorker struct {
	*codexRuntimeSupervisorAcceptanceWorker
	callerState *runtimeCallerCredentialState
}

func (worker *codexRuntimeSupervisorAcceptanceRefreshingWorker) CallerIndex(ctx context.Context) (NormalCallerIndexV1, error) {
	if worker == nil || worker.callerState == nil {
		return NormalCallerIndexV1{}, ErrNormalCallerAuthUnavailable
	}
	_, index, err := worker.callerState.snapshot(ctx)
	return index, err
}

func (worker *codexRuntimeSupervisorAcceptanceWorker) Boot(context.Context, WorkerManifestV1) (RuntimeBootAckV1, error) {
	return RuntimeBootAckV1{SchemaVersion: 1, Kind: "runtime_boot_ack_v1", Holder: worker.holder}, nil
}

func (worker *codexRuntimeSupervisorAcceptanceWorker) BeginDrain(context.Context, TrafficMode, uint64) error {
	return nil
}

func (worker *codexRuntimeSupervisorAcceptanceWorker) AwaitQuiescence(context.Context, uint64) (RuntimeQuiescenceAckV1, error) {
	return RuntimeQuiescenceAckV1{SchemaVersion: 1, Quiescent: true}, nil
}

func (worker *codexRuntimeSupervisorAcceptanceWorker) StopAndReap(context.Context) (RuntimeWorkerReleaseV1, error) {
	return RuntimeWorkerReleaseV1{
		ProcessIdentityDigest:         "validation-process",
		ProcessTreeAbsenceProofDigest: "validation-absence",
		HolderReleaseProofDigest:      "validation-release",
	}, nil
}

func (worker *codexRuntimeSupervisorAcceptanceWorker) HolderProof() LifecycleHolderProof {
	return worker.holder
}
func (worker *codexRuntimeSupervisorAcceptanceWorker) Exited() <-chan struct{} { return worker.exited }
func (worker *codexRuntimeSupervisorAcceptanceWorker) ExecuteHTTP(context.Context, RuntimeHTTPRequestV1) (RuntimeHTTPResponseV1, error) {
	return RuntimeHTTPResponseV1{}, ErrRuntimeWorkerUnavailable
}
func (worker *codexRuntimeSupervisorAcceptanceWorker) ServeHTTP(writer http.ResponseWriter, request *http.Request, caller RuntimeCallerAuthorityV1) error {
	worker.handler.ServeHTTP(writer, request.WithContext(withRuntimeCallerAuthority(request.Context(), caller)))
	return nil
}

type codexRuntimeSupervisorAcceptanceLauncher struct {
	worker RuntimeWorkerProcess
}

func (launcher *codexRuntimeSupervisorAcceptanceLauncher) Launch(context.Context, WorkerManifestV1) (RuntimeWorkerProcess, error) {
	return launcher.worker, nil
}

type codexRuntimeSupervisorAcceptanceConsumer struct {
	mu       sync.Mutex
	consumed map[string]struct{}
}

type codexRuntimeSupervisorAcceptanceCallerRotation struct {
	mu          sync.RWMutex
	key         []byte
	credentials []NormalCallerCredentialV1
}

func (rotation *codexRuntimeSupervisorAcceptanceCallerRotation) source(ctx context.Context) ([]NormalCallerCredentialV1, error) {
	if ctx == nil {
		return nil, ErrNormalCallerAuthUnavailable
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rotation.mu.RLock()
	defer rotation.mu.RUnlock()
	return append([]NormalCallerCredentialV1(nil), rotation.credentials...), nil
}

func (rotation *codexRuntimeSupervisorAcceptanceCallerRotation) rotate(credentials []NormalCallerCredentialV1) error {
	if rotation == nil || len(credentials) == 0 {
		return ErrNormalCallerAuthUnavailable
	}
	rotation.mu.RLock()
	key := append([]byte(nil), rotation.key...)
	rotation.mu.RUnlock()
	if _, err := bindRuntimeCallerCredentials(key, credentials); err != nil {
		return err
	}
	rotation.mu.Lock()
	rotation.credentials = append(rotation.credentials[:0], credentials...)
	rotation.mu.Unlock()
	return nil
}

func (consumer *codexRuntimeSupervisorAcceptanceConsumer) Consume(_ context.Context, consumption ProviderBranchAdmissionConsumptionV1) error {
	consumer.mu.Lock()
	defer consumer.mu.Unlock()
	if _, exists := consumer.consumed[consumption.AdmissionID]; exists {
		return ErrNormalCallerAdmissionReplayed
	}
	consumer.consumed[consumption.AdmissionID] = struct{}{}
	return nil
}

func newCodexRuntimeSupervisorAcceptanceServer(t *testing.T, handler http.Handler, localToken string) (*httptest.Server, *RuntimeSupervisor) {
	t.Helper()
	credential := NormalCallerCredentialV1{Domain: NormalCallerLocal, Bearer: localToken, SubjectID: "validation-local"}
	return newCodexRuntimeSupervisorAcceptanceServerWithCredential(t, handler, credential)
}

func newCodexRuntimeSupervisorAcceptanceServerWithCredential(t *testing.T, handler http.Handler, credential NormalCallerCredentialV1) (*httptest.Server, *RuntimeSupervisor) {
	return newCodexRuntimeSupervisorAcceptanceServerWithCredentials(t, handler, []NormalCallerCredentialV1{credential})
}

func newCodexRuntimeSupervisorAcceptanceServerWithCredentials(t *testing.T, handler http.Handler, credentials []NormalCallerCredentialV1) (*httptest.Server, *RuntimeSupervisor) {
	listener, supervisor, _ := newCodexRuntimeSupervisorAcceptanceServerWithRotatingCredentials(t, handler, credentials)
	return listener, supervisor
}

func newCodexRuntimeSupervisorAcceptanceServerWithRotatingCredentials(t *testing.T, handler http.Handler, credentials []NormalCallerCredentialV1) (*httptest.Server, *RuntimeSupervisor, *codexRuntimeSupervisorAcceptanceCallerRotation) {
	t.Helper()
	if len(credentials) == 0 {
		t.Fatal("Codex acceptance caller credentials are empty")
	}
	key := sha256.Sum256([]byte(credentials[0].Bearer))
	rotation := &codexRuntimeSupervisorAcceptanceCallerRotation{
		key:         append([]byte(nil), key[:]...),
		credentials: append([]NormalCallerCredentialV1(nil), credentials...),
	}
	callerState, err := newRuntimeCallerCredentialState(key[:], rotation.source)
	if err != nil {
		t.Fatal(err)
	}
	boundCredentials, err := bindRuntimeCallerCredentials(key[:], credentials)
	if err != nil {
		t.Fatal(err)
	}
	events := []string{}
	worker := &codexRuntimeSupervisorAcceptanceRefreshingWorker{codexRuntimeSupervisorAcceptanceWorker: &codexRuntimeSupervisorAcceptanceWorker{
		holder:  runtimeHolder("validation-worker"),
		handler: normalWorkerHandlerWithSource(handler, callerState.credentials),
		exited:  make(chan struct{}),
	}, callerState: callerState}
	supervisor, err := NewRuntimeSupervisor(
		&runtimeTestListener{},
		runtimeHolder("validation-supervisor"),
		&codexRuntimeSupervisorAcceptanceLauncher{worker: worker},
		&runtimeTestCheckpointStore{events: &events},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := supervisor.Boot(context.Background(), WorkerManifestV1{SchemaVersion: 1, WorkerArtifactDigest: "validation-artifact"}); err != nil {
		t.Fatal(err)
	}
	authority, err := NewNormalCallerAuthority(
		key[:],
		1,
		boundCredentials,
		&codexRuntimeSupervisorAcceptanceConsumer{consumed: make(map[string]struct{})},
		time.Now,
		rand.Reader,
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := supervisor.SetCallerAuthority(authority); err != nil {
		t.Fatal(err)
	}
	listener := httptest.NewServer(supervisor)
	listenerURL, err := url.Parse(listener.URL)
	if err != nil || listenerURL.Port() == "" || listenerURL.Port() == "19280" {
		listener.Close()
		t.Fatal("Codex acceptance listener did not use an isolated alternate port")
	}
	t.Cleanup(listener.Close)
	return listener, supervisor, rotation
}
