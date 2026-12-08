package server

import (
	"context"
	"errors"
	"net/http"
	"path"
	"strings"

	"github.com/max-zit/backupzit/internal/fsutil"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/vmfs"
)

// The console's own configuration on its host: server.env holds the
// password of its database (BACKUPZIT_DB). A file or VM backup of the
// console host holds it; only administrators download or restore it, like
// the console's settings themselves. Restore operators and the other roles
// get the rest of the folder without it.
var consoleConfigComps = []string{"etc", "backupzit", "server.env"}

var errConsoleConfig = errors.New("the configuration of the console (/etc/backupzit/server.env, with its database password) is downloaded or restored only by an administrator; untick it")

var errConsoleConfigFolder = errors.New("this restore would include the configuration of the console (/etc/backupzit/server.env, with its database password), which only an administrator restores; tick the files and folders without it")

// mayGetConsoleConfig tells whether the user of the request may download
// or restore the console's configuration: administrators (who may change
// the console's settings) only.
func mayGetConsoleConfig(r *http.Request) bool {
	return currentUser(r).Can(string(PermSettings))
}

// cleanComps resolves "." and ".." in path components.
func cleanComps(comps []string) []string {
	c := path.Clean("/" + strings.Join(comps, "/"))
	if c == "/" {
		return nil
	}
	return strings.Split(c[1:], "/")
}

// isConsoleConfigPath tells whether comps, a path in a backup split into
// its components, is the console's configuration. Case is ignored, like
// the agent's configuration (X2).
func isConsoleConfigPath(comps []string) bool {
	comps = cleanComps(comps)
	if len(comps) != len(consoleConfigComps) {
		return false
	}
	for i, c := range consoleConfigComps {
		if !strings.EqualFold(comps[i], c) {
			return false
		}
	}
	return true
}

// isConsoleConfigVolumePath is isConsoleConfigPath for a path inside the
// file system of a VM disk ("/etc/backupzit/server.env").
func isConsoleConfigVolumePath(p string) bool {
	return isConsoleConfigPath(strings.Split(strings.ReplaceAll(p, `\`, "/"), "/"))
}

// holdsConsoleConfig tells whether comps is a folder above the console's
// configuration (or the whole backup, for none), so that restoring it
// would restore the configuration too.
func holdsConsoleConfig(comps []string) bool {
	comps = cleanComps(comps)
	if len(comps) >= len(consoleConfigComps) {
		return false
	}
	for i, c := range comps {
		if !strings.EqualFold(c, consoleConfigComps[i]) {
			return false
		}
	}
	return true
}

// sourcesMayHoldConsoleConfig tells whether the sources of a backup may
// have taken in the console's configuration: a source above it or the
// file itself, a wildcard path that may reach it, or no sources known.
// {users} paths are the profile folders, never /etc.
func sourcesMayHoldConsoleConfig(sources []string) bool {
	if len(sources) == 0 {
		return true
	}
	for _, src := range sources {
		if fsutil.IsPattern(src) {
			if i := strings.IndexAny(src, "*?"); i >= 0 {
				src = src[:i] // the part before the first wildcard
				if j := strings.LastIndexAny(src, `/\`); j >= 0 {
					src = src[:j]
				} else {
					src = ""
				}
			} else {
				continue // {users}: the profiles, never /etc
			}
		}
		comps, err := fsutil.ParseSnapshotPath(src)
		if err != nil {
			return true
		}
		if isConsoleConfigPath(comps) || holdsConsoleConfig(comps) {
			return true
		}
	}
	return false
}

// checkConsoleConfigRestore refuses a file restore of run by a user who
// is no administrator when it would restore the console's configuration:
// ticked itself, or inside a ticked folder (none = the whole backup) that
// holds it. Whether the backup holds it is read from the backup when the
// console can read it, else told by the backup's sources.
func (s *Server) checkConsoleConfigRestore(r *http.Request, run Run, includes []string) error {
	if mayGetConsoleConfig(r) {
		return nil
	}
	above := len(includes) == 0
	for _, p := range includes {
		comps, err := fsutil.ParseSnapshotPath(p)
		if err != nil {
			continue
		}
		if isConsoleConfigPath(comps) {
			return errConsoleConfig
		}
		above = above || holdsConsoleConfig(comps)
	}
	if !above {
		return nil
	}
	ctx := context.WithoutCancel(r.Context())
	repoR, sn, err := s.fileSnapshot(ctx, run)
	if err != nil {
		if sourcesMayHoldConsoleConfig(run.Paths) {
			return errConsoleConfigFolder
		}
		return nil
	}
	if consoleConfigInSnapshot(ctx, repoR, sn.Tree) {
		return errConsoleConfigFolder
	}
	return nil
}

// vmConsoleConfigRestore refuses a file restore of sel from the file
// system f of a guest disk by a user who is no administrator when it would
// restore the console's configuration: sel is it (or a link to it), or a
// folder above it (by its name or where it really is) while the guest holds
// it.
func vmConsoleConfigRestore(r *http.Request, f vmfs.FS, sel string) error {
	if mayGetConsoleConfig(r) {
		return nil
	}
	if vmfs.NewPathCheck(f, sel, isConsoleConfigVolumePath).Selected() {
		return errConsoleConfig
	}
	above := holdsConsoleConfig(strings.Split(vmfs.Clean(sel), "/"))
	if rp, err := vmfs.RealPath(f, sel); err == nil {
		above = above || holdsConsoleConfig(strings.Split(rp, "/"))
	}
	if !above {
		return nil
	}
	if _, err := f.Stat("/" + strings.Join(consoleConfigComps, "/")); err == nil {
		return errConsoleConfigFolder
	}
	return nil
}

// consoleConfigInSnapshot tells whether a snapshot holds the console's
// configuration, by the names as they are stored (case ignored).
func consoleConfigInSnapshot(ctx context.Context, r *repo.Repository, root repo.ID) bool {
	id := root
	for i, want := range consoleConfigComps {
		t, err := r.LoadTree(ctx, id)
		if err != nil {
			return true // cannot tell: refuse rather than hand it out
		}
		var found *repo.Node
		for j := range t.Nodes {
			if strings.EqualFold(t.Nodes[j].Name, want) {
				found = &t.Nodes[j]
				break
			}
		}
		if found == nil {
			return false
		}
		if i == len(consoleConfigComps)-1 {
			return true
		}
		if found.Type != repo.NodeDir || found.Subtree == nil {
			return false
		}
		id = *found.Subtree
	}
	return false
}
