//go:build !windows

package agent

import (
	"fmt"
	"os"
	"strings"
	"syscall"
)

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// privateDir makes sure the update folder is root's own: a real folder
// (not a link), owned by the agent's user, writable by nobody else, so
// that nobody can swap the checked package before it is installed.
func privateDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.IsDir() || !ok || int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("%s is not a folder owned by the agent's user; refusing to install from it", dir)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(dir, 0o700); err != nil { // #nosec G302 -- a folder: 0700 is root only
			return err
		}
	}
	// On macOS an access control entry (inherited from the folder above)
	// can let others in although the mode says 0700.
	return clearACL(dir)
}

// rootOwnedDir tells whether dir is a real folder (not a link) of the
// agent's user that nobody else may write to.
func rootOwnedDir(dir string) bool {
	fi, err := os.Lstat(dir)
	if err != nil {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return fi.IsDir() && ok && int(st.Uid) == os.Geteuid() && fi.Mode().Perm()&0o022 == 0
}

// ownPrivateDir tells whether dir is a real folder (not a link) of the
// agent's user that nobody else may enter (user mode: the runtime and
// state folders the status socket goes in).
func ownPrivateDir(dir string) bool {
	fi, err := os.Lstat(dir)
	if err != nil {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return fi.IsDir() && ok && int(st.Uid) == os.Geteuid() && fi.Mode().Perm()&0o077 == 0
}
