package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Old agent packages and copies made before updates (#112). Every console
// version brings the agent packages of its version into dist/ (Docker image,
// Linux package), and the packages of earlier versions stayed there: about
// 65 to 140 MiB per release. Agents only ever update to the newest version,
// so dist/ keeps the packages of the last versions only (default 2, a
// setting under Settings → Updates; 0 keeps everything). Only files that
// carry an agent version in their name are removed (backupzit-agent-X.Y.Z…,
// agent-manifest-X.Y.Z.json and .sig), never a recovery ISO or another file
// placed there by hand, never the version of this console and never one an
// agent is being updated to. pre-upgrade/ (containers) keeps the last
// copies the same way (default 3, at least 1).

// Defaults of the update settings for old versions and copies.
const (
	defaultKeepAgentVersions = 2
	defaultKeepPreUpgrade    = 3
	maxKeep                  = 100
)

// AgentVersionsKept is how many agent versions dist/ keeps (0: all).
func (u UpdateSettings) AgentVersionsKept() int {
	if u.KeepAgentVersions == nil {
		return defaultKeepAgentVersions
	}
	return *u.KeepAgentVersions
}

// PreUpgradeKept is how many copies made before updates are kept.
func (u UpdateSettings) PreUpgradeKept() int {
	if u.KeepPreUpgrade == nil {
		return defaultKeepPreUpgrade
	}
	return *u.KeepPreUpgrade
}

// manifestVersionRe matches the signed list of the agent installers of a
// version and its signature.
var manifestVersionRe = regexp.MustCompile(`^agent-manifest-(\d+)\.(\d+)\.(\d+)\.json(\.sig)?$`)

// distVersion returns the agent version a file of dist/ belongs to; ok is
// false for files without one (they are never removed).
func distVersion(name string) (v [3]int, ok bool) {
	n := strings.ToLower(name)
	m := pkgVersionRe.FindStringSubmatch(n)
	if m == nil || !deployName.MatchString(name) {
		m = manifestVersionRe.FindStringSubmatch(n)
	}
	if m == nil {
		return v, false
	}
	return parseVersion(m[1] + "." + m[2] + "." + m[3])
}

func versionText(v [3]int) string { return fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2]) }

// distUsage is what dist/ holds: all files, and the files of agent versions
// that a cleanup would remove now.
type distUsage struct {
	Total, Old       uint64
	OldFiles         int
	Versions, Remove []string // newest first
}

// planDist lists the files of dir that a cleanup keeping keep versions
// removes. protect names versions that stay in any case.
func planDist(dir string, keep int, protect map[string]bool) (distUsage, []string) {
	var u distUsage
	entries, err := os.ReadDir(dir)
	if err != nil {
		return u, nil
	}
	byVersion := map[[3]int][]os.DirEntry{}
	size := map[string]int64{}
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		u.Total += uint64(max(fi.Size(), 0)) // #nosec G115 -- not negative
		size[e.Name()] = fi.Size()
		if v, ok := distVersion(e.Name()); ok {
			byVersion[v] = append(byVersion[v], e)
		}
	}
	var versions [][3]int
	for v := range byVersion {
		versions = append(versions, v)
	}
	sort.Slice(versions, func(i, j int) bool { return versionLess(versions[j], versions[i]) })
	var remove []string
	for i, v := range versions {
		t := versionText(v)
		u.Versions = append(u.Versions, t)
		if keep <= 0 || i < keep || protect[t] {
			continue
		}
		u.Remove = append(u.Remove, t)
		for _, e := range byVersion[v] {
			remove = append(remove, e.Name())
			u.Old += uint64(max(size[e.Name()], 0)) // #nosec G115 -- not negative
			u.OldFiles++
		}
	}
	return u, remove
}

// protectedVersions are the versions dist/ keeps in any case: this
// console's, and those agent updates waiting or running now install.
func (s *Server) protectedVersions(ctx context.Context) map[string]bool {
	p := map[string]bool{}
	if v, ok := parseVersion(s.Version); ok {
		p[versionText(v)] = true
	}
	rows, err := s.store.db.Query(ctx, `SELECT paths FROM runs WHERE kind='agent-update' AND status IN ('queued','running')`)
	if err != nil {
		return p
	}
	defer rows.Close()
	for rows.Next() {
		var paths []string
		if rows.Scan(&paths) == nil {
			for _, f := range paths {
				if v, ok := distVersion(filepath.Base(f)); ok {
					p[versionText(v)] = true
				}
			}
		}
	}
	return p
}

// distUsageNow is dist/ as the Updates page shows it.
func (s *Server) distUsageNow(ctx context.Context) distUsage {
	if s.DistDir == "" {
		return distUsage{}
	}
	u, _ := planDist(s.DistDir, s.updateSettings(ctx).AgentVersionsKept(), s.protectedVersions(ctx))
	return u
}

// cleanDist removes the agent packages of old versions from dist/. It
// returns the versions removed and the bytes freed.
func (s *Server) cleanDist(ctx context.Context) ([]string, int64, error) {
	if s.DistDir == "" {
		return nil, 0, nil
	}
	u, files := planDist(s.DistDir, s.updateSettings(ctx).AgentVersionsKept(), s.protectedVersions(ctx))
	var firstErr error
	var freed int64
	for _, f := range files {
		p := filepath.Join(s.DistDir, f)
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		if err := os.Remove(p); err != nil { // #nosec G304 G703 -- a versioned agent package of the console's own dist folder
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		freed += fi.Size()
	}
	return u.Remove, freed, firstErr
}

// dirSize is the size of the files below dir.
func dirSize(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

// preUpgradeKept reads how many copies made before updates are kept, from
// the settings in the database (PreUpgradeCopy runs before the console).
func preUpgradeKept(ctx context.Context, pool *pgxpool.Pool) int {
	var b []byte
	if pool.QueryRow(ctx, `SELECT value FROM settings WHERE key=$1`, settingUpdates).Scan(&b) != nil {
		return defaultKeepPreUpgrade
	}
	var u UpdateSettings
	if json.Unmarshal(b, &u) != nil {
		return defaultKeepPreUpgrade
	}
	return max(u.PreUpgradeKept(), 1)
}

// cleanupAfterUpdate removes old agent packages when a new console version
// started (#112) and records it.
func (s *Server) cleanupAfterUpdate(ctx context.Context) {
	if s.updateSettings(ctx).AgentVersionsKept() == 0 {
		return
	}
	removed, freed, err := s.cleanDist(ctx)
	if err != nil {
		s.log.Warn("old agent packages", "err", err)
	}
	if len(removed) > 0 {
		_, _ = s.store.AppendAudit(ctx, "", "update.cleanup", fmt.Sprintf("agent packages of %s removed (%s freed)", strings.Join(removed, ", "), humanBytes(uint64(freed))), "") // #nosec G115 -- a file size
	}
}
