//go:build windows

package fsutil

import (
	"io/fs"
	"os"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

func openMeta(p string, flags uint32) (windows.Handle, error) {
	n, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return 0, err
	}
	h, err := windows.CreateFile(n, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|flags, 0)
	if err != nil {
		return 0, &os.PathError{Op: "open", Path: p, Err: err}
	}
	return h, nil
}

// sourceLinkTarget reads where a junction or symbolic link leads; link is false for
// other reparse points.
func sourceLinkTarget(p string) (target string, link bool, err error) {
	h, err := openMeta(p, windows.FILE_FLAG_OPEN_REPARSE_POINT)
	if err != nil {
		return "", false, err
	}
	defer windows.CloseHandle(h)                                                                                                                           //nolint:errcheck // read-only handle
	var ti struct{ attrs, tag uint32 }                                                                                                                     // FILE_ATTRIBUTE_TAG_INFO
	if err := windows.GetFileInformationByHandleEx(h, windows.FileAttributeTagInfo, (*byte)(unsafe.Pointer(&ti)), uint32(unsafe.Sizeof(ti))); err != nil { // #nosec G103 -- structure the API fills
		return "", false, err
	}
	if ti.tag != windows.IO_REPARSE_TAG_MOUNT_POINT && ti.tag != windows.IO_REPARSE_TAG_SYMLINK {
		return "", false, nil
	}
	target, err = reparseTarget(h)
	return target, true, err
}

func mountedVolume(target string) bool {
	return strings.HasPrefix(strings.ToLower(target), `\\?\volume{`)
}

// retargetRights let somebody point an existing link elsewhere.
const retargetRights = windows.WRITE_DAC | windows.WRITE_OWNER | windows.GENERIC_WRITE | windows.GENERIC_ALL | fileWriteData | fileWriteAttribute

// ownLink tells whether the link at p may be followed to target: everybody who
// owns the link or may point it elsewhere, apart from the system and
// administrators, owns the target or was given write access to it by name.
// (That somebody may read the target is not enough: everybody may read C:\,
// with folders below it that not everybody may read.)
func ownLink(p string, _ fs.FileInfo, target string) (bool, error) {
	h, err := openMeta(p, windows.FILE_FLAG_OPEN_REPARSE_POINT)
	if err != nil {
		return false, err
	}
	who, all, err := othersWhoMay(h, retargetRights)
	_ = windows.CloseHandle(h)
	if err != nil || all {
		return false, err
	}
	if len(who) == 0 {
		return true, nil
	}
	th, err := openMeta(target, 0)
	if err != nil {
		return false, err
	}
	defer windows.CloseHandle(th) //nolint:errcheck // read-only handle
	may, all, err := othersWhoMay(th, windows.GENERIC_WRITE|windows.GENERIC_ALL|fileWriteData)
	if err != nil || all {
		return all, err
	}
	for sid := range who {
		if !may[sid] {
			return false, nil
		}
	}
	return true, nil
}

// othersWhoMay lists who, besides the system and administrators, owns h or has
// one of rights on it; all: it has no access list, everybody may.
func othersWhoMay(h windows.Handle, rights uint32) (who map[string]bool, all bool, err error) {
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return nil, false, err
	}
	who = map[string]bool{}
	add := func(sid *windows.SID) {
		if !trustedOwner(sid) && !serviceSID(sid) && sid.String() != ownerRights {
			who[sid.String()] = true
		}
	}
	if owner, _, err := sd.Owner(); err != nil {
		return nil, false, err
	} else if owner != nil {
		add(owner)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return nil, false, err
	}
	if dacl == nil {
		return who, true, nil
	}
	count := le16((*[8]byte)(unsafe.Pointer(dacl))[4:]) // #nosec G103 -- the ACL header
	for i := range uint32(count) {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return nil, false, err
		}
		if ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || uint32(ace.Mask)&rights == 0 {
			continue
		}
		add((*windows.SID)(unsafe.Pointer(&ace.SidStart))) // #nosec G103 -- the SID inside the entry
	}
	return who, false, nil
}
