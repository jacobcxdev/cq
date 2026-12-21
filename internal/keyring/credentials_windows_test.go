package keyring

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/testutil"
	"golang.org/x/sys/windows"
)

func TestWriteCredentialsFileKeepsSiblingACL(t *testing.T) {
	home := testutil.PrivateRoot(t)
	setKeyringTestHome(t, home)
	dir := filepath.Join(home, ".claude")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	testutil.SetMode(t, dir, 0o755)
	sibling := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(sibling, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	permissions := func() string {
		t.Helper()
		sd, err := windows.GetNamedSecurityInfo(sibling, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			t.Fatal(err)
		}
		return sd.String()
	}
	before := permissions()
	if err := WriteCredentialsFile(&ClaudeCredentials{}); err != nil {
		t.Fatal(err)
	}
	if permissions() != before {
		t.Fatal("credential directory repair altered sibling permissions")
	}
	if err := os.Link(sibling, filepath.Join(dir, ".credentials.json.link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, ".credentials.json.link"), filepath.Join(dir, ".credentials.json")); err != nil {
		t.Fatal(err)
	}
	if err := WriteCredentialsFile(&ClaudeCredentials{}); !errors.Is(err, fsutil.ErrUnsafeSecurePath) {
		t.Fatalf("linked destination: got %v, want unsafe path", err)
	}
	if permissions() != before {
		t.Fatal("linked destination altered sibling permissions")
	}
}
