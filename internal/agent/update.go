package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/update"
)

// stateDir is the service's own folder for its working files (updates,
// object lock dates, leftovers, job commands), which only the service
// account can change. Windows and macOS keep them next to the configuration
// (macOS has no /var/lib; "/Library/Application Support/BackupZit" is
// root's own, see protectDir), Linux in /var/lib/backupzit-agent, or in
// user mode in the user's own folder (userStateDir, #161).
func stateDir() string {
	if userMode {
		if d := userStateDir(); d != "" {
			return d
		}
	}
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return filepath.Dir(DefaultConfigPath())
	}
	return "/var/lib/backupzit-agent"
}

// updateDir holds downloaded installers.
func updateDir() string {
	// Root's own folder: in /var/tmp (before 0.54.1) any local user could
	// create the folder first and swap the checked package before dpkg -i.
	return filepath.Join(stateDir(), "updates")
}

// Limits of the download of an installer: it may take long on a slow line,
// but not stand still. A limit on the whole download of 60 s, as for the
// other calls to the console, kept agents behind slow lines from updating.
var downloadIdle = 2 * time.Minute

const downloadMax = 6 * time.Hour

// activityReader calls active for every read that brought data.
type activityReader struct {
	r      io.Reader
	active func()
}

func (a activityReader) Read(p []byte) (int, error) {
	n, err := a.r.Read(p)
	if n > 0 {
		a.active()
	}
	return n, err
}

// download fetches an agent installer from the console.
func (c *Client) download(ctx context.Context, name string, w io.Writer) (err error) {
	ctx, cancel := context.WithTimeoutCause(ctx, downloadMax, fmt.Errorf("not finished after %s", downloadMax))
	defer cancel()
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	idle := time.AfterFunc(downloadIdle, func() { stop(fmt.Errorf("no data from the console for %s", downloadIdle)) })
	defer idle.Stop()
	defer func() {
		if err != nil && ctx.Err() != nil {
			err = context.Cause(ctx) // which limit, or that the run was cancelled
		}
	}()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cfg.ServerURL+api.PathDownloadPrefix+url.PathEscape(name), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.AgentUUID+":"+c.cfg.Secret)
	hc := &http.Client{Transport: c.http.Transport} // without the total timeout
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("server: HTTP %d", resp.StatusCode)
	}
	body := activityReader{resp.Body, func() { idle.Reset(downloadIdle) }}
	_, err = io.Copy(w, io.LimitReader(body, 1<<30))
	return err
}

// selfUpdate downloads and checks the installer; the installation starts
// after the result is reported, because it restarts the agent.
func (a *Agent) selfUpdate(ctx context.Context, run api.Run) (api.RunResult, func()) {
	name := run.UpdateFile
	if name == "" || name != filepath.Base(name) || strings.HasPrefix(name, ".") {
		return failed(fmt.Errorf("invalid installer name %q", name)), nil
	}
	if strings.TrimSuffix(a.version, "-legacy") == run.UpdateVersion {
		return api.RunResult{Status: api.StatusSuccess, Message: "Already running version " + a.version}, nil
	}
	// What to install is decided by the release signature, not by the
	// console: the installer must be in the signed list of its version, and
	// that list is checked with the release keys built into this agent
	// (GHSA-v284-8576-jp84). The console's checksum only has to agree.
	want, err := signedInstaller(run, a.version)
	if err != nil {
		return failed(err), nil
	}
	dir := updateDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return failed(err), nil
	}
	if err := privateDir(dir); err != nil {
		return failed(err), nil
	}
	// Keep only the newest download.
	if old, _ := filepath.Glob(filepath.Join(dir, "backupzit-agent*")); old != nil {
		for _, f := range old {
			_ = os.Remove(f)
		}
	}
	path := filepath.Join(dir, name)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600) // #nosec G304 -- the agent's own configuration, update or work file
	if err != nil {
		return failed(err), nil
	}
	h := sha256.New()
	err = a.client.download(ctx, name, io.MultiWriter(f, h))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(path)
		return failed(fmt.Errorf("download %s: %w", name, err)), nil
	}
	if got := hex.EncodeToString(h.Sum(nil)); !strings.EqualFold(got, want.SHA256) || !strings.EqualFold(got, run.UpdateSHA256) {
		_ = os.Remove(path)
		return failed(fmt.Errorf("installer %s is damaged or was changed (SHA-256 %s, the signed release lists %s)", name, got, want.SHA256)), nil
	}
	// Deb and rpm (#133): the signed list goes with the download, so the
	// new version keeps the package once it runs; the package of this
	// version, kept from its own update, is installed again if the new one
	// fails to install.
	fallback := ""
	if want.Format == "deb" || want.Format == "rpm" {
		if err := update.WriteJSON(filepath.Join(dir, pendingUpdateFile), pendingUpdate{Manifest: run.UpdateManifest, Signature: run.UpdateManifestSig, File: name}, 0o600); err != nil {
			a.log.Warn("keep the signed list of the update", "err", err)
		}
		p, _, kerr := update.KeptPackage(keptUpdateDir(dir), updateKeys, strings.TrimSuffix(a.version, "-legacy"), agentKinds, want.Format)
		if kerr == nil {
			fallback = p
		} else {
			a.log.Info("no package of this version to install again if the update fails", "reason", kerr)
		}
	}
	install, err := installWithFallback(path, fallback)
	if err != nil {
		_ = os.Remove(path)
		return failed(err), nil
	}
	res := api.RunResult{Status: api.StatusSuccess,
		Message: fmt.Sprintf("Downloaded and verified %s; installing version %s now — the agent restarts and reports the new version within a few minutes", name, run.UpdateVersion)}
	return res, func() {
		a.log.Info("starting agent update", "installer", path)
		if err := install(); err != nil {
			a.log.Error("start agent update", "err", err)
		}
	}
}

// pendingUpdateFile, in the update folder, holds the signed list of the
// deb or rpm being installed (#133).
const pendingUpdateFile = "pending-update.json"

type pendingUpdate struct {
	Manifest  string `json:"manifest"`
	Signature string `json:"signature"`
	File      string `json:"file"`
}

// agentKinds are the release kinds of agent installers.
var agentKinds = []string{"agent", "agent-legacy"}

// keptUpdateDir holds the package of the last successful update.
func keptUpdateDir(dir string) string { return filepath.Join(dir, "last-good") }

// keepUpdatedPackage runs when the agent starts: if the update named in
// the pending list of dir is the running version (own), its package is
// checked again and kept as the package of the last successful update
// (#133). An update that did not take (another version runs) changes
// nothing kept. The pending list is consumed in any case.
func keepUpdatedPackage(dir, own string, keys []string, goos, goarch string) error {
	p := filepath.Join(dir, pendingUpdateFile)
	var pu pendingUpdate
	if err := update.ReadJSON(p, &pu); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		_ = os.Remove(p)
		return err
	}
	defer os.Remove(p)
	if pu.File == "" || pu.File != filepath.Base(pu.File) {
		return fmt.Errorf("invalid installer name %q", pu.File)
	}
	f, err := update.VerifyAgentInstaller([]byte(pu.Manifest), pu.Signature, keys, strings.TrimSuffix(own, "-legacy"), pu.File)
	if err != nil {
		return err
	}
	if err := forThisAgent(f, goos, goarch); err != nil {
		return err
	}
	if f.Format != "deb" && f.Format != "rpm" {
		return nil
	}
	pkg := filepath.Join(dir, f.Name)
	if fi, err := os.Lstat(pkg); err != nil || !fi.Mode().IsRegular() {
		return fmt.Errorf("the installed package %s is no longer in %s", f.Name, dir)
	}
	if err := update.CheckFile(pkg, f); err != nil {
		return err
	}
	return update.KeepPackage(keptUpdateDir(dir), []byte(pu.Manifest), pu.Signature, f, pkg)
}

// RetainCachePath is the service's file of known object lock dates: in its
// own folder, which only the service account can change (a forged date
// would skip extending a lock).
func RetainCachePath() string {
	return filepath.Join(stateDir(), "retain-cache.json")
}

// SMBSignedPath is the service's file of the SMB servers and accounts whose
// connections were signed (backend.SMBSignedFile).
func SMBSignedPath() string {
	return filepath.Join(stateDir(), "smb-signed.json")
}

// updateKeys are the release keys an update must be signed with (nil:
// update.TrustedKeys; tests replace them).
var updateKeys []string

// signedInstaller returns the signed release entry of the installer an
// update run names: the run must carry the signed list of the agent
// installers of its version, the list must verify with the release keys,
// name the installer, and the version must be newer than the agent's (a
// console must not downgrade agents to an older, signed but vulnerable
// release).
func signedInstaller(run api.Run, own string) (update.File, error) {
	if run.UpdateManifest == "" || run.UpdateManifestSig == "" {
		return update.File{}, fmt.Errorf("the console sent no signed list of the agent installers of %s; update the console to %s or newer (its package carries the list), then update the agent", run.UpdateVersion, "0.56.0")
	}
	if !update.Newer(run.UpdateVersion, strings.TrimSuffix(own, "-legacy")) {
		return update.File{}, fmt.Errorf("version %s is not newer than this agent's %s; agents are not downgraded", run.UpdateVersion, own)
	}
	f, err := update.VerifyAgentInstaller([]byte(run.UpdateManifest), run.UpdateManifestSig, updateKeys, run.UpdateVersion, run.UpdateFile)
	if err != nil {
		return update.File{}, fmt.Errorf("the update was refused: %w", err)
	}
	if err := forThisAgent(f, runtime.GOOS, runtime.GOARCH); err != nil {
		return update.File{}, fmt.Errorf("the update was refused: %w", err)
	}
	return f, nil
}

// agentFormats are the installer formats of the agent of each system.
var agentFormats = map[string][]string{"windows": {"msi"}, "linux": {"deb", "rpm"}, "darwin": {"pkg"}}

// forThisAgent checks that a signed agent installer is one for this
// agent's system and processor (MED 14): the signed list holds the
// installers of every system, and the console only names the file.
func forThisAgent(f update.File, goos, goarch string) error {
	if !slices.Contains(agentFormats[goos], f.Format) {
		return fmt.Errorf("%s is a %s package, not an agent installer for %s", f.Name, f.Format, goos)
	}
	if f.Arch != "" && f.Arch != goarch && (goos != "darwin" || f.Arch != "universal") {
		return fmt.Errorf("%s is for %s processors, this agent runs on %s", f.Name, f.Arch, goarch)
	}
	return nil
}
