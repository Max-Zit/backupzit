// Package agent connects a machine to the management server: it enrolls,
// polls for work and executes backup and restore runs.
package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/fsutil"
	"github.com/max-zit/backupzit/internal/leftover"
	"github.com/max-zit/backupzit/internal/macperm"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/restorer"
	"github.com/max-zit/backupzit/internal/tlsutil"
	"github.com/max-zit/backupzit/internal/vmware"
)

// Config is persisted after enrollment.
type Config struct {
	ServerURL   string `json:"server_url"`
	Fingerprint string `json:"server_fingerprint"`
	AgentUUID   string `json:"agent_uuid"`
	Secret      string `json:"secret"`
	// HideTray is the console's last choice for the Windows tray icon
	// (#146); nil until the console made one.
	HideTray *bool `json:"hide_tray,omitempty"`
}

// DefaultConfigPath is where the service keeps its configuration.
func DefaultConfigPath() string {
	if runtime.GOOS == "windows" {
		pd := os.Getenv("ProgramData")
		if pd == "" {
			pd = `C:\ProgramData`
		}
		return filepath.Join(pd, "backupzit", "agent.json")
	}
	if runtime.GOOS == "darwin" {
		// macOS keeps /etc for the system (a link into /private):
		// system-wide application data belongs in /Library/Application
		// Support, which only root can write to.
		return "/Library/Application Support/BackupZit/agent.json"
	}
	return "/etc/backupzit/agent.json"
}

// LogPath is the agent's log file for a configuration file: with the
// default configuration /var/log/backupzit/agent.log on Linux and
// /Library/Logs/BackupZit/agent.log on macOS (where Console.app lists it),
// otherwise agent.log next to the configuration (C:\ProgramData\backupzit
// on Windows). Rotated files end in .1 to .3.
func LogPath(cfgPath string) string {
	if runtime.GOOS == "darwin" && cfgPath == DefaultConfigPath() {
		return "/Library/Logs/BackupZit/agent.log"
	}
	if runtime.GOOS != "windows" && cfgPath == DefaultConfigPath() {
		return "/var/log/backupzit/agent.log"
	}
	return filepath.Join(filepath.Dir(cfgPath), "agent.log")
}

// TrustConfigDir checks the folder of the default configuration before
// anything in it is read or written (Windows, HIGH 6, see
// trustdir_windows.go): a folder another user made before the agent was
// installed, or a link, is renamed aside unread and a new, protected
// folder is made. It returns the name the old folder got ("" when it was
// the agent's own). Other configuration paths (tests, --config) are left
// as they are.
func TrustConfigDir(cfgPath string) (string, error) {
	if cfgPath != DefaultConfigPath() {
		return "", nil
	}
	return trustDir(filepath.Dir(cfgPath))
}

func LoadConfig(path string) (*Config, error) {
	if _, err := TrustConfigDir(path); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(path) // #nosec G304 -- the agent's own configuration, update or work file
	if err != nil {
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if c.ServerURL == "" || c.AgentUUID == "" || c.Secret == "" {
		return nil, fmt.Errorf("%s: incomplete configuration, enroll the agent again", path)
	}
	return &c, nil
}

func (c *Config) Save(path string) error {
	if _, err := TrustConfigDir(path); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if path == DefaultConfigPath() {
		if err := protectDir(filepath.Dir(path)); err != nil {
			return fmt.Errorf("protect configuration directory: %w", err)
		}
	}
	defer func() {
		if path == DefaultConfigPath() {
			MarkEnrolled()
		}
	}()
	b, err := json.MarshalIndent(c, "", "  ") // #nosec G117 -- the agent's configuration file, written with mode 0600
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// httpClient pins the server certificate by SHA-256 fingerprint. The
// server uses a self-signed certificate, so normal CA validation is
// replaced by the pin obtained at enrollment.
func httpClient(fingerprint string) *http.Client {
	tr := &http.Transport{
		TLSClientConfig:     tlsutil.PinnedConfig(fingerprint),
		Proxy:               http.ProxyFromEnvironment,
		TLSHandshakeTimeout: 15 * time.Second,
	}
	return &http.Client{Transport: tr, Timeout: 60 * time.Second}
}

// reportOSEnv overrides the operating system a macOS agent reports to the
// console. Development aid: a Mac set to e.g. "Debian GNU/Linux 12" is
// handled by a console that does not know macOS agents yet exactly like a
// Linux agent. macOS only: the reported system decides which jobs and
// updates the console offers, and nothing but testing a Mac against an
// older console needs to change it.
const reportOSEnv = "BACKUPZIT_REPORT_OS"

func hostInfo(version string) (hostname, osName, arch string) {
	hostname, _ = os.Hostname()
	return hostname, reportedOS(runtime.GOOS, osDescription(), os.Getenv(reportOSEnv)), runtime.GOARCH
}

// reportedOS is the system the agent reports: the real one, or on macOS
// the override when one is set.
func reportedOS(goos, real, override string) string {
	if v := strings.TrimSpace(override); goos == "darwin" && v != "" {
		return v
	}
	return real
}

// Enroll registers this machine with the server and returns the config to save.
func Enroll(ctx context.Context, serverURL, token, fingerprint, version string) (*Config, error) {
	return enroll(ctx, serverURL, token, fingerprint, version, false)
}

// EnrollRecovery registers a temporary agent running from recovery media.
func EnrollRecovery(ctx context.Context, serverURL, token, fingerprint, version string) (*Config, error) {
	return enroll(ctx, serverURL, token, fingerprint, version, true)
}

func enroll(ctx context.Context, serverURL, token, fingerprint, version string, recovery bool) (*Config, error) {
	serverURL = strings.TrimRight(serverURL, "/")
	if !strings.HasPrefix(serverURL, "https://") {
		return nil, errors.New("server URL must start with https://")
	}
	if !strings.HasPrefix(fingerprint, "SHA256:") {
		return nil, errors.New("server fingerprint must look like SHA256:...")
	}
	host, osName, arch := hostInfo(version)
	c := &Client{cfg: &Config{ServerURL: serverURL, Fingerprint: fingerprint}, http: httpClient(fingerprint)}
	var resp api.EnrollResponse
	req := api.EnrollRequest{Token: token, Hostname: host, OS: osName, Arch: arch, Version: version, Recovery: recovery, UserMode: userMode && !recovery}
	err := c.post(ctx, api.PathEnroll, req, &resp, false)
	if err != nil && errors.Is(err, tlsutil.ErrFingerprintMismatch) {
		// Codes made by consoles before 0.33.6 on their web port (443,
		// another certificate) name that port. The pinned certificate is
		// the agents' port: try it there, still pinned.
		if alt := agentPortURL(serverURL); alt != "" {
			c2 := &Client{cfg: &Config{ServerURL: alt, Fingerprint: fingerprint}, http: httpClient(fingerprint)}
			if err2 := c2.post(ctx, api.PathEnroll, req, &resp, false); err2 == nil {
				serverURL, err = alt, nil
			}
		}
	}
	if err != nil {
		return nil, err
	}
	return &Config{ServerURL: serverURL, Fingerprint: fingerprint, AgentUUID: resp.AgentUUID, Secret: resp.Secret}, nil
}

// Client talks to the management server.
type Client struct {
	cfg  *Config
	http *http.Client
}

func NewClient(cfg *Config) *Client {
	return &Client{cfg: cfg, http: httpClient(cfg.Fingerprint)}
}

// httpStatusError is an answer of the console without an explanation.
type httpStatusError int

func (e httpStatusError) Error() string { return fmt.Sprintf("server: HTTP %d", int(e)) }

func (c *Client) post(ctx context.Context, path string, in, out any, auth bool) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.ServerURL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if auth {
		req.Header.Set("Authorization", "Bearer "+c.cfg.AgentUUID+":"+c.cfg.Secret)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode/100 != 2 {
		var e api.Error
		if json.Unmarshal(b, &e) == nil && e.Error != "" {
			return fmt.Errorf("server: %s", e.Error)
		}
		return httpStatusError(resp.StatusCode)
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

// UnknownToConsole tells whether the console answers that it does not know the
// agent of cfg (it was removed there). No answer, or any other one, is no.
func UnknownToConsole(ctx context.Context, cfg *Config) bool {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// A download that does not exist: the console checks the agent first.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.ServerURL+api.PathDownloadPrefix+"none", nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+cfg.AgentUUID+":"+cfg.Secret)
	resp, err := httpClient(cfg.Fingerprint).Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var e api.Error
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode == http.StatusUnauthorized && json.Unmarshal(b, &e) == nil && e.Error != ""
}

// Agent runs the poll loop.
type Agent struct {
	client  *Client
	log     *slog.Logger
	version string
	// VSS makes files backups read from a snapshot: shadow copies on
	// Windows, an APFS local snapshot on macOS (default on both).
	VSS bool
	// Recovery is set on a recovery medium: the job's commands never run
	// there, the medium only restores (R1).
	Recovery bool
	// InventoryInterval is how often disks are reported (default 15 min).
	InventoryInterval time.Duration
	// RepoStatePath keeps which repositories need an automatic clean-up
	// (autoprune.go); empty: in memory only.
	RepoStatePath string
	repoMu        sync.Mutex
	marks         repoMarks

	mu sync.Mutex
	// running counts the runs in progress (the console may hand out several
	// at once when the agent allows it).
	running int
	// active holds the IDs of the runs in progress, reported with each poll so
	// the console can fail runs this process no longer knows (it restarted).
	active map[int64]bool
	// LogPath is the agent's log file, sent to the console on request.
	LogPath string
	// ConfigPath is the agent's configuration file (empty: the default
	// one); its files are left out of file backups (X2).
	ConfigPath string
	// cancels stops a running run when the console cancels it.
	cancels map[int64]context.CancelFunc
	// userCancelled are the runs among them that a user cancelled (not the
	// job's time limit), for the log's "run finished" line.
	userCancelled map[int64]bool
	// inventoryAt is when the disk inventory was last sent.
	inventoryAt time.Time
	// hv is the hypervisor inventory being read or waiting for a poll
	// (inventory.go).
	hv hypervisorScan
	// relaying is true while the agent reads storage for the console (relay.go).
	relaying bool
	wg       sync.WaitGroup

	localOnce sync.Once
	// machineUUID is the BIOS UUID of this machine (VMware proxies), read once.
	machineOnce sync.Once
	machineUUID string
	ls          *localState

	// instance identifies this agent process; the console sees two
	// machines using one enrollment (a clone) by two live instances.
	instance string

	// checkpointsAt: last look for leftover Hyper-V backup checkpoints.
	checkpointsAt time.Time
	// janitorAt and janitorRunning: the last clean-up of leftovers (S-2);
	// leftoversSent is the list the console got last.
	janitorAt      time.Time
	janitorRunning bool
	leftoversSent  json.RawMessage

	// resourcesAt: when the disks and memory were last reported (#163).
	resourcesAt time.Time

	// tray is where the tray icon setting lives (nil: the registry on
	// Windows; tests set their own).
	tray trayStore
}

func New(cfg *Config, log *slog.Logger, version string) *Agent {
	if log != nil {
		repo.SetLockLog(func(msg string, kv ...any) { log.Warn(msg, kv...) })
	}
	return &Agent{client: NewClient(cfg), log: log, version: version, VSS: readsSnapshots, instance: newInstanceID()}
}

// PollOnce sends one heartbeat and starts a run if one was assigned.
// It returns the server's requested poll interval.
func (a *Agent) PollOnce(ctx context.Context) (time.Duration, error) {
	a.mu.Lock()
	busy, running := a.running > 0, a.running
	active := make([]int64, 0, len(a.active))
	for id := range a.active {
		active = append(active, id)
	}
	invAt := a.inventoryAt
	a.mu.Unlock()
	host, osName, arch := hostInfo(a.version)
	var resp api.PollResponse
	req := api.PollRequest{Hostname: host, OS: osName, Arch: arch, Version: a.version, Busy: busy, Running: running, Parallel: true, IPs: localIPs(), Instance: a.instance, Progress: a.runProgress()}
	req.WantStatus = a.wantStatus()
	req.ConfigurableVMBlocks = true
	req.Runs, req.ReportsRuns = active, true
	req.Relay = true // reads storage for the console (relay.go, 0.61)
	// macOS: the console marks a Mac without Full Disk Access (0.61, #62).
	if fda := macperm.FullDiskAccess(); fda != macperm.NotApplicable {
		req.FullDiskAccess = string(fda)
	}
	// User mode (#161): the console sends only what the agent can run
	// without root; nothing that needs root is tried (the BIOS UUID and the
	// hypervisor are root's to read, and only VM work needs them).
	req.UserMode = userMode
	a.machineOnce.Do(func() {
		if userMode {
			return
		}
		if ids := vmware.MachineUUIDs(); len(ids) > 0 {
			a.machineUUID = ids[0]
		}
	})
	req.MachineUUID = a.machineUUID
	invEvery := a.InventoryInterval
	if invEvery <= 0 {
		invEvery = inventoryInterval
	}
	sendInventory := !busy && time.Since(invAt) > invEvery
	if !busy {
		a.cleanupCheckpoints(ctx)
	}
	a.janitor(ctx)
	if sendInventory {
		req.Disks = a.diskInventory()
		if !userMode && a.scanWanted(invEvery) {
			a.scanHypervisor(ctx)
		}
	}
	hypervisorSent := a.addHypervisor(&req)
	req.Leftovers = a.leftoverReport(sendInventory)
	req.Time = time.Now().UnixMilli()
	req.TrayHidden = a.trayReport()
	req.Resources = a.resourceReport()
	err := a.client.post(ctx, api.PathPoll, req, &resp, true)
	a.recordPoll(err, resp.Status)
	if err != nil {
		return 30 * time.Second, err
	}
	hypervisorSent()
	if sendInventory {
		a.mu.Lock()
		a.inventoryAt, a.hv.asked = time.Now(), false
		a.mu.Unlock()
	}
	if req.Leftovers != nil {
		a.mu.Lock()
		a.leftoversSent = req.Leftovers
		a.mu.Unlock()
	}
	if req.Resources != nil {
		a.mu.Lock()
		a.resourcesAt = time.Now()
		a.mu.Unlock()
	}
	if resp.Relay {
		a.startRelay(ctx)
	}
	a.applyHideTray(resp.HideTray)
	if resp.SendInventory {
		a.inventoryChanged()
		a.pollSoon()
	}
	a.cancelRuns(resp.Cancel, resp.CancelledByUser)
	if resp.Run != nil {
		a.mu.Lock()
		a.running++
		if a.active == nil {
			a.active = map[int64]bool{}
		}
		a.active[resp.Run.ID] = true
		a.mu.Unlock()
		a.wg.Add(1)
		go func(run api.Run) {
			defer a.wg.Done()
			a.execute(ctx, run)
			a.mu.Lock()
			a.running--
			delete(a.active, run.ID)
			if strings.HasPrefix(run.Kind, "vm-") {
				// Guests may have come or gone: the console sees them at
				// the next idle poll, not after up to 15 minutes.
				a.inventoryAt, a.hv.asked = time.Time{}, false
			}
			a.mu.Unlock()
		}(*resp.Run)
		// Ask again at once: the console may hand out another run.
		a.pollSoon()
	}
	iv := time.Duration(resp.PollIntervalSec) * time.Second
	if iv <= 0 {
		iv = 30 * time.Second
	}
	return iv, nil
}

// cancelRuns stops the running runs the console lists, remembering which a
// user cancelled (byUser; the others are over their job's time limit, and
// a console before 0.64 tells none).
func (a *Agent) cancelRuns(ids, byUser []int64) {
	for _, id := range ids {
		a.mu.Lock()
		stop := a.cancels[id]
		if stop != nil && slices.Contains(byUser, id) {
			if a.userCancelled == nil {
				a.userCancelled = map[int64]bool{}
			}
			a.userCancelled[id] = true
		}
		a.mu.Unlock()
		if stop != nil {
			a.log.Info("run cancelled in the console", "run", id)
			stop()
		}
	}
}

// Wait blocks until running work has finished.
func (a *Agent) Wait() { a.wg.Wait() }

// failedPollPause is the shortest wait after a failed poll. A variable for
// tests.
var failedPollPause = 5 * time.Second

// Run polls until ctx is cancelled. While a run is in progress, polling
// continues as a heartbeat.
func (a *Agent) Run(ctx context.Context) {
	a.log.Info("agent started", "server", a.client.cfg.ServerURL, "version", a.version)
	// After an update from the console: keep its package for a rollback of
	// the next one (#133; deb and rpm in root's own update folder).
	if dir := updateDir(); !userMode && rootOwnedDir(dir) {
		if err := keepUpdatedPackage(dir, a.version, updateKeys, runtime.GOOS, runtime.GOARCH); err != nil {
			a.log.Warn("keep the package of the update", "err", err)
		}
	}
	failed := 0
	for {
		iv, err := a.PollOnce(ctx)
		switch {
		case err != nil && ctx.Err() == nil:
			a.log.Warn("poll failed", "err", err)
			failed++
		case err == nil && failed > 0:
			a.log.Info("connected to the console again", "failed_polls", failed)
			failed = 0
		}
		a.mu.Lock()
		if a.running > 0 && iv > 15*time.Second {
			iv = 15 * time.Second
		}
		a.mu.Unlock()
		if err != nil {
			// Whatever asks for an early poll: a console or DNS server that is
			// down must not be asked again without a pause (#205).
			select {
			case <-ctx.Done():
			case <-time.After(failedPollPause):
				iv -= failedPollPause
			}
		}
		select {
		case <-ctx.Done():
			a.Wait()
			return
		case <-time.After(iv):
		case <-a.local().pollNow:
		}
	}
}

func (a *Agent) execute(ctx context.Context, run api.Run) {
	ctx = withRunID(ctx, run.ID)
	ctx, repoCreated := watchRepoCreated(ctx)
	ctx = leftover.WithRun(ctx, run.ID) // what the run creates on a hypervisor is recorded with it
	a.log.Info("run started", "run", run.ID, "kind", run.Kind, "job", run.JobName)
	if run.ForeignCapped {
		// The console named only the newest imported backups (X7).
		a.log.Warn("the repository holds more imported backups than the console names; older ones may count as the job's own if their job tag matches",
			"run", run.ID, "named", len(run.ForeignSnapshots))
	}
	a.runStarted(run)
	// The console can cancel the run; the command after the backup still runs
	// (with the agent's context), e.g. to restart services stopped before.
	parent := ctx
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	a.mu.Lock()
	if a.cancels == nil {
		a.cancels = map[int64]context.CancelFunc{}
	}
	a.cancels[run.ID] = stop
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.cancels, run.ID)
		delete(a.userCancelled, run.ID)
		a.mu.Unlock()
	}()
	var res api.RunResult
	var after func() // runs once the result is reported
	if run.Limit != nil {
		limit := run.Limit
		ctx = backend.WithLimiter(ctx, backend.NewLimiter(func() int64 {
			if limit.Active(time.Now().Hour()) {
				return limit.BytesPerSec
			}
			return 0
		}))
	}
	kind := run.Kind
	var commands []api.CommandResult
	// User mode (#161): what needs root is refused before anything runs,
	// the job's commands included.
	refused := userModeRefusal(run)
	if refused == "" {
		refused = a.recoveryRefusal(run)
	}
	if refused != "" {
		res = api.RunResult{Status: api.StatusFailed, Message: refused}
		kind = ""
	}
	if refused == "" && run.PreCommand != "" && backupKind(run.Kind) {
		out, err := a.jobCommand(ctx, run, "pre", run.PreCommand, "")
		commands = append(commands, commandResult("pre", out, err))
		if err != nil {
			res = api.RunResult{Status: api.StatusFailed, Message: "The command before the backup failed (" + err.Error() + "); the backup did not run", Errors: commandOutput(out)}
			kind = "" // skip the backup
		}
	}
	// A backup that does not finish leaves data in its repository: the next
	// successful one there frees it (autoprune.go).
	writes := writesRepo(kind)
	if writes {
		a.repoStarted(run)
	}
	switch kind {
	case "":
		// The command before the backup failed, or user mode refused the run.
	case api.KindBackup:
		res = a.backup(ctx, run)
	case api.KindRestore:
		res = a.restore(ctx, run)
	case api.KindM365Restore:
		res = a.m365Restore(ctx, run)
	case api.KindImageBackup:
		res = a.imageBackup(ctx, run)
	case api.KindImageFileRestore:
		res = a.imageFileRestore(ctx, run)
	case api.KindCopy:
		res = a.copyRun(ctx, run)
	case api.KindVerify:
		res = a.verifyRun(ctx, run)
	case api.KindSystemBackup:
		res = a.systemBackup(ctx, run)
	case api.KindSystemRestore:
		res = a.systemRestore(ctx, run)
	case api.KindVMFileRestore:
		res = a.vmFileRestore(ctx, run)
	case api.KindAgentUpdate:
		res, after = a.selfUpdate(ctx, run)
	case api.KindAgentLog:
		res = a.sendLog(ctx, run)
	case api.KindAgentUninstall:
		res, after = a.uninstall()
	case api.KindRepoCheck:
		res = a.repoCheck(ctx, run)
	case api.KindRepoRepair:
		res = a.repoRepair(ctx, run)
	case api.KindRepoScan:
		res = a.repoScan(ctx, run)
	case api.KindRecover:
		res = a.recoverRun(ctx, run)
	case api.KindTargetTest:
		res = a.targetTest(ctx, run)
	case api.KindLeftoverCleanup:
		res = a.leftoverCleanup(ctx, run)
	case api.KindVMwareProbe:
		res = a.vmwareProbe(ctx, run)
	case api.KindVMBackup:
		res = a.vmBackup(ctx, run)
	case api.KindVMRestore:
		res = a.vmRestore(ctx, run)
		a.inventoryChanged() // guest list changed
	case api.KindSQLBackup, api.KindSQLLog:
		res = a.sqlBackup(ctx, run)
	case api.KindSQLRestore:
		res = a.sqlRestore(ctx, run)
	case api.KindVMReplica, api.KindVMReplicaStart:
		res = a.vmReplica(ctx, run)
		a.inventoryChanged()
	case api.KindVMInstant, api.KindVMInstantFinish, api.KindVMInstantDiscard:
		res = a.vmInstant(ctx, run)
		a.inventoryChanged()
	case api.KindImageRestore:
		res = a.imageRestore(ctx, run)
		a.inventoryChanged() // disk layout changed
	default:
		res = api.RunResult{Status: api.StatusFailed, Message: "unsupported run kind " + run.Kind}
	}
	if writes {
		a.repoFinished(run, res.Status)
	}
	if refused == "" && run.PostCommand != "" && backupKind(run.Kind) {
		// Runs also after failures, e.g. to restart services the command
		// before the backup stopped.
		out, err := a.jobCommand(parent, run, "post", run.PostCommand, res.Status)
		commands = append(commands, commandResult("post", out, err))
		if err != nil {
			if res.Status == api.StatusSuccess {
				res.Status = api.StatusWarning
			}
			res.Message = strings.TrimSpace(res.Message + ". The command after the backup failed (" + err.Error() + ")")
			res.Errors = append(res.Errors, commandOutput(out)...)
		}
	}
	res.Commands = commands
	if run.RepoHasBackups && repoCreated.Load() {
		noteNewRepo(&res)
	}
	if strings.HasPrefix(run.Repository.URL, "usb://") && res.Status != api.StatusFailed && (run.Kind == api.KindBackup || run.Kind == api.KindImageBackup || run.Kind == api.KindVMBackup || run.Kind == api.KindSystemBackup || run.Kind == api.KindCopy) {
		// Record which of the rotating disks holds this backup.
		if _, loc, err := backend.ResolveUSB(run.Repository.URL); err == nil {
			res.RepoURL = loc
			res.Message = strings.TrimSpace("Disk " + backend.USBLabel(loc) + ". " + res.Message)
		}
	}
	if backupKind(run.Kind) && (res.Status == api.StatusSuccess || res.Status == api.StatusWarning) {
		noteLocalTarget(&res, run.Repository.URL)
	}
	// The agent's own context ends when the service stops (shutdown,
	// reboot, update): say so instead of a bare "context canceled".
	if res.Status == api.StatusFailed && parent.Err() != nil && strings.Contains(res.Message, context.Canceled.Error()) {
		res.Message = agentStoppedMessage
	}
	logStatus := res.Status
	a.mu.Lock()
	byUser := a.userCancelled[run.ID]
	a.mu.Unlock()
	if res.Status == api.StatusFailed && ctx.Err() != nil && parent.Err() == nil && byUser {
		// Cancelled by a user in the console, which shows it so (#86). The
		// result stays failed: the console sets cancelled itself, older
		// consoles included. A stop for the job's time limit stays failed,
		// as in the console.
		logStatus = api.StatusCancelled
	}
	a.log.Info("run finished", "run", run.ID, "status", logStatus, "message", res.Message, "errors", len(res.Errors))
	// The errors of the run, as many as the console gets: a warning such as
	// a VM's checkpoint was in the console but not in the log (#86).
	for _, e := range trimResult(res).Errors {
		a.log.Warn("run error", "run", run.ID, "error", e)
	}
	a.addRemoved(run, &res)
	a.runFinished(run.ID, res)
	if a.report(parent, run, res, after) {
		a.removedReported(run, res)
	}
}

// reportRetryWait is the first pause between two attempts to report a
// result; it grows with each attempt (tests shorten it).
var reportRetryWait = 3 * time.Second

// report sends a run's result to the console and then runs after (the
// update's or uninstall's installer), if any. It tells whether the console
// has the result, or ended the run before and took from it what was removed
// (not for rotating USB disks: which one it was the console does not know then).
func (a *Agent) report(parent context.Context, run api.Run, res api.RunResult, after func()) bool {
	// Report with a fresh context: the result must reach the server even
	// when the agent is shutting down. Retry for a while on network errors:
	// for two hours while the agent runs (the console may be restarting or
	// updating its appliance; it still takes the result), for a minute when
	// the agent itself is stopping.
	stopping := parent.Err() != nil
	deadline := time.Now().Add(2 * time.Hour)
	if stopping {
		deadline = time.Now().Add(time.Minute)
	}
	trimmed := false
	// sent: an earlier attempt may have reached the console although its
	// answer never came back (a timeout, a cut connection).
	sent := false
	for i := 0; time.Now().Before(deadline); i++ {
		rctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := a.client.post(rctx, fmt.Sprintf("%s%d/finish", api.PathRunsPrefix, run.ID), res, nil, true)
		cancel()
		if err == nil {
			if after != nil {
				after()
			}
			return true
		}
		a.log.Warn("report run result", "run", run.ID, "err", err)
		if after != nil && sent && storedBefore(run.Kind, err) {
			// The console stored the earlier report and only its answer was
			// lost: it now refuses the repeat because the run is finished
			// (or, after an uninstall, because it removed the agent). The
			// update or uninstall it has recorded as done still happens,
			// once (LOW 3); before, the agent stayed as it was.
			a.log.Info("the console already has the result (the answer to an earlier report was lost); going ahead", "run", run.ID, "kind", run.Kind)
			after()
			return true
		}
		sent = sent || mayHaveArrived(err)
		if strings.Contains(err.Error(), "not found or not running") {
			return !strings.HasPrefix(run.Repository.URL, "usb://")
		}
		// The console refused the result itself (too large, not readable):
		// once more with the long lists cut, then give up (the console marks
		// the run failed) instead of keeping the job blocked for hours.
		if strings.Contains(err.Error(), "server: invalid request") {
			if trimmed {
				return false
			}
			trimmed = true
			res = trimResult(res)
			continue
		}
		// The service is stopping (update, reboot): a minute more at most,
		// so the stop does not wait for hours.
		if !stopping && parent.Err() != nil {
			stopping = true
			if soon := time.Now().Add(time.Minute); soon.Before(deadline) {
				deadline = soon
			}
		}
		wait := min(time.Duration(i+1)*reportRetryWait, time.Minute)
		if stopping {
			time.Sleep(min(wait, 10*time.Second))
			continue
		}
		select {
		case <-time.After(wait):
		case <-parent.Done():
		}
	}
	return false
}

// mayHaveArrived tells whether a failed report may still have reached the
// console: it was sent, but no answer came (a timeout, a cut connection).
// Not when the console answered with an error, nor when no connection was
// made (refused, no such host).
func mayHaveArrived(err error) bool {
	if err == nil || strings.HasPrefix(err.Error(), "server: ") {
		return false
	}
	var oe *net.OpError
	return !errors.As(err, &oe) || oe.Op != "dial"
}

// storedBefore tells whether the console's refusal of a repeated report
// means that it stored an earlier one: the run is no longer running (404),
// or, for an uninstall, the console removed the agent with it (401).
func storedBefore(kind string, err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "not found or not running") ||
		(kind == api.KindAgentUninstall && strings.Contains(msg, "server: unknown agent"))
}

// trimResult shortens what can make a run result too large for the console.
func trimResult(res api.RunResult) api.RunResult {
	if len(res.Errors) > 100 {
		res.Errors = append(res.Errors[:100:100], fmt.Sprintf("... and %d more", len(res.Errors)-100))
	}
	if len(res.Message) > 4000 {
		res.Message = res.Message[:4000] + " …"
	}
	return res
}

// backendOptions are the credentials of rs for backend.Open. An SFTP key
// is written to a temporary file for the SFTP client; cleanup removes it
// once the storage is closed.
func backendOptions(rs api.Repository) (opts backend.Options, cleanup func(), err error) {
	opts = backend.Options{SFTPPassword: rs.SFTPPassword, SFTPHostKey: rs.SFTPHostKey,
		S3AccessKey: rs.S3AccessKey, S3SecretKey: rs.S3SecretKey, S3Region: rs.S3Region, S3LockDays: rs.S3LockDays,
		SMBPassword: rs.SMBPassword, SMBDomain: rs.SMBDomain,
		HardenedKey: rs.HardenedKey, HardenedFingerprint: rs.HardenedFingerprint,
		AzureKey: rs.AzureKey, AzureSAS: rs.AzureSAS, Uploads: rs.Uploads}
	cleanup = func() {}
	if rs.SFTPKey != "" {
		f, err := os.CreateTemp("", "bz-key-*")
		if err != nil {
			return opts, nil, err
		}
		_, _ = f.Write([]byte(rs.SFTPKey))
		_ = f.Close()
		opts.SFTPKeyFile = f.Name()
		cleanup = func() { _ = os.Remove(f.Name()) }
	}
	return opts, cleanup, nil
}

// initMu: the runs of this agent create repositories one at a time.
var initMu sync.Mutex

// initRepo creates the repository at be, or opens it when another run of
// this agent has created it meanwhile: two first runs at the same time into
// new storage would each write a master key and a configuration, and the
// data of one of them could not be read again.
func initRepo(ctx context.Context, be backend.Backend, password string) (*repo.Repository, error) {
	initMu.Lock()
	defer initMu.Unlock()
	r, err := repo.Open(ctx, be, repo.Password(password))
	if errors.Is(err, repo.ErrNotInitialized) {
		return repo.Init(ctx, be, repo.Password(password), repo.Settle(initSettle))
	}
	return r, err
}

// initSettle: agents of other computers may create the same repository at
// this moment (a variable for tests).
var initSettle = 3 * time.Second

func (a *Agent) openRepo(ctx context.Context, rs api.Repository, create bool) (*repo.Repository, func(), error) {
	opts, cleanup, err := backendOptions(rs)
	if err != nil {
		return nil, nil, err
	}
	be, err := backend.Open(ctx, rs.URL, opts)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	// Uploads honor the speed limit of the run (backend.WithLimiter).
	be = backend.Throttle(be)
	r, err := repo.Open(ctx, be, repo.Password(rs.Password), repo.IndexProgress(a.indexProgress(be.Location())))
	if errors.Is(err, repo.ErrNotInitialized) && create {
		if r, err = initRepo(ctx, be, rs.Password); err == nil {
			noteRepoCreated(ctx)
		}
	}
	if err != nil {
		_ = be.Close()
		cleanup()
		return nil, nil, err
	}
	if rs.Compression != "" {
		if err := r.SetCompression(rs.Compression); err != nil {
			a.log.Warn("compression level ignored", "err", err)
		}
	}
	if err := r.SetVMBlockSizeKiB(rs.VMBlockSizeKiB); err != nil {
		_ = r.Close()
		cleanup()
		return nil, nil, err
	}
	return r, func() { _ = r.Close(); cleanup() }, nil
}

func failed(err error) api.RunResult {
	msg := err.Error()
	// SFTP servers answer a full disk or quota with a bare "Failure".
	if m := strings.ToLower(msg); strings.Contains(m, "ssh_fx_failure") || strings.Contains(m, "no space left") || strings.Contains(m, "quota exceeded") {
		msg += " (the storage may be full or over its quota)"
	}
	return api.RunResult{Status: api.StatusFailed, Message: msg}
}

func (a *Agent) backup(ctx context.Context, run api.Run) api.RunResult {
	if run.M365 != nil {
		return a.m365Backup(ctx, run)
	}
	// A job saved before the console cleaned its lines may still hold the
	// invisible characters of a copied path (#188).
	run.Paths, run.Excludes = cleanSources(run.Paths), cleanExcludes(run.Excludes)
	if run.NAS != nil {
		return a.withNAS(ctx, run, false, func(paths []string) api.RunResult {
			return a.backupPaths(ctx, run, paths, false, false, "", nil)
		})
	}
	// {users} and wildcards become the folders that exist now, so new users
	// and new folders are included without editing the job.
	paths, unmatched := fsutil.ExpandSources(run.Paths)
	// A plain path that does not exist (a folder deleted, a drive not
	// connected) is left out like a pattern that matched nothing, instead of
	// failing the whole backup (#188).
	paths, missing := existingSources(paths)
	paths, kernel := kernelSources(longPaths(paths), runtime.GOOS)
	var notes []string
	if len(unmatched) > 0 {
		notes = append(notes, "Nothing matched "+strings.Join(unmatched, ", ")+".")
	}
	if len(missing) > 0 {
		notes = append(notes, "Not found, so not backed up: "+strings.Join(missing, ", ")+".")
		a.log.Warn("backup: sources not found", "run", run.ID, "paths", strings.Join(missing, ", "))
	}
	if len(kernel) > 0 {
		a.log.Warn("backup: sources below /proc or /sys left out", "run", run.ID, "paths", strings.Join(kernel, ", "))
	}
	if len(paths) == 0 {
		return api.RunResult{Status: api.StatusFailed, Message: "Nothing to back up: no folder or file matches " + strings.Join(slices.Concat(unmatched, missing, kernel), ", ")}
	}
	// Those a pattern (/*/*) found are left out like below any other folder;
	// one the job names is told.
	kernel = slices.DeleteFunc(kernel, func(p string) bool {
		return !slices.ContainsFunc(run.Paths, func(s string) bool { return filepath.Clean(s) == filepath.Clean(p) })
	})
	if len(kernel) > 0 {
		notes = append(notes, "Not backed up, because /proc and /sys only show the running system: "+strings.Join(kernel, ", ")+". Name the real folder instead.")
	}
	var skipped []string
	for _, u := range unmatched {
		if unmatchedWarns([]string{u}) {
			skipped = append(skipped, u)
		}
	}
	skipped = append(append(skipped, missing...), kernel...)
	useVSS, required := vssChoice(run.VSSMode, a.VSS, runtime.GOOS)
	res := a.backupPaths(ctx, run, a.withPVEConfigCopy(paths), useVSS, required, strings.Join(notes, " "), skipped)
	if res.Status == api.StatusSuccess && len(skipped) > 0 {
		// A drive gone or a folder renamed: a source the job names matched
		// nothing or is not there. Not a plain success, or the data stops
		// being backed up without anyone told (0.70 review L6).
		res.Status = api.StatusWarning
	}
	return res
}

// checkFoundSource checks the links above the sources that a pattern found
// (fsutil.CheckSourceLinks). Paths the job names in full are the
// administrator's choice.
func checkFoundSource(named []string) func(p, read string) error {
	if !slices.ContainsFunc(named, fsutil.IsPattern) {
		return nil
	}
	return func(p, read string) error {
		if slices.ContainsFunc(named, func(n string) bool {
			return !fsutil.IsPattern(n) && strings.EqualFold(filepath.Clean(fsutil.LongPath(n)), filepath.Clean(p))
		}) {
			return nil
		}
		return fsutil.CheckSourceLinks(p, read)
	}
}

// longPaths writes the sources with their long names on Windows
// (C:\PROGRA~3\backupzit → C:\ProgramData\backupzit), so that the backup
// records the real names and its own configuration is left out by name
// (X2) also when a job names it by 8.3 short names. A source named twice
// that way is backed up once.
func longPaths(paths []string) []string {
	out := make([]string, 0, len(paths))
	seen := map[string]bool{}
	for _, p := range paths {
		p = fsutil.LongPath(p)
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

// unmatchedWarns tells whether sources that matched nothing make the run a
// warning: wildcards and missing paths do, {users} alone does not (a server
// may have no user folders).
func unmatchedWarns(unmatched []string) bool {
	for _, u := range unmatched {
		if !strings.Contains(u, "{users}") {
			return true
		}
	}
	return false
}

// vssChoice applies the job's VSS mode (#90) to files backups on Windows:
// "required" fails the backup when a source cannot be read from a
// snapshot, "disabled" reads every file live, without a warning. Elsewhere
// (the APFS snapshot of macOS) and for "" the agent's default stays.
func vssChoice(mode string, def bool, goos string) (useVSS, required bool) {
	if goos != "windows" {
		return def, false
	}
	switch mode {
	case api.VSSDisabled:
		return false, false
	case api.VSSRequired:
		return true, true
	}
	return def, false
}

// backupPaths backs up local paths (or those of a mounted NAS share). note
// is added to the message of the result. vssRequired fails the backup when
// a source cannot be read from a snapshot. skipped lists the sources of
// the job that were left out (a pattern that matched nothing, a path not
// found): the job's retention does not run when it would remove an older
// backup that holds one of them (G1, X1), nor one that holds a source that
// could not be read now.
func (a *Agent) backupPaths(ctx context.Context, run api.Run, paths []string, useVSS, vssRequired bool, note string, skipped []string) api.RunResult {
	r, closeRepo, err := a.openRepo(ctx, run.Repository, true)
	if err != nil {
		return failed(fmt.Errorf("open repository: %w", err))
	}
	defer closeRepo()
	lock, err := r.Lock(ctx, false, lockWait)
	if err != nil {
		return failed(err)
	}
	defer lock.Unlock()
	var warns, unreadable, changed, vanished []string
	notes := a.startRecoverNotes(r, run, paths)
	sn, err := archiver.Run(ctx, r, archiver.Options{
		FolderDone:  notes.folderDone,
		Paths:       paths,
		Excludes:    append(slices.Clip(run.Excludes), a.ownConfigExcludes()...),
		Version:     a.version,
		Tags:        []string{fmt.Sprintf("run:%d", run.ID), jobTag(run.JobID)},
		SkipParent:  foreignFilter(run),
		VSS:         useVSS,
		VSSRequired: vssRequired,
		FileReaders: run.FileReaders,
		Counted:     a.counter(ctx, run),
		Progress: func(p string, s *repo.SnapshotStats) {
			a.progressPath(ctx, p)
			a.progressScanned(ctx, s.BytesRead, 0, s.Files, s.Bytes)
		},
		Warn: func(msg string) {
			a.log.Warn("backup", "run", run.ID, "msg", msg)
			warns = append(warns, msg)
		},
		SourceUnreadable: func(p string, _ error) { unreadable = append(unreadable, p) },
		CheckSource:      checkFoundSource(run.Paths),
		ChangedWhileRead: func(p string) {
			if len(changed) < maxChangedNames {
				changed = append(changed, p)
			}
		},
		Vanished: func(p string) {
			if len(vanished) < maxChangedNames {
				vanished = append(vanished, p)
			}
		},
	})
	if err != nil {
		res := failed(err)
		notes.finish(ctx, &res, false)
		return res
	}
	notes.finish(ctx, &api.RunResult{}, true)
	stats, _ := json.Marshal(sn.Stats)
	res := api.RunResult{Status: api.StatusSuccess, SnapshotID: sn.ID.String(), Stats: stats, Errors: sn.Stats.Errors}
	if len(sn.VSSVolumes) > 0 {
		res.Message = snapshotMessage(sn.VSSVolumes)
	}
	if sn.Stats.CloudOnlyFiles > 0 {
		// Their content is missing from the backup: a warning, but
		// apart from the read errors, with what to do.
		res.Status = api.StatusWarning
		res.Message = strings.TrimSpace(cloudOnlyMessage(runtime.GOOS, sn.Stats) + " " + res.Message)
	}
	if len(sn.Stats.Errors) > 0 {
		res.Status = api.StatusWarning
		res.Message = strings.TrimSpace(fmt.Sprintf("%d files or folders could not be read. %s", len(sn.Stats.Errors), res.Message))
	}
	if run.NAS == nil {
		// Local files only: a share's access does not depend on it.
		if w := permissionWarning(paths); w != "" {
			res.Status = api.StatusWarning
			res.Message = strings.TrimSpace(w + " " + res.Message)
		}
	}
	if len(warns) > 0 {
		res.Status = api.StatusWarning
		res.Message = strings.TrimSpace(strings.Join(warns, ". ") + ". " + res.Message)
	}
	if n := sn.Stats.FilesChangedWhileRead; n > 0 {
		// Growing log files change all the time: a note, no warning (G4).
		a.log.Info("backup: files changed while they were read", "run", run.ID, "count", n, "first", strings.Join(changed, ", "))
		res.Message = addSentence(res.Message, changedMessage(n))
	}
	if n := sn.Stats.FilesVanished; n > 0 {
		// Mail and temporary files come and go: a note, no warning (#219).
		a.log.Info("backup: files were deleted or renamed before they were read", "run", run.ID, "count", n, "first", strings.Join(vanished, ", "))
		res.Message = addSentence(res.Message, vanishedMessage(n))
	}
	res.Message = strings.TrimSpace(res.Message + " " + note)
	if (len(skipped) > 0 || len(unreadable) > 0) && run.Retention != nil && !run.Retention.Empty() &&
		a.retentionDropsSources(ctx, r, withOwnOrigin(run, sn.ID.String()), skipped, unreadable) {
		// A source of the job is missing from this backup: with a drive gone
		// for longer than the job keeps backups, retention would remove
		// every backup that holds it (G1). The older backups stay, as after
		// a SQL backup with a missing database; the locks of immutable
		// storage are still extended, then for every backup of the job.
		// A source no backup of the job holds (a folder only some agents of
		// the job have) keeps nothing: retention runs as before 0.78 (X1).
		// Errors of single files and folders below a source do not stop
		// retention.
		if len(unreadable) > 0 {
			a.log.Warn("backup: sources could not be read, retention skipped", "run", run.ID, "paths", strings.Join(unreadable, ", "))
		}
		run.Retention = nil
		run.AutoPrune = false // nothing is deleted after it
		res.Message = addSentence(res.Message, "Older backups were kept: a source of the job could not be read")
	}
	_ = lock.Unlock() // retention needs an exclusive lock
	return a.withRetention(ctx, r, run, res)
}

// maxChangedNames is how many of the files changed or gone while they were read
// the agent log names.
const maxChangedNames = 10

// changedMessage is the note of a backup with files that changed while
// they were read (G4).
func changedMessage(n uint64) string {
	if n == 1 {
		return "1 file changed while it was read; it may be inconsistent."
	}
	return fmt.Sprintf("%d files changed while they were read; they may be inconsistent.", n)
}

// vanishedMessage tells how many files were deleted or renamed before the
// backup could read them.
func vanishedMessage(n uint64) string {
	if n == 1 {
		return "1 file was deleted or renamed while the backup ran."
	}
	return fmt.Sprintf("%d files were deleted or renamed while the backup ran.", n)
}

// addSentence adds s to a run message, with one full stop between them.
func addSentence(msg, s string) string {
	if msg = strings.TrimSpace(msg); msg == "" {
		return s
	}
	return strings.TrimSuffix(msg, ".") + ". " + s
}

func (a *Agent) restore(ctx context.Context, run api.Run) api.RunResult {
	if run.NAS != nil && run.RestoreTarget == "" && run.RestoreNew == nil {
		// Back to the share: mount it where the backup read it, writable.
		share := api.Run{ID: run.ID, NAS: wholeShare(run.NAS)}
		return a.withNAS(ctx, share, true, func(paths []string) api.RunResult { return a.restoreFiles(ctx, run, paths[0]) })
	}
	return a.restoreFiles(ctx, run, "")
}

// restoreFiles restores files of a backup; share is where the network share
// of a restore to its original location is connected ("": none is).
func (a *Agent) restoreFiles(ctx context.Context, run api.Run, share string) api.RunResult {
	r, closeRepo, err := a.openRepo(ctx, run.Repository, false)
	if err != nil {
		return failed(fmt.Errorf("open repository: %w", err))
	}
	defer closeRepo()
	lock, err := r.Lock(ctx, false, lockWait)
	if err != nil {
		return failed(err)
	}
	defer lock.Unlock()
	sn, err := r.LoadSnapshot(ctx, run.SnapshotID)
	if err != nil {
		return failed(err)
	}
	if run.FilesOnly && (len(sn.Images) > 0 || len(sn.Guests) > 0) {
		return failed(errors.New("this copy holds disk images, not files: restore it with the command line agent (see Documentation)"))
	}
	if run.RestoreNew != nil {
		return a.restoreNew(ctx, r, sn, run)
	}
	if run.RestoreTarget == "" {
		if err := checkShareRestore(sn.Paths, run.Includes, share); err != nil {
			return failed(err)
		}
	}
	// The size is known when the whole backup is restored; a part shows
	// the bytes and files restored so far.
	var total uint64
	if len(run.Includes) == 0 {
		total = sn.Stats.Bytes
	}
	st, err := restorer.Run(ctx, r, sn, restorer.Options{
		Target:  run.RestoreTarget,
		Include: run.Includes,
		Verify:  run.Verify,
		// Backups made before 0.71 hold agent.json (X2).
		SkipAgentConfig: true,
		// Into a folder or on another computer: no setuid/setgid, no
		// device nodes (0.78 review S4).
		Elsewhere: run.RestoreTarget != "" || run.RestoreOtherAgent,
		// Stops at once when a target file system is too small (#163).
		CheckSpace: true,
		Progress: func(_ string, s *restorer.Stats) {
			a.progress(ctx, s.Bytes, max(total, s.Bytes), s.Files)
		},
	})
	if err != nil {
		return failed(err)
	}
	stats, _ := json.Marshal(st)
	res := api.RunResult{Status: api.StatusSuccess, Stats: stats, Errors: st.Errors}
	if len(st.Errors) > 0 {
		res.Status = api.StatusWarning
		res.Message = fmt.Sprintf("%d items could not be restored", len(st.Errors))
	}
	res.Message = strings.TrimSpace(res.Message + " " + elsewhereMessage(st))
	return res
}

// elsewhereMessage tells what a restore into a folder or on another
// computer left out (0.78 review S4): device nodes, and the setuid/setgid
// bits and file capabilities of programs (X4). A machine set up again and
// enrolled anew is another computer too, so it is said, not silent.
func elsewhereMessage(st *restorer.Stats) string {
	var out []string
	if st.DevicesSkipped > 0 {
		out = append(out, fmt.Sprintf("%d device nodes were not restored (restore into a folder or on another computer).", st.DevicesSkipped))
	}
	if n := st.PrivilegesRemoved; n > 0 {
		what := fmt.Sprintf("%d programs were", n)
		if n == 1 {
			what = "1 program was"
		}
		out = append(out, what+" restored without set-user-ID/set-group-ID bits or file capabilities (restore into a folder or on another computer); set them again where needed, e.g. for sudo, passwd or ping.")
	}
	return strings.Join(out, " ")
}

// FetchFingerprint connects to serverURL and returns the fingerprint of the
// certificate it presents, for trust-on-first-use confirmation by a human.
func FetchFingerprint(ctx context.Context, serverURL string) (string, error) {
	u := strings.TrimPrefix(strings.TrimRight(serverURL, "/"), "https://")
	if !strings.Contains(u, ":") {
		u += ":443"
	}
	return tlsutil.FetchFingerprint(ctx, u)
}

// SecureConfigDir restricts access to the directory of the default
// configuration to administrators. The service calls it on start, which
// also fixes installations made by older versions.
func SecureConfigDir(path string) error {
	if path != DefaultConfigPath() {
		return nil
	}
	if _, err := TrustConfigDir(path); err != nil {
		return err
	}
	return protectDir(filepath.Dir(path))
}

// pendingEnrollment is kept when an installer could not reach the console;
// the service retries until enrollment succeeds.
type pendingEnrollment struct {
	Server, Token, Fingerprint string
}

func pendingPath(cfgPath string) string {
	return filepath.Join(filepath.Dir(cfgPath), "pending-enrollment.json")
}

// SavePendingEnrollment stores enrollment data for later retries.
func SavePendingEnrollment(cfgPath, server, token, fingerprint string) error {
	if _, err := TrustConfigDir(cfgPath); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		return err
	}
	if err := SecureConfigDir(cfgPath); err != nil {
		return err
	}
	b, _ := json.Marshal(pendingEnrollment{server, token, fingerprint})
	return os.WriteFile(pendingPath(cfgPath), b, 0o600)
}

// ForgetPendingEnrollment deletes an enrollment that waits for its console.
func ForgetPendingEnrollment(cfgPath string) error {
	if err := os.Remove(pendingPath(cfgPath)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// TryPendingEnrollment enrolls with stored data if there is any. It returns
// true when the agent is now enrolled.
func TryPendingEnrollment(ctx context.Context, cfgPath, version string) (bool, error) {
	// A pending enrollment planted in a folder that is not the agent's own
	// would enroll the agent with another console.
	if _, err := TrustConfigDir(cfgPath); err != nil {
		return false, err
	}
	b, err := os.ReadFile(pendingPath(cfgPath))
	if err != nil {
		return false, nil
	}
	var p pendingEnrollment
	if err := json.Unmarshal(b, &p); err != nil {
		_ = os.Remove(pendingPath(cfgPath))
		return false, err
	}
	cfg, err := Enroll(ctx, p.Server, p.Token, p.Fingerprint, version)
	if err != nil {
		return false, err
	}
	if err := cfg.Save(cfgPath); err != nil {
		return false, err
	}
	_ = os.Remove(pendingPath(cfgPath))
	return true, nil
}

// localIPs lists this machine's addresses for the console (no loopback or
// link-local addresses).
func localIPs() []string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var out []string
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok || ipn.IP.IsLoopback() || ipn.IP.IsLinkLocalUnicast() || ipn.IP.IsMulticast() {
			continue
		}
		out = append(out, ipn.IP.String())
	}
	return out
}

// ProbeServer checks that a console answers at serverURL with the pinned
// certificate (any HTTP response counts).
func ProbeServer(ctx context.Context, serverURL, fingerprint string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(serverURL, "/")+"/login", nil)
	if err != nil {
		return err
	}
	resp, err := httpClient(fingerprint).Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}

// newInstanceID is a random identifier of this agent process.
func newInstanceID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// PendingServer is the console of a stored, not yet completed enrollment
// ("" if there is none).
func PendingServer(cfgPath string) string {
	if _, err := TrustConfigDir(cfgPath); err != nil {
		return ""
	}
	b, err := os.ReadFile(pendingPath(cfgPath))
	if err != nil {
		return ""
	}
	var p pendingEnrollment
	if json.Unmarshal(b, &p) != nil {
		return ""
	}
	return p.Server
}

// agentPortURL is serverURL on the console's default agent port (8443),
// or "" when it already uses that port.
func agentPortURL(serverURL string) string {
	u, err := url.Parse(serverURL)
	if err != nil || u.Hostname() == "" || u.Port() == defaultAgentPort {
		return ""
	}
	u.Host = net.JoinHostPort(u.Hostname(), defaultAgentPort)
	return strings.TrimRight(u.String(), "/")
}

// defaultAgentPort is where consoles listen for agents (tests change it).
var defaultAgentPort = "8443"

// indexProgress logs the loading of a large repository index (thousands of
// files at a distant object store can take minutes before a backup starts):
// a line when it starts, every 30 seconds, and when it is done.
func (a *Agent) indexProgress(location string) func(done, total int) {
	var mu sync.Mutex
	var start, last time.Time
	return func(done, total int) {
		if total < 200 {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		now := time.Now()
		switch {
		case start.IsZero():
			start, last = now, now
			a.log.Info("loading the repository index", "repository", location, "files", total)
		case done == total:
			a.log.Info("repository index loaded", "repository", location, "files", total, "duration", now.Sub(start).Round(time.Second).String())
		case now.Sub(last) >= 30*time.Second:
			last = now
			a.log.Info("loading the repository index", "repository", location, "done", done, "files", total)
		}
	}
}

// agentStoppedMessage: see api.AgentStoppedMessage.
const agentStoppedMessage = api.AgentStoppedMessage
