package agent

import (
	"errors"
	"io/fs"
	"os"
	"syscall"

	"github.com/max-zit/backupzit/internal/fsutil"
)

// cleanSources drops the invisible characters of copied paths (a BOM, a
// no-break space: #188) from the sources of a job saved before the console
// cleaned them. A path that exists as written is kept as it is (a folder
// whose name really holds a no-break space).
func cleanSources(sources []string) []string {
	out := make([]string, 0, len(sources))
	for _, s := range sources {
		c := fsutil.CleanSource(s)
		if c != s {
			if _, err := os.Lstat(s); err == nil {
				c = s
			}
		}
		if c != "" {
			out = append(out, c)
		}
	}
	return out
}

// cleanExcludes is cleanSources for exclusions, which are patterns.
func cleanExcludes(excludes []string) []string {
	out := make([]string, 0, len(excludes))
	for _, e := range excludes {
		if c := fsutil.CleanSource(e); c != "" {
			out = append(out, c)
		}
	}
	return out
}

// existingSources splits the sources of a files backup into those that
// exist and those that do not: a folder deleted or renamed, a drive or
// disk that is not connected (#188). The missing ones are left out of the
// backup like a pattern that matched nothing; other errors (no permission
// to look) stay for the archiver to report.
func existingSources(paths []string) (exist, missing []string) {
	for _, p := range paths {
		if _, err := os.Lstat(p); err != nil && sourceMissing(err) {
			missing = append(missing, p)
			continue
		}
		exist = append(exist, p)
	}
	return exist, missing
}

// sourceMissing tells whether an error of Lstat means the path is not there.
func sourceMissing(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || driveMissing(err)
}
