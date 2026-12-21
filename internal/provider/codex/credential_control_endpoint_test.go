//go:build darwin || linux || freebsd || openbsd || netbsd || dragonfly || windows

package codex

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/auth"
	"github.com/jacobcxdev/cq/internal/testutil"
)

func shortControlPath(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return filepath.Join(t.TempDir(), "control.sock")
	}
	tempRoot, err := filepath.EvalSymlinks("/tmp")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(tempRoot, "cqctl-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "control.sock")
}

func TestCredentialControlPreparedInitializerFailureRevokesAndCleansEndpoint(t *testing.T) {
	coordinator, _ := testCoordinator(t)
	path := shortControlPath(t)
	wantErr := errors.New("initialization failed")
	var captured CredentialOwnerCapability
	control, err := OpenCredentialControlPrepared(context.Background(), path, coordinator, func(_ context.Context, _ *CredentialCoordinator, capability CredentialOwnerCapability) error {
		captured = capability
		return wantErr
	})
	if control != nil || !errors.Is(err, wantErr) {
		t.Fatalf("prepared control = %v, %v, want initializer error", control, err)
	}
	if captured == nil || !errors.Is(captured.AssertOwner(), ErrCredentialOwnerRevoked) {
		t.Fatalf("initializer capability after failure = %v, want revoked", captured)
	}
	assertFailedCredentialEndpointReleased(t, path)
}

func TestCredentialControlPreparedInitializerPanicRevokesAndCleansEndpoint(t *testing.T) {
	coordinator, _ := testCoordinator(t)
	path := shortControlPath(t)
	var captured CredentialOwnerCapability
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_, _ = OpenCredentialControlPrepared(context.Background(), path, coordinator, func(_ context.Context, _ *CredentialCoordinator, capability CredentialOwnerCapability) error {
			captured = capability
			panic("initializer panic")
		})
	}()
	if recovered != "initializer panic" {
		t.Fatalf("recovered panic = %v", recovered)
	}
	if captured == nil || !errors.Is(captured.AssertOwner(), ErrCredentialOwnerRevoked) {
		t.Fatalf("initializer capability after panic = %v, want revoked", captured)
	}
	assertFailedCredentialEndpointReleased(t, path)
}

func TestCredentialControlPreparedDelegateSkipsInitializer(t *testing.T) {
	coordinator, _ := testCoordinator(t)
	path := shortControlPath(t)
	owner, err := OpenCredentialControlPrepared(context.Background(), path, coordinator, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	var calls atomic.Int32
	delegate, err := OpenCredentialControlPrepared(context.Background(), path, coordinator, func(context.Context, *CredentialCoordinator, CredentialOwnerCapability) error {
		calls.Add(1)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer delegate.Close()
	if delegate.Owner() || calls.Load() != 0 {
		t.Fatalf("delegate owner=%t initializer calls=%d", delegate.Owner(), calls.Load())
	}
}

func TestCredentialControlPreparedDelegateWaitsForOwnerInitializer(t *testing.T) {
	coordinator, _ := testCoordinator(t)
	path := shortControlPath(t)
	initializerStarted := make(chan struct{})
	releaseInitializer := make(chan struct{})
	type openResult struct {
		control *CredentialControl
		err     error
	}
	ownerResult := make(chan openResult, 1)
	go func() {
		control, err := OpenCredentialControlPrepared(context.Background(), path, coordinator, func(context.Context, *CredentialCoordinator, CredentialOwnerCapability) error {
			close(initializerStarted)
			<-releaseInitializer
			return nil
		})
		ownerResult <- openResult{control: control, err: err}
	}()

	select {
	case <-initializerStarted:
	case <-time.After(time.Second):
		t.Fatal("owner initializer did not start")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	delegateResult := make(chan openResult, 1)
	go func() {
		control, err := OpenCredentialControlPrepared(ctx, path, coordinator, nil)
		delegateResult <- openResult{control: control, err: err}
	}()

	var delegate openResult
	returnedBeforeInitialization := false
	select {
	case delegate = <-delegateResult:
		returnedBeforeInitialization = true
	case <-time.After(400 * time.Millisecond):
	}
	close(releaseInitializer)

	var owner openResult
	select {
	case owner = <-ownerResult:
	case <-time.After(time.Second):
		t.Fatal("owner did not finish initialization")
	}
	if !returnedBeforeInitialization {
		select {
		case delegate = <-delegateResult:
		case <-time.After(time.Second):
			t.Fatal("delegate did not connect after owner initialization")
		}
	}
	if owner.control != nil {
		defer owner.control.Close()
	}
	if delegate.control != nil {
		defer delegate.control.Close()
	}
	if owner.err != nil {
		t.Fatalf("owner startup failed: %v", owner.err)
	}
	if returnedBeforeInitialization {
		t.Fatalf("delegate returned before owner initialization completed: %v", delegate.err)
	}
	if delegate.err != nil {
		t.Fatalf("delegate startup failed: %v", delegate.err)
	}
	if !owner.control.Owner() || delegate.control.Owner() {
		t.Fatalf("owner/delegate authority = %t/%t", owner.control.Owner(), delegate.control.Owner())
	}
}

func TestCredentialControlPreparedDelegateHonoursStartupContext(t *testing.T) {
	coordinator, _ := testCoordinator(t)
	path := shortControlPath(t)
	initializerStarted := make(chan struct{})
	releaseInitializer := make(chan struct{})
	type openResult struct {
		control *CredentialControl
		err     error
	}
	ownerResult := make(chan openResult, 1)
	go func() {
		control, err := OpenCredentialControlPrepared(context.Background(), path, coordinator, func(context.Context, *CredentialCoordinator, CredentialOwnerCapability) error {
			close(initializerStarted)
			<-releaseInitializer
			return nil
		})
		ownerResult <- openResult{control: control, err: err}
	}()

	select {
	case <-initializerStarted:
	case <-time.After(time.Second):
		t.Fatal("owner initializer did not start")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	delegate, err := OpenCredentialControlPrepared(ctx, path, coordinator, nil)
	close(releaseInitializer)
	owner := <-ownerResult
	if owner.control != nil {
		defer owner.control.Close()
	}
	if delegate != nil {
		defer delegate.Close()
	}
	if owner.err != nil {
		t.Fatalf("owner startup failed: %v", owner.err)
	}
	if delegate != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("delegate startup = %v, %v, want context deadline", delegate, err)
	}
}

func TestCredentialControlFirstOwnerSecondDelegates(t *testing.T) {
	coordinator, fs := testCoordinator(t)
	path := shortControlPath(t)
	owner, err := OpenCredentialControl(path, coordinator)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if !owner.Owner() {
		t.Fatal("first control did not own endpoint")
	}
	client, err := OpenCredentialControl(path, coordinator)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if client.Owner() {
		t.Fatal("second control unexpectedly owns endpoint")
	}
	ref, revision, err := client.SaveLogin(context.Background(), testLoginCredential())
	if err != nil {
		t.Fatal(err)
	}
	if ref.AccountKey == "" || ref.CandidateID == "" || revision == "" {
		t.Fatalf("delegated reply = %+v %q", ref, revision)
	}
	fs.dirEntries = map[string][]fakeDirEntry{
		testutil.Abs("/fake/home/.codex/accounts"): {{name: string(ref.CandidateID) + ".auth.json"}},
	}
	inventory, err := client.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(inventory.Accounts) != 1 || inventory.Accounts[0].Key != ref.AccountKey {
		t.Fatalf("delegated inventory = %+v", inventory)
	}
	material, err := client.Resolve(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	if material.AccessToken != "access" {
		t.Fatalf("delegated material = %+v", material)
	}
}

func TestCredentialControlDelegatesRefreshToOwner(t *testing.T) {
	coordinator, fs := testCoordinator(t)
	coordinator.RefreshExchange = func(context.Context, string) (*auth.CodexTokenResponse, error) {
		return &auth.CodexTokenResponse{AccessToken: "rpc-refreshed", RefreshToken: "rpc-rotated"}, nil
	}
	path := shortControlPath(t)
	owner, err := OpenCredentialControl(path, coordinator)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	client, err := OpenCredentialControl(path, coordinator)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	credential := testLoginCredential()
	credential.Tokens.IDToken = fakeCodexJWT("rpc@test.invalid", "rpc-account", "rpc-user", "plus")
	credential.Claims = auth.DecodeCodexClaims(credential.Tokens.IDToken)
	ref, revision, err := client.SaveLogin(context.Background(), credential)
	if err != nil {
		t.Fatal(err)
	}
	fs.dirEntries = map[string][]fakeDirEntry{
		testutil.Abs("/fake/home/.codex/accounts"): {{name: string(ref.CandidateID) + ".auth.json"}},
	}
	result, err := client.Refresh(context.Background(), ref, revision)
	if err != nil {
		t.Fatal(err)
	}
	if result.Material.AccessToken != "rpc-refreshed" {
		t.Fatalf("result material did not come from owner")
	}
}

func TestCredentialControlResolveExactPreservesTypedStaleRevision(t *testing.T) {
	coordinator, fs := testCoordinator(t)
	systemPath := testutil.Abs("/fake/home/.codex/auth.json")
	jwt := fakeCodexJWT("rpc@example.test", "rpc-account", "rpc-user", "plus")
	fs.files[systemPath] = codexAuthJSON("first-secret", "rpc-account", jwt)
	fs.modes[systemPath] = 0o600

	path := shortControlPath(t)
	owner, err := OpenCredentialControl(path, coordinator)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	client, err := OpenCredentialControl(path, coordinator)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	inventory, err := client.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	planned := PlanCandidate(inventory.Accounts[0], inventory.Accounts[0].Candidates[0])
	fs.files[systemPath] = codexAuthJSON("second-secret", "rpc-account", jwt)

	material, err := client.ResolveExact(context.Background(), planned)
	if !errors.Is(err, ErrStaleRevision) {
		t.Fatalf("ResolveExact error = %T %v, want typed ErrStaleRevision", err, err)
	}
	if material != (CredentialMaterial{}) {
		t.Fatalf("ResolveExact returned stale replacement material: %+v", material)
	}
}

func TestCredentialControlResolveExactPreservesTypedInventoryDegradation(t *testing.T) {
	identity := AccountIdentity{AccountID: "rpc-account", UserID: "rpc-user", Email: "rpc@example.test"}
	source := &fakeExternalCredentialSource{
		candidates: []ExternalCandidate{{
			Ref:      ExternalCandidateRef{Source: "external-test", RecordID: "record-1", Revision: "revision-1"},
			Identity: identity, AccessExpiresAt: time.Now().Add(time.Hour), Routable: true,
		}},
		listErr: ErrExternalUnavailable, listErrAfter: 1,
	}
	coordinator, _ := testCoordinator(t)
	coordinator.ExternalSources = []ExternalCredentialSource{source}
	path := shortControlPath(t)
	owner, err := OpenCredentialControl(path, coordinator)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	client, err := OpenCredentialControl(path, coordinator)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	inventory, err := client.List(context.Background())
	if err != nil || len(inventory.Accounts) != 1 {
		t.Fatalf("List inventory/error = %+v/%v, want external candidate", inventory, err)
	}
	if got := inventory.Accounts[0].Candidates[0].ExternalSource; got != "external-test" {
		t.Fatalf("RPC external source = %q, want external-test", got)
	}
	planned := PlanCandidate(inventory.Accounts[0], inventory.Accounts[0].Candidates[0])
	material, err := client.ResolveExact(context.Background(), planned)
	if !errors.Is(err, ErrCredentialInventoryDegraded) {
		t.Fatalf("ResolveExact error = %T %v, want typed inventory degradation", err, err)
	}
	if material != (CredentialMaterial{}) {
		t.Fatalf("ResolveExact returned material after source loss: %+v", material)
	}
}

func TestCredentialControlSimultaneousStartupHasOneOwner(t *testing.T) {
	coordinator, _ := testCoordinator(t)
	path := shortControlPath(t)
	// This checks ownership, not startup latency under race-enabled CI load.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	controls := make(chan *CredentialControl, 2)
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			control, err := OpenCredentialControlPrepared(ctx, path, coordinator, nil)
			controls <- control
			errs <- err
		}()
	}
	wg.Wait()
	close(controls)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	owners := 0
	for control := range controls {
		if control.Owner() {
			owners++
		}
		defer control.Close()
	}
	if owners != 1 {
		t.Fatalf("owners = %d, want 1", owners)
	}
}

func TestCredentialControlOwnerCloseDrainsClientsBeforeRebind(t *testing.T) {
	coordinator, _ := testCoordinator(t)
	path := shortControlPath(t)
	owner, err := OpenCredentialControl(path, coordinator)
	if err != nil {
		t.Fatal(err)
	}
	client, err := OpenCredentialControl(path, coordinator)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	replacement, err := OpenCredentialControl(path, coordinator)
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.Close()
	if !replacement.Owner() {
		t.Fatal("replacement did not own drained endpoint")
	}
	if err := client.client.Call("CredentialRPC.Ping", struct{}{}, &struct{}{}); err == nil {
		t.Fatal("drained client remained usable")
	}
}
