package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"

	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/auth"
	"github.com/jacobcxdev/cq/internal/fsutil"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/testutil"
)

const codexReleaseExecutableNormalClientAuthEnvironment = "CQ_CODEX_RELEASE_NORMAL_CLIENT_AUTH_FILE"
const codexReleaseExecutableRoutingAccountEnvironment = "CQ_CODEX_LIVE_ROUTING_ACCOUNT_ID"

func codexReleaseExecutableNormalClientAuthPath() string {
	if path := os.Getenv(codexReleaseExecutableNormalClientAuthEnvironment); path != "" {
		return path
	}
	return os.Getenv("CQ_CODEX_LIVE_AUTH_FILE")
}

func TestCodexReleaseExecutableNormalClientAuthPath(t *testing.T) {
	t.Setenv("CQ_CODEX_LIVE_AUTH_FILE", "/global/auth.json")
	t.Setenv("CQ_CODEX_RELEASE_NORMAL_CLIENT_AUTH_FILE", "")
	if got := codexReleaseExecutableNormalClientAuthPath(); got != "/global/auth.json" {
		t.Fatalf("normal client auth path = %q, want global auth path", got)
	}

	t.Setenv("CQ_CODEX_RELEASE_NORMAL_CLIENT_AUTH_FILE", "/normal/auth.json")
	if got := codexReleaseExecutableNormalClientAuthPath(); got != "/normal/auth.json" {
		t.Fatalf("normal client auth path = %q, want normal auth path", got)
	}
}

type codexReleaseExecutableIsolation struct {
	root        string
	home        string
	codexHome   string
	tmp         string
	cache       string
	config      string
	data        string
	continuity  string
	resilience  string
	claude      string
	diagnostics string
	localToken  string
	port        int
}

type codexReleaseExecutableRouteEvidence struct {
	httpOK             int
	webSocketProtocols int
	failures           int
	status503          int
	status502          int
}

func codexReleaseExecutableRouteEvidenceFromEvents(events []RouteEvent) codexReleaseExecutableRouteEvidence {
	var evidence codexReleaseExecutableRouteEvidence
	for _, event := range events {
		if event.Provider != "codex" {
			continue
		}
		isNativeHTTP := event.Method == http.MethodPost &&
			((event.RouteKind == "codex_native" && event.Path == legacyCodexResponsesPath) ||
				(event.RouteKind == "codex_compact" && event.Path == legacyCodexCompactResponsesPath))
		isWebSocket := event.RouteKind == "codex_websocket_broker" &&
			event.Method == http.MethodGet &&
			event.Path == legacyCodexResponsesPath
		if !isNativeHTTP && !isWebSocket {
			continue
		}

		success := event.Error == ""
		if isNativeHTTP {
			success = success && event.StatusCode == http.StatusOK
		} else {
			success = success && event.StatusCode == http.StatusSwitchingProtocols
		}
		if !success {
			evidence.failures++
			switch event.StatusCode {
			case http.StatusServiceUnavailable:
				evidence.status503++
			case http.StatusBadGateway:
				evidence.status502++
			}
			continue
		}
		if isNativeHTTP {
			evidence.httpOK++
		} else {
			evidence.webSocketProtocols++
		}
	}
	return evidence
}

func TestCodexReleaseExecutableRouteEvidenceRetainsFailuresBeforeRecovery(t *testing.T) {
	evidence := codexReleaseExecutableRouteEvidenceFromEvents([]RouteEvent{
		{Provider: "codex", RouteKind: "codex_native", Method: http.MethodPost, Path: legacyCodexResponsesPath, StatusCode: http.StatusServiceUnavailable},
		{Provider: "codex", RouteKind: "codex_native", Method: http.MethodPost, Path: legacyCodexResponsesPath, StatusCode: http.StatusOK},
		{Provider: "codex", RouteKind: "codex_compact", Method: http.MethodPost, Path: legacyCodexCompactResponsesPath, StatusCode: http.StatusBadGateway},
		{Provider: "codex", RouteKind: "codex_compact", Method: http.MethodPost, Path: legacyCodexCompactResponsesPath, StatusCode: http.StatusOK},
		{Provider: "codex", RouteKind: "codex_websocket_broker", Method: http.MethodGet, Path: legacyCodexResponsesPath, StatusCode: http.StatusSwitchingProtocols, Error: "api_error:upstream_outcome_indeterminate"},
		{Provider: "codex", RouteKind: "codex_websocket_broker", Method: http.MethodGet, Path: legacyCodexResponsesPath, StatusCode: http.StatusSwitchingProtocols},
		{Provider: "claude", RouteKind: "codex_native", Method: http.MethodPost, Path: legacyCodexResponsesPath, StatusCode: http.StatusOK},
	})
	if evidence.httpOK != 2 || evidence.webSocketProtocols != 1 || evidence.failures != 3 || evidence.status503 != 1 || evidence.status502 != 1 {
		t.Fatalf(
			"release executable route evidence = HTTP %d/WebSocket %d/failures %d/503 %d/502 %d, want 2/1/3/1/1",
			evidence.httpOK,
			evidence.webSocketProtocols,
			evidence.failures,
			evidence.status503,
			evidence.status502,
		)
	}
}

type codexReleaseCredentialSource interface {
	ProtectionSnapshot() (codex.CodexBarProtectionSnapshot, error)
	List(context.Context) ([]codex.ExternalCandidate, error)
	Resolve(context.Context, codex.ExternalCandidateRef) (codex.CredentialMaterial, error)
}

type fakeCodexReleaseCredentialSource struct {
	snapshots  []codex.CodexBarProtectionSnapshot
	candidates []codex.ExternalCandidate
	materials  map[codex.ExternalCandidateRef]codex.CredentialMaterial
	resolved   []codex.ExternalCandidateRef
}

func (source *fakeCodexReleaseCredentialSource) ProtectionSnapshot() (codex.CodexBarProtectionSnapshot, error) {
	if len(source.snapshots) == 0 {
		return codex.CodexBarProtectionSnapshot{}, errors.New("missing protection snapshot")
	}
	snapshot := source.snapshots[0]
	if len(source.snapshots) > 1 {
		source.snapshots = source.snapshots[1:]
	}
	return snapshot, nil
}

func (source *fakeCodexReleaseCredentialSource) List(context.Context) ([]codex.ExternalCandidate, error) {
	return append([]codex.ExternalCandidate(nil), source.candidates...), nil
}

func (source *fakeCodexReleaseCredentialSource) Resolve(_ context.Context, ref codex.ExternalCandidateRef) (codex.CredentialMaterial, error) {
	source.resolved = append(source.resolved, ref)
	material, ok := source.materials[ref]
	if !ok {
		return codex.CredentialMaterial{}, codex.ErrStaleRevision
	}
	return material, nil
}

func TestSnapshotCodexReleaseExecutableCredentialUsesExactAccessOnlyRevision(t *testing.T) {
	accessToken := codexLiveAcceptanceTestJWT(t, map[string]any{"exp": time.Now().Add(30 * time.Minute).Unix()})
	idToken := codexLiveAcceptanceTestJWT(t, map[string]any{
		"email": "validation@example.test",
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "validation-account",
			"chatgpt_user_id":    "validation-user",
			"chatgpt_plan_type":  "plus",
		},
	})
	ref := codex.ExternalCandidateRef{Source: "codexbar", RecordID: "record", Revision: "revision"}
	proof := codex.CodexBarProtectionSnapshot{DeclaredAuthFiles: 1}
	source := &fakeCodexReleaseCredentialSource{
		snapshots: []codex.CodexBarProtectionSnapshot{proof, proof},
		candidates: []codex.ExternalCandidate{{
			Ref: ref,
			Identity: codex.AccountIdentity{
				AccountID: "validation-account", UserID: "validation-user", Email: "validation@example.test", PlanType: "plus",
			},
			AccessExpiresAt: time.Time{}, Routable: true,
		}},
		materials: map[codex.ExternalCandidateRef]codex.CredentialMaterial{ref: {
			AccessToken: accessToken, RefreshToken: "must-not-copy", IDToken: idToken, AccountID: "validation-account",
		}},
	}

	credential, gotProof, err := snapshotCodexReleaseExecutableCredential(context.Background(), source, codexLiveAcceptanceCredential{})
	if err != nil {
		t.Fatal(err)
	}
	if gotProof != proof || len(source.resolved) != 1 || source.resolved[0] != ref {
		t.Fatal("release validation did not preserve exact CodexBar source revision")
	}
	if credential.material.AccessToken != accessToken || credential.material.IDToken != idToken || credential.material.RefreshToken != "" || credential.localToken == "" {
		t.Fatal("release validation snapshot did not retain only access authority")
	}
}

func TestSnapshotCodexReleaseExecutableCredentialRejectsSourceMutation(t *testing.T) {
	accessToken := codexLiveAcceptanceTestJWT(t, map[string]any{"exp": time.Now().Add(30 * time.Minute).Unix()})
	idToken := codexLiveAcceptanceTestJWT(t, map[string]any{
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "validation-account",
			"chatgpt_user_id":    "validation-user",
		},
	})
	ref := codex.ExternalCandidateRef{Source: "codexbar", RecordID: "record", Revision: "revision"}
	source := &fakeCodexReleaseCredentialSource{
		snapshots: []codex.CodexBarProtectionSnapshot{{DeclaredAuthFiles: 1}, {DeclaredAuthFiles: 2}},
		candidates: []codex.ExternalCandidate{{
			Ref: ref, Identity: codex.AccountIdentity{AccountID: "validation-account", UserID: "validation-user"},
			AccessExpiresAt: time.Now().Add(30 * time.Minute), Routable: true,
		}},
		materials: map[codex.ExternalCandidateRef]codex.CredentialMaterial{ref: {
			AccessToken: accessToken, IDToken: idToken, AccountID: "validation-account",
		}},
	}
	if _, _, err := snapshotCodexReleaseExecutableCredential(context.Background(), source, codexLiveAcceptanceCredential{}); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatal("release validation accepted a changing CodexBar source")
	}
}

func TestSnapshotCodexReleaseExecutableCredentialExcludesSystemCallerIdentity(t *testing.T) {
	callerAccessToken := codexLiveAcceptanceTestJWT(t, map[string]any{
		"exp": time.Now().Add(30 * time.Minute).Unix(), "jti": "caller",
	})
	routingAccessToken := codexLiveAcceptanceTestJWT(t, map[string]any{
		"exp": time.Now().Add(30 * time.Minute).Unix(), "jti": "routing",
	})
	idToken := func(account, user string) string {
		return codexLiveAcceptanceTestJWT(t, map[string]any{
			"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": account, "chatgpt_user_id": user},
		})
	}
	matchingRef := codex.ExternalCandidateRef{Source: "codexbar", RecordID: "matching", Revision: "revision-a"}
	sameBearerRef := codex.ExternalCandidateRef{Source: "codexbar", RecordID: "same-bearer", Revision: "revision-b"}
	distinctRef := codex.ExternalCandidateRef{Source: "codexbar", RecordID: "distinct", Revision: "revision-c"}
	proof := codex.CodexBarProtectionSnapshot{DeclaredAuthFiles: 3}
	source := &fakeCodexReleaseCredentialSource{
		snapshots: []codex.CodexBarProtectionSnapshot{proof, proof},
		candidates: []codex.ExternalCandidate{
			{Ref: matchingRef, Identity: codex.AccountIdentity{AccountID: "system-account", UserID: "system-user"}, Routable: true},
			{Ref: sameBearerRef, Identity: codex.AccountIdentity{AccountID: "other-account", UserID: "other-user"}, Routable: true},
			{Ref: distinctRef, Identity: codex.AccountIdentity{AccountID: "routing-account", UserID: "routing-user"}, Routable: true},
		},
		materials: map[codex.ExternalCandidateRef]codex.CredentialMaterial{
			matchingRef:   {AccessToken: callerAccessToken, IDToken: idToken("system-account", "system-user"), AccountID: "system-account"},
			sameBearerRef: {AccessToken: callerAccessToken, IDToken: idToken("other-account", "other-user"), AccountID: "other-account"},
			distinctRef:   {AccessToken: routingAccessToken, IDToken: idToken("routing-account", "routing-user"), AccountID: "routing-account"},
		},
	}

	clientCredential := codexLiveAcceptanceCredential{
		identity: codex.AccountIdentity{AccountID: "system-account", UserID: "system-user"},
		material: codex.CredentialMaterial{AccessToken: callerAccessToken},
	}
	credential, _, err := snapshotCodexReleaseExecutableCredential(context.Background(), source, clientCredential)
	if err != nil {
		t.Fatal(err)
	}
	if len(source.resolved) != 2 || source.resolved[0] != sameBearerRef || source.resolved[1] != distinctRef ||
		credential.identity.AccountID != "routing-account" || credential.material.AccessToken != routingAccessToken {
		t.Fatalf("resolved refs = %#v, identity = %#v", source.resolved, credential.identity)
	}
	t.Setenv(codexReleaseExecutableRoutingAccountEnvironment, "routing-account")
	filtered := &fakeCodexReleaseCredentialSource{
		snapshots:  []codex.CodexBarProtectionSnapshot{proof, proof},
		candidates: source.candidates,
		materials:  source.materials,
	}
	credential, _, err = snapshotCodexReleaseExecutableCredential(context.Background(), filtered, clientCredential)
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered.resolved) != 1 || filtered.resolved[0] != distinctRef || credential.identity.AccountID != "routing-account" {
		t.Fatalf("filtered refs = %#v, identity = %#v", filtered.resolved, credential.identity)
	}
	matchingOnly := &fakeCodexReleaseCredentialSource{
		snapshots:  []codex.CodexBarProtectionSnapshot{proof, proof},
		candidates: source.candidates[:1],
		materials:  source.materials,
	}
	if _, _, err := snapshotCodexReleaseExecutableCredential(context.Background(), matchingOnly, clientCredential); err == nil || len(matchingOnly.resolved) != 0 {
		t.Fatal("release validation accepted system caller auth as routing auth")
	}
}

func snapshotCodexReleaseExecutableCredential(ctx context.Context, source codexReleaseCredentialSource, excludedCredential codexLiveAcceptanceCredential) (codexLiveAcceptanceCredential, codex.CodexBarProtectionSnapshot, error) {
	var result codexLiveAcceptanceCredential
	before, err := source.ProtectionSnapshot()
	if err != nil {
		return result, before, errors.New("snapshot normal CQ Codex auth")
	}
	candidates, err := source.List(ctx)
	if err != nil {
		return result, before, errors.New("list normal CQ Codex auth")
	}
	requiredAccountID := os.Getenv(codexReleaseExecutableRoutingAccountEnvironment)
	minimumExpiry := time.Now().Add(codexLiveAcceptanceMinimumCredentialLifetime)
	for _, candidate := range candidates {
		if !candidate.Routable || candidate.Identity.AccountID == "" || candidate.Identity.UserID == "" {
			continue
		}
		if requiredAccountID != "" && candidate.Identity.AccountID != requiredAccountID {
			continue
		}
		if excludedCredential.identity.AccountID != "" && excludedCredential.identity.UserID != "" &&
			candidate.Identity.AccountID == excludedCredential.identity.AccountID && candidate.Identity.UserID == excludedCredential.identity.UserID {
			continue
		}
		material, resolveErr := source.Resolve(ctx, candidate.Ref)
		if resolveErr != nil {
			return result, before, errors.New("resolve exact normal CQ Codex auth revision")
		}
		identityClaims := auth.DecodeCodexClaims(material.IDToken)
		accessClaims := auth.DecodeCodexClaims(material.AccessToken)
		if material.AccessToken == "" || material.IDToken == "" || material.AccountID != candidate.Identity.AccountID ||
			identityClaims.AccountID != candidate.Identity.AccountID || identityClaims.UserID != candidate.Identity.UserID {
			return result, before, errors.New("normal CQ Codex auth identity mismatch")
		}
		if excludedCredential.material.AccessToken != "" && material.AccessToken == excludedCredential.material.AccessToken {
			continue
		}
		if accessClaims.ExpiresAt == 0 || time.Unix(accessClaims.ExpiresAt, 0).Before(minimumExpiry) {
			continue
		}
		localToken, tokenErr := newCodexInstalledHTTPValidationToken()
		if tokenErr != nil {
			return result, before, tokenErr
		}
		material.RefreshToken = ""
		result = codexLiveAcceptanceCredential{
			identity: candidate.Identity, material: material, localToken: localToken,
		}
		break
	}
	after, err := source.ProtectionSnapshot()
	if err != nil || after != before {
		return codexLiveAcceptanceCredential{}, before, errors.New("normal CQ Codex auth changed while staging validation access")
	}
	if result.material.AccessToken == "" {
		return result, before, errors.New("normal CQ has no fresh distinct routable Codex auth for validation")
	}
	return result, before, nil
}

func prepareCodexReleaseNormalRouting(ctx context.Context, caller codexLiveAcceptanceCredential) (codexLiveAcceptanceCredential, func() error, error) {
	var empty codexLiveAcceptanceCredential
	changed := errors.New("normal CQ Codex auth changed during release executable acceptance")
	// A pinned routing identity can use the same access-only source as the
	// other live checks when the operator supplies a separate native caller.
	if required := os.Getenv(codexReleaseExecutableRoutingAccountEnvironment); required != "" &&
		os.Getenv(codexReleaseExecutableNormalClientAuthEnvironment) != "" {
		path := os.Getenv("CQ_CODEX_LIVE_AUTH_FILE")
		routing, err := readCodexLiveAcceptanceCredential(path)
		if err == nil && routing.identity.AccountID == required {
			if (routing.identity.AccountID == caller.identity.AccountID && routing.identity.UserID == caller.identity.UserID) ||
				routing.material.AccessToken == caller.material.AccessToken {
				return empty, nil, errors.New("normal CQ routing auth must be distinct from native caller auth")
			}
			return routing, func() error {
				after, err := readCodexLiveAcceptanceCredential(path)
				if err != nil || after.sourceDigest != routing.sourceDigest ||
					!os.SameFile(after.sourceInfo, routing.sourceInfo) {
					return changed
				}
				return nil
			}, nil
		}
	}

	root := os.Getenv("CQ_CODEXBAR_LIVE_ROOT")
	if !filepath.IsAbs(root) {
		return empty, nil, errors.New("CQ_CODEXBAR_LIVE_ROOT must be absolute")
	}
	source := codex.NewCodexBarSource(root)
	routing, before, err := snapshotCodexReleaseExecutableCredential(ctx, source, caller)
	if err != nil {
		return empty, nil, err
	}
	return routing, func() error {
		after, err := source.ProtectionSnapshot()
		if err != nil || after != before {
			return changed
		}
		return nil
	}, nil
}

func TestPrepareCodexReleaseNormalRoutingUsesPinnedAccessFile(t *testing.T) {
	path := writeCodexLiveAcceptanceTestAuth(t, time.Now().Add(time.Hour).Unix())
	t.Setenv("CQ_CODEX_LIVE_AUTH_FILE", path)
	t.Setenv(codexReleaseExecutableNormalClientAuthEnvironment, "/native/caller.json")
	t.Setenv(codexReleaseExecutableRoutingAccountEnvironment, "validation-account")
	t.Setenv("CQ_CODEXBAR_LIVE_ROOT", "relative")
	caller := codexLiveAcceptanceCredential{
		identity: codex.AccountIdentity{AccountID: "caller-account", UserID: "caller-user"},
		material: codex.CredentialMaterial{AccessToken: "caller-access"},
	}
	routing, verifySource, err := prepareCodexReleaseNormalRouting(t.Context(), caller)
	if err != nil {
		t.Fatal(err)
	}
	if routing.identity.AccountID != "validation-account" || routing.material.RefreshToken != "" {
		t.Fatal("did not select pinned access-only routing auth")
	}
	if err := verifySource(); err != nil {
		t.Fatal(err)
	}
	for _, duplicate := range []codexLiveAcceptanceCredential{
		{identity: routing.identity, material: caller.material},
		{identity: caller.identity, material: routing.material},
	} {
		if _, _, err := prepareCodexReleaseNormalRouting(t.Context(), duplicate); err == nil {
			t.Fatal("accepted routing auth shared with native caller")
		}
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(body, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verifySource(); err == nil {
		t.Fatal("accepted changed source auth bytes")
	}
	t.Setenv(codexReleaseExecutableRoutingAccountEnvironment, "different-account")
	if _, _, err := prepareCodexReleaseNormalRouting(t.Context(), caller); err == nil {
		t.Fatal("accepted access file with a different pinned identity")
	}
}

func TestWriteCodexReleaseExecutableAccessSnapshotOmitsRefreshAuthority(t *testing.T) {
	path := filepath.Join(testutil.PrivateRoot(t), ".codex", "accounts", "release-validation.auth.json")
	credential := codexLiveAcceptanceCredential{material: codex.CredentialMaterial{
		AccessToken:  "access-secret",
		RefreshToken: "must-not-copy",
		IDToken:      "identity-secret",
		AccountID:    "validation-account",
	}}

	if err := writeCodexReleaseExecutableAccessSnapshot(path, credential); err != nil {
		t.Fatal(err)
	}
	info, err := (fsutil.OSFileSystem{}).Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("snapshot mode = %o, want 600", got)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(body, []byte(credential.material.RefreshToken)) {
		t.Fatal("snapshot retained refresh authority")
	}
	var document struct {
		AuthMode    string `json:"auth_mode"`
		CQExpiresAt int64  `json:"cq_expires_at"`
		Metadata    struct {
			Version        int                  `json:"version"`
			OperationState codex.OperationState `json:"operation_state"`
		} `json:"_cq"`
		Tokens struct {
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
			IDToken      string `json:"id_token"`
			AccountID    string `json:"account_id"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal(body, &document); err != nil {
		t.Fatal(err)
	}
	if document.AuthMode != "chatgpt" || document.Tokens.AccessToken != credential.material.AccessToken ||
		document.Tokens.IDToken != credential.material.IDToken || document.Tokens.AccountID != credential.material.AccountID ||
		document.Tokens.RefreshToken != "" || document.Metadata.Version != 1 || document.Metadata.OperationState != codex.OperationReady {
		t.Fatal("snapshot did not contain only the required access material")
	}
}

func TestWriteCodexReleaseExecutableClientAuthSnapshotUsesSystemAccessOnly(t *testing.T) {
	directory := testutil.PrivateRoot(t)
	path := filepath.Join(directory, "auth.json")
	credential := codexLiveAcceptanceCredential{material: codex.CredentialMaterial{
		AccessToken:  "system-access-secret",
		RefreshToken: "must-not-copy",
		IDToken:      "system-identity-secret",
		AccountID:    "system-account",
	}}

	if err := writeCodexReleaseExecutableClientAuthSnapshot(path, credential); err != nil {
		t.Fatal(err)
	}
	info, err := (fsutil.OSFileSystem{}).Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("client snapshot mode = %o, want 600", got)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(body, []byte(credential.material.RefreshToken)) {
		t.Fatal("client snapshot retained refresh authority")
	}
	var document struct {
		AuthMode    string `json:"auth_mode"`
		LastRefresh string `json:"last_refresh"`
		Tokens      struct {
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
			IDToken      string `json:"id_token"`
			AccountID    string `json:"account_id"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal(body, &document); err != nil {
		t.Fatal(err)
	}
	if document.AuthMode != "chatgpt" || document.Tokens.AccessToken != credential.material.AccessToken ||
		document.Tokens.IDToken != credential.material.IDToken || document.Tokens.AccountID != credential.material.AccountID ||
		document.Tokens.RefreshToken != "" || document.LastRefresh == "" {
		t.Fatal("client snapshot did not contain exact access-only system auth")
	}
}

func TestNewCodexReleaseExecutableIsolationSeparatesSystemCallerFromRoutingAuth(t *testing.T) {
	routingCredential := codexLiveAcceptanceCredential{
		material: codex.CredentialMaterial{
			AccessToken: "routing-access-secret", IDToken: "routing-identity-secret", AccountID: "routing-account",
		},
		localToken: "local-validation-token",
	}
	clientCredential := codexLiveAcceptanceCredential{material: codex.CredentialMaterial{
		AccessToken: "system-access-secret", IDToken: "system-identity-secret", AccountID: "system-account",
	}}

	isolation := newCodexReleaseExecutableIsolationWithEgress(t, routingCredential, clientCredential, "http://127.0.0.1:1")
	body, err := os.ReadFile(filepath.Join(isolation.codexHome, "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(body, []byte(clientCredential.material.AccessToken)) ||
		bytes.Contains(body, []byte(routingCredential.material.AccessToken)) {
		t.Fatal("private CQ system auth did not remain separate from routing auth")
	}
	config, err := LoadConfigFile(filepath.Join(isolation.config, "cq", "proxy.json"))
	if err != nil {
		t.Fatal(err)
	}
	if config.CodexEgressProxy != "http://127.0.0.1:1" {
		t.Fatal("synthetic isolation did not preserve its blocked egress proxy")
	}
	if config.CodexRoutingPinnedAccountKey != "release-validation-account" {
		t.Fatalf("validation routing pin = %q, want release-validation-account", config.CodexRoutingPinnedAccountKey)
	}
	if config.DiagnosticsLog != isolation.diagnostics || filepath.Dir(config.DiagnosticsLog) != isolation.root {
		t.Fatalf("validation diagnostics log = %q, want isolated path %q", config.DiagnosticsLog, isolation.diagnostics)
	}
	managedBody, err := os.ReadFile(filepath.Join(isolation.codexHome, "accounts", "release-validation.auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	var managed struct {
		Tokens struct {
			AccountID string `json:"account_id"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal(managedBody, &managed); err != nil {
		t.Fatal(err)
	}
	if managed.Tokens.AccountID != routingCredential.material.AccountID || managed.Tokens.AccountID == clientCredential.material.AccountID {
		t.Fatal("validation routing auth did not remain distinct from system caller auth")
	}
}

func TestNewCodexReleaseExecutableIsolationInitialisesRescueState(t *testing.T) {
	credential := codexLiveAcceptanceCredential{
		material: codex.CredentialMaterial{
			AccessToken: "access-secret", IDToken: "identity-secret", AccountID: "validation-account",
		},
		localToken: "local-validation-token",
	}
	isolation := newCodexReleaseExecutableIsolationWithEgress(t, credential, credential, "http://127.0.0.1:1")

	state, err := OpenProxyRescueState(context.Background(), ProxyResilienceStateOptions{
		FS: testutil.PrivateFS(t, isolation.resilience), Root: isolation.resilience, Random: strings.NewReader(strings.Repeat("r", 4096)), Now: time.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}
}

func writeCodexReleaseExecutableClientAuthSnapshot(path string, credential codexLiveAcceptanceCredential) error {
	material := credential.material
	if material.AccessToken == "" || material.IDToken == "" || material.AccountID == "" || !filepath.IsAbs(path) {
		return errors.New("release acceptance client access material is incomplete")
	}
	document := map[string]any{
		"auth_mode":      "chatgpt",
		"OPENAI_API_KEY": nil,
		"last_refresh":   time.Now().UTC().Format(time.RFC3339Nano),
		"tokens": map[string]any{
			"access_token":  material.AccessToken,
			"refresh_token": "",
			"id_token":      material.IDToken,
			"account_id":    material.AccountID,
		},
	}
	encoded, err := json.Marshal(document)
	if err != nil {
		return err
	}
	return writeCodexFixtureFile(path, encoded)
}

func writeCodexReleaseExecutableAccessSnapshot(path string, credential codexLiveAcceptanceCredential) error {
	material := credential.material
	if material.AccessToken == "" || material.IDToken == "" || material.AccountID == "" || !filepath.IsAbs(path) {
		return errors.New("release acceptance access material is incomplete")
	}
	document := map[string]any{"auth_mode": "chatgpt", "OPENAI_API_KEY": nil}
	if expiresAt := auth.DecodeCodexClaims(material.AccessToken).ExpiresAt; expiresAt > 0 {
		document["cq_expires_at"] = expiresAt * 1000
	}
	record := codex.ManagedRecord{
		Path: path,
		Metadata: codex.ManagedMetadata{
			Version: 1, AccountKey: "release-validation-account", CandidateID: "release-validation-candidate",
			LineageID: "release-validation-lineage", Generation: 1,
			Provenance: codex.ProvenanceLegacyUnknown, RefreshOwnership: codex.RefreshOwnershipUnknown,
			OperationState: codex.OperationReady,
		},
		Credential: codex.CredentialMaterial{
			AccessToken: material.AccessToken,
			IDToken:     material.IDToken,
			AccountID:   material.AccountID,
		},
		Document: document,
	}
	store := &codex.ManagedStore{
		FS: fsutil.OSFileSystem{}, Home: filepath.Dir(filepath.Dir(filepath.Dir(path))),
		EnsureEpoch: func() error { return nil },
	}
	if err := store.Commit(&record, ""); err != nil {
		return err
	}
	loaded, err := store.Load(path)
	if err != nil {
		return err
	}
	if loaded.Credential.RefreshToken != "" || !loaded.RefreshSuspended || codex.RefreshEligible(loaded) {
		return errors.New("release acceptance credential retained refresh authority")
	}
	return nil
}

func newCodexReleaseExecutableIsolationWithEgress(t *testing.T, routingCredential, clientCredential codexLiveAcceptanceCredential, proxyURL string) codexReleaseExecutableIsolation {
	t.Helper()
	root := codexTestAcceptanceRoot(t, "cqv-")
	isolation := codexReleaseExecutableIsolation{
		root: root, home: filepath.Join(root, "home"), tmp: filepath.Join(root, "tmp"),
		cache: filepath.Join(root, "cache"), config: filepath.Join(root, "config"), data: filepath.Join(root, "data"),
		continuity: filepath.Join(root, "continuity"), resilience: filepath.Join(root, "resilience"),
		claude: filepath.Join(root, "claude"), diagnostics: filepath.Join(root, "routes.jsonl"), localToken: routingCredential.localToken,
	}
	isolation.codexHome = filepath.Join(isolation.home, ".codex")
	for _, directory := range []string{isolation.home, isolation.codexHome, isolation.tmp, isolation.cache, isolation.config, isolation.data, isolation.continuity, isolation.resilience, isolation.claude} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
		testutil.SetMode(t, directory, 0o700)
	}
	testutil.SetPrivateDir(t, isolation.resilience)
	if err := writeCodexReleaseExecutableClientAuthSnapshot(filepath.Join(isolation.codexHome, "auth.json"), clientCredential); err != nil {
		t.Fatal(err)
	}
	if err := InitialiseProxyResilienceState(context.Background(), ProxyResilienceStateOptions{
		FS: testutil.PrivateFS(t, isolation.resilience), Root: isolation.resilience, Random: rand.Reader, Now: time.Now,
	}); err != nil {
		t.Fatal(err)
	}
	isolation.port = reserveCodexReleaseExecutablePort(t)
	if isolation.port == DefaultPort {
		t.Fatal("release executable acceptance selected system proxy port")
	}
	managedPath := filepath.Join(isolation.codexHome, "accounts", "release-validation.auth.json")
	if err := writeCodexReleaseExecutableAccessSnapshot(managedPath, routingCredential); err != nil {
		t.Fatal(err)
	}
	config := &Config{
		Port: isolation.port, ClaudeUpstream: DefaultUpstream, CodexUpstream: DefaultCodexUpstream,
		LocalToken: routingCredential.localToken, DiagnosticsLog: isolation.diagnostics,
		CodexTurnRouting: CodexRoutingEnforce, CodexWSTurnRouting: CodexRoutingEnforce,
		CodexRoutingPinnedAccountKey: "release-validation-account",
		CodexLeaseRetentionDays:      7, CodexContinuityStateDir: isolation.continuity,
		ProxyResilienceStateDir: isolation.resilience, CodexWindowPriming: CodexWindowPrimingConfig{Enabled: false},
	}
	config.CodexEgressProxy = proxyURL
	if err := config.validate(); err != nil {
		t.Fatal(err)
	}
	configDir := filepath.Join(isolation.config, "cq")
	configFS := testutil.PrivateFS(t, configDir)
	if err := fsutil.EnsureSecureDirectory(configFS, configDir); err != nil {
		t.Fatal(err)
	}
	if err := saveConfig(filepath.Join(configDir, "proxy.json"), config); err != nil {
		t.Fatal(err)
	}
	bootstrap, err := json.Marshal(ProxyRescueBootstrapConfig{
		SchemaVersion: 1,
		LocalToken:    config.LocalToken,
		StateRoot:     config.ProxyResilienceStateDir,
		Port:          config.Port,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := fsutil.SecureAtomicWrite(
		configFS, filepath.Join(configDir, proxyRescueBootstrapName),
		bootstrap,
	); err != nil {
		t.Fatal(err)
	}
	return isolation
}

func reserveCodexReleaseExecutablePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}
