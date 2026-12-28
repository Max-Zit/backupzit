//go:build !windows

package fsutil

import (
	"fmt"
	"os"
	"syscall"
)

// owned returns the mode of the folder and whether root or the agent's own
// user owns it.
func (d *Dir) owned() (os.FileMode, bool, error) {
	fi, err := d.root.Stat(".")
	if err != nil {
		return 0, false, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return fi.Mode(), ok && (st.Uid == 0 || int(st.Uid) == os.Geteuid()), nil
}

// justMade tells whether the folder can be the one NewSub made.
func (d *Dir) justMade() (bool, error) {
	if ok, err := d.empty(); err != nil || !ok {
		return false, err
	}
	fi, err := d.root.Stat(".")
	if err != nil {
		return false, err
	}
	mode, own, err := d.owned()
	if err != nil {
		return false, err
	}
	private := mode.Perm()&0o077 == 0
	// NFS gives what root makes to nobody.
	if st, ok := fi.Sys().(*syscall.Stat_t); private && (own || ok && st.Uid == 65534) {
		return true, nil
	}
	if private {
		return false, nil
	}
	// SMB, FAT and NTFS mounts show the same rights for everything, whatever a
	// folder is made with. Where a change of the mode has an effect, the
	// folder was not made by NewSub.
	_ = d.root.Chmod(".", 0o700)
	after, _, err := d.owned()
	if err != nil || after.Perm() == mode.Perm() {
		return err == nil, err
	}
	_ = d.root.Chmod(".", mode.Perm())
	return false, nil
}

// OnlyAdmins tells whether nobody but root (or the agent's own user) can open
// the folder.
func (d *Dir) OnlyAdmins() (bool, error) {
	mode, own, err := d.owned()
	return own && mode.Perm()&0o077 == 0, err
}

// SetOnlyAdmins closes the folder for everybody else.
func (d *Dir) SetOnlyAdmins() error { return d.root.Chmod(".", 0o700) }

// OwnAccess tells whether the entry name has access rules that a new folder
// would not have. File backups of Unix keep the permissions, so no.
func (d *Dir) OwnAccess(string) bool { return false }

// AsParent gives the folder d the owner and permissions of the folder parent:
// what is restored into it is open to nobody else than the folder it lies in.
func (d *Dir) AsParent(parent *Dir) error {
	fi, err := parent.root.Stat(".")
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%s: no owner", parent.path)
	}
	if os.Geteuid() == 0 {
		if err := d.root.Chown(".", int(st.Uid), int(st.Gid)); err != nil {
			return err
		}
	}
	// The sticky bit keeps users from replacing each other's files.
	mode := fi.Mode() & (os.ModePerm | os.ModeSticky | os.ModeSetgid)
	// With an access control list the group bits are its mask, not the rights
	// of the group: the list is copied, or the group gets nothing.
	list, err := accessList(parent)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		return d.root.Chmod(".", mode)
	}
	if err := d.root.Chmod(".", mode&^0o070); err != nil {
		return err
	}
	return setAccessList(d, list)
}
