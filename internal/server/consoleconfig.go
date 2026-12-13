package server

import (
	"context"
	"errors"
	"net/http"
	"path"
	"strings"

	"github.com/max-zit/backupzit/internal/api"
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
// The appliance and packaged installs keep the console's database in the
// system PostgreSQL (/var/lib/postgresql on Debian/Ubuntu, /var/lib/pgsql
// on AlmaLinux/Rocky): its folder is admin-only on every host, not only
// where the backup also holds server.env. The per-path checks have no view
// of the rest of the backup (an image volume, a guest disk), and a job that
// leaves out /etc/backupzit would let the database through; restoring a
// PostgreSQL data folder file by file is an administrator's task anyway.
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
	{"var", "lib", "postgresql"},
	{"var", "lib", "pgsql"},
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

var errConsoleConfig = errors.New("the console's own secrets (/etc/backupzit/server.env, and in /var/lib/backupzit the secrets key, the certificate and ACME keys, the database folder pgdata and the initial admin password, plus the system database folder /var/lib/postgresql or /var/lib/pgsql) are downloaded or restored only by an administrator; untick them")

var errConsoleConfigFolder = errors.New("this restore would include the console's own secrets (/etc/backupzit/server.env, and in /var/lib/backupzit the secrets key, the certificate and ACME keys, the database folder pgdata and the initial admin password, plus the system database folder /var/lib/postgresql or /var/lib/pgsql), which only an administrator restores; tick the files and folders without them")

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
// file system of a VM disk ("/etc/backupzit/server.env"). The container
// volume forms (lxc/<ID>/<volume>/...) never match there: a disk's file
// system has no such folders unless someone made them. They are left in,
// harmless; container volumes are files in a file snapshot and checked
// with their mount points (containerMounts). The same holds for disk-image
// downloads and restores (imageConsoleConfigRestore).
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
	above, inVolume := len(includes) == 0, false
	var ticked [][]string
	for _, p := range includes {
		comps, err := fsutil.ParseSnapshotPath(p)
		if err != nil {
			continue
		}
		if isConsoleConfigPath(comps) {
			return errConsoleConfig
		}
		above = above || holdsConsoleConfig(comps)
		// Inside a container volume: where the container mounts it decides
		// (a volume mounted at /var/lib/backupzit holds secrets.key at its
		// root), read from the backup.
		c := cleanComps(comps)
		inVolume = inVolume || (len(c) >= 3 && strings.EqualFold(c[0], "lxc"))
		ticked = append(ticked, comps)
	}
	if !above && !inVolume {
		return nil
	}
	ctx := context.WithoutCancel(r.Context())
	repoR, sn, err := s.fileSnapshot(ctx, run)
	if err != nil {
		for _, comps := range ticked {
			if inVolumeSecret(comps) {
				return errConsoleConfigFolder
			}
		}
		if above && runMayHoldConsoleConfig(run) {
			return errConsoleConfigFolder
		}
		return nil
	}
	mounts := snapshotMounts(sn)
	for _, comps := range ticked {
		if mounts.isSecret(comps) {
			return errConsoleConfig
		}
		above = above || mounts.holds(comps)
	}
	if above && consoleConfigInSnapshot(ctx, repoR, sn.Tree, mounts) {
		return errConsoleConfigFolder
	}
	return nil
}

// runMayHoldConsoleConfig tells, for a backup the console cannot read,
// whether it may hold the console's configuration: always for VM and
// container backups (and their copies), whose sources are guest IDs, not
// paths (0.76 F2); else by its sources.
func runMayHoldConsoleConfig(run Run) bool {
	if run.Kind == api.KindVMBackup || vmDetails(run) != nil {
		return true
	}
	return sourcesMayHoldConsoleConfig(run.Paths)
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
// console's secrets, also in a container's volume (by the full path, or
// by where the container mounts the volume), by the names as they are
// stored (case ignored).
func consoleConfigInSnapshot(ctx context.Context, r *repo.Repository, root repo.ID, mounts containerMounts) bool {
	for _, want := range consoleSecretPatterns {
		if treeHolds(ctx, r, root, want) {
			return true
		}
	}
	return mounts.volumeHolds(ctx, r, root)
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

// containerMounts maps the file volumes of the containers in a snapshot
// ("lxc/101/mp0", lower case) to the components of the path where the
// container mounts them, read from the container's configuration in the
// snapshot. A volume holds its files from its own root: one mounted at
// /var/lib/backupzit holds secrets.key as lxc/101/mp0/secrets.key.
type containerMounts map[string][]string

// snapshotMounts reads the mount points of the container volumes stored as
// files in sn. The root file system is mounted at / (nothing to add).
func snapshotMounts(sn *repo.Snapshot) containerMounts {
	if sn == nil {
		return nil
	}
	var m containerMounts
	for _, g := range sn.Guests {
		if g.Type != "lxc" {
			continue
		}
		at := lxcMountPoints(g.Config)
		for _, d := range g.Disks {
			mp, ok := at[d.Key]
			if d.Path == "" || !ok {
				continue
			}
			if m == nil {
				m = containerMounts{}
			}
			m[strings.ToLower(strings.Join(cleanComps(strings.Split(d.Path, "/")), "/"))] = cleanComps(strings.Split(strings.ToLower(mp), "/"))
		}
	}
	return m
}

// lxcMountPoints reads the mount points (mp=) of the volumes mp<N> of a
// Proxmox container configuration; rootfs is at /.
func lxcMountPoints(conf string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(conf, "\n") {
		if strings.HasPrefix(line, "[") {
			break // snapshot sections
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		if k == "rootfs" {
			out[k] = "/"
			continue
		}
		if len(k) < 3 || !strings.HasPrefix(k, "mp") || strings.Trim(k[2:], "0123456789") != "" {
			continue
		}
		for _, o := range strings.Split(v, ",") {
			if p, ok := strings.CutPrefix(strings.TrimSpace(o), "mp="); ok && strings.HasPrefix(p, "/") {
				out[k] = p
			}
		}
	}
	return out
}

// inContainer is comps (cleaned) with the mount point of its container
// volume put after the volume (lxc/101/mp0/secrets.key becomes
// lxc/101/mp0/var/lib/backupzit/secrets.key), so the secret paths match
// it; ok is false outside a volume with a known mount point other than /.
func (m containerMounts) inContainer(comps []string) (out []string, ok bool) {
	if len(comps) < 3 {
		return nil, false
	}
	mp, ok := m[strings.ToLower(strings.Join(comps[:3], "/"))]
	if !ok || len(mp) == 0 {
		return nil, false
	}
	out = append(append(append([]string(nil), comps[:3]...), mp...), comps[3:]...)
	return out, true
}

// isSecret is isConsoleConfigPath, also for a file of a container volume
// by where the container mounts it.
func (m containerMounts) isSecret(comps []string) bool {
	comps = cleanComps(comps)
	if isConsoleConfigPath(comps) {
		return true
	}
	c, ok := m.inContainer(comps)
	return ok && isConsoleConfigPath(c)
}

// holds is holdsConsoleConfig, also for a folder of a container volume by
// where the container mounts it.
func (m containerMounts) holds(comps []string) bool {
	comps = cleanComps(comps)
	if holdsConsoleConfig(comps) {
		return true
	}
	c, ok := m.inContainer(comps)
	return ok && holdsConsoleConfig(c)
}

// inVolumeSecret tells, for a backup the console cannot read (no mount
// points known), whether comps inside a container volume other than the
// root file system (lxc/<ID>/mp<N>/...) could be one of the console's
// secrets, or a folder above one, for some mount point: the volume's
// path with a leading part of a secret path put in front. A volume that
// may be mounted at a secret folder (pgdata, the system PostgreSQL) holds
// nothing that could not be a secret: all of it is refused then.
func inVolumeSecret(comps []string) bool {
	comps = cleanComps(comps)
	// The whole volume (lxc/<ID>/mp<N>) too (0.76 F2).
	if len(comps) < 3 || !strings.EqualFold(comps[0], "lxc") || strings.EqualFold(comps[2], "rootfs") {
		return false
	}
	for _, p := range consoleSecretPaths {
		// A volume can be mounted at a secret folder itself (pgdata, the
		// system PostgreSQL), not at a secret file.
		last := len(p) - 1
		if secretFolder(p) {
			last = len(p)
		}
		for k := 1; k <= last; k++ {
			c := append(append(append([]string(nil), comps[:3]...), p[:k]...), comps[3:]...)
			if isConsoleConfigPath(c) || holdsConsoleConfig(c) {
				return true
			}
		}
	}
	return false
}

// secretFolder tells whether the secret path p names a folder (pgdata, the
// system PostgreSQL), not a file.
func secretFolder(p []string) bool {
	switch p[len(p)-1] {
	case "pgdata", "postgresql", "pgsql":
		return true
	}
	return false
}

// volumeHolds tells whether the tree root holds one of the console's
// secrets inside a container volume by where the container mounts it: the
// part of a secret path below the mount point, from the volume's root, or
// the whole volume when it is mounted at or below a secret folder.
func (m containerMounts) volumeHolds(ctx context.Context, r *repo.Repository, root repo.ID) bool {
	for vol, mp := range m {
		if len(mp) == 0 {
			continue
		}
		volComps := strings.Split(vol, "/")
		for _, p := range consoleSecretPaths {
			n := min(len(p), len(mp))
			if !prefixMatches(p[:n], mp[:n]) {
				continue
			}
			if treeHolds(ctx, r, root, append(append([]string(nil), volComps...), p[n:]...)) {
				return true
			}
		}
	}
	return false
}
