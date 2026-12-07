package backend

import (
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// repoFolderSDDL is the access of a repository folder the agent creates on
// Windows (S20): full control for SYSTEM, the Administrators and the
// folder's owner (who ran a command line backup), inherited by everything
// below and not by what the folder above allows. A folder made below D:\
// inherited "Authenticated Users: Modify", so any user of the computer
// could change or delete the backups.
const repoFolderSDDL = "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;OW)"

// protectNewFolder gives dir, a folder this backend just created, the
// access of repoFolderSDDL. A network path keeps the access of its share,
// and a file system without access lists (FAT, exFAT on USB disks) has
// none to set; elsewhere a failure is an error.
func protectNewFolder(dir string) error {
	if strings.HasPrefix(dir, `\\`) {
		return nil
	}
	sd, err := windows.SecurityDescriptorFromString(repoFolderSDDL)
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	const aclOnly = windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION
	// The Administrators own it, also if another user made the folder
	// between the check and its creation (as SYSTEM or an administrator;
	// a command line run by a user keeps that user as the owner).
	if admins, serr := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid); serr == nil {
		if windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, aclOnly|windows.OWNER_SECURITY_INFORMATION, admins, nil, dacl, nil) == nil {
			return nil
		}
	}
	err = windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, aclOnly, nil, nil, dacl, nil)
	if err != nil && !persistentACLs(dir) {
		return nil
	}
	return err
}

// fileDeleteChild is FILE_DELETE_CHILD (delete what a folder holds).
const fileDeleteChild = 0x40

// persistentACLs tells whether the volume of dir keeps access lists.
func persistentACLs(dir string) bool {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return false
	}
	vol := make([]uint16, windows.MAX_PATH+1)
	if windows.GetVolumePathName(p, &vol[0], uint32(len(vol))) != nil {
		return false
	}
	var flags uint32
	if windows.GetVolumeInformation(&vol[0], nil, 0, nil, nil, &flags, nil, 0) != nil {
		return false
	}
	return flags&windows.FILE_PERSISTENT_ACLS != 0
}

// openToAllUsers tells whether the access list of dir lets every user of
// the computer (Everyone, Authenticated Users, Users) write, delete or
// change access in it or in what it holds.
func openToAllUsers(dir string) bool {
	if strings.HasPrefix(dir, `\\`) {
		return false // the share decides
	}
	sd, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return dacl == nil && err == nil // no access list: everybody may do everything
	}
	const write = windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA | fileDeleteChild | windows.DELETE |
		windows.WRITE_DAC | windows.WRITE_OWNER | windows.GENERIC_WRITE | windows.GENERIC_ALL
	everyone := map[string]bool{"S-1-1-0": true, "S-1-5-11": true, "S-1-5-32-545": true}
	for i := range uint32(dacl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(dacl, i, &ace) != nil {
			return false
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || uint32(ace.Mask)&write == 0 {
			continue
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart)) // #nosec G103 -- the SID inside the entry
		if everyone[sid.String()] {
			return true
		}
	}
	return false
}
