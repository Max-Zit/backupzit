//go:build !windows

package agent

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/max-zit/backupzit/internal/api"
)

// nasMountDir holds the mount points of NAS shares, one per share, so the
// paths in the snapshots stay the same from backup to backup.
const nasMountDir = api.NASMountDir

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// nasMountPoint is the share's fixed mount point.
func nasMountPoint(s nasShare) string {
	return filepath.Join(nasMountDir, unsafeName.ReplaceAllString(s.Host, "_"),
		unsafeName.ReplaceAllString(strings.Trim(s.Share, "/"), "_"))
}

// nasKey: runs whose share has the same mount point share the mount.
func nasKey(s nasShare) string { return nasMountPoint(s) }

// mountNAS mounts the share (s.Sub is not used: withNAS looks the folder
// up below the mount) and returns its mount point.
func mountNAS(ctx context.Context, s nasShare, cred *api.NASShare, writable bool) (string, func(), error) {
	helper := map[string]string{"smb": "mount.cifs", "nfs": "mount.nfs"}[s.Proto]
	if _, err := exec.LookPath(helper); err != nil {
		pkg := map[string]string{"smb": "cifs-utils", "nfs": "nfs-common (Debian, Ubuntu) or nfs-utils (AlmaLinux, Rocky Linux)"}[s.Proto]
		return "", nil, fmt.Errorf("%s is missing on this machine; install %s", helper, pkg)
	}
	dir := nasMountPoint(s)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, err
	}
	if mounted(dir) {
		_ = exec.CommandContext(ctx, "umount", dir).Run() // #nosec G204 -- left over from an interrupted run
	}
	mode := "ro"
	if writable {
		mode = "rw"
	}
	var args []string
	switch s.Proto {
	case "smb":
		opts := mode + ",iocharset=utf8"
		if cred.User == "" {
			opts += ",guest"
		} else {
			// Credentials go through a file only root can read, not the
			// command line.
			// One value per line in that file (0.70 review A4).
			if strings.ContainsAny(cred.User+cred.Password+cred.Domain, "\r\n") {
				return "", nil, errors.New("the share's user name, domain or password contains a line break")
			}
			f, err := os.CreateTemp("", "bz-nas-*.cred")
			if err != nil {
				return "", nil, err
			}
			defer os.Remove(f.Name())
			fmt.Fprintf(f, "username=%s\npassword=%s\n", cred.User, cred.Password)
			if cred.Domain != "" {
				fmt.Fprintf(f, "domain=%s\n", cred.Domain)
			}
			_ = f.Close()
			opts += ",credentials=" + f.Name()
		}
		args = []string{"-t", "cifs", "-o", opts, "--", "//" + s.Host + "/" + s.Share, dir}
	case "nfs":
		opts := mode + ",nolock"
		if !writable {
			// A server that goes away gives read errors after about three
			// minutes. Mounted hard, as is the default, a read would wait for
			// ever, and neither cancelling nor a time limit could end the run.
			opts += ",soft,timeo=600,retrans=2"
		}
		args = []string{"-t", "nfs", "-o", opts, "--", s.Host + ":" + s.Share, dir}
	}
	if out, err := exec.CommandContext(ctx, "mount", args...).CombinedOutput(); err != nil { // #nosec G204 -- fixed program; arguments are separate values, no shell
		return "", nil, fmt.Errorf("mount: %s", strings.TrimSpace(string(out)))
	}
	unmount := func() {
		if err := exec.Command("umount", dir).Run(); err != nil { // #nosec G204 -- fixed program; arguments are separate values, no shell
			_ = exec.Command("umount", "-f", "-l", dir).Run() // #nosec G204 -- fixed program; arguments are separate values, no shell
		}
	}
	return dir, unmount, nil
}

// mounted reports whether dir is a mount point.
func mounted(dir string) bool {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if fields := strings.Fields(sc.Text()); len(fields) > 4 && unescapeMountinfo(fields[4]) == dir {
			return true
		}
	}
	return false
}

func unescapeMountinfo(s string) string {
	return strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`).Replace(s)
}
