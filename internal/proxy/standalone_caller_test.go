package proxy

import (
	"context"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStandaloneCallerIngressAttachesExactCodexIdentity(t *testing.T) {
	credentials := []NormalCallerCredentialV1{
		{Domain: NormalCallerLocal, Bearer: "local-token", SubjectID: "local-owner"},
		{Domain: NormalCallerCodex, Bearer: "codex-token", SubjectID: "account\x00candidate\x00revision"},
	}
	reads := 0
	consumer := &callerAuthorityTestConsumer{consumed: make(map[string]ProviderBranchAdmissionConsumptionV1)}
	source := func(context.Context) ([]NormalCallerCredentialV1, error) {
		reads++
		return credentials, nil
	}
	wantIdentity := "account\x00candidate\x00revision"
	var wantEpoch uint64 = 1
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller, ok := runtimeCallerAuthority(r.Context())
		identity, identified := runtimeCallerIdentity(r.Context())
		if !ok || !identified || caller.Domain != NormalCallerCodex || caller.IndexEpoch != wantEpoch || identity != wantIdentity {
			t.Errorf("caller domain/epoch = %s/%d, identity matched = %t", caller.Domain, caller.IndexEpoch, identity == wantIdentity)
		}
		if _, consumed := consumer.consumed[caller.AdmissionID]; !consumed || caller.SubjectID == identity || r.Header.Get(runtimeCallerAuthorityHeader) != "" {
			t.Error("request reached the route without isolated, consumed authority")
		}
		w.WriteHeader(http.StatusNoContent)
	})
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	handler, err := newStandaloneCallerIngress(next, NewNormalCallerBranchClassifier(nil), source, consumer, key)
	if err != nil {
		t.Fatal(err)
	}

	serve := func(path, bearer string, wantStatus int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"claude-opus-4-7"}`))
		r.Header.Set("Authorization", bearer)
		r.Header.Set(runtimeCallerAuthorityHeader, "untrusted")
		w := httptest.NewRecorder()
		before := reads
		handler.ServeHTTP(w, r)
		if w.Code != wantStatus || reads != before+1 {
			t.Errorf("%s status = %d, source reads = %d, want %d, 1 read", path, w.Code, reads-before, wantStatus)
		}
	}
	serve("/responses", "Bearer codex-token", http.StatusNoContent)
	serve("/responses", "bearer codex-token", http.StatusUnauthorized)
	serve("/unclassified", "Bearer codex-token", http.StatusForbidden)
	credentials[1] = NormalCallerCredentialV1{Domain: NormalCallerCodex, Bearer: "renewed-token", SubjectID: "account\x00candidate\x00new-revision"}
	wantIdentity = credentials[1].SubjectID
	wantEpoch = 2
	serve("/responses", "Bearer renewed-token", http.StatusNoContent)
	if len(consumer.consumed) != 2 {
		t.Fatalf("consumed %d admissions, want 2", len(consumer.consumed))
	}
}
