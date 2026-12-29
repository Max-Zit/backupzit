package recovery

import "strings"

// mediumDrives returns the drives that belong to the medium Windows PE was
// started from and must not become a restore target. boot is the drive
// Windows PE names as its source ("" when it does not know it), roots are
// all drives, hasFiles tells whether a drive holds a recovery medium's
// files and fixed whether it is a built-in disk.
//
// The files alone prove nothing on a built-in disk: every user of a Windows
// may create folders in C:\, and a planted file would keep the very disk to
// be restored from being chosen. They count there only while Windows PE
// cannot say what it was started from (a USB disk that reports itself as
// built in) and no stick or CD holds them. A network start (network) has no
// medium.
func mediumDrives(boot string, network bool, roots []string, hasFiles, fixed func(root string) bool) []string {
	var out []string
	seen := map[string]bool{}
	add := func(root string) {
		if root = driveRoot(root); root != "" && !seen[root] {
			seen[root] = true
			out = append(out, root)
		}
	}
	add(boot)
	for _, builtIn := range []bool{false, true} {
		if builtIn && (network || len(out) > 0) {
			break
		}
		for _, root := range roots {
			if fixed(root) == builtIn && hasFiles(root) {
				add(root)
			}
		}
	}
	return out
}

// driveRoot returns the root of the drive p is on ("C:\"), or "" when p
// does not start with a drive letter.
func driveRoot(p string) string {
	if len(p) < 2 || p[1] != ':' {
		return ""
	}
	c := strings.ToUpper(p[:1])
	if c < "A" || c > "Z" {
		return ""
	}
	return c + `:\`
}
