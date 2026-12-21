package proxy

import (
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/testutil"
)

var testCodexInstalledArtifacts = codexInstalledArtifactRequirement{
	cqExecutableSHA256:     sha256.Sum256([]byte("cq executable")),
	clientExecutableSHA256: sha256.Sum256([]byte("client executable")),
	serviceKind:            codexInstalledListenerServiceLaunchd,
	serviceIdentitySHA256:  sha256.Sum256([]byte("loaded service")),
}

func testCodexRequirements(transport CodexRoutingTransport) CodexTransportRequirements {
	required := CodexTransportRequirements{
		Transport:          transport,
		CQBuild:            "cq-test-build",
		ParserSchema:       3,
		LeaseSchema:        4,
		SemanticsRevision:  "http-test-semantics-v2",
		ClientBuild:        "codex-test-build",
		RetryBudget:        1,
		FixtureHash:        "fixture-sha256",
		RequiredGates:      []string{"corpus", "installed"},
		ObserveImplemented: true,
		EnforceImplemented: true,
	}
	if transport == CodexRoutingHTTP {
		required.installedArtifacts = testCodexInstalledArtifacts
	}
	return required
}

func testCodexMarker(requirements CodexTransportRequirements) CodexReadinessMarker {
	artifacts := requirements.installedArtifacts
	if requirements.Transport == CodexRoutingHTTP && !artifacts.valid() {
		artifacts = testCodexInstalledArtifacts
	}
	return CodexReadinessMarker{
		Version:                CodexReadinessMarkerVersion,
		Transport:              requirements.Transport,
		CQBuild:                requirements.CQBuild,
		ParserSchema:           requirements.ParserSchema,
		LeaseSchema:            requirements.LeaseSchema,
		SemanticsRevision:      requirements.SemanticsRevision,
		ClientBuild:            requirements.ClientBuild,
		RetryBudget:            requirements.RetryBudget,
		FixtureHash:            requirements.FixtureHash,
		CQExecutableSHA256:     artifacts.cqExecutableHex(),
		ClientExecutableSHA256: artifacts.clientExecutableHex(),
		ServiceKind:            string(artifacts.serviceKind),
		ServiceIdentitySHA256:  artifacts.serviceIdentityHex(),
		InstalledResult:        "passed",
		CompletedGates:         append([]string(nil), requirements.RequiredGates...),
		ValidatedAt:            time.Unix(20_000, 0).UTC(),
	}
}

func TestCodexReadinessMarkerRejectsChangedInstalledArtifactAtSameBuild(t *testing.T) {
	required := testCodexRequirements(CodexRoutingHTTP)
	required.CQBuild = "dev"
	required.ClientBuild = "0.146.0"
	valid := testCodexMarker(required)

	tests := []struct {
		name   string
		mutate func(*CodexReadinessMarker)
		want   string
	}{
		{name: "CQ executable", mutate: func(marker *CodexReadinessMarker) {
			marker.CQExecutableSHA256 = strings.Repeat("a", sha256.Size*2)
		}, want: "CQ executable"},
		{name: "client executable", mutate: func(marker *CodexReadinessMarker) {
			marker.ClientExecutableSHA256 = strings.Repeat("b", sha256.Size*2)
		}, want: "client executable"},
		{name: "loaded service", mutate: func(marker *CodexReadinessMarker) {
			marker.ServiceIdentitySHA256 = strings.Repeat("c", sha256.Size*2)
		}, want: "service identity"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			marker := valid
			test.mutate(&marker)
			if err := ValidateCodexReadinessMarker(marker, required); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %q mismatch", err, test.want)
			}
		})
	}
}

func TestLoadCodexReadinessMarkerRejectsMalformedInstalledArtifactBinding(t *testing.T) {
	required := testCodexRequirements(CodexRoutingHTTP)
	for _, test := range []struct {
		name   string
		mutate func(*CodexReadinessMarker)
	}{
		{name: "zero digest", mutate: func(marker *CodexReadinessMarker) { marker.CQExecutableSHA256 = strings.Repeat("0", sha256.Size*2) }},
		{name: "uppercase digest", mutate: func(marker *CodexReadinessMarker) {
			marker.ClientExecutableSHA256 = strings.ToUpper(marker.ClientExecutableSHA256)
		}},
		{name: "invalid service kind", mutate: func(marker *CodexReadinessMarker) { marker.ServiceKind = "ephemeral" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := filepath.Join(testutil.PrivateRoot(t), "state")
			marker := testCodexMarker(required)
			test.mutate(&marker)
			data, err := json.MarshalIndent(marker, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			data = append(data, '\n')
			if err := fsutil.SecureAtomicWrite(testutil.PrivateFS(t, dir), codexReadinessPath(dir, CodexRoutingHTTP), data); err != nil {
				t.Fatal(err)
			}
			if loaded, err := testLoadCodexReadinessMarker(t, dir, CodexRoutingHTTP); err == nil {
				t.Fatalf("malformed marker loaded: %#v", loaded)
			}
		})
	}
}

func TestLoadCodexReadinessMarkerRejectsUnsafeFilesystemAuthority(t *testing.T) {
	required := testCodexRequirements(CodexRoutingHTTP)
	for _, test := range []struct {
		name   string
		mutate func(*testing.T, string) string
	}{
		{name: "marker symlink", mutate: func(t *testing.T, dir string) string {
			markerPath := codexReadinessPath(dir, CodexRoutingHTTP)
			target := filepath.Join(testutil.PrivateRoot(t), "target.json")
			if err := os.Rename(markerPath, target); err != nil {
				t.Fatalf("move marker target: %v", err)
			}
			if err := os.Symlink(target, markerPath); err != nil {
				t.Fatalf("symlink marker: %v", err)
			}
			return dir
		}},
		{name: "directory symlink", mutate: func(t *testing.T, dir string) string {
			link := filepath.Join(testutil.PrivateRoot(t), "linked-state")
			if err := os.Symlink(dir, link); err != nil {
				t.Fatalf("symlink state directory: %v", err)
			}
			return link
		}},
		{name: "marker mode", mutate: func(t *testing.T, dir string) string {
			testutil.SetMode(t, codexReadinessPath(dir, CodexRoutingHTTP), 0o644)
			return dir
		}},
		{name: "marker hardlink", mutate: func(t *testing.T, dir string) string {
			markerPath := codexReadinessPath(dir, CodexRoutingHTTP)
			if err := os.Link(markerPath, filepath.Join(dir, "marker-copy.json")); err != nil {
				t.Fatalf("hardlink marker: %v", err)
			}
			return dir
		}},
		{name: "directory mode", mutate: func(t *testing.T, dir string) string {
			testutil.SetMode(t, dir, 0o755)
			return dir
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := filepath.Join(testutil.PrivateRoot(t), "state")
			if err := testSaveCodexReadinessMarker(t, dir, testCodexMarker(required)); err != nil {
				t.Fatalf("save marker: %v", err)
			}
			dir = test.mutate(t, dir)
			if marker, err := testLoadCodexReadinessMarker(t, dir, CodexRoutingHTTP); err == nil {
				t.Fatalf("unsafe marker loaded: %#v", marker)
			}
		})
	}
}

func TestLoadCodexReadinessMarkerRejectsNonCanonicalJSON(t *testing.T) {
	required := testCodexRequirements(CodexRoutingHTTP)
	marker := testCodexMarker(required)
	canonical, err := json.MarshalIndent(&marker, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	canonical = append(canonical, '\n')
	minified, err := json.Marshal(&marker)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		data []byte
	}{
		{name: "unknown field", data: []byte(strings.Replace(string(canonical), "{\n", "{\n  \"unknown\": true,\n", 1))},
		{name: "duplicate field", data: []byte(strings.Replace(string(canonical), "  \"version\":", "  \"version\": 3,\n  \"version\":", 1))},
		{name: "trailing whitespace", data: append(append([]byte(nil), canonical...), '\n')},
		{name: "minified", data: minified},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := filepath.Join(testutil.PrivateRoot(t), "state")
			if err := testSaveCodexReadinessMarker(t, dir, marker); err != nil {
				t.Fatalf("save marker: %v", err)
			}
			if err := os.WriteFile(codexReadinessPath(dir, CodexRoutingHTTP), test.data, 0o600); err != nil {
				t.Fatalf("replace marker bytes: %v", err)
			}
			if loaded, err := testLoadCodexReadinessMarker(t, dir, CodexRoutingHTTP); err == nil {
				t.Fatalf("noncanonical marker loaded: %#v", loaded)
			}
		})
	}
}

func TestCodexReadinessMarkerRejectsEveryStaleDimension(t *testing.T) {
	required := testCodexRequirements(CodexRoutingHTTP)
	valid := testCodexMarker(required)
	if err := ValidateCodexReadinessMarker(valid, required); err != nil {
		t.Fatalf("valid marker rejected: %v", err)
	}
	tests := []struct {
		name   string
		mutate func(*CodexReadinessMarker)
		want   string
	}{
		{"version", func(m *CodexReadinessMarker) { m.Version++ }, "version"},
		{"transport", func(m *CodexReadinessMarker) { m.Transport = CodexRoutingWebSocket }, "transport"},
		{"CQ build", func(m *CodexReadinessMarker) { m.CQBuild = "old" }, "CQ build"},
		{"parser schema", func(m *CodexReadinessMarker) { m.ParserSchema-- }, "parser schema"},
		{"lease schema", func(m *CodexReadinessMarker) { m.LeaseSchema-- }, "lease schema"},
		{"semantics revision", func(m *CodexReadinessMarker) { m.SemanticsRevision = "old" }, "semantics revision"},
		{"client build", func(m *CodexReadinessMarker) { m.ClientBuild = "old" }, "client build"},
		{"retry budget", func(m *CodexReadinessMarker) { m.RetryBudget++ }, "retry budget"},
		{"fixture hash", func(m *CodexReadinessMarker) { m.FixtureHash = "old" }, "fixture hash"},
		{"installed result", func(m *CodexReadinessMarker) { m.InstalledResult = "failed" }, "installed result"},
		{"gate", func(m *CodexReadinessMarker) { m.CompletedGates = []string{"corpus"} }, "gate set mismatch"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			marker := valid
			marker.CompletedGates = append([]string(nil), valid.CompletedGates...)
			test.mutate(&marker)
			err := ValidateCodexReadinessMarker(marker, required)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestCodexHTTPReadinessRevisionInvalidatesPriorMarker(t *testing.T) {
	required, _ := DefaultCodexRoutingRequirements("cq-build", "codex-cli 0.146.0")
	if required.LeaseSchema != 3 || required.SemanticsRevision != "http-conservative-routing-v3" {
		t.Fatalf("current readiness boundary = lease %d semantics %q, want 3/v3", required.LeaseSchema, required.SemanticsRevision)
	}
	prior := testCodexMarker(required)
	prior.LeaseSchema = 2
	prior.SemanticsRevision = "http-conservative-routing-v2"
	prior.CompletedGates = []string{
		"strong-metadata",
		"lease-pinning",
		"pre-admission-failover",
		"synchronous-journal",
		"continuity-affinity",
		"compressed-replay",
		"installed-listener",
	}
	if err := ValidateCodexReadinessMarker(prior, required); err == nil || !strings.Contains(err.Error(), "lease schema") {
		t.Fatalf("prior marker error = %v, want lease-schema invalidation", err)
	}
}

func TestCodexHTTPReadinessRequiresExactCanonicalGateTuple(t *testing.T) {
	required, _ := DefaultCodexRoutingRequirements("cq-build", "codex-cli 0.146.0")
	valid := testCodexMarker(required)
	if err := ValidateCodexReadinessMarker(valid, required); err != nil {
		t.Fatalf("valid marker rejected: %v", err)
	}

	tests := []struct {
		name  string
		gates []string
	}{
		{name: "missing", gates: valid.CompletedGates[:len(valid.CompletedGates)-1]},
		{name: "extra", gates: append(append([]string(nil), valid.CompletedGates...), "legacy-routing")},
		{name: "duplicate", gates: append(append([]string(nil), valid.CompletedGates...), valid.CompletedGates[0])},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			marker := valid
			marker.CompletedGates = append([]string(nil), test.gates...)
			if err := ValidateCodexReadinessMarker(marker, required); err == nil || !strings.Contains(err.Error(), "gate set mismatch") {
				t.Fatalf("gate error = %v, want exact-set rejection", err)
			}
		})
	}
}

func TestDefaultCodexHTTPReadinessTupleCoversConservativeRuntime(t *testing.T) {
	httpReq, wsReq := DefaultCodexRoutingRequirements("cq-build", "codex-cli 0.146.0")
	wantGates := []string{
		"frozen-single-transform-envelope",
		"warm-affinity",
		"deterministic-fallback",
		"terminal-default-once",
		"exact-pre-admission-hard429-replay",
		"admitted-no-migration",
		"v2-journal-runtime",
		"installed-listener",
	}
	if httpReq.SemanticsRevision != CodexHTTPReadinessSemanticsRevision {
		t.Fatalf("HTTP semantics revision = %q", httpReq.SemanticsRevision)
	}
	if !reflect.DeepEqual(httpReq.RequiredGates, wantGates) {
		t.Fatalf("HTTP gates = %#v, want %#v", httpReq.RequiredGates, wantGates)
	}
	httpReq.RequiredGates[0] = "mutated"
	freshHTTPReq, _ := DefaultCodexRoutingRequirements("cq-build", "codex-cli 0.146.0")
	if !reflect.DeepEqual(freshHTTPReq.RequiredGates, wantGates) {
		t.Fatalf("fresh HTTP gates = %#v after caller mutation, want %#v", freshHTTPReq.RequiredGates, wantGates)
	}
	if !httpReq.EnforceImplemented {
		t.Fatal("HTTP enforcement unexpectedly unavailable")
	}
	wantWSGates := []string{
		"strong-frame-authority",
		"portable-pre-admission-hard429-rotation",
		"same-account-candidate-auth-recovery",
		"admitted-no-migration",
		"persistent-account-upstream",
		"upstream-generation-fence",
		"canonical-terminal-error",
		"compression-subprotocol",
		"installed-isolated-client",
	}
	if !wsReq.EnforceImplemented || wsReq.SemanticsRevision != CodexWebSocketReadinessSemanticsRevision ||
		wsReq.FixtureHash != CodexWebSocketFixtureHash || !reflect.DeepEqual(wsReq.RequiredGates, wantWSGates) {
		t.Fatalf("WebSocket readiness tuple = %#v", wsReq)
	}
}

func TestBuildCodexWebSocketReadinessMarkerRequiresExactIsolatedEvidence(t *testing.T) {
	_, required := DefaultCodexRoutingRequirements("cq-build", "codex-cli 0.146.0")
	evidence := CodexWebSocketReadinessEvidence{
		Source: CodexWebSocketReadinessEvidenceInstalledIsolated,
		Tuple:  readinessTuple(required),
		Gates: CodexWebSocketReadinessGateEvidence{
			StrongFrameAuthorityCases:             1,
			PortablePreAdmissionHard429Rotations:  1,
			SameAccountCandidateAuthRecoveryCases: 1,
			AdmittedNoMigrationCases:              1,
			PersistentAccountUpstreamCases:        1,
			UpstreamGenerationFenceCases:          1,
			CanonicalTerminalErrorCases:           1,
			CompressionSubprotocolCases:           1,
		},
		Acceptance: CodexWebSocketAcceptanceResult{
			InstalledVersion:      required.ClientBuild,
			DownstreamConnections: 1,
			WebSocketRequests:     1,
			UpstreamDials:         1,
			PongVerified:          true,
		},
	}
	marker, err := buildCodexWebSocketReadinessMarker(evidence, required, time.Unix(30_000, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	if marker.Transport != CodexRoutingWebSocket || !reflect.DeepEqual(marker.CompletedGates, required.RequiredGates) {
		t.Fatalf("WebSocket marker = %#v", marker)
	}

	unsafe := evidence
	unsafe.Gates.LateGenerationMutations = 1
	if _, err := buildCodexWebSocketReadinessMarker(unsafe, required, time.Now()); err == nil {
		t.Fatal("unsafe late generation evidence minted marker")
	}
	notInstalled := evidence
	notInstalled.Source = CodexWebSocketReadinessEvidenceSynthetic
	if _, err := buildCodexWebSocketReadinessMarker(notInstalled, required, time.Now()); err == nil {
		t.Fatal("synthetic-only WebSocket evidence minted marker")
	}
}

func TestSaveCodexWebSocketReadinessMarkerDurablyRoundTrips(t *testing.T) {
	_, required := DefaultCodexRoutingRequirements("cq-build", "codex-cli 0.146.0")
	marker := testCodexMarker(required)
	marker.CQExecutableSHA256 = ""
	marker.ClientExecutableSHA256 = ""
	marker.ServiceKind = ""
	marker.ServiceIdentitySHA256 = ""
	dir := testutil.PrivateRoot(t)
	testutil.SetPrivateDir(t, dir)
	if err := testSaveCodexReadinessMarker(t, dir, marker); err != nil {
		t.Fatal(err)
	}
	loaded, err := testLoadCodexReadinessMarker(t, dir, CodexRoutingWebSocket)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateCodexReadinessMarker(loaded, required); err != nil {
		t.Fatal(err)
	}
}

func TestCodexRoutingFingerprintTracksRuntimeContractOnly(t *testing.T) {
	required, _ := DefaultCodexRoutingRequirements("cq-build", "codex-cli 0.146.0")
	baseline := requirementsFingerprint(required)

	for name, mutate := range map[string]func(*CodexTransportRequirements){
		"CQ build":     func(value *CodexTransportRequirements) { value.CQBuild = "next-build" },
		"client build": func(value *CodexTransportRequirements) { value.ClientBuild = "codex-cli 0.147.0" },
		"fixture":      func(value *CodexTransportRequirements) { value.FixtureHash = "changed" },
		"gates":        func(value *CodexTransportRequirements) { value.RequiredGates = []string{"changed"} },
		"artifacts": func(value *CodexTransportRequirements) {
			value.installedArtifacts = testCodexInstalledArtifacts
		},
	} {
		t.Run("ignores "+name, func(t *testing.T) {
			changed := required
			mutate(&changed)
			if got := requirementsFingerprint(changed); got != baseline {
				t.Fatalf("runtime fingerprint changed: %q != %q", got, baseline)
			}
		})
	}

	for name, mutate := range map[string]func(*CodexTransportRequirements){
		"parser schema":      func(value *CodexTransportRequirements) { value.ParserSchema++ },
		"lease schema":       func(value *CodexTransportRequirements) { value.LeaseSchema++ },
		"semantics revision": func(value *CodexTransportRequirements) { value.SemanticsRevision = "changed" },
		"retry budget":       func(value *CodexTransportRequirements) { value.RetryBudget++ },
	} {
		t.Run("tracks "+name, func(t *testing.T) {
			changed := required
			mutate(&changed)
			if got := requirementsFingerprint(changed); got == baseline {
				t.Fatal("runtime contract change did not change fingerprint")
			}
		})
	}
}

func TestCodexEnforceDoesNotRequireReadinessMarker(t *testing.T) {
	dir := testutil.PrivateRoot(t)
	cfg := &Config{CodexTurnRouting: CodexRoutingEnforce, CodexWSTurnRouting: CodexRoutingOff}
	httpReq, wsReq := DefaultCodexRoutingRequirements("build", "client")
	runtime, err := openCodexRoutingRuntimeAt(dir, cfg, httpReq, wsReq)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.HTTP.Configured != CodexRoutingEnforce || runtime.HTTP.Effective != CodexRoutingEnforce || runtime.HTTP.InhibitionReason != "" || runtime.HTTP.AuthoritativeEpoch == 0 {
		t.Fatalf("HTTP status = %+v", runtime.HTTP)
	}
}

func TestCodexRoutingUpgradeIgnoresReadinessMarkerDrift(t *testing.T) {
	dir := filepath.Join(testutil.PrivateRoot(t), "state")
	httpReq := testCodexRequirements(CodexRoutingHTTP)
	wsReq := testCodexRequirements(CodexRoutingWebSocket)
	if err := testSaveCodexReadinessMarker(t, dir, testCodexMarker(httpReq)); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{CodexTurnRouting: CodexRoutingEnforce, CodexWSTurnRouting: CodexRoutingOff}
	before, err := openCodexRoutingRuntimeAt(dir, cfg, httpReq, wsReq)
	if err != nil {
		t.Fatal(err)
	}

	httpReq.CQBuild = "next-cq-build"
	httpReq.ClientBuild = "next-client-build"
	httpReq.FixtureHash = "next-fixture"
	httpReq.RequiredGates = []string{"next-gate"}
	after, err := openCodexRoutingRuntimeAt(dir, cfg, httpReq, wsReq)
	if err != nil {
		t.Fatal(err)
	}
	if after.HTTP.Effective != CodexRoutingEnforce || after.HTTP.InhibitionReason != "" {
		t.Fatalf("upgraded HTTP status = %+v", after.HTTP)
	}
	if after.HTTP.ModeEpoch != before.HTTP.ModeEpoch {
		t.Fatalf("upgrade changed routing epoch: %d != %d", after.HTTP.ModeEpoch, before.HTTP.ModeEpoch)
	}
}

func TestCodexRoutingRejectsUnavailableConfiguredMode(t *testing.T) {
	httpReq, wsReq := DefaultCodexRoutingRequirements("build", "client")
	httpReq.EnforceImplemented = false
	_, err := openCodexRoutingRuntimeAt(testutil.PrivateRoot(t), &Config{CodexTurnRouting: CodexRoutingEnforce}, httpReq, wsReq)
	if err == nil || !strings.Contains(err.Error(), "HTTP enforcement implementation unavailable") {
		t.Fatalf("error = %v", err)
	}
}

func TestCodexRoutingEpochsNeverPromoteShadowState(t *testing.T) {
	dir := filepath.Join(testutil.PrivateRoot(t), "state")
	httpReq := testCodexRequirements(CodexRoutingHTTP)
	wsReq := testCodexRequirements(CodexRoutingWebSocket)

	cfg := &Config{CodexTurnRouting: CodexRoutingObserve, CodexWSTurnRouting: CodexRoutingOff}
	observed, err := openCodexRoutingRuntimeAt(dir, cfg, httpReq, wsReq)
	if err != nil {
		t.Fatal(err)
	}
	if observed.HTTP.ShadowEpoch == 0 || observed.HTTP.AuthoritativeEpoch != 0 {
		t.Fatalf("observe status = %+v", observed.HTTP)
	}

	cfg.CodexTurnRouting = CodexRoutingEnforce
	enforced, err := openCodexRoutingRuntimeAt(dir, cfg, httpReq, wsReq)
	if err != nil {
		t.Fatal(err)
	}
	if enforced.HTTP.AuthoritativeEpoch == 0 || enforced.HTTP.AuthoritativeEpoch == observed.HTTP.ShadowEpoch || enforced.HTTP.ShadowEpoch != 0 {
		t.Fatalf("enforce status = %+v after %+v", enforced.HTTP, observed.HTTP)
	}
	firstAuthoritative := enforced.HTTP.AuthoritativeEpoch

	cfg.CodexTurnRouting = CodexRoutingOff
	off, err := openCodexRoutingRuntimeAt(dir, cfg, httpReq, wsReq)
	if err != nil {
		t.Fatal(err)
	}
	if off.HTTP.AuthoritativeEpoch != 0 || !containsEpoch(off.HTTP.RetainedAuthoritativeEpochs, firstAuthoritative) {
		t.Fatalf("off status = %+v, want retained %d", off.HTTP, firstAuthoritative)
	}

	cfg.CodexTurnRouting = CodexRoutingEnforce
	reenforced, err := openCodexRoutingRuntimeAt(dir, cfg, httpReq, wsReq)
	if err != nil {
		t.Fatal(err)
	}
	if reenforced.HTTP.AuthoritativeEpoch <= firstAuthoritative || !containsEpoch(reenforced.HTTP.RetainedAuthoritativeEpochs, firstAuthoritative) {
		t.Fatalf("re-enforce status = %+v, want fresh epoch retaining %d", reenforced.HTTP, firstAuthoritative)
	}
	if reenforced.HTTP.AuthoritativeEpoch == observed.HTTP.ShadowEpoch {
		t.Fatal("shadow epoch promoted to authoritative")
	}

	restarted, err := openCodexRoutingRuntimeAt(dir, cfg, httpReq, wsReq)
	if err != nil {
		t.Fatal(err)
	}
	if restarted.HTTP.ModeEpoch != reenforced.HTTP.ModeEpoch {
		t.Fatalf("unchanged restart epoch = %d, want %d", restarted.HTTP.ModeEpoch, reenforced.HTTP.ModeEpoch)
	}
}

func TestCodexRoutingRuntimeDoesNotCreateReadinessMarker(t *testing.T) {
	dir := testutil.PrivateRoot(t)
	cfg := &Config{CodexTurnRouting: CodexRoutingEnforce, CodexWSTurnRouting: CodexRoutingEnforce}
	httpReq, wsReq := DefaultCodexRoutingRequirements("new-build", "new-client")
	runtime, err := openCodexRoutingRuntimeAt(dir, cfg, httpReq, wsReq)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.HTTP.Effective != CodexRoutingEnforce || runtime.WebSocket.Effective != CodexRoutingEnforce {
		t.Fatalf("runtime = %+v, want configured enforcement", runtime)
	}
	for _, transport := range []CodexRoutingTransport{CodexRoutingHTTP, CodexRoutingWebSocket} {
		if _, err := os.Stat(codexReadinessPath(dir, transport)); !os.IsNotExist(err) {
			t.Fatalf("upgrade created %s marker: %v", transport, err)
		}
	}
	if info, err := (fsutil.OSFileSystem{}).Lstat(filepath.Join(dir, "codex-routing-mode.json")); err != nil {
		t.Fatal(err)
	} else if info.Mode().Perm() != 0o600 {
		t.Fatalf("journal permissions = %o, want 600", info.Mode().Perm())
	}
}

func TestCodexRoutingRuntimeIsRestartScoped(t *testing.T) {
	dir := testutil.PrivateRoot(t)
	cfg := &Config{CodexTurnRouting: CodexRoutingOff, CodexWSTurnRouting: CodexRoutingOff}
	httpReq, wsReq := DefaultCodexRoutingRequirements("build", "client")
	runtime, err := openCodexRoutingRuntimeAt(dir, cfg, httpReq, wsReq)
	if err != nil {
		t.Fatal(err)
	}
	cfg.CodexTurnRouting = CodexRoutingObserve
	if runtime.HTTP.Configured != CodexRoutingOff || runtime.HTTP.Effective != CodexRoutingOff {
		t.Fatalf("runtime mutated without restart: %+v", runtime.HTTP)
	}
	if !runtime.ConfiguredModesDiffer(cfg) {
		t.Fatal("restart-required mode difference not detected")
	}
}

func containsEpoch(epochs []uint64, want uint64) bool {
	for _, epoch := range epochs {
		if epoch == want {
			return true
		}
	}
	return false
}
