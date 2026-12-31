package pve

import "syscall"

// diskSpace returns the free and the total space of the file system of dir.
var diskSpace = func(dir string) (free, total uint64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, 0, err
	}
	bs := uint64(st.Bsize) // #nosec G115 -- block sizes are positive
	return st.Bavail * bs, st.Blocks * bs, nil
}
