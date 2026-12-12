//go:build linux

package tape

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// noFollow keeps the files of the tape folder from being opened through a
// symbolic link.
const noFollow = syscall.O_NOFOLLOW

// CheckMirrorRoot refuses a tape folder that someone other than root could
// redirect (review L4): when the agent runs as root, the folder and every
// existing folder above it must be real folders (no symbolic links) owned
// by root and not writable by group or others. A folder that does not exist
// yet is made by the agent (0700).
func CheckMirrorRoot(root string) error {
	if os.Geteuid() != 0 {
		return nil // not the agent service: it cannot be made to write as root
	}
	return checkMirrorPath(root, 0)
}

func checkMirrorPath(root string, owner uint32) error {
	if root == "" {
		root = DefaultMirrorDir
	}
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return fmt.Errorf("the tape folder %s is not an absolute, clean path", root)
	}
	p := "/"
	parts := strings.Split(strings.TrimPrefix(root, "/"), "/")
	for i := -1; i < len(parts); i++ {
		if i >= 0 {
			p = filepath.Join(p, parts[i])
		}
		fi, err := os.Lstat(p)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("tape folder: %w", err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("the tape folder %s goes through the symbolic link %s: use the real path", root, p)
		}
		if !fi.IsDir() {
			return fmt.Errorf("the tape folder %s: %s is not a folder", root, p)
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("the tape folder %s: owner of %s not known", root, p)
		}
		if st.Uid != owner {
			return fmt.Errorf("the tape folder %s: %s is not owned by root", root, p)
		}
		if fi.Mode().Perm()&0o022 != 0 {
			return fmt.Errorf("the tape folder %s: %s is writable by other users", root, p)
		}
	}
	return nil
}
