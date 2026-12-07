package codex

import (
	"bytes"
	"encoding/gob"
	"path/filepath"
	"testing"
)

func TestRoutingAccountProjectsOnlyConsistentNativeSubject(t *testing.T) {
	for _, tt := range []struct {
		name      string
		idIssuer  string
		accessSub string
		want      string
	}{
		{name: "bound native identity", idIssuer: "https://auth.openai.com", accessSub: "auth0|platform-user", want: "auth0|platform-user"},
		{name: "different access principal", idIssuer: "https://auth.openai.com", accessSub: "auth0|other-user"},
		{name: "unrecognised ID issuer", idIssuer: "https://other.example", accessSub: "auth0|platform-user"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fs := newInventoryFakeFS()
			id := fakeJWT(map[string]any{
				"iss": tt.idIssuer, "sub": "auth0|platform-user", "email": "person@example.test",
				"https://api.openai.com/auth": map[string]any{"chatgpt_user_id": "chatgpt-user", "chatgpt_account_id": "account"},
			})
			access := fakeJWT(map[string]any{"iss": "https://auth.openai.com", "sub": tt.accessSub})
			fs.files[filepath.Join(fs.homeDir, ".codex", "auth.json")] = validAuthJSON(access, "refresh", id, "account")
			inventory := sanitiseCredentialInventory(DiscoverInventory(fs))
			var wire bytes.Buffer
			if err := gob.NewEncoder(&wire).Encode(inventory); err != nil {
				t.Fatal(err)
			}
			var received Inventory
			if err := gob.NewDecoder(&wire).Decode(&received); err != nil {
				t.Fatal(err)
			}
			p := Provider{inventory: staticCredentialInventory{inventory: received}}
			accounts, err := p.RoutingAccounts(t.Context())
			if err != nil || len(accounts) != 1 {
				t.Fatalf("routing accounts = %d, error = %v", len(accounts), err)
			}
			if accounts[0].Subject != tt.want {
				t.Errorf("presentation subject = %q, want %q", accounts[0].Subject, tt.want)
			}
			if len(received.Accounts[0].Candidates) != 1 || received.Accounts[0].Candidates[0].Credential.AccessToken != "" || received.Accounts[0].Candidates[0].Credential.IDToken != "" {
				t.Fatal("inventory RPC retained secret credentials")
			}
		})
	}
}
