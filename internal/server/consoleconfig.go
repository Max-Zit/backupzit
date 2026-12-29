package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path"
	"slices"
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
// on AlmaLinux/Rocky) (consoleDBPaths). Its folder is one of the console's
// secrets only where the same backup, guest file system or disk image
// volume also holds one of the secrets above: the console's host. On
// every other PostgreSQL server it is restored like any other folder
// (0.76 F1). A backup the console cannot read counts as the console
// host's when its sources may hold the console's files.
//
// Each entry is a path in lower case; a component may be a pattern
// (path.Match). An entry matches the path itself and, for a folder,
// everything below it.
//
// The Docker and Podman deployment (packaging/docker) keeps the data
// folder in a named volume (<project>_data, on the host
// /var/lib/docker/volumes/<project>_data/_data, with Podman under
// /var/lib/containers/storage/volumes or, rootless, a user's
// ~/.local/share/containers/storage/volumes) and its database in the
// volume <project>_db (0.78 S2). Only the secrets key is the console's
// in any volume's _data folder: the other names (key.pem, web/*.pem, the
// ACME key, the initial password) are common in other containers'
// volumes, so they count only in a volume that also holds the secrets key,
// and a volume <project>_db only next to such a volume <project>_data
// (X5, volumeSecrets).
var consoleSecretPaths = append([][]string{
	{"etc", "backupzit", "server.env"},
	{"var", "lib", "backupzit", SecretKeyFile},
	{"var", "lib", "backupzit", "key.pem"},
	{"var", "lib", "backupzit", "web", "*.pem"},
	{"var", "lib", "backupzit", "web", "acme-account.key"},
	{"var", "lib", "backupzit", "pgdata"},
	{"var", "lib", "backupzit", "initial-admin-password.txt"},
	{"var", "lib", "backupzit", "console-backup"}, // the settings while the console backup gathers them
	{"var", "lib", "backupzit-update"},            // database copies made before updates
}, inVolumes(allVolumeRoots(), "*", [][]string{{SecretKeyFile}})...)

// consoleDBPaths are the folders of the system PostgreSQL: secrets on the
// console's host only.
var consoleDBPaths = [][]string{
	{"var", "lib", "postgresql"},
	{"var", "lib", "pgsql"},
}

// volumeDataPaths are the files of the console's data folder in a
// container volume besides the secrets key, and volumeDBPaths its
// database volume: the console's only in or next to a volume that holds
// the secrets key (X5).
var (
	volumeDataPaths = inVolumes(allVolumeRoots(), "*", consoleDataFiles[1:])
	volumeDBPaths   = inVolumes(allVolumeRoots(), "*_db", [][]string{nil})
)

// consoleDataFiles are the secrets of the console's data folder as a
// container volume mounted there holds them, from its root; the secrets
// key first. Not pgdata:
// the Docker deployment keeps its database in a volume of its own, and a
// pgdata folder is common in the volumes of other PostgreSQL containers.
var consoleDataFiles = [][]string{
	{SecretKeyFile},
	{"key.pem"},
	{"web", "*.pem"},
	{"web", "acme-account.key"},
	{"initial-admin-password.txt"},
	{"console-backup"},
}

// containerVolumeRoots are the folders of the named volumes of Docker and
// Podman (each volume as <name>/_data).
var containerVolumeRoots = [][]string{
	{"var", "lib", "docker", "volumes"},
	{"var", "lib", "containers", "storage", "volumes"},
}

// rootlessVolumeRoots are those of rootless Podman, in each user's home.
var rootlessVolumeRoots = [][]string{
	{"home", "*", ".local", "share", "containers", "storage", "volumes"},
}

func allVolumeRoots() [][]string {
	return append(append([][]string(nil), containerVolumeRoots...), rootlessVolumeRoots...)
}

// inVolumes is each of files in the _data folder of the volumes named like
// volume (a pattern) under each of roots.
func inVolumes(roots [][]string, volume string, files [][]string) [][]string {
	var out [][]string
	for _, root := range roots {
		for _, f := range files {
			p := append(append([]string(nil), root...), volume, "_data")
			out = append(out, append(p, f...))
		}
	}
	return out
}

// secretSet is a list of secret paths, with the same paths inside the file
// volumes of a container backup (lxc/<ID>/<volume>/...): a container may
// run the console. volumes are the console's files in a container volume
// that count only where volumeKey (set by withVolumes) finds the secrets
// key for them (X5).
//
// The files count at any depth (isPath, 0.80 S7): the same file is also
// /proc/1/root/etc/backupzit/server.env, or in a file system snapshot.
// Folders above one (holds) are looked for where a copy of the whole
// system usually is only (systemRoots), as every folder could hold one.
type secretSet struct {
	paths     [][]string
	copies    [][]string // paths below each of systemRoots
	patterns  [][]string
	volumes   []volumeSecret
	volumeKey func(keyPath []string) bool
}

// systemRoots are the folders that hold the whole system once more: the
// root of a process, the subvolumes of a btrfs disk and the snapshots of
// btrfs (snapper, Timeshift) and ZFS.
var systemRoots = [][]string{
	{"proc", "*", "root"},
	{"@"},
	{"@rootfs"},
	{".snapshots", "*", "snapshot"},
	{"@snapshots", "*", "snapshot"},
	{"@", ".snapshots", "*", "snapshot"},
	{"timeshift-btrfs", "snapshots", "*", "@"},
	{"timeshift", "snapshots", "*", "localhost"},
	{".zfs", "snapshot", "*"},
}

// diskRoots are those of a guest or image disk besides: Fedora's btrfs
// subvolume "root". Not of a file backup, where /root is a home folder.
var diskRoots = [][]string{{"root"}}

// below is each of paths below each of roots.
func below(roots, paths [][]string) [][]string {
	var out [][]string
	for _, root := range roots {
		for _, p := range paths {
			out = append(out, append(append([]string(nil), root...), p...))
		}
	}
	return out
}

// onDisk is s for the file system of a guest or image disk (diskRoots).
func (s secretSet) onDisk() secretSet {
	more := below(diskRoots, s.paths)
	s.copies = append(slices.Clip(s.copies), more...)
	s.patterns = append(slices.Clip(s.patterns), more...)
	return s
}

// places are all paths to look for in a file system that is no container
// backup.
func (s secretSet) places() [][]string { return append(slices.Clip(s.paths), s.copies...) }

// under are the places inside the folder comps (all, for none).
func (s secretSet) under(comps []string) [][]string {
	comps = cleanComps(comps)
	var out [][]string
	for _, p := range s.places() {
		if len(comps) < len(p) && prefixMatches(p[:len(comps)], comps) {
			out = append(out, p)
		}
	}
	return out
}

// volumeSecret is a pattern of volumeDataPaths or volumeDBPaths; vol is
// the index of the volume's name in it.
type volumeSecret struct {
	pattern []string
	vol     int
	db      bool
}

// keyPath is where the secrets key is for the path comps that matches v:
// in the same volume, or for a database volume <project>_db in
// <project>_data.
func (v volumeSecret) keyPath(comps []string) []string {
	name := comps[v.vol]
	if v.db {
		name = name[:len(name)-len("_db")] + "_data"
	}
	return append(append(append([]string(nil), comps[:v.vol]...), name), "_data", SecretKeyFile)
}

// volumeSecrets are volumeDataPaths and volumeDBPaths, also in the file
// volumes of a container backup.
var volumeSecrets = func() []volumeSecret {
	var out []volumeSecret
	for _, l := range []struct {
		paths [][]string
		db    bool
	}{{volumeDataPaths, false}, {volumeDBPaths, true}} {
		for _, p := range l.paths {
			vol := slices.Index(p, "_data") - 1 // the volume's name before its _data
			out = append(out, volumeSecret{pattern: p, vol: vol, db: l.db},
				volumeSecret{pattern: append([]string{"lxc", "*", "*"}, p...), vol: vol + 3, db: l.db})
		}
	}
	return out
}()

// withVolumes is s with the console's files in container volumes, which
// count where key finds the secrets key at the path it is given (from the
// path checked, names as in the backup).
func (s secretSet) withVolumes(key func(keyPath []string) bool) secretSet {
	s.volumes, s.volumeKey = volumeSecrets, key
	return s
}

// inVolume tells whether comps is one of the console's files in a volume
// that holds the secrets key (above: a folder above one, at or below the
// volume's folder; one further up holds the secrets key itself).
func (s secretSet) inVolume(comps []string, above bool) bool {
	if s.volumeKey == nil {
		return false
	}
	for _, v := range s.volumes {
		if above {
			if len(comps) < len(v.pattern) && len(comps) > v.vol && prefixMatches(v.pattern[:len(comps)], comps) && s.volumeKey(v.keyPath(comps)) {
				return true
			}
			continue
		}
		if v.pattern[0] == "lxc" {
			continue // the same volume is found at its depth below
		}
		for i := range comps {
			if prefixMatches(v.pattern, comps[i:]) && s.volumeKey(append(slices.Clone(comps[:i]), v.keyPath(comps[i:])...)) {
				return true
			}
		}
	}
	return false
}

func newSecretSet(lists ...[][]string) secretSet {
	var s secretSet
	for _, l := range lists {
		s.paths = append(s.paths, l...)
	}
	s.copies = below(systemRoots, s.paths)
	s.patterns = s.places()
	for _, p := range s.paths {
		s.patterns = append(s.patterns, append([]string{"lxc", "*", "*"}, p...))
	}
	return s
}

var (
	// consoleOnlySecrets are the secrets wherever they are.
	consoleOnlySecrets = newSecretSet(consoleSecretPaths)
	// consoleHostSecrets are those of the console's host: with the system
	// PostgreSQL.
	consoleHostSecrets = newSecretSet(consoleSecretPaths, consoleDBPaths)
	// consoleAnySecrets are all that may be the console's, for a backup
	// the console cannot read: also the console's files in every
	// container volume (X5).
	consoleAnySecrets = newSecretSet(consoleSecretPaths, consoleDBPaths, volumeDataPaths, volumeDBPaths)
)

// consoleSecrets are the secrets of a backup, guest file system or volume
// that holds one of consoleOnlySecrets (host) or not.
func consoleSecrets(host bool) secretSet {
	if host {
		return consoleHostSecrets
	}
	return consoleOnlySecrets
}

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
// secret folders (not counting the system PostgreSQL: secretSet.isPath).
func isConsoleConfigPath(comps []string) bool {
	return consoleOnlySecrets.isPath(comps)
}

// isPath tells whether comps is one of the set's paths or inside one, at
// any depth.
func (s secretSet) isPath(comps []string) bool {
	comps = cleanComps(comps)
	for i := range comps {
		for _, want := range s.paths {
			if prefixMatches(want, comps[i:]) {
				return true
			}
		}
	}
	return s.inVolume(comps, false)
}

// isConsoleConfigVolumePath is isConsoleConfigPath for a path inside the
// file system of a VM disk ("/etc/backupzit/server.env"). The container
// volume forms (lxc/<ID>/<volume>/...) never match there: a disk's file
// system has no such folders unless someone made them. They are left in,
// harmless; container volumes are files in a file snapshot and checked
// with their mount points (containerMounts). The same holds for disk-image
// downloads and restores (imageConsoleConfigRestore).
func isConsoleConfigVolumePath(p string) bool {
	return consoleOnlySecrets.isVolumePath(p)
}

// isVolumePath is isPath for a path inside a file system.
func (s secretSet) isVolumePath(p string) bool {
	return s.isPath(strings.Split(strings.ReplaceAll(p, `\`, "/"), "/"))
}

// holdsConsoleConfig tells whether comps is a folder above one of the
// console's secrets (or the whole backup, for none), so that restoring it
// would restore them too.
func holdsConsoleConfig(comps []string) bool {
	return consoleOnlySecrets.holds(comps)
}

// holds tells whether comps is a folder above one of the set's paths (or
// the whole backup, for none).
func (s secretSet) holds(comps []string) bool {
	comps = cleanComps(comps)
	for _, want := range s.patterns {
		if len(comps) < len(want) && prefixMatches(want[:len(comps)], comps) {
			return true
		}
	}
	return s.inVolume(comps, true)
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
		if isConsoleConfigPath(comps) || holdsConsoleConfig(comps) && !homeFolder(comps) {
			return true
		}
	}
	return false
}

// homeFolder tells whether comps is /home or a user's home folder: above
// the volumes of rootless Podman only, which so rarely hold the console
// that a backup of the homes the console cannot read is not taken for the
// console's (a restore of all of them stays possible). A source at or
// below ~/.local still counts.
func homeFolder(comps []string) bool {
	c := cleanComps(comps)
	return len(c) >= 1 && len(c) <= 2 && strings.EqualFold(c[0], "home")
}

// checkConsoleConfigRestore refuses a file restore of run by a user who
// is no administrator when it would restore the console's configuration:
// ticked itself, or inside a ticked folder (none = the whole backup) that
// holds it. Whether the backup holds it is read from the backup when the
// console can read it, else told by the backup's sources. The system
// PostgreSQL counts only in a backup of the console's host (0.76 F1): one
// that also holds the console's configuration, or of the console's own
// computer (runOnConsoleHost, 0.76 M2).
func (s *Server) checkConsoleConfigRestore(r *http.Request, run Run, includes []string) error {
	if mayGetConsoleConfig(r) {
		return nil
	}
	// db: a ticked path is the system PostgreSQL, in it or above it.
	above, inVolume, db := len(includes) == 0, false, false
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
		db = db || consoleAnySecrets.isPath(comps) || consoleAnySecrets.holds(comps)
		// Inside a container volume: where the container mounts it decides
		// (a volume mounted at /var/lib/backupzit holds secrets.key at its
		// root), read from the backup.
		c := cleanComps(comps)
		inVolume = inVolume || (len(c) >= 3 && strings.EqualFold(c[0], "lxc"))
		ticked = append(ticked, comps)
	}
	if !above && !inVolume && !db {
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
		if (above || db) && runMayHoldConsoleConfig(run) || db && s.runOnConsoleHost(ctx, run, "") {
			for _, comps := range ticked {
				if consoleAnySecrets.isPath(comps) {
					return errConsoleConfig
				}
			}
			return errConsoleConfigFolder
		}
		return nil
	}
	mounts := snapshotMounts(sn)
	set := snapshotConsoleSecrets(ctx, repoR, sn, s.runOnConsoleHost(ctx, run, sn.Hostname) || consoleConfigInSnapshot(ctx, repoR, sn.Tree, mounts, consoleOnlySecrets))
	for _, comps := range ticked {
		if mounts.isSecret(set, comps) {
			return errConsoleConfig
		}
		above = above || mounts.holds(set, comps)
	}
	if above && consoleConfigInSnapshot(ctx, repoR, sn.Tree, mounts, set) {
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

// statPathFrom is where a secret path is looked for in a file system: up
// to its first pattern component at or after from (the folder that holds
// the matching files); the components before from are taken as names.
func statPathFrom(want []string, from int) string {
	for i, w := range want {
		if i >= from && strings.ContainsAny(w, "*?[") {
			return "/" + strings.Join(want[:i], "/")
		}
	}
	return "/" + strings.Join(want, "/")
}

// vmConsoleConfigRestore refuses a file restore of sel from the file
// system f of a guest disk by a user who is no administrator when it would
// restore the console's secrets: sel is one (or a link to one), or a
// folder above one (by its name or where it really is) while the guest
// holds it (the system PostgreSQL only while the guest holds one of the
// others: the console's host).
func vmConsoleConfigRestore(r *http.Request, f vmfs.FS, sel string) error {
	if mayGetConsoleConfig(r) {
		return nil
	}
	set := guestConsoleSecrets(f)
	if vmfs.NewPathCheck(f, sel, set.isVolumePath).Selected() {
		return errConsoleConfig
	}
	// Only what is inside the folder counts: /home of the console's guest
	// is restored like any other.
	above := func(p string) bool {
		comps := cleanComps(strings.Split(p, "/"))
		return set.inVolume(comps, true) || guestHolds(f, set.under(comps))
	}
	if above(vmfs.Clean(sel)) {
		return errConsoleConfigFolder
	}
	if rp, err := vmfs.RealPath(f, sel); err == nil && above(rp) {
		return errConsoleConfigFolder
	}
	return nil
}

// guestHolds tells whether the guest file system f holds one of paths.
func guestHolds(f vmfs.FS, paths [][]string) bool {
	stat := func(p string) bool {
		_, err := f.Stat(p)
		return err == nil
	}
	list := func(dir string) []string {
		es, _ := f.List(dir)
		names := make([]string, 0, len(es))
		for _, e := range es {
			names = append(names, e.Name)
		}
		return names
	}
	for _, want := range paths {
		if fsHolds(stat, list, want) {
			return true
		}
	}
	return false
}

// fsHolds tells whether a file system holds the secret path want: stat
// tells whether a path ("/a/b") is there, list the names in a folder (nil
// when it cannot). A pattern as the last component counts by the folder
// of the matching files (statPathFrom); one in between (the name of a
// container volume, a user's home) by each matching folder listed.
func fsHolds(stat func(string) bool, list func(string) []string, want []string) bool {
	return fsHoldsFrom(stat, list, want, 0)
}

// fsHoldsFrom is fsHolds with the components before from already resolved
// (names as listed, never taken for patterns again).
func fsHoldsFrom(stat func(string) bool, list func(string) []string, want []string, from int) bool {
	for i := from; i < len(want)-1; i++ {
		w := want[i]
		if !strings.ContainsAny(w, "*?[") {
			continue
		}
		if list == nil {
			return false
		}
		for _, name := range list("/" + strings.Join(want[:i], "/")) {
			if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) || !compMatches(w, name) {
				continue
			}
			p := append(append(append([]string(nil), want[:i]...), name), want[i+1:]...)
			if fsHoldsFrom(stat, list, p, i+1) {
				return true
			}
		}
		return false
	}
	return stat(statPathFrom(want, from))
}

// guestConsoleSecrets are the console's secrets in the guest file system
// f: with the system PostgreSQL when f holds one of the others.
func guestConsoleSecrets(f vmfs.FS) secretSet {
	return consoleSecrets(guestHolds(f, consoleOnlySecrets.onDisk().places())).onDisk().withVolumes(func(k []string) bool {
		_, err := f.Stat("/" + strings.Join(k, "/"))
		return err == nil
	})
}

// snapshotConsoleSecrets are the console's secrets in the file backup sn
// (host: with the system PostgreSQL), with the console's files in the
// container volumes that hold the secrets key (X5).
func snapshotConsoleSecrets(ctx context.Context, r *repo.Repository, sn *repo.Snapshot, host bool) secretSet {
	return consoleSecrets(host).withVolumes(func(k []string) bool {
		want := make([]string, len(k))
		for i, c := range k {
			want[i] = matchLiteral(strings.ToLower(c))
		}
		return treeHolds(ctx, r, sn.Tree, want)
	})
}

// matchLiteral escapes the pattern characters of a name for path.Match.
func matchLiteral(name string) string {
	var b strings.Builder
	for _, c := range name {
		if strings.ContainsRune(`\*?[`, c) {
			b.WriteByte('\\')
		}
		b.WriteRune(c)
	}
	return b.String()
}

// imageConsoleConfigRestore refuses a restore or download of paths from a
// partition of a disk image by a user who is no administrator when it
// would hand out the console's secrets, like the file browser: one is
// ticked, or a folder above one while the volume v holds it. The system
// PostgreSQL counts while v holds one of the others; nil (the console
// cannot read the volume, which may be the console host's) holds all.
func imageConsoleConfigRestore(r *http.Request, paths []string, v volumeStatter) error {
	if mayGetConsoleConfig(r) {
		return nil
	}
	set := volumeConsoleSecrets(v)
	above := false
	for _, p := range paths {
		if set.isVolumePath(p) {
			return errConsoleConfig
		}
		comps := cleanComps(strings.Split(strings.ReplaceAll(p, `\`, "/"), "/"))
		in := set.under(comps)
		above = above || set.inVolume(comps, true) || len(in) > 0 && volumeHolds(v, in)
	}
	if above {
		return errConsoleConfigFolder
	}
	return nil
}

// volumeStatter looks up a path in a volume (imaging.Volume).
type volumeStatter interface {
	Stat(p string) (imaging.Entry, error)
}

// volumeHolds tells whether the volume of a disk image holds one of paths
// (for a pattern, the folder of the matching files); nil (the console
// cannot read it) counts as holding them.
func volumeHolds(v volumeStatter, paths [][]string) bool {
	if v == nil {
		return true
	}
	stat := func(p string) bool {
		_, err := v.Stat(strings.ReplaceAll(p, "/", `\`))
		return err == nil
	}
	var list func(string) []string
	if l, ok := v.(volumeLister); ok {
		list = func(dir string) []string {
			es, _ := l.List(strings.ReplaceAll(dir, "/", `\`))
			names := make([]string, 0, len(es))
			for _, e := range es {
				names = append(names, e.Name)
			}
			return names
		}
	}
	for _, want := range paths {
		if fsHolds(stat, list, want) {
			return true
		}
	}
	return false
}

// volumeLister lists a folder of a volume (imaging.Volume).
type volumeLister interface {
	List(dir string) ([]imaging.Entry, error)
}

// volumeConsoleSecrets are the console's secrets in the disk image volume
// v: with the system PostgreSQL when v holds one of the others (or cannot
// be read).
func volumeConsoleSecrets(v volumeStatter) secretSet {
	return consoleSecrets(volumeHolds(v, consoleOnlySecrets.onDisk().places())).onDisk().withVolumes(func(k []string) bool {
		if v == nil {
			return true // cannot be read: may be the console host's
		}
		_, err := v.Stat(`\` + strings.Join(k, `\`))
		return err == nil
	})
}

// consoleConfigInSnapshot tells whether a snapshot holds one of the
// secrets of set, also in a container's volume (by the full path, or by
// where the container mounts the volume), by the names as they are stored
// (case ignored).
func consoleConfigInSnapshot(ctx context.Context, r *repo.Repository, root repo.ID, mounts containerMounts, set secretSet) bool {
	if treeHoldsAny(ctx, r, root, set.patterns) {
		return true
	}
	return mounts.volumeHolds(ctx, r, root, set)
}

// treeHolds tells whether the tree id holds a path matching want. A tree
// that cannot be read counts as holding it: refuse rather than hand it
// out.
func treeHolds(ctx context.Context, r *repo.Repository, id repo.ID, want []string) bool {
	return treeHoldsAny(ctx, r, id, [][]string{want})
}

// treeHoldsAny is treeHolds for several paths; each folder is read once.
func treeHoldsAny(ctx context.Context, r *repo.Repository, id repo.ID, wants [][]string) bool {
	t, err := r.LoadTree(ctx, id)
	if err != nil {
		return true
	}
	for j := range t.Nodes {
		n := &t.Nodes[j]
		var rest [][]string
		for _, want := range wants {
			if !compMatches(want[0], n.Name) {
				continue
			}
			if len(want) == 1 {
				return true
			}
			rest = append(rest, want[1:])
		}
		if len(rest) > 0 && n.Type == repo.NodeDir && n.Subtree != nil && treeHoldsAny(ctx, r, *n.Subtree, rest) {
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

// isSecret is set.isPath, also for a file of a container volume by where
// the container mounts it.
func (m containerMounts) isSecret(set secretSet, comps []string) bool {
	comps = cleanComps(comps)
	if set.isPath(comps) {
		return true
	}
	c, ok := m.inContainer(comps)
	return ok && set.isPath(c)
}

// holds is set.holds, also for a folder of a container volume by where the
// container mounts it.
func (m containerMounts) holds(set secretSet, comps []string) bool {
	comps = cleanComps(comps)
	if set.holds(comps) {
		return true
	}
	c, ok := m.inContainer(comps)
	return ok && set.holds(c)
}

// inVolumeSecret tells, for a backup the console cannot read (no mount
// points known), whether comps inside a container volume other than the
// root file system (lxc/<ID>/mp<N>/...) could be one of the console's
// secrets, or a folder above one, for some mount point: the volume's
// path with a leading part of a secret path put in front. A volume that
// may be mounted at a secret folder (pgdata, the system PostgreSQL) holds
// nothing that could not be a secret: all of it is refused then. The
// system PostgreSQL counts: the backup may be the console host's.
func inVolumeSecret(comps []string) bool {
	comps = cleanComps(comps)
	// The whole volume (lxc/<ID>/mp<N>) too (0.76 F2).
	if len(comps) < 3 || !strings.EqualFold(comps[0], "lxc") || strings.EqualFold(comps[2], "rootfs") {
		return false
	}
	for _, p := range consoleAnySecrets.paths {
		// A volume can be mounted at a secret folder itself (pgdata, the
		// system PostgreSQL), not at a secret file.
		last := len(p) - 1
		if secretFolder(p) {
			last = len(p)
		}
		for k := 1; k <= last; k++ {
			c := append(append(append([]string(nil), comps[:3]...), p[:k]...), comps[3:]...)
			if consoleAnySecrets.isPath(c) || consoleAnySecrets.holds(c) {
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
	case "pgdata", "postgresql", "pgsql", "_data", "console-backup", "backupzit-update":
		return true
	}
	return false
}

// volumeHolds tells whether the tree root holds one of the console's
// secrets inside a container volume by where the container mounts it: the
// part of a secret path below the mount point, from the volume's root, or
// the whole volume when it is mounted at or below a secret folder.
func (m containerMounts) volumeHolds(ctx context.Context, r *repo.Repository, root repo.ID, set secretSet) bool {
	for vol, mp := range m {
		if len(mp) == 0 {
			continue
		}
		volComps := strings.Split(vol, "/")
		for _, p := range set.paths {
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

// consoleHostIdentity is the host name of the console's computer and its
// own addresses (not loopback, link-local or those of container bridges,
// which other hosts have too); a hook for tests.
var consoleHostIdentity = func() (string, []string) {
	host, _ := os.Hostname()
	if h := strings.TrimSpace(os.Getenv("BACKUPZIT_CONSOLE_HOST")); h != "" {
		// In a container the console sees only the container's name and
		// address; this names the computer it runs on.
		host = h
	}
	var ips []string
	ifs, _ := net.Interfaces()
	for _, ifc := range ifs {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 || bridgeInterface(ifc.Name) {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok || ipn.IP.IsLoopback() || ipn.IP.IsLinkLocalUnicast() || ipn.IP.IsMulticast() {
				continue
			}
			ips = append(ips, ipn.IP.String())
		}
	}
	return host, ips
}

// bridgeInterface tells whether a network interface is a bridge of
// containers or VMs, whose addresses (172.17.0.1) many hosts share.
func bridgeInterface(name string) bool {
	for _, p := range []string{"docker", "br-", "veth", "virbr", "cni", "flannel", "podman", "lxcbr", "vEthernet"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// shortHost is a host name without its domain, in lower case ("" for none
// or localhost, which says nothing).
func shortHost(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	if i := strings.IndexByte(h, '.'); i >= 0 {
		h = h[:i]
	}
	if h == "localhost" {
		return ""
	}
	return h
}

// runOnConsoleHost tells whether run is a backup of the console's own
// computer: the backup (snapHost, the host name in its snapshot; "" when
// unknown) or the agent of the backed-up computer reports the console's
// host name or one of its addresses. The system PostgreSQL in it then
// holds the console's database even without /etc/backupzit in the same
// backup (0.76 M2). A copy run is a backup of the source job's agent (as
// queueCopy keeps its repository folder), not of the agent that copies. A
// removed agent still counts by its last host name and addresses; when the
// agent of the backup cannot be told, the backup counts as the console's
// (0.77 F1).
func (s *Server) runOnConsoleHost(ctx context.Context, run Run, snapHost string) bool {
	host, ips := consoleHostIdentity()
	host = shortHost(host)
	if host != "" && shortHost(snapHost) == host {
		return true
	}
	copyRun := run.Kind == api.KindCopy
	if host != "" && !copyRun && shortHost(run.ReportedHost) == host {
		return true
	}
	if s.store == nil {
		// No database: unit tests of the other checks.
		return false
	}
	agentID := run.AgentID
	if copyRun {
		agentID = s.copySourceAgent(ctx, run)
	}
	if agentID == 0 {
		return true
	}
	a, err := s.store.agentAny(ctx, agentID)
	if err != nil {
		return true
	}
	return agentOnHost(a, host, ips)
}

// agentOnHost tells whether agent a runs on the computer with that name (as
// shortHost gives it) or one of its addresses.
func agentOnHost(a Agent, host string, ips []string) bool {
	if host != "" && (shortHost(a.Hostname) == host || shortHost(a.EnrollHostname) == host) {
		return true
	}
	return slices.ContainsFunc(a.LocalIPs, func(ip string) bool { return slices.Contains(ips, ip) })
}

var errConsoleHostRestore = errors.New("restores onto the computer the console runs on are for administrators: a file written there can take over the console")

// checkRestoreDestination refuses a restore that writes files or databases
// on the console's own computer by a user who is no administrator. The agent
// writes as root: a backup can hold a file somebody else put into a share,
// and restored there it would hand out the console and with it every
// computer it backs up (0.82). agentID 0 is the agent that made the backup.
func (s *Server) checkRestoreDestination(r *http.Request, runID, agentID int64) error {
	if mayGetConsoleConfig(r) {
		return nil
	}
	if agentID == 0 {
		run, err := s.store.GetRun(r.Context(), runID)
		if err != nil {
			return err
		}
		agentID = s.store.restoreAgent(r.Context(), run)
	}
	a, err := s.store.agentAny(r.Context(), agentID)
	if errors.Is(err, ErrNotFound) {
		return nil // refused where the restore is queued
	}
	if err != nil {
		return err
	}
	host, ips := consoleHostIdentity()
	if agentOnHost(a, shortHost(host), ips) {
		return errConsoleHostRestore
	}
	return nil
}

// copySourceAgent is the agent of the source job of a copy run (0 when it
// cannot be told: the copy job or its source job was deleted).
func (s *Server) copySourceAgent(ctx context.Context, run Run) int64 {
	if run.JobID == nil {
		return 0
	}
	j, err := s.store.GetJob(ctx, *run.JobID)
	if err != nil || j.SourceJobID == nil {
		return 0
	}
	src, err := s.store.GetJob(ctx, *j.SourceJobID)
	if err != nil {
		return 0
	}
	return src.AgentID
}
