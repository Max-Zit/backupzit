package restorer

import "golang.org/x/sys/unix"

// compressingFS reports whether p is on a file system that usually
// compresses (ZFS, btrfs, bcachefs): the files may take far less than
// their size, so the space check would stop restores that fit.
func compressingFS(p string) bool {
	var st unix.Statfs_t
	if unix.Statfs(p, &st) != nil {
		return false
	}
	switch uint32(st.Type) { // #nosec G115 -- file system magic numbers fit
	case 0x2fc12fc1, 0x9123683e, 0xca451a4e: // ZFS, btrfs, bcachefs
		return true
	}
	return false
}
