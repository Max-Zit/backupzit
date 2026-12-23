package agent

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/max-zit/backupzit/internal/fsutil"
)

// ownConfigExcludes are the exclusion patterns that leave the agent's own
// configuration out of its file backups (X2): agent.json holds
// the agent's secret, with which anyone who restores or downloads it could
// act as this agent and get its jobs' storage keys. The enrollments set
// aside next to it and a pending enrollment (with its token) go too. The
// console refuses to hand these files out of any backup. System backups
// keep them, so a whole-system restore comes back enrolled.
func (a *Agent) ownConfigExcludes() []string {
	cfg := a.ConfigPath
	if cfg == "" {
		cfg = DefaultConfigPath()
	}
	if abs, err := filepath.Abs(cfg); err == nil {
		cfg = abs // the archiver matches absolute paths
	}
	cfg = fsutil.LongPath(cfg) // the sources carry long names too (longPaths)
	return configExcludes(cfg, runtime.GOOS)
}

// isOwnConfig returns a check for the same files under any other path (0.80
// S7): the patterns above know one name of the folder, but /proc/1/root/etc,
// a bind mount, a link or C:\Users\All Users lead to it too. The file's
// folder is compared, not its name, so another agent.json is backed up.
func (a *Agent) isOwnConfig() func(string) bool {
	cfg := a.ConfigPath
	if cfg == "" {
		cfg = DefaultConfigPath()
	}
	dir, dirErr := os.Stat(filepath.Dir(cfg))
	file, fileErr := os.Stat(cfg)
	return func(p string) bool {
		if n := filepath.Base(p); !fsutil.IsAgentConfigName(n) && !strings.EqualFold(n, filepath.Base(cfg)) {
			return false
		}
		if fi, err := os.Stat(filepath.Dir(p)); err == nil && dirErr == nil && os.SameFile(fi, dir) {
			return true
		}
		fi, err := os.Lstat(p) // a hard link or a file bind-mounted elsewhere
		return err == nil && fileErr == nil && os.SameFile(fi, file)
	}
}

// configExcludes builds the patterns for the configuration file cfg on goos.
func configExcludes(cfg, goos string) []string {
	seps := "/"
	if goos == "windows" {
		seps = `\/`
	}
	dirs := []string{cfg[:max(strings.LastIndexAny(cfg, seps), 0)]}
	if goos == "darwin" && strings.HasPrefix(dirs[0], "/") && !strings.HasPrefix(dirs[0], "/System/Volumes/Data/") {
		// The same folder as seen on the data volume, which a job may name.
		dirs = append(dirs, "/System/Volumes/Data"+dirs[0])
	}
	var out []string
	for _, d := range dirs {
		// A pattern: the folder's name must match as written. A character
		// class escapes on every system (on Windows a backslash separates
		// folders and escapes nothing).
		sep := "/"
		if goos == "windows" {
			d, sep = winGlobEscaper.Replace(d), `\`
		} else {
			d = globEscaper.Replace(d)
		}
		out = append(out, d+sep+"agent.json", d+sep+"agent.json.*", d+sep+"pending-enrollment.json")
	}
	return out
}

var (
	winGlobEscaper = strings.NewReplacer(`*`, `[*]`, `?`, `[?]`, `[`, `[[]`)
	globEscaper    = strings.NewReplacer(`\`, `\\`, `*`, `[*]`, `?`, `[?]`, `[`, `[[]`)
)
