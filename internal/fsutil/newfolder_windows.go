//go:build windows

package fsutil

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

// onlyAdmins is full access for the system and administrators, and nothing
// from the folder above.
const onlyAdmins = "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"

// meta opens the folder itself with more rights, by its path, and makes sure
// that it is still this folder.
func (d *Dir) meta(access uint32) (windows.Handle, error) {
	n, err := windows.UTF16PtrFromString(d.path)
	if err != nil {
		return 0, err
	}
	h, err := windows.CreateFile(n, access|windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", d.path, err)
	}
	var fi windows.ByHandleFileInformation
	id, err := rootID(d.root)
	if err == nil {
		err = windows.GetFileInformationByHandle(h, &fi)
	}
	if err == nil && id != (fileID{fi.VolumeSerialNumber, uint64(fi.FileIndexHigh)<<32 | uint64(fi.FileIndexLow)}) {
		err = fmt.Errorf("%s is another folder now", d.path)
	}
	if err != nil {
		_ = windows.CloseHandle(h)
		return 0, err
	}
	return h, nil
}

// justMade tells whether the folder can be the one NewSub made: empty, and of
// an administrator or this process, not a user's own put in its place.
func (d *Dir) justMade() (bool, error) {
	if ok, err := d.empty(); err != nil || !ok {
		return false, err
	}
	h, err := d.meta(0)
	if err != nil {
		return false, err
	}
	defer windows.CloseHandle(h) //nolint:errcheck // read-only handle
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return false, err
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return false, err
	}
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	return trustedOwner(owner) || err == nil && me.User.Sid.Equals(owner), nil
}

// OnlyAdmins tells whether nobody but the system and administrators can open
// the folder.
func (d *Dir) OnlyAdmins() (bool, error) {
	h, err := d.meta(0)
	if err != nil {
		return false, err
	}
	defer windows.CloseHandle(h) //nolint:errcheck // read-only handle
	return onlyTrustedMay(h, ^uint32(0)), nil
}

// SetOnlyAdmins closes the folder for everybody else, also what is in it.
func (d *Dir) SetOnlyAdmins() error {
	sd, err := windows.SecurityDescriptorFromString(onlyAdmins)
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	owner, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return err
	}
	h, err := d.meta(windows.WRITE_DAC | windows.WRITE_OWNER)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h) //nolint:errcheck // nothing is buffered
	return windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, owner, nil, dacl, nil)
}

// maxAccessChecks bounds the files OwnAccess looks at.
const maxAccessChecks = 50000

// OwnAccess tells whether the entry name, or something in it, has access rules
// of its own, not only those of the folder it lies in: file backups do not hold
// them, so a copy beside it would be open to more people. When it cannot be
// told: true.
func (d *Dir) OwnAccess(name string) bool {
	if e, err := d.lstat(name); err == nil && e.kind == entryMissing {
		return false // gone: nothing to compare with
	}
	n := 0
	err := filepath.WalkDir(d.Join(name), func(p string, _ fs.DirEntry, err error) error {
		if n++; err != nil || n > maxAccessChecks || ownRules(p) {
			return errOwnAccess
		}
		return nil
	})
	return err != nil
}

var errOwnAccess = errors.New("access rules of its own")

func ownRules(p string) bool {
	h, err := openMeta(p, windows.FILE_FLAG_OPEN_REPARSE_POINT)
	if err != nil {
		return true
	}
	defer windows.CloseHandle(h) //nolint:errcheck // read-only handle
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return true
	}
	if control, _, err := sd.Control(); err != nil || control&windows.SE_DACL_PROTECTED != 0 {
		return true
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return false // open to everybody
	}
	for i := range uint32(le16((*[8]byte)(unsafe.Pointer(dacl))[4:])) { // #nosec G103 -- the ACL header
		var ace *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(dacl, i, &ace) != nil || ace.Header.AceType == windows.ACCESS_DENIED_ACE_TYPE && ace.Header.AceFlags&windows.INHERITED_ACE == 0 {
			return true
		}
	}
	return false
}

// AsParent: a new folder inherits the access list of the folder it lies in.
func (d *Dir) AsParent(*Dir) error { return nil }
