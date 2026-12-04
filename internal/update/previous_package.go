package update

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// keepPreviousPackage saves the package of the version that is running, so a
// failed update can install it again. Restoring only the program file leaves
// dpkg's database naming the failed version; reinstalling the kept package
// makes dpkg record the old version again (T-06/M-61).
//
// It first uses a package that is still in the package manager's cache and
// otherwise builds one from the installed files. An error means no package
// could be kept; the update itself may still proceed, but a rollback then has
// to be followed by a manual reinstall.
func (a *Applier) keepPreviousPackage(ctx context.Context) (string, error) {
	if a.OSFamily == "rpm" || (a.OSFamily == "" && a.packageFormat() == "rpm") {
		return a.findCachedPackage(ctx, "*.rpm")
	}
	if p, err := a.findCachedPackage(ctx, "*.deb"); err == nil && p != "" {
		return p, nil
	}
	return a.repackInstalled(ctx)
}

// packageFormat returns "rpm" on RPM systems and "deb" otherwise.
func (a *Applier) packageFormat() string {
	if a.OSFamily == "rpm" {
		return "rpm"
	}
	return "deb"
}

// rooted returns the absolute path of p below the (test) root.
func (a *Applier) rooted(p string) string {
	if a.Root == "" {
		return p
	}
	return filepath.Join(a.Root, strings.TrimPrefix(p, "/"))
}

// findCachedPackage looks for the running version's package in the package
// manager's cache below Root. A package installed by hand is not cached; the
// caller then repacks it.
func (a *Applier) findCachedPackage(_ context.Context, ext string) (string, error) {
	for _, dir := range []string{"/var/cache/apt/archives", "/var/cache/dnf", "/var/cache/yum"} {
		pattern := filepath.Join(a.rooted(dir), "*"+a.packageName()+"*"+a.CurrentVersion+"*"+ext)
		matches, _ := filepath.Glob(pattern)
		for _, src := range matches {
			st, err := os.Stat(src)
			if err != nil || !st.Mode().IsRegular() {
				continue
			}
			dst := filepath.Join(a.Work, "previous-"+filepath.Base(src))
			if err := copyRegular(src, dst); err != nil {
				return "", err
			}
			return dst, nil
		}
	}
	return "", nil
}

func (a *Applier) packageName() string {
	if a.Binary == "" {
		return "backupzit-server"
	}
	return filepath.Base(a.Binary)
}

// repackInstalled builds a package from the files dpkg lists for the running
// server package. It runs as root, so ownership and permissions are kept.
func (a *Applier) repackInstalled(ctx context.Context) (string, error) {
	out, err := a.Run(ctx, "dpkg-query", "-W", "-f", "${Package}\t${Version}\t${Architecture}", "backupzit-server")
	if err != nil {
		return "", err
	}
	fields := strings.Fields(strings.TrimSpace(string(out)))
	if len(fields) != 3 {
		return "", fmt.Errorf("dpkg-query did not name the package: %q", strings.TrimSpace(string(out)))
	}
	name, version, arch := fields[0], fields[1], fields[2]
	status, err := a.Run(ctx, "dpkg-query", "-s", name)
	if err != nil {
		return "", err
	}
	control := controlFields(string(status))
	if control == "" {
		return "", fmt.Errorf("no control fields for %s", name)
	}
	list, err := a.Run(ctx, "dpkg-query", "-L", name)
	if err != nil {
		return "", err
	}
	build := filepath.Join(a.Work, "previous-package")
	if err := os.RemoveAll(build); err != nil {
		return "", err
	}
	for _, dir := range []string{build, filepath.Join(build, "DEBIAN")} {
		if err := os.MkdirAll(dir, 0o755); err != nil { // #nosec G301 -- build tree inside the root-only Work directory
			return "", err
		}
	}
	for _, line := range strings.Split(string(list), "\n") {
		if err := a.copyPackageEntry(build, strings.TrimSpace(line)); err != nil {
			return "", err
		}
	}
	if err := os.WriteFile(filepath.Join(build, "DEBIAN", "control"), []byte(control), 0o644); err != nil { // #nosec G306 -- package metadata
		return "", err
	}
	pkg := filepath.Join(a.Work, fmt.Sprintf("%s_%s_%s.deb", name, version, arch))
	if _, err := a.Run(ctx, "dpkg-deb", "--build", build, pkg); err != nil {
		return "", err
	}
	if st, err := os.Stat(pkg); err != nil || !st.Mode().IsRegular() {
		return "", fmt.Errorf("dpkg-deb did not write %s", pkg)
	}
	return pkg, nil
}

// controlFields returns a DEBIAN/control file from dpkg-query -s output. The
// Status and Conffiles lines describe the installed state, not the package.
func controlFields(status string) string {
	var lines []string
	skipContinuation := false
	for _, line := range strings.Split(status, "\n") {
		switch {
		case strings.HasPrefix(line, "Status:"):
			continue
		case strings.HasPrefix(line, "Conffiles:"):
			skipContinuation = true
			continue
		case skipContinuation && (line == "" || strings.HasPrefix(line, " ")):
			continue
		}
		skipContinuation = false
		if line != "" {
			lines = append(lines, line)
		}
	}
	// dpkg-deb needs at least Package and Version, which are among the kept
	// fields; an empty output is a failure.
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "Package:") || !strings.Contains(joined, "Version:") {
		return ""
	}
	return joined + "\n"
}

// copyPackageEntry copies one installed file or link into the repacked tree.
func (a *Applier) copyPackageEntry(build, name string) error {
	if name == "" {
		return nil
	}
	src := a.rooted(name)
	st, err := os.Lstat(src)
	if err != nil {
		return nil // gone since the package was installed; not part of the package anymore
	}
	rel := filepath.Clean(strings.TrimPrefix(name, "/"))
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("package path escapes its root: %q", name)
	}
	dst := filepath.Join(build, rel)
	switch {
	case st.IsDir():
		return os.MkdirAll(dst, 0o755) // #nosec G301 -- package tree inside the root-only Work directory
	case st.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil { // #nosec G301 -- package tree inside the root-only Work directory
			return err
		}
		return os.Symlink(target, dst)
	case st.Mode().IsRegular():
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil { // #nosec G301 -- package tree inside the root-only Work directory
			return err
		}
		if err := copyRegular(src, dst); err != nil {
			return err
		}
		return os.Chmod(dst, st.Mode().Perm())
	}
	return nil
}
