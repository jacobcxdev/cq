package proxy

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/auth"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
)

func TestReadCodexLiveAcceptanceCredentialIsAccessOnly(t *testing.T) {
	path := writeCodexLiveAcceptanceTestAuth(t, time.Now().Add(30*time.Minute).Unix())

	credential, err := readCodexLiveAcceptanceCredential(path)
	if err != nil {
		t.Fatal(err)
	}
	if credential.material.AccessToken == "" || credential.material.IDToken == "" {
		t.Fatal("live acceptance credential lost required access material")
	}
	if credential.material.RefreshToken != "" {
		t.Fatal("live acceptance credential retained refresh authority")
	}
}

func TestReadCodexLiveAcceptanceCredentialRequiresKnownLifetime(t *testing.T) {
	for _, expiresAt := range []int64{0, time.Now().Add(time.Minute).Unix()} {
		path := writeCodexLiveAcceptanceTestAuth(t, expiresAt)
		if _, err := readCodexLiveAcceptanceCredential(path); err == nil {
			t.Fatalf("credential with expiry %d was accepted", expiresAt)
		}
	}
}

func writeCodexLiveAcceptanceTestAuth(t *testing.T, expiresAt int64) string {
	t.Helper()
	idToken := codexLiveAcceptanceTestJWT(t, map[string]any{
		"email": "validation@example.test",
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "validation-account",
			"chatgpt_user_id":    "validation-user",
			"chatgpt_plan_type":  "plus",
		},
	})
	accessClaims := map[string]any{}
	if expiresAt != 0 {
		accessClaims["exp"] = expiresAt
	}
	accessToken := codexLiveAcceptanceTestJWT(t, accessClaims)
	document := map[string]any{
		"auth_mode": "chatgpt",
		"tokens": map[string]any{
			"access_token":  accessToken,
			"refresh_token": "must-not-leave-source",
			"id_token":      idToken,
			"account_id":    "validation-account",
		},
	}
	body, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func codexLiveAcceptanceTestJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return "e30." + base64.RawURLEncoding.EncodeToString(payload) + ".signature"
}

const codexLiveAcceptanceMinimumCredentialLifetime = 15 * time.Minute

type codexLiveAcceptanceCredential struct {
	identity     codex.AccountIdentity
	material     codex.CredentialMaterial
	localToken   string
	sourceDigest [sha256.Size]byte
	sourceInfo   os.FileInfo
}

func readCodexLiveAcceptanceCredential(path string) (codexLiveAcceptanceCredential, error) {
	var result codexLiveAcceptanceCredential
	if !filepath.IsAbs(path) {
		return result, errors.New("live Codex auth file must be absolute")
	}
	before, err := os.Lstat(path)
	if err != nil || before.Mode()&os.ModeSymlink != 0 || !before.Mode().IsRegular() {
		return result, errors.New("live Codex auth file is unavailable")
	}
	file, err := os.Open(path)
	if err != nil {
		return result, errors.New("open live Codex auth file")
	}
	body, readErr := io.ReadAll(io.LimitReader(file, (1<<20)+1))
	closeErr := file.Close()
	if readErr != nil || closeErr != nil || len(body) == 0 || len(body) > 1<<20 {
		return result, errors.New("read live Codex auth file")
	}
	defer clearBytes(body)
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(before, after) {
		return result, errors.New("live Codex auth file changed during read")
	}
	var document struct {
		Tokens struct {
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
			IDToken      string `json:"id_token"`
			AccountID    string `json:"account_id"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal(body, &document); err != nil {
		return result, errors.New("decode live Codex auth file")
	}
	claims := auth.DecodeCodexClaims(document.Tokens.IDToken)
	accessClaims := auth.DecodeCodexClaims(document.Tokens.AccessToken)
	if document.Tokens.AccessToken == "" || document.Tokens.IDToken == "" || claims.AccountID == "" || claims.UserID == "" ||
		(document.Tokens.AccountID != "" && document.Tokens.AccountID != claims.AccountID) ||
		accessClaims.ExpiresAt == 0 || time.Unix(accessClaims.ExpiresAt, 0).Before(time.Now().Add(codexLiveAcceptanceMinimumCredentialLifetime)) {
		return result, errors.New("live Codex auth credential is incomplete or expired")
	}
	localToken, err := newCodexInstalledHTTPValidationToken()
	if err != nil {
		return result, err
	}
	result.identity = codex.AccountIdentity{
		AccountID: claims.AccountID,
		UserID:    claims.UserID,
		Email:     claims.Email,
		PlanType:  claims.PlanType,
		RecordKey: claims.RecordKey(),
	}
	result.material = codex.CredentialMaterial{
		AccessToken: document.Tokens.AccessToken,
		IDToken:     document.Tokens.IDToken,
		AccountID:   claims.AccountID,
	}
	result.localToken = localToken
	result.sourceDigest = sha256.Sum256(body)
	result.sourceInfo = after
	return result, nil
}
