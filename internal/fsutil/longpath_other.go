//go:build !windows

package fsutil

// LongPath returns p: only Windows has 8.3 short names.
func LongPath(p string) string { return p }
