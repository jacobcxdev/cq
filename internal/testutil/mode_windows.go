package testutil

import (
	"fmt"
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

// SetMode models a private path, or one exposed to other users, with a
// protected DACL. Directories pass the same permissions on to children.
func SetMode(t testing.TB, path string, mode os.FileMode) {
	t.Helper()
	setMode(t, path, mode, true)
}

// SetPrivateDir applies CQ's strict non-inheritable directory ACL.
func SetPrivateDir(t testing.TB, path string) {
	t.Helper()
	setMode(t, path, 0o700, false)
}

func setMode(t testing.TB, path string, mode os.FileMode, inheritable bool) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("cannot set fixture permissions through symlink %q", path)
	}
	inherit := ""
	if inheritable && info.IsDir() {
		inherit = "OICI"
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sid := user.User.Sid.String()
	sddl := fmt.Sprintf("O:%sD:P(A;%s;FA;;;%s)(A;%s;FA;;;SY)(A;%s;FA;;;BA)", sid, inherit, sid, inherit, inherit)
	if mode&0o077 != 0 {
		rights := ""
		if mode&0o044 != 0 {
			rights += "FR"
		}
		if mode&0o022 != 0 {
			rights += "FW"
		}
		if mode&0o011 != 0 {
			rights += "FX"
		}
		sddl += fmt.Sprintf("(A;%s;%s;;;WD)", inherit, rights)
	}
	security, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		t.Fatal(err)
	}
	owner, _, err := security.Owner()
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := security.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, owner, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
}
