package backend

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// S20: a repository folder the backend creates on Windows gets a protected
// access list (SYSTEM, Administrators, its owner), without what the folder
// above lets every user do; an existing folder open to every user is left
// as it is and reported by OpenToAllUsers.
func TestLocalFolderAccessWindows(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	// The folder above lets Authenticated Users change everything, as D:\ does.
	setSDDL(t, base, "D:(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;OW)(A;OICI;0x1301bf;;;AU)")
	if !openToAllUsers(base) {
		t.Fatal("a folder with Authenticated Users: Modify is not seen as open")
	}

	l, err := OpenLocal(filepath.Join(base, "new", "repo"))
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Save(ctx, "keys/k1", []byte("key")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(base, "new"), l.Location(), filepath.Join(l.Location(), "keys", "k1")} {
		if openToAllUsers(p) {
			t.Errorf("%s is open to every user: %s", p, sddl(t, p))
		}
	}
	if s := sddl(t, filepath.Join(base, "new")); !strings.Contains(s, "D:P") {
		t.Errorf("the new folder's access list is not protected: %s", s)
	}
	if l.OpenToAllUsers() {
		t.Error("OpenToAllUsers on a folder the backend created")
	}

	// An existing folder keeps its access list; it is only reported.
	old := filepath.Join(base, "old")
	if err := os.Mkdir(old, 0o700); err != nil {
		t.Fatal(err)
	}
	lo, _ := OpenLocal(old)
	if err := lo.Save(ctx, "config", []byte("c")); err != nil {
		t.Fatal(err)
	}
	if !lo.OpenToAllUsers() {
		t.Errorf("an existing folder open to every user is not reported: %s", sddl(t, old))
	}
	if firstMissing(old) != "" || firstMissing(filepath.Join(old, "a", "b")) != filepath.Join(old, "a") {
		t.Error("firstMissing")
	}
}

func setSDDL(t *testing.T, p, s string) {
	t.Helper()
	sd, err := windows.SecurityDescriptorFromString(s)
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(p, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
}

func sddl(t *testing.T, p string) string {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(p, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	return sd.String()
}
