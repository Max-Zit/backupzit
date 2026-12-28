package fsutil

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Sources found with {users} or a wildcard lead through folders of ordinary
// users. One of them could put a link to another person's folder in the way
// (C:\Users\eve\Documents -> C:\Users\boss\Documents): the agent, which may
// read everything, would back those files up as eve's, and a restore would
// give them to eve (0.84). So a link on the way counts only when it leads
// where the people who could have set it may write themselves, or when none
// but administrators could.

// errLinkElsewhere is a source that is left out for it.
type errLinkElsewhere struct{ link, target string }

func (e errLinkElsewhere) Error() string {
	return fmt.Sprintf("not backed up: %s is a link to %s, set by a user who has no rights of their own there", e.link, e.target)
}

// CheckSourceLinks checks the links above the source p. read is where p is
// read from: p itself, or its place in a snapshot, where nobody can change a
// link any more after the check. The source itself may be a link: it is
// stored as one, not followed.
func CheckSourceLinks(p, read string) error {
	p, read = filepath.Clean(p), filepath.Clean(read)
	vol := volumeRoot(p)
	rest := strings.TrimPrefix(p, vol)
	base, ok := strings.CutSuffix(read, rest)
	if !ok || base == "" {
		base = vol
	}
	parts := strings.Split(rest, string(filepath.Separator))
	return checkLinks(base, vol, parts[:len(parts)-1], 0)
}

// checkLinks walks parts below base; shown is the folder the user knows.
func checkLinks(base, shown string, parts []string, depth int) error {
	if depth > maxLinks {
		return fmt.Errorf("%s: too many links", shown)
	}
	for _, c := range parts {
		if c == "" {
			continue
		}
		dir := base
		base, shown = joinRaw(base, c), filepath.Join(shown, c)
		fi, err := os.Lstat(base)
		if err != nil {
			return err
		}
		if fi.Mode()&(fs.ModeSymlink|fs.ModeIrregular) == 0 {
			continue
		}
		target, link, err := sourceLinkTarget(base)
		if err != nil {
			return err
		}
		if !link {
			continue // a cloud file placeholder and the like
		}
		if mountedVolume(target) {
			continue // only an administrator can mount a volume in a folder
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(dir, target)
		}
		ok, err := ownLink(base, fi, target)
		if err != nil {
			return err
		}
		if !ok {
			return errLinkElsewhere{shown, target}
		}
		// The way to the target can hold links as well.
		if v := volumeRoot(target); filepath.VolumeName(target) == "" || !strings.HasPrefix(target, `\\`) {
			if err := checkLinks(v, v, strings.Split(strings.TrimPrefix(target, v), string(filepath.Separator)), depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

// joinRaw joins without cleaning: the path of a snapshot is no ordinary one.
func joinRaw(dir, name string) string {
	return strings.TrimSuffix(dir, string(filepath.Separator)) + string(filepath.Separator) + name
}
