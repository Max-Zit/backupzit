package sysbackup

import (
	"fmt"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
)

// A system backup covers the file systems it can create again (localFS). A
// data disk with another one (ZFS, NTFS, …), or one its disk list does not
// show, was left out without a word: the folder it is mounted on was stored
// empty (0.82). leftOutMounts finds them; the run then ends with a warning
// that names them.

// leftOutFS are file systems that hold a computer's own data.
var leftOutFS = map[string]bool{"zfs": true, "btrfs": true, "ntfs": true, "ntfs3": true, "fuseblk": true, "exfat": true, "f2fs": true,
	"jfs": true, "reiserfs": true, "nilfs2": true, "bcachefs": true, "ext2": true, "ext3": true, "ext4": true, "xfs": true, "vfat": true}

// leftOutMounts lists the mount points in mountinfo (the content of
// /proc/self/mountinfo) that hold data and are not among paths, what the
// system backup covers. The job's excludes, removable media and the folders
// of container engines are not listed.
func leftOutMounts(mountinfo string, paths, excludes []string) []string {
	type mount struct{ point, fs, dev, root, source string }
	last := map[string]mount{} // the mount on top of each point
	for _, line := range strings.Split(mountinfo, "\n") {
		pre, post, ok := strings.Cut(line, " - ")
		f, g := strings.Fields(pre), strings.Fields(post)
		if !ok || len(f) < 5 || len(g) < 2 {
			continue
		}
		p := unescape(f[4])
		last[p] = mount{point: p, fs: g[0], dev: f[2], root: f[3], source: g[1]}
	}
	covered := map[string]bool{} // devices whose file system is in the backup
	for _, p := range paths {
		if m, ok := last[p]; ok {
			covered[m.dev] = true
		}
	}
	below := func(p, dir string) bool { return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/") }
	var out []string
	for p, m := range last {
		switch {
		case !leftOutFS[m.fs] || slices.Contains(paths, p) || covered[m.dev]:
			continue
		case m.root != "/" && m.fs != "zfs" && m.fs != "btrfs": // a folder of another mount
			continue
		case strings.HasPrefix(m.source, "/dev/loop"):
			continue
		}
		skip := false
		for _, dir := range []string{"/media", "/run", "/proc", "/sys", "/dev", "/snap", "/var/lib/docker", "/var/lib/containers", "/var/lib/containerd", "/var/lib/kubelet"} {
			skip = skip || below(p, dir)
		}
		for _, e := range excludes {
			e = strings.TrimSpace(e)
			if strings.HasPrefix(e, "/") {
				skip = skip || below(p, path.Clean(strings.TrimSuffix(e, "/*")))
			}
		}
		if !skip {
			out = append(out, fmt.Sprintf("%s (%s)", p, m.fs))
		}
	}
	slices.Sort(out)
	return out
}

// leftOutProblem is the warning for a run ("" when nothing is left out).
func leftOutProblem(paths, excludes []string) string {
	b, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return ""
	}
	return leftOutText(leftOutMounts(string(b), paths, excludes))
}

func leftOutText(l []string) string {
	if len(l) == 0 {
		return ""
	}
	const show = 5
	more := ""
	if len(l) > show {
		more = fmt.Sprintf(" and %d more", len(l)-show)
		l = l[:show]
	}
	return "not in this backup: " + strings.Join(l, ", ") + more + ". A system backup does not cover these file systems: back up their folders with a files job, or exclude them in this job to end this warning"
}

// unescape decodes the octal escapes of mountinfo (\040 for a space).
func unescape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
