//go:build !windows && !linux

package fsutil

// accessList: on macOS a new folder inherits what its parent's list hands on,
// and the group bits are the group's own.
func accessList(*Dir) ([]byte, error) { return nil, nil }

func setAccessList(*Dir, []byte) error { return nil }
