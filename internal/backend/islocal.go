package backend

import "strings"

// IsLocal reports whether be is a folder on a disk of this computer (behind
// wrappers such as the throttle): nothing there is cut short on the way, so a
// read that does not fit its hash is damaged for good. A network path
// (\\server\share, //server/share) is not local. A drive letter mapped to a
// share cannot be told from a disk here and counts as local.
func IsLocal(be Backend) bool {
	for be != nil {
		if l, ok := be.(*Local); ok {
			loc := l.Location()
			return !strings.HasPrefix(loc, `\\`) && !strings.HasPrefix(loc, "//")
		}
		w, ok := be.(interface{ Unwrap() Backend })
		if !ok {
			return false
		}
		be = w.Unwrap()
	}
	return false
}
