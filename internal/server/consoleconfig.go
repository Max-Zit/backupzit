package server

import (
	"context"
	"errors"
	"net/http"
	"path"
	"strings"

	"github.com/max-zit/backupzit/internal/fsutil"
	"github.com/max-zit/backupzit/internal/imaging"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/vmfs"
)

// The console's own secrets on its host: server.env holds the password of
// its database (BACKUPZIT_DB); its data folder the secrets key that
// decrypts the stored credentials, the keys of its certificates and of
// its ACME account, the embedded database (pgdata) and the initial admin
// password (0.75 review S2). A file or VM backup of the console host
// holds them; only administrators download or restore them, like the
// console's settings themselves. Restore operators and the other roles
// get the rest of the folders without them. This is defence in depth: a
// whole-VM restore of the console host brings everything back.
//
// Each entry is a path in lower case; a component may be a pattern
// (path.Match). An entry matches the path itself and, for a folder,
// everything below it.
var consoleSecretPaths = [][]string{
	{"etc", "backupzit", "server.env"},
	{"var", "lib", "backupzit", SecretKeyFile},
	{"var", "lib", "backupzit", "key.pem"},
	{"var", "lib", "backupzit", "web", "*.pem"},
	{"var", "lib", "backupzit", "web", "acme-account.key"},
	{"var", "lib", "backupzit", "pgdata"},
	{"var", "lib", "backupzit", "initial-admin-password.txt"},
}

// consoleSecretPatterns are consoleSecretPaths, also inside the file
// volumes of a container backup (lxc/<ID>/<volume>/...): a container may
// run the console.
var consoleSecretPatterns = func() [][]string {
	out := append([][]string(nil), consoleSecretPaths...)
	for _, p := range consoleSecretPaths {
		out = append(out, append([]string{"lxc", "*", "*"}, p...))
	}
	return out
}()

var errConsoleConfig = errors.New("the console's own secrets (/etc/backupzit/server.env, and in /var/lib/backupzit the secrets key, the certificate and ACME keys, the database folder pgdata and the initial admin password) are downloaded or restored only by an administrator; untick them")

var errConsoleConfigFolder = errors.New("this restore would include the console's own secrets (/etc/backupzit/server.env, and in /var/lib/backupzit the secrets key, the certificate and ACME keys, the database folder pgdata and the initial admin password), which only an administrator restores; tick the files and folders without them")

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

// compMatches tells whether the path component comp matches the pattern
// component want (lower case). Case is ignored, like the agent's
// configuration (X2).
func compMatches(want, comp string) bool {
	ok, err := path.Match(want, strings.ToLower(comp))
	return err == nil && ok
}

// prefixMatches tells whether comps starts with the components of want.
func prefixMatches(want, comps []string) bool {
	if len(comps) < len(want) {
		return false
	}
	for i, w := range want {
		if !compMatches(w, comps[i]) {
			return false
		}
	}
	return true
}

// isConsoleConfigPath tells whether comps, a path in a backup split into
// its components, is one of the console's secrets or inside one of its
// secret folders.
func isConsoleConfigPath(comps []string) bool {
	comps = cleanComps(comps)
	for _, want := range consoleSecretPatterns {
		if prefixMatches(want, comps) {
			return true
		}
	}
	return false
}

// isConsoleConfigVolumePath is isConsoleConfigPath for a path inside the
// file system of a VM disk ("/etc/backupzit/server.env").
func isConsoleConfigVolumePath(p string) bool {
	return isConsoleConfigPath(strings.Split(strings.ReplaceAll(p, `\`, "/"), "/"))
}

// holdsConsoleConfig tells whether comps is a folder above one of the
// console's secrets (or the whole backup, for none), so that restoring it
// would restore them too.
func holdsConsoleConfig(comps []string) bool {
	comps = cleanComps(comps)
	for _, want := range consoleSecretPatterns {
		if len(comps) < len(want) && prefixMatches(want[:len(comps)], comps) {
			return true
		}
	}
	return false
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

// statPath is where a secret path is looked for in a file system: up to
// its first pattern component (the folder that holds the matching files).
func statPath(want []string) string {
	for i, w := range want {
		if strings.ContainsAny(w, "*?[") {
			return "/" + strings.Join(want[:i], "/")
		}
	}
	return "/" + strings.Join(want, "/")
}

// vmConsoleConfigRestore refuses a file restore of sel from the file
// system f of a guest disk by a user who is no administrator when it would
// restore the console's secrets: sel is one (or a link to one), or a
// folder above one (by its name or where it really is) while the guest
// holds it.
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
	for _, want := range consoleSecretPaths {
		if _, err := f.Stat(statPath(want)); err == nil {
			return errConsoleConfigFolder
		}
	}
	return nil
}

// imageConsoleConfigRestore refuses a restore or download of paths from a
// partition of a disk image by a user who is no administrator when it
// would hand out the console's secrets, like the file browser: one is
// ticked, or a folder above one while the volume holds it (holds; asked
// only then).
func imageConsoleConfigRestore(r *http.Request, paths []string, holds func() bool) error {
	if mayGetConsoleConfig(r) {
		return nil
	}
	above := false
	for _, p := range paths {
		if isConsoleConfigVolumePath(p) {
			return errConsoleConfig
		}
		above = above || holdsConsoleConfig(strings.Split(strings.ReplaceAll(p, `\`, "/"), "/"))
	}
	if above && holds() {
		return errConsoleConfigFolder
	}
	return nil
}

// volumeStatter looks up a path in a volume (imaging.Volume).
type volumeStatter interface {
	Stat(p string) (imaging.Entry, error)
}

// volumeHoldsConsoleConfig tells whether the volume of a disk image holds
// one of the console's secrets (or the folder of the certificate keys);
// nil (the console cannot read it) counts as holding them.
func volumeHoldsConsoleConfig(v volumeStatter) bool {
	if v == nil {
		return true
	}
	for _, want := range consoleSecretPaths {
		if _, err := v.Stat(strings.ReplaceAll(statPath(want), "/", `\`)); err == nil {
			return true
		}
	}
	return false
}

// consoleConfigInSnapshot tells whether a snapshot holds one of the
// console's secrets, also in a container's volume, by the names as they
// are stored (case ignored).
func consoleConfigInSnapshot(ctx context.Context, r *repo.Repository, root repo.ID) bool {
	for _, want := range consoleSecretPatterns {
		if treeHolds(ctx, r, root, want) {
			return true
		}
	}
	return false
}

// treeHolds tells whether the tree id holds a path matching want. A tree
// that cannot be read counts as holding it: refuse rather than hand it
// out.
func treeHolds(ctx context.Context, r *repo.Repository, id repo.ID, want []string) bool {
	t, err := r.LoadTree(ctx, id)
	if err != nil {
		return true
	}
	for j := range t.Nodes {
		n := &t.Nodes[j]
		if !compMatches(want[0], n.Name) {
			continue
		}
		if len(want) == 1 {
			return true
		}
		if n.Type == repo.NodeDir && n.Subtree != nil && treeHolds(ctx, r, *n.Subtree, want[1:]) {
			return true
		}
	}
	return false
}
