package codexdesktop

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestInventoryChoosesFreshestMatchingSecondary(t *testing.T) {
	c := catalogueTestClient(t)
	now := c.now().Unix()
	cq := catalogueTestDocument("secondary", now+3600)
	catalogueTestWrite(t, filepath.Join(c.Settings.CQAccounts, "secondary.auth.json"), cq)
	catalogueTestWrite(t, filepath.Join(c.Settings.CQAccounts, "system.auth.json"), catalogueTestDocument("system", now+7200))
	source := filepath.Join(filepath.Dir(c.Settings.SystemAuth), "declared")
	home := filepath.Join(source, "managed")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	c.Settings.AccountSource = source
	for _, tc := range []struct {
		name         string
		lifetime     int64
		viewer       string
		wantExternal bool
	}{
		{"newer CodexBar", 7200, "viewer-secondary", true},
		{"newer CQ", 1800, "viewer-secondary", false},
		{"equal expiry keeps CQ", 3600, "viewer-secondary", false},
		{"expired CodexBar", 0, "viewer-secondary", false},
		{"different viewer", 7200, "another-viewer", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			external := catalogueTestDocument("secondary", now+tc.lifetime)
			claims, err := json.Marshal(map[string]any{"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "secondary", "chatgpt_user_id": tc.viewer}, "exp": now + tc.lifetime})
			if err != nil {
				t.Fatal(err)
			}
			external["tokens"].(map[string]any)["access_token"] = "declared." + base64.RawURLEncoding.EncodeToString(claims) + ".signature"
			path := filepath.Join(home, "auth.json")
			catalogueTestWrite(t, path, external)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			row := map[string]any{"managedHomePath": home, "providerAccountID": "secondary", "workspaceAccountID": "secondary", "authFingerprint": fmt.Sprintf("%x", sha256.Sum256(data))}
			catalogueTestWrite(t, filepath.Join(source, "managed-codex-accounts.json"), map[string]any{"version": 3, "accounts": []any{row}})
			got, err := c.Inventory()
			if err != nil || len(got.Accounts) != 2 {
				t.Fatalf("inventory count %d, err %v", len(got.Accounts), err)
			}
			if got.System.Token != got.Accounts[0].Token || got.System.AccountID != "system" {
				t.Fatal("replaced active system account")
			}
			want := cq
			if tc.wantExternal {
				want = external
			}
			if got.Accounts[1].Token != want["tokens"].(map[string]any)["access_token"] {
				t.Fatal("wrong secondary source")
			}
		})
	}
}
