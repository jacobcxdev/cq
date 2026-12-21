package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
)

func TestRuntimeProcessWorkerBootCancellationInterruptsPrivateSocket(t *testing.T) {
	supervisor, child := net.Pipe()
	defer child.Close()
	secret, err := NewRuntimeSecret(bytes.Repeat([]byte{0x51}, RuntimeSecretSize))
	if err != nil {
		t.Fatal(err)
	}
	worker := &runtimeProcessWorker{control: supervisor, secret: secret, receiver: NewRuntimeControlReceiver(secret), next: 1}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, err := worker.Boot(ctx, WorkerManifestV1{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Boot cancellation error = %v", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("Boot cancellation took %v", elapsed)
	}
	if worker.control != nil {
		t.Fatal("cancelled private socket remained reusable")
	}
}

func runtimeHolder(description string) LifecycleHolderProof {
	return LifecycleHolderProof{
		LockIdentity:  fsutil.SecureFileIdentity{Device: 7, Inode: 11, Links: 1},
		DescriptionID: description,
		Mode:          LifecycleShared,
	}
}

func TestRuntimeWorkerRequiresDistinctHolderAndSelectedCheckpoint(t *testing.T) {
	calls := 0
	worker, err := NewRuntimeWorker(runtimeHolder("supervisor"), runtimeHolder("worker"), func(context.Context, RuntimeWorkV1) (RuntimeWorkResultV1, error) {
		calls++
		return RuntimeWorkResultV1{StatusCode: 204}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := worker.Execute(context.Background(), RuntimeWorkV1{RequestID: "r-1"}); !errors.Is(err, ErrRuntimeCheckpointUnavailable) {
		t.Fatalf("pre-checkpoint Execute error = %v", err)
	}
	if calls != 0 {
		t.Fatalf("handler calls = %d before checkpoint", calls)
	}
	if err := worker.SelectCheckpoint("checkpoint-digest"); err != nil {
		t.Fatal(err)
	}
	if _, err := worker.Execute(context.Background(), RuntimeWorkV1{RequestID: "r-1"}); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("handler calls = %d, want 1", calls)
	}
	if _, err := NewRuntimeWorker(runtimeHolder("same"), runtimeHolder("same"), nil); !errors.Is(err, ErrLifecycleHolderConflict) {
		t.Fatalf("duplicate holder error = %v", err)
	}
}

func TestRuntimeWorkerCancellationDoesNotInvokeHandler(t *testing.T) {
	worker, err := NewRuntimeWorker(runtimeHolder("supervisor"), runtimeHolder("worker"), func(context.Context, RuntimeWorkV1) (RuntimeWorkResultV1, error) {
		t.Fatal("handler invoked after cancellation")
		return RuntimeWorkResultV1{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := worker.SelectCheckpoint("checkpoint-digest"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := worker.Execute(ctx, RuntimeWorkV1{RequestID: "r-1"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Execute error = %v", err)
	}
}

func TestRuntimeCallerCredentialStateRetainsKnownExpiryBeyondAdmissionLifetime(t *testing.T) {
	key := bytes.Repeat([]byte{0x71}, sha256.Size)
	now := time.Now().UTC()
	expires := now.Add(time.Hour)
	current := []NormalCallerCredentialV1{{
		Domain: NormalCallerCodex, Bearer: "old-bearer", SubjectID: "account\x00candidate\x00revision-a", ValidUntil: expires,
	}}
	state, err := newRuntimeCallerCredentialState(key, func(context.Context) ([]NormalCallerCredentialV1, error) {
		return append([]NormalCallerCredentialV1(nil), current...), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	state.now = func() time.Time { return now }
	bound, _, err := state.snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	oldSubject := bound[0].SubjectID
	current = []NormalCallerCredentialV1{{
		Domain: NormalCallerCodex, Bearer: "new-bearer", SubjectID: "account\x00candidate\x00revision-b", ValidUntil: expires,
	}}
	_, index, err := state.snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(index.Entries) != 2 {
		t.Fatalf("published caller entries = %d, want current and superseded bearers", len(index.Entries))
	}
	now = now.Add(6 * time.Second)

	var forwardedBearer string
	var forwardedIdentity string
	handler := normalWorkerHandlerWithSource(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		forwardedBearer = request.Header.Get("Authorization")
		forwardedIdentity, _ = runtimeCallerIdentity(request.Context())
		writer.WriteHeader(http.StatusNoContent)
	}), state.credentials)
	request := httptest.NewRequest(http.MethodPost, "http://cq.test/responses", nil)
	request = request.WithContext(withRuntimeCallerAuthority(request.Context(), RuntimeCallerAuthorityV1{
		SchemaVersion:     1,
		Kind:              "provider_branch_admission_consumed_v1",
		Domain:            NormalCallerCodex,
		SubjectID:         oldSubject,
		BearerFingerprint: "fingerprint",
		IndexEpoch:        1,
		AdmissionID:       strings.Repeat("a", 32),
		SingleUseNonce:    strings.Repeat("b", 32),
		RequestNonce:      strings.Repeat("c", 32),
		Method:            http.MethodPost,
		RequestURI:        "/responses",
		ValidUntil:        time.Now().Add(time.Minute),
		ConsumptionDigest: "consumption",
		MAC:               "mac",
	}))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent {
		t.Fatalf("superseded caller status = %d, want %d", response.Code, http.StatusNoContent)
	}
	if forwardedBearer != "Bearer old-bearer" || forwardedIdentity != "account\x00candidate\x00revision-a" {
		t.Fatalf("superseded caller forwarding = bearer %q identity %q", forwardedBearer, forwardedIdentity)
	}
}

func TestRuntimeCallerCredentialStateBoundsOpaqueBearerRollover(t *testing.T) {
	key := bytes.Repeat([]byte{0x72}, sha256.Size)
	current := []NormalCallerCredentialV1{{
		Domain: NormalCallerCodex, Bearer: "opaque-bearer", SubjectID: "account\x00candidate\x00revision-a",
	}}
	state, err := newRuntimeCallerCredentialState(key, func(context.Context) ([]NormalCallerCredentialV1, error) {
		return append([]NormalCallerCredentialV1(nil), current...), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	initial, _, err := state.snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	oldSubject := initial[0].SubjectID
	current = []NormalCallerCredentialV1{{
		Domain: NormalCallerCodex, Bearer: "opaque-bearer", SubjectID: "account\x00candidate\x00revision-b",
	}}

	forwardedIdentity := ""
	handler := normalWorkerHandlerWithSource(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		forwardedIdentity, _ = runtimeCallerIdentity(request.Context())
		writer.WriteHeader(http.StatusNoContent)
	}), state.credentials)
	caller := RuntimeCallerAuthorityV1{
		SchemaVersion:     1,
		Kind:              "provider_branch_admission_consumed_v1",
		Domain:            NormalCallerCodex,
		SubjectID:         oldSubject,
		BearerFingerprint: "fingerprint",
		IndexEpoch:        1,
		AdmissionID:       strings.Repeat("a", 32),
		SingleUseNonce:    strings.Repeat("b", 32),
		RequestNonce:      strings.Repeat("c", 32),
		Method:            http.MethodPost,
		RequestURI:        "/responses",
		ValidUntil:        time.Now().Add(time.Minute),
		ConsumptionDigest: "consumption",
		MAC:               "mac",
	}
	request := httptest.NewRequest(http.MethodPost, "http://cq.test/responses", nil)
	request = request.WithContext(withRuntimeCallerAuthority(request.Context(), caller))
	response := httptest.NewRecorder()
	rolloverStarted := time.Now()
	handler.ServeHTTP(response, request)
	rolloverFinished := time.Now()
	if response.Code != http.StatusNoContent || forwardedIdentity != "account\x00candidate\x00revision-a" {
		t.Fatalf("opaque rollover = status %d identity %q", response.Code, forwardedIdentity)
	}

	foundRetired := false
	retireAt := time.Time{}
	state.mu.Lock()
	for index := range state.bound {
		if state.bound[index].SubjectID == oldSubject {
			retireAt = state.bound[index].ValidUntil
			state.bound[index].ValidUntil = time.Now().Add(-time.Second)
			foundRetired = true
		}
	}
	state.mu.Unlock()
	if !foundRetired {
		t.Fatal("superseded opaque caller lacked bounded retirement")
	}
	if retireAt.Before(rolloverStarted.Add(5*time.Second)) || retireAt.After(rolloverFinished.Add(5*time.Second)) {
		t.Fatalf("opaque caller retirement = %v, want five seconds after rollover", retireAt)
	}

	request = httptest.NewRequest(http.MethodPost, "http://cq.test/responses", nil)
	request = request.WithContext(withRuntimeCallerAuthority(request.Context(), caller))
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden {
		t.Fatalf("expired opaque rollover status = %d, want %d", response.Code, http.StatusForbidden)
	}
}

func TestRuntimeCallerCredentialStatePublishesOpaqueBearerOnceAfterRollover(t *testing.T) {
	key := bytes.Repeat([]byte{0x73}, sha256.Size)
	current := []NormalCallerCredentialV1{{
		Domain: NormalCallerCodex, Bearer: "opaque-bearer", SubjectID: "account\x00candidate\x00revision-a",
	}}
	state, err := newRuntimeCallerCredentialState(key, func(context.Context) ([]NormalCallerCredentialV1, error) {
		return append([]NormalCallerCredentialV1(nil), current...), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := state.snapshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	current = []NormalCallerCredentialV1{{
		Domain: NormalCallerCodex, Bearer: "opaque-bearer", SubjectID: "account\x00candidate\x00revision-b",
	}}
	bound, index, err := state.snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(bound) != 2 {
		t.Fatalf("bound credentials = %d, want current and retained", len(bound))
	}
	if len(index.Entries) != 1 {
		t.Fatalf("published caller entries = %d, want one", len(index.Entries))
	}

	authority, err := NewNormalCallerAuthorityFromIndex(
		key,
		index,
		&callerAuthorityTestConsumer{consumed: make(map[string]ProviderBranchAdmissionConsumptionV1)},
		time.Now,
		rand.Reader,
	)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/responses", nil)
	request.Header.Set("Authorization", "Bearer opaque-bearer")
	if _, err := authority.authenticate(request, normalCallerRouteCodex); err != nil {
		t.Fatalf("current opaque bearer rejected after rollover: %v", err)
	}
}

func TestRuntimeProcessWorkerStopAndReapAfterControlFailure(t *testing.T) {
	secret, err := NewRuntimeSecret(bytes.Repeat([]byte{0x52}, RuntimeSecretSize))
	if err != nil {
		t.Fatal(err)
	}
	lifecycle, err := os.OpenFile(filepath.Join(t.TempDir(), "lifecycle.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	waitDone := make(chan struct{})
	close(waitDone)
	worker := &runtimeProcessWorker{
		secret: secret, receiver: NewRuntimeControlReceiver(secret), lifecycle: lifecycle,
		holder: LifecycleHolderProof{DescriptionID: "worker"}, waitDone: waitDone,
	}

	if release, err := worker.StopAndReap(context.Background()); err != nil || !release.valid() {
		t.Fatalf("StopAndReap() = (%#v, %v)", release, err)
	}
}

func TestRuntimeProcessWorkerStopAndReapToleratesPartialCleanup(t *testing.T) {
	waitDone := make(chan struct{})
	close(waitDone)
	worker := &runtimeProcessWorker{
		holder:   LifecycleHolderProof{DescriptionID: "partial-worker"},
		waitDone: waitDone,
	}

	if release, err := worker.StopAndReap(context.Background()); err != nil || !release.valid() {
		t.Fatalf("StopAndReap() = (%#v, %v)", release, err)
	}
}

func TestRuntimeProcessWorkerStopAndReapSynchronisesControlCleanup(t *testing.T) {
	control, peer := net.Pipe()
	defer peer.Close()
	waitDone := make(chan struct{})
	close(waitDone)
	worker := &runtimeProcessWorker{
		control:  control,
		holder:   LifecycleHolderProof{DescriptionID: "concurrent-worker"},
		waitDone: waitDone,
	}
	started := make(chan struct{})
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		close(started)
		for {
			select {
			case <-stop:
				return
			default:
				worker.mu.Lock()
				worker.control = nil
				worker.mu.Unlock()
			}
		}
	}()
	<-started
	_, _ = worker.StopAndReap(context.Background())
	close(stop)
	<-done
}
