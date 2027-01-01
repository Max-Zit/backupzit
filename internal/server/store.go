package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/fsutil"
	"github.com/max-zit/backupzit/internal/imaging"
	"github.com/max-zit/backupzit/internal/pve"
	"github.com/max-zit/backupzit/internal/repo"
	"golang.org/x/crypto/bcrypt"
)

// Store wraps all database access.
type Store struct {
	db  *pgxpool.Pool
	box *secretBox // encrypts stored secrets; nil = plaintext (tests)
	// auditKey keys the audit chain (derived from the secrets key);
	// auditHeadFile keeps the newest entry outside the database; auditSink
	// receives every new entry (syslog export).
	auditKey      []byte
	auditHeadFile string
	auditHeadMu   sync.Mutex // serialises writes of auditHeadFile
	auditSink     func(AuditEntry)
	// coverageErr makes jobCoverage fail (tests).
	coverageErr error
	// held: until then (Unix nanoseconds) no run starts (holdStarts).
	held atomic.Int64
}

func NewStore(db *pgxpool.Pool) *Store { return &Store{db: db} }

var ErrNotFound = errors.New("not found")

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// randomToken returns a URL-safe random string with n bytes of entropy.
func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func hashToken(t string) []byte {
	h := sha256.Sum256([]byte(t))
	return h[:]
}

// dummyHash is compared against when a username does not exist, so login
// takes the same time whether or not the user exists.
var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("backupzit-dummy"), bcrypt.DefaultCost)

func subtleEqual(a, b []byte) bool { return subtle.ConstantTimeCompare(a, b) == 1 }

// RandomPassword returns a random password for generated accounts.
func RandomPassword() string { return randomToken(15) }

// ---- users & sessions

func (s *Store) EnsureAdmin(ctx context.Context, username, password string) (created bool, err error) {
	var n int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM users`).Scan(&n); err != nil {
		return false, err
	}
	if n > 0 {
		return false, nil
	}
	h, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return false, err
	}
	_, err = s.db.Exec(ctx, `INSERT INTO users(username, password_hash, role) VALUES($1,$2,'admin')`, username, string(h))
	return err == nil, err
}

// SetPassword changes (or creates) a local administrator's password; used
// to recover access from the server's command line.
func (s *Store) SetPassword(ctx context.Context, username, password string) error {
	h, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := lockConnections(ctx, tx); err != nil {
		return err
	}
	var id int64
	if err := tx.QueryRow(ctx, `INSERT INTO users(username, password_hash, role) VALUES($1,$2,'admin')
		ON CONFLICT (username) DO UPDATE SET password_hash=EXCLUDED.password_hash, role='admin', source='local', disabled=false,
			directory_id='', password_reset_at=NULL, password_reset_by='', password_own_at=NULL RETURNING id`, username, string(h)).Scan(&id); err != nil {
		return err
	}
	// A new password signs out every existing session of the user and revokes
	// the API tokens: whoever made it necessary may hold either.
	if _, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_id=$1`, id); err != nil {
		return err
	}
	if _, err := deleteTokensTx(ctx, tx, `user_id=$1`, id); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) Logout(ctx context.Context, token string) error {
	_, err := s.db.Exec(ctx, `DELETE FROM sessions WHERE token_hash=$1`, hashToken(token))
	return err
}

// ---- storage targets

type Target struct {
	ID                  int64
	Name                string
	Kind                string
	URL                 string
	SFTPPassword        string
	SFTPKey             string
	SFTPHostKey         string
	S3AccessKey         string
	S3SecretKey         string
	S3Region            string
	S3LockDays          int // Object Lock retention for new objects, 0 = off
	SMBPassword         string
	SMBDomain           string
	HardenedKey         string
	HardenedFingerprint string
	AzureKey            string
	AzureSAS            string
	// Uploads is how many packs go to an object store target at once
	// (S3, Azure; 1 to backend.MaxUploads), 0 = the default of 4.
	Uploads int
	// Encrypted targets protect every repository with RecoveryKey.
	Encrypted   bool
	RecoveryKey string
	// AgentsOnly: network storage only the agents reach, e.g. a NAS on a
	// customer's network while the console runs elsewhere (#63). The console
	// never connects to it: agents test and search it, the console backup
	// does not use it and its backups are not browsed in the console.
	AgentsOnly bool
	// WarnBytes: warn when the backups take more than this (0: no warning).
	WarnBytes int64
	CreatedAt time.Time
}

// errAgentsOnlyLocal: local and USB disks are reachable by their agent
// only anyway; the option is for network storage.
var errAgentsOnlyLocal = errors.New("a local or USB disk is always reached by its agent only; the option is for network storage")

var errTargetExists = errors.New("a storage target with that name already exists")

// checkTarget validates a storage target to add and brings its fields into
// the form they are stored in.
func checkTarget(t *Target) error {
	if !t.Encrypted {
		t.RecoveryKey = ""
	}
	t.Name = strings.TrimSpace(t.Name)
	t.URL = strings.TrimRight(strings.TrimSpace(t.URL), "/")
	if t.Name == "" || t.URL == "" {
		return errors.New("name and location are required")
	}
	if t.Kind != "s3" {
		t.S3LockDays = 0
	}
	var err error
	if t.Uploads, err = checkUploads(t.Kind, t.Uploads); err != nil {
		return err
	}
	if localTarget(*t) {
		t.AgentsOnly = false
	}
	switch t.Kind {
	case "sftp":
		if !strings.HasPrefix(t.URL, "sftp://") {
			return errors.New("SFTP location must look like sftp://user@host:22/path")
		}
		if t.SFTPHostKey == "" {
			return errors.New("SFTP host key fingerprint is required (SHA256:...)")
		}
		if t.SFTPPassword == "" && t.SFTPKey == "" {
			return errors.New("SFTP password or private key is required")
		}
	case "s3":
		if !strings.HasPrefix(t.URL, "s3://") {
			return errors.New("S3 location must look like s3://endpoint/bucket/prefix")
		}
		if t.S3AccessKey == "" || t.S3SecretKey == "" {
			return errors.New("S3 access key and secret key are required")
		}
	case "smb":
		if !strings.HasPrefix(t.URL, "smb://") {
			return errors.New("SMB location must look like smb://user@host/share/path")
		}
		if t.SMBPassword == "" {
			return errors.New("SMB password is required")
		}
	case "usb":
		if !strings.HasPrefix(t.URL, "usb://") {
			return errors.New("removable disk location must look like usb://LABEL/folder")
		}
	case "azure":
		if !strings.HasPrefix(t.URL, "azure://") {
			return errors.New("Azure location must look like azure://account/container/folder")
		}
		if t.AzureKey == "" && t.AzureSAS == "" {
			return errors.New("the storage account key or a SAS token is required")
		}
	case "hardened":
		if !strings.HasPrefix(t.URL, "hardened://") {
			return errors.New("hardened repository location must look like hardened://host:8500/path")
		}
		if t.HardenedKey == "" || !strings.HasPrefix(t.HardenedFingerprint, "SHA256:") {
			return errors.New("access key and certificate fingerprint (SHA256:...) of the hardened repository are required")
		}
	case "local":
	default:
		return fmt.Errorf("unknown target type %q", t.Kind)
	}
	return nil
}

// CreateTarget adds a storage target. An encrypted one without a key gets a
// new recovery key.
func (s *Store) CreateTarget(ctx context.Context, t Target) (int64, error) {
	if err := checkTarget(&t); err != nil {
		return 0, err
	}
	if t.Encrypted && t.RecoveryKey == "" {
		t.RecoveryKey = NewRecoveryKey()
	}
	var err error
	s.encryptTarget(&t)
	var id int64
	err = s.db.QueryRow(ctx, `INSERT INTO storage_targets(name,kind,url,sftp_password,sftp_key,sftp_host_key,s3_access_key,s3_secret_key,s3_region,smb_password,smb_domain,encrypted,repo_password,s3_lock_days,hardened_key,hardened_fingerprint,azure_key,azure_sas,agents_only,uploads,warn_bytes)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21) RETURNING id`,
		t.Name, t.Kind, t.URL, t.SFTPPassword, t.SFTPKey, strings.TrimSpace(t.SFTPHostKey), strings.TrimSpace(t.S3AccessKey), t.S3SecretKey, strings.TrimSpace(t.S3Region), t.SMBPassword, strings.TrimSpace(t.SMBDomain), t.Encrypted, t.RecoveryKey, t.S3LockDays, t.HardenedKey, t.HardenedFingerprint, t.AzureKey, t.AzureSAS, t.AgentsOnly, t.Uploads, t.WarnBytes).Scan(&id)
	if err != nil && strings.Contains(err.Error(), "duplicate key") {
		return 0, errTargetExists
	}
	return id, err
}

// SetTargetAgentsOnly turns the option "Connect through agents only" of a
// network storage target on or off.
func (s *Store) SetTargetAgentsOnly(ctx context.Context, id int64, on bool) error {
	t, err := s.GetTarget(ctx, id)
	if err != nil {
		return err
	}
	if localTarget(t) {
		return errAgentsOnlyLocal
	}
	_, err = s.db.Exec(ctx, `UPDATE storage_targets SET agents_only=$2 WHERE id=$1`, id, on)
	return err
}

const targetCols = `id, name, kind, url, sftp_password, sftp_key, sftp_host_key, created_at, s3_access_key, s3_secret_key, s3_region, smb_password, smb_domain, encrypted, repo_password, s3_lock_days, hardened_key, hardened_fingerprint, azure_key, azure_sas, agents_only, uploads, warn_bytes`

func scanTarget(r pgx.Row) (Target, error) {
	var t Target
	err := r.Scan(&t.ID, &t.Name, &t.Kind, &t.URL, &t.SFTPPassword, &t.SFTPKey, &t.SFTPHostKey, &t.CreatedAt, &t.S3AccessKey, &t.S3SecretKey, &t.S3Region, &t.SMBPassword, &t.SMBDomain, &t.Encrypted, &t.RecoveryKey, &t.S3LockDays, &t.HardenedKey, &t.HardenedFingerprint, &t.AzureKey, &t.AzureSAS, &t.AgentsOnly, &t.Uploads, &t.WarnBytes)
	return t, err
}

func (s *Store) ListTargets(ctx context.Context) ([]Target, error) {
	rows, err := s.db.Query(ctx, `SELECT `+targetCols+` FROM storage_targets ORDER BY name`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Target, error) {
		t, err := scanTarget(r)
		if err == nil {
			err = s.decryptTarget(&t)
		}
		return t, err
	})
}

func (s *Store) GetTarget(ctx context.Context, id int64) (Target, error) {
	t, err := scanTarget(s.db.QueryRow(ctx, `SELECT `+targetCols+` FROM storage_targets WHERE id=$1`, id))
	if err == nil {
		err = s.decryptTarget(&t)
	}
	return t, notFound(err)
}

// DeleteTarget deletes a storage target. The restore points stored on it
// are marked expired in the same step (#189): without the storage they can
// no longer be restored, so they leave the restore pages; their runs stay
// in the history.
func (s *Store) DeleteTarget(ctx context.Context, id int64) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Locks that ended hold nothing any more.
	if _, err := tx.Exec(ctx, `DELETE FROM snapshot_locks l WHERE l.target_id=$1 AND NOT (`+liveLock+`)`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE runs SET expired=true WHERE target_id=$1 AND snapshot_id<>'' AND NOT expired`, id); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `DELETE FROM storage_targets WHERE id=$1`, id)
	if err != nil && strings.Contains(err.Error(), "snapshot_locks") {
		return errLocked
	}
	// The code, not the text: PostgreSQL 18 words it in another way and has a
	// code of its own for ON DELETE RESTRICT (#230).
	var pe *pgconn.PgError
	if errors.As(err, &pe) && (pe.Code == pgForeignKey || pe.Code == pgRestrict) {
		return errTargetUsed
	}
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// The codes of PostgreSQL for a row that others still refer to.
const (
	pgRestrict   = "23001"
	pgForeignKey = "23503"
)

// errTargetUsed: jobs still write to the storage.
var errTargetUsed = errors.New("target is used by jobs; delete them first")

// targetUsers are the names of the jobs (one for a job for several agents)
// that write to a storage target.
func (s *Store) targetUsers(ctx context.Context, id int64) ([]string, error) {
	rows, err := s.db.Query(ctx, `SELECT name FROM job_groups WHERE target_id=$1
		UNION ALL SELECT name FROM jobs WHERE target_id=$1 AND group_id IS NULL ORDER BY 1`, id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// targetUsedError names the jobs that still write to a storage target.
func targetUsedError(names []string) error {
	const most = 5
	list := strings.Join(names[:min(len(names), most)], ", ")
	if more := len(names) - most; more > 0 {
		return textError{"The storage is used by jobs: %s and %d more. Delete these jobs first; their backups stay on the storage.", []any{list, more}}
	}
	return textError{"The storage is used by jobs: %s. Delete these jobs first; their backups stay on the storage.", []any{list}}
}

// ---- enrollment & agents

// CreateEnrollmentToken returns a new token valid for ttl.
func (s *Store) CreateEnrollmentToken(ctx context.Context, ttl time.Duration) (string, time.Time, error) {
	tok := randomToken(24)
	exp := time.Now().Add(ttl)
	_, err := s.db.Exec(ctx, `INSERT INTO enrollment_tokens(token_hash, expires_at) VALUES($1,$2)`, hashToken(tok), exp)
	return tok, exp, err
}

// CreateRecoveryToken makes an enrollment code for recovery media: it
// enrolls recovery agents only (A3), which join no job group and get no
// jobs.
func (s *Store) CreateRecoveryToken(ctx context.Context, ttl time.Duration) (string, time.Time, error) {
	tok := randomToken(24)
	exp := time.Now().Add(ttl)
	_, err := s.db.Exec(ctx, `INSERT INTO enrollment_tokens(token_hash, expires_at, recovery) VALUES($1,$2,true)`, hashToken(tok), exp)
	return tok, exp, err
}

// createSingleUseToken makes an enrollment code for one machine (an agent
// installed from the console, B9): the first enrollment uses it up.
func (s *Store) createSingleUseToken(ctx context.Context, ttl time.Duration) (string, error) {
	tok := randomToken(24)
	_, err := s.db.Exec(ctx, `INSERT INTO enrollment_tokens(token_hash, expires_at, single_use) VALUES($1,$2,true)`, hashToken(tok), time.Now().Add(ttl))
	return tok, err
}

// deleteEnrollmentToken removes one code (an install that ended).
func (s *Store) deleteEnrollmentToken(ctx context.Context, tok string) {
	_, _ = s.db.Exec(ctx, `DELETE FROM enrollment_tokens WHERE token_hash=$1`, hashToken(tok))
}

// RevokeEnrollmentTokens removes every enrollment code, the ones on
// recovery media included; enrolled agents keep working.
func (s *Store) RevokeEnrollmentTokens(ctx context.Context) (int64, error) {
	ct, err := s.db.Exec(ctx, `DELETE FROM enrollment_tokens`)
	return ct.RowsAffected(), err
}

var unsafeDirChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// agentRepoDir builds a readable, unique repository directory name.
func agentRepoDir(hostname, uuid string) string {
	h := strings.Trim(unsafeDirChars.ReplaceAllString(strings.ToLower(hostname), "-"), "-.")
	if h == "" {
		h = "agent"
	}
	if len(h) > 40 {
		h = h[:40]
	}
	return h + "_" + strings.ReplaceAll(uuid, "-", "")[:8]
}

// EnrollAgent validates a token and registers a new agent.
func (s *Store) EnrollAgent(ctx context.Context, req api.EnrollRequest) (api.EnrollResponse, error) {
	var single, multi *bool // the code's recovery flag, nil when it does not fit
	// A single-use code is used up by this enrollment (B9).
	err := s.db.QueryRow(ctx, `WITH used AS (DELETE FROM enrollment_tokens WHERE token_hash=$1 AND single_use AND expires_at > now() RETURNING recovery)
		SELECT (SELECT recovery FROM used), (SELECT recovery FROM enrollment_tokens WHERE token_hash=$1 AND NOT single_use AND expires_at > now())`,
		hashToken(req.Token)).Scan(&single, &multi)
	if err != nil {
		return api.EnrollResponse{}, err
	}
	if single == nil && multi == nil {
		return api.EnrollResponse{}, errors.New("invalid or expired enrollment token")
	}
	if (single != nil && *single) || (multi != nil && *multi) {
		req.Recovery = true // a recovery code enrolls a recovery agent only (A3)
	}
	if strings.TrimSpace(req.Hostname) == "" {
		return api.EnrollResponse{}, errors.New("hostname is required")
	}
	req.Hostname, req.OS, req.Arch, req.Version = clipAgentNames(req.Hostname, req.OS, req.Arch, req.Version)
	resp := api.EnrollResponse{AgentUUID: newUUID(), Secret: randomToken(32)}
	// New Windows agents hide their tray icon when the console says so;
	// otherwise the choice stays with the installation (#146).
	var hideTray *bool
	if !req.Recovery && osFamily(req.OS) == GroupWindows && s.newAgentsHideTray(ctx) {
		hideTray = new(true)
	}
	_, err = s.db.Exec(ctx, `INSERT INTO agents(uuid, secret_hash, hostname, repo_dir, os, arch, version, last_seen_at, recovery, enroll_hostname, hide_tray, user_mode)
		VALUES($1,$2,$3,$4,$5,$6,$7,now(),$8,$3,$9,$10)`,
		resp.AgentUUID, hashToken(resp.Secret), req.Hostname, agentRepoDir(req.Hostname, resp.AgentUUID), req.OS, req.Arch, req.Version, req.Recovery, hideTray, req.UserMode && !req.Recovery)
	return resp, err
}

// clip bounds strings reported by agents.
func clip(s string, n int) string {
	if len(s) > n {
		return strings.ToValidUTF8(s[:n], "")
	}
	return s
}

// clipName bounds a name an agent reports (host name, system, version)
// and drops its control characters: a CR or LF in it would start a forged
// line in the syslog copy of the audit log and in other logs (0.71 S27).
func clipName(s string, n int) string {
	return clip(mapControl(s, -1), n)
}

// mapControl replaces the control characters of s (also the Unicode line
// and paragraph separators) with to, or drops them when to is -1.
func mapControl(s string, to rune) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == ' ' || r == ' ' {
			return to
		}
		return r
	}, s)
}

// clipAgentNames applies clipName to the names in an agent's report.
func clipAgentNames(host, os, arch, version string) (string, string, string, string) {
	return clipName(host, 255), clipName(os, 255), clipName(arch, 32), clipName(version, 64)
}

func newUUID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

type Agent struct {
	ID         int64
	UUID       string
	Hostname   string
	RepoDir    string
	OS         string
	Arch       string
	Version    string
	EnrolledAt time.Time
	LastSeen   *time.Time
	// Inventory is the agent's disk list (JSON array of imaging.Disk).
	Inventory   json.RawMessage
	InventoryAt *time.Time
	// Recovery agents run from boot media to restore a machine.
	Recovery bool
	// MaxRuns is how many runs the agent may execute at once.
	MaxRuns int
	// LocalIPs are reported by the agent; RemoteAddr is the address its
	// requests come from (the public address when it is behind NAT).
	LocalIPs   []string
	RemoteAddr string
	// Hypervisor is the Proxmox VE inventory of an agent on a Proxmox node.
	Hypervisor json.RawMessage
	// HypervisorAt is when the agent last reported it.
	HypervisorAt *time.Time
	// HypervisorError is why the agent could not read that inventory last
	// time ("" if it could, and for agents before 0.80).
	HypervisorError string
	// RemovedAt is set for removed agents kept for their backups.
	RemovedAt *time.Time
	// DisplayName is the name shown in the console, set by its users (empty:
	// the host name). Tags are free labels for finding agents. The agent
	// never sets either.
	DisplayName string
	Tags        []string
	// FullDiskAccess is the macOS permission as the agent reports it
	// (granted, denied, unknown; "" for other systems and agents before 0.61).
	FullDiskAccess string
	// MissingAfter is how many minutes the agent may go without contact
	// before it counts as missing (#84): 0 the default (15 minutes), -1
	// never. See Missing.
	MissingAfter int
	// OSFamily is GroupWindows, GroupLinux or GroupMacOS as the agent
	// reported it with its first poll ("" until then): jobs
	// for several agents go by it, so an agent cannot join the jobs of
	// another system by reporting another one later (0.71 X1).
	OSFamily string
	// HVClusterOK is the Hyper-V failover cluster the agent is trusted as a
	// node of: a trusted node of the cluster lists it, or a user confirmed
	// it. Cluster jobs take only trusted nodes (0.71 X1).
	HVClusterOK string
	// EnrollHostname is the host name the agent enrolled with ("" for
	// agents imported from storage); the pages show when it reports another
	// one later (0.71 S25).
	EnrollHostname string
	// HideTray is the console's choice for the Windows tray icon (#146): nil
	// keeps what the installation set (HIDETRAY). TrayHidden is what the
	// agent reports (Windows agents 0.72 and newer; nil: not reported).
	HideTray   *bool
	TrayHidden *bool
	// Resources are the disks and memory the agent reported last, at
	// ResourcesAt (agents 0.76 and newer, #163; nil: not reported).
	Resources   *api.AgentResources
	ResourcesAt *time.Time
	// UserMode: a Linux agent run without root, as the agent reports it
	// with every poll (#161): it gets only what api.UserModeKind allows and
	// no automatic updates.
	UserMode bool
}

// Renamed reports whether the agent reports another host name than the one
// it enrolled with.
func (a Agent) Renamed() bool {
	return a.EnrollHostname != "" && !strings.EqualFold(a.EnrollHostname, a.Hostname)
}

// Disks decodes the reported disk inventory.
func (a Agent) Disks() []imaging.Disk {
	var d []imaging.Disk
	if len(a.Inventory) > 0 {
		_ = json.Unmarshal(a.Inventory, &d)
	}
	return d
}

// Online reports whether the agent polled recently.
func (a Agent) Online() bool {
	return a.LastSeen != nil && time.Since(*a.LastSeen) < 3*time.Minute
}

const agentCols = `id, uuid, hostname, repo_dir, os, arch, version, enrolled_at, last_seen_at, inventory, inventory_at, recovery, local_ips, remote_addr, hypervisor, hypervisor_at, max_runs, removed_at, display_name, tags, full_disk_access, missing_after, os_family, hv_cluster_ok, enroll_hostname, hide_tray, tray_hidden, resources, resources_at, user_mode, hypervisor_error`

func scanAgent(r pgx.Row, extra ...any) (Agent, error) {
	var a Agent
	var res []byte
	dest := append([]any{&a.ID, &a.UUID, &a.Hostname, &a.RepoDir, &a.OS, &a.Arch, &a.Version, &a.EnrolledAt, &a.LastSeen, &a.Inventory, &a.InventoryAt, &a.Recovery, &a.LocalIPs, &a.RemoteAddr, &a.Hypervisor, &a.HypervisorAt, &a.MaxRuns, &a.RemovedAt, &a.DisplayName, &a.Tags, &a.FullDiskAccess, &a.MissingAfter, &a.OSFamily, &a.HVClusterOK, &a.EnrollHostname, &a.HideTray, &a.TrayHidden, &res, &a.ResourcesAt, &a.UserMode, &a.HypervisorError}, extra...)
	err := r.Scan(dest...)
	a.Resources = decodeResources(res)
	return a, err
}

// AuthenticateAgent checks "uuid:secret" credentials.
func (s *Store) AuthenticateAgent(ctx context.Context, uuid, secret string) (Agent, error) {
	var hash []byte
	a, err := scanAgent(s.db.QueryRow(ctx, `SELECT `+agentCols+`, secret_hash FROM agents WHERE uuid=$1 AND removed_at IS NULL`, uuid), &hash)
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, ErrNotFound) {
		return Agent{}, errUnknownAgent
	} else if err != nil {
		return Agent{}, err
	}
	if subtleEqual(hash, hashToken(secret)) {
		return a, nil
	}
	return Agent{}, errAgentCredentials
}

var (
	errUnknownAgent     = errors.New("unknown agent")
	errAgentCredentials = errors.New("invalid agent credentials")
)

func (s *Store) TouchAgent(ctx context.Context, id int64, req api.PollRequest, remote string) error {
	_, err := s.touchAgent(ctx, id, req, remote)
	return err
}

// agentChange is what a poll changed of an agent, for the audit log.
type agentChange struct {
	OldOS, OS             string
	OldHostname, Hostname string
	// OSFamily is the family pinned at the first report (0.71 X1).
	OSFamily string
}

// touchAgent is TouchAgent; it returns the reported facts before and after.
func (s *Store) touchAgent(ctx context.Context, id int64, req api.PollRequest, remote string) (agentChange, error) {
	var ch agentChange
	req.Hostname, req.OS, req.Arch, req.Version = clipAgentNames(req.Hostname, req.OS, req.Arch, req.Version)
	// The disk list is written when it changed, and only of a sane size (S26).
	if len(req.Disks) > 0 && len(req.Disks) <= maxDiskInventory {
		if disks, ok := typedJSON[[]imaging.Disk](req.Disks, 2*maxDiskInventory); ok {
			if _, err := s.db.Exec(ctx, `UPDATE agents SET inventory=$2, inventory_at=now() WHERE id=$1 AND inventory IS DISTINCT FROM $2::jsonb`, id, disks); err != nil {
				return ch, err
			}
		}
	}
	// An agent in user mode (#161) restores and backs up no VMs: its
	// hypervisor inventory (also one stored while it had root) is dropped,
	// so that no VM job, restore or restore test is offered on it (0.76 L4).
	if req.UserMode {
		if _, err := s.db.Exec(ctx, `UPDATE agents SET hypervisor=NULL, hypervisor_at=NULL, hypervisor_error='' WHERE id=$1 AND (hypervisor IS NOT NULL OR hypervisor_at IS NOT NULL OR hypervisor_error<>'')`, id); err != nil {
			return ch, err
		}
	} else if len(req.Hypervisor) > 0 && len(req.Hypervisor) < 4<<20 {
		if inv, ok := typedJSON[*pve.Inventory](req.Hypervisor, maxHypervisor); ok {
			if _, err := s.db.Exec(ctx, `UPDATE agents SET hypervisor=$2, hypervisor_at=now() WHERE id=$1`, id, inv); err != nil {
				return ch, err
			}
		}
	}
	if req.HypervisorError != nil && !req.UserMode { // agents 0.80 and newer (#197)
		if _, err := s.db.Exec(ctx, `UPDATE agents SET hypervisor_error=$2 WHERE id=$1 AND hypervisor_error<>$2`, id, clipName(*req.HypervisorError, api.MaxHypervisorError)); err != nil {
			return ch, err
		}
	}
	if err := s.saveLeftovers(ctx, id, req.Leftovers); err != nil {
		return ch, err
	}
	if len(req.IPs) > 16 {
		req.IPs = req.IPs[:16]
	}
	for i := range req.IPs {
		req.IPs[i] = clipName(req.IPs[i], 64)
	}
	if req.IPs == nil {
		req.IPs = []string{}
	}
	if _, err := s.db.Exec(ctx, `UPDATE agents SET local_ips=$2, remote_addr=$3 WHERE id=$1`, id, req.IPs, clip(remote, 64)); err != nil {
		return ch, err
	}
	if err := s.saveResources(ctx, id, req.Resources); err != nil { // agents 0.76 and newer (#163)
		return ch, err
	}
	if req.TrayHidden != nil { // Windows agents 0.72 and newer (#146)
		if _, err := s.db.Exec(ctx, `UPDATE agents SET tray_hidden=$2 WHERE id=$1 AND tray_hidden IS DISTINCT FROM $2`, id, *req.TrayHidden); err != nil {
			return ch, err
		}
	}
	// User mode as the agent reports it now (#161): an agent installed as
	// root later reports false and gets every job again.
	if _, err := s.db.Exec(ctx, `UPDATE agents SET user_mode=$2 WHERE id=$1 AND user_mode<>$2`, id, req.UserMode); err != nil {
		return ch, err
	}
	// The OS family is pinned at the first report: a later one is stored
	// as the agent's system, but jobs for several agents keep going by the
	// first (0.71 X1).
	err := s.db.QueryRow(ctx, `UPDATE agents a SET last_seen_at=now(),
		hostname=COALESCE(NULLIF($2,''),a.hostname), os=COALESCE(NULLIF($3,''),a.os),
		arch=COALESCE(NULLIF($4,''),a.arch), version=COALESCE(NULLIF($5,''),a.version),
		machine_uuid=COALESCE(NULLIF($6,''),a.machine_uuid),
		os_family=CASE WHEN a.os_family='' THEN $7 ELSE a.os_family END
		FROM (SELECT os AS old_os, hostname AS old_host FROM agents WHERE id=$1 FOR UPDATE) o
		WHERE a.id=$1 RETURNING o.old_os, a.os, a.os_family, o.old_host, a.hostname`,
		id, req.Hostname, req.OS, req.Arch, req.Version, strings.ToLower(clip(req.MachineUUID, 64)), osFamily(req.OS)).Scan(&ch.OldOS, &ch.OS, &ch.OSFamily, &ch.OldHostname, &ch.Hostname)
	if errors.Is(err, pgx.ErrNoRows) {
		return ch, nil
	}
	return ch, err
}

// reportsOtherOS reports whether the poll changed the reported system to
// one of another family than the pinned one (the first poll that does).
func (c agentChange) reportsOtherOS() bool {
	now := osFamily(c.OS)
	return now != "" && c.OSFamily != "" && now != c.OSFamily && osFamily(c.OldOS) != now
}

// setFullDiskAccess stores the Full Disk Access a macOS agent reported and
// returns the state it had before when it changed (changed false: same as
// before, nothing written).
func (s *Store) setFullDiskAccess(ctx context.Context, id int64, state string) (prev string, changed bool, err error) {
	err = s.db.QueryRow(ctx, `UPDATE agents a SET full_disk_access=$2
		FROM (SELECT full_disk_access AS old FROM agents WHERE id=$1 FOR UPDATE) o
		WHERE a.id=$1 AND a.full_disk_access<>$2 RETURNING o.old`, id, state).Scan(&prev)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	return prev, err == nil, err
}

// agentMachineUUID is the BIOS UUID the agent reported ("" if none).
func (s *Store) agentMachineUUID(ctx context.Context, id int64) string {
	var u string
	_ = s.db.QueryRow(ctx, `SELECT machine_uuid FROM agents WHERE id=$1`, id).Scan(&u)
	return u
}

func (s *Store) ListAgents(ctx context.Context) ([]Agent, error) {
	rows, err := s.db.Query(ctx, `SELECT `+agentCols+` FROM agents WHERE removed_at IS NULL ORDER BY hostname`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Agent, error) { return scanAgent(r) })
}

func (s *Store) GetAgent(ctx context.Context, id int64) (Agent, error) {
	a, err := scanAgent(s.db.QueryRow(ctx, `SELECT `+agentCols+` FROM agents WHERE id=$1 AND removed_at IS NULL`, id))
	return a, notFound(err)
}

func (s *Store) DeleteAgent(ctx context.Context, id int64) error {
	_, err := s.db.Exec(ctx, `DELETE FROM agents WHERE id=$1`, id)
	return err
}

// ---- jobs

type Job struct {
	ID int64
	// Kind is JobFiles or JobImage.
	Kind string
	// Retention decides which of the job's backups are kept.
	Retention repo.RetentionPolicy
	// Image jobs: disk number and partitions (nil = whole disk).
	ImageDisk       *int
	ImagePartitions []int
	AgentID         int64
	Hostname        string
	TargetID        int64
	TargetName      string
	Name            string
	Paths           []string
	Excludes        []string
	Schedule        string
	Enabled         bool
	LastSched       *time.Time
	// Copy jobs: the job whose backups are copied.
	SourceJobID   *int64
	SourceJobName *string
	// RetentionHold pauses retention after a suspicious backup.
	RetentionHold bool
	// AnomalyMode is what a suspicious backup does (anomalyHold: pauses
	// retention); changed on a page of its own only (anomalymode.go).
	AnomalyMode string
	// VMware VM jobs: the ESXi host (AgentID is its proxy agent).
	VMwareHostID   *int64
	VMwareHostName *string
	// Options: speed limit, commands before and after the backup.
	Options JobOptions
	// Group jobs: the group this job is the member of for its agent.
	GroupID   *int64
	GroupName *string
	// TemplateID: the template the job was made from through the API
	// (written when the job is created, not read back).
	TemplateID *int64
	CreatedAt  time.Time
	// Last run summary
	LastStatus   *string
	LastFinished *time.Time
}

// checkJob validates and normalizes a job before it is stored.
func (s *Store) checkJob(ctx context.Context, j *Job) error {
	j.Name = strings.TrimSpace(j.Name)
	if j.Kind == "" {
		j.Kind = JobFiles
	}
	if j.Name == "" {
		return errors.New("name is required")
	}
	switch j.Kind {
	case JobFiles:
		if len(j.Paths) == 0 {
			return errors.New("at least one folder or file is required")
		}
		j.ImageDisk, j.ImagePartitions = nil, nil
	case JobImage:
		if j.ImageDisk == nil {
			if a, err := s.GetAgent(ctx, j.AgentID); err == nil {
				switch agentPlatform(a) { // #217
				case GroupLinux:
					return errors.New("disk images are for Windows computers only; to back up a whole Linux computer, choose the job type Linux system")
				case GroupMacOS:
					return errors.New("disk images are for Windows computers only")
				}
			}
			return errors.New("choose a disk to image")
		}
		j.Paths = []string{}
	case JobVM:
		j.ImageDisk, j.ImagePartitions = nil, nil
	case JobSystem:
		j.Paths, j.ImageDisk, j.ImagePartitions = []string{"/"}, nil, nil
	case JobSQL:
		// Paths are database names; none means all user databases.
		if j.Paths == nil {
			j.Paths = []string{}
		}
		for _, p := range j.Paths {
			if len(p) > 128 || strings.ContainsAny(p, "\x00") {
				return fmt.Errorf("invalid database name %q", p)
			}
		}
		j.ImageDisk, j.ImagePartitions = nil, nil
	case JobM365:
		if err := s.checkM365Job(j); err != nil {
			return err
		}
	case JobNAS:
		if err := checkNASShare(j.Options.NASURL); err != nil {
			return err
		}
		paths, err := cleanNASFolders(j.Paths)
		if err != nil {
			return err
		}
		j.Paths, j.ImageDisk, j.ImagePartitions = paths, nil, nil
		if j.Options.NASUser == "" {
			j.Options.NASDomain, j.Options.NASPassword = "", ""
		}
		// The agent writes them into a credentials file, one per line (0.70
		// review A4).
		if strings.ContainsAny(j.Options.NASUser+j.Options.NASDomain, "\r\n") || (!strings.HasPrefix(j.Options.NASPassword, secretPrefix) && strings.ContainsAny(j.Options.NASPassword, "\r\n")) {
			return errors.New("the share's user name, domain and password cannot contain line breaks")
		}
		if p := j.Options.NASPassword; p != "" && !strings.HasPrefix(p, secretPrefix) {
			j.Options.NASPassword = s.seal(ctxNASPassword, p)
		}
	case JobCopy:
		if j.SourceJobID == nil {
			return errors.New("choose the job whose backups are copied")
		}
		src, err := s.GetJob(ctx, *j.SourceJobID)
		if err != nil {
			return errors.New("unknown source job")
		}
		if src.Kind == JobCopy {
			return errors.New("choose a backup job, not another copy job")
		}
		if src.TargetID == j.TargetID {
			return errors.New("the copy must go to a different storage target than the source job")
		}
		if err := s.setCopyAgent(ctx, j, src); err != nil {
			return err
		}
		j.Paths, j.ImageDisk, j.ImagePartitions = []string{}, nil, nil
	default:
		return fmt.Errorf("unknown job kind %q", j.Kind)
	}
	if err := s.checkSchedule(ctx, j); err != nil {
		return err
	}
	if j.Kind == JobVM && j.VMwareHostID != nil {
		if h, err := s.GetVMwareHost(ctx, *j.VMwareHostID); err == nil && h.ProxyAgentID != nil {
			j.AgentID = *h.ProxyAgentID
		}
	}
	agent, err := s.GetAgent(ctx, j.AgentID)
	if err != nil {
		return errors.New("unknown agent")
	}
	// An agent without root runs only some kinds of jobs (#161).
	if err := userModeJobErr(agent, j.Kind); err != nil {
		return err
	}
	if j.Kind == JobSQL {
		if err := sqlAgentOK(agent, j.Options.SQLEngine); err != nil {
			return err
		}
		if j.Options.SQLEngine == "mysql" {
			j.Options.SQLInstance = "" // the local socket
		}
		if err := checkSQLNoData(agent, j); err != nil {
			return err
		}
	}
	if j.Kind != JobSQL {
		j.Options.SQLInstance, j.Options.SQLSystem, j.Options.SQLLogMinutes = "", false, 0
	}
	if j.Kind != JobCopy {
		j.Options.CopyAgentID = 0
	}
	if j.Kind != JobM365 {
		j.Options.clearM365()
	} else if min := m365MinVersion(j.Options); agentOlder(agent, min) {
		return fmt.Errorf("the agent on %s (%s) cannot back up %s yet; update it to %s or newer, or choose another agent", agent.Hostname, agent.Version, m365Parts(j.Options), min)
	}
	if err := checkSourcePatterns(agent, j); err != nil {
		return err
	}
	if j.Kind == JobFiles && agentPlatform(agent) == GroupWindows {
		for _, p := range j.Paths {
			if isNetworkPath(p) {
				return fmt.Errorf("%s is a network share: back it up with a NAS shares job (a files job reads the agent's own disks)", p)
			}
		}
	}
	if j.Kind == JobNAS && agentPlatform(agent) == GroupMacOS {
		return fmt.Errorf("%s is a Mac: the Mac agent does not connect shares yet; choose a Windows or Linux agent for the NAS shares job", agent.Hostname)
	}
	if j.Kind == JobSystem && (agentPlatform(agent) == GroupWindows || agent.Recovery) {
		return fmt.Errorf("%s is not a Linux machine; use a disk image job for Windows", agent.Hostname)
	}
	if j.Kind == JobSystem && agentPlatform(agent) == GroupMacOS {
		// The system volume of a Mac is sealed and signed by Apple: it is
		// reinstalled, not restored; its data are backed up as files.
		return fmt.Errorf("%s is a Mac: back it up with a files job (a Mac cannot be restored as a system)", agent.Hostname)
	}
	if j.Kind == JobVM && j.VMwareHostID != nil {
		h, err := s.GetVMwareHost(ctx, *j.VMwareHostID)
		if err != nil {
			return errors.New("unknown VMware host")
		}
		if h.ProxyAgentID == nil {
			return fmt.Errorf("choose a proxy agent for %s first", h.Name)
		}
		j.AgentID = *h.ProxyAgentID
		if err := checkVMwareSelection(h, j.Paths, j.Excludes); err != nil {
			return err
		}
	} else if j.Kind == JobVM {
		if err := checkVMSelection(agent, j.Paths, j.Excludes); err != nil {
			return err
		}
	} else {
		j.VMwareHostID = nil
	}
	if j.Kind == JobImage {
		if err := checkImageSelection(agent, *j.ImageDisk, j.ImagePartitions); err != nil {
			return err
		}
	}
	// Disks are left out of All disks only (#83).
	if j.Kind != JobImage || j.ImageDisk == nil || *j.ImageDisk != imaging.AllDisks {
		j.Options.ImageExclude = nil
	} else if j.Options.ImageExclude, err = checkImageExclude(agent, j.Options.ImageExclude); err != nil {
		return err
	}
	if _, err := s.GetTarget(ctx, j.TargetID); err != nil {
		return errors.New("unknown storage target")
	}
	if j.Excludes == nil {
		j.Excludes = []string{}
	}
	if err := j.Options.Validate(); err != nil {
		return err
	}
	return s.checkReplica(ctx, j, agent)
}

// checkSchedule validates and normalizes the schedule of a job.
func (s *Store) checkSchedule(ctx context.Context, j *Job) error {
	sc, err := ParseSchedule(j.Schedule)
	if err != nil {
		return err
	}
	if sc.Kind == SchedAfter && j.Kind != JobCopy {
		return errors.New("\"after each backup\" is only available for copy jobs")
	}
	after := sc.AfterJob
	if sc.Kind == SchedAfter && j.SourceJobID != nil {
		after = *j.SourceJobID
	}
	if after != 0 {
		if err := s.checkChain(ctx, j.ID, after); err != nil {
			return err
		}
	}
	if j.Options.Window && (sc.Kind == SchedDaily || sc.Kind == SchedMonthly) {
		for _, t := range sc.Times {
			if h, _, err := parseHM(t); err == nil && !j.Options.inWindow(h) {
				return fmt.Errorf("the start time %s is outside the backup window %s", t, j.Options.WindowText())
			}
		}
	}
	j.Schedule = sc.Encode()
	return nil
}

func (s *Store) CreateJob(ctx context.Context, j Job) (int64, error) {
	if err := s.checkJob(ctx, &j); err != nil {
		return 0, err
	}
	var id int64
	err := s.db.QueryRow(ctx, `INSERT INTO jobs(agent_id, target_id, name, paths, excludes, schedule, enabled, last_scheduled_at, kind, image_disk, image_partitions, retention, source_job_id, vmware_host_id, options, group_id, template_id)
		VALUES($1,$2,$3,$4,$5,$6,$7,now(),$8,$9,$10,$11,$12,$13,$14,$15,$16) RETURNING id`,
		j.AgentID, j.TargetID, j.Name, j.Paths, j.Excludes, j.Schedule, j.Enabled, j.Kind, j.ImageDisk, j.ImagePartitions, j.Retention, j.SourceJobID, j.VMwareHostID, j.Options, j.GroupID, j.TemplateID).Scan(&id)
	return id, err
}

const jobCols = `j.id, j.kind, j.image_disk, j.image_partitions, j.retention, j.agent_id, ` + agentNameSQL + `, j.target_id, st.name, j.name, j.paths, j.excludes,
	j.schedule, j.enabled, j.last_scheduled_at, j.created_at,
	` + lastStatusSQL + `,
	` + lastFinishedSQL + `,
	j.source_job_id, (SELECT sj.name FROM jobs sj WHERE sj.id=j.source_job_id), j.retention_hold, j.anomaly_mode,
	j.vmware_host_id, (SELECT vh.name FROM vmware_hosts vh WHERE vh.id=j.vmware_host_id), j.options,
	j.group_id, (SELECT g.name FROM job_groups g WHERE g.id=j.group_id)`

const jobFrom = ` FROM jobs j JOIN agents a ON a.id=j.agent_id JOIN storage_targets st ON st.id=j.target_id`

func scanJob(r pgx.Row) (Job, error) {
	var j Job
	err := r.Scan(&j.ID, &j.Kind, &j.ImageDisk, &j.ImagePartitions, &j.Retention, &j.AgentID, &j.Hostname, &j.TargetID, &j.TargetName, &j.Name,
		&j.Paths, &j.Excludes, &j.Schedule, &j.Enabled, &j.LastSched, &j.CreatedAt, &j.LastStatus, &j.LastFinished, &j.SourceJobID, &j.SourceJobName, &j.RetentionHold, &j.AnomalyMode, &j.VMwareHostID, &j.VMwareHostName, &j.Options,
		&j.GroupID, &j.GroupName)
	return j, err
}

func (s *Store) ListJobs(ctx context.Context) ([]Job, error) {
	rows, err := s.db.Query(ctx, `SELECT `+jobCols+jobFrom+` ORDER BY a.hostname, j.name`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Job, error) { return scanJob(r) })
}

func (s *Store) GetJob(ctx context.Context, id int64) (Job, error) {
	j, err := scanJob(s.db.QueryRow(ctx, `SELECT `+jobCols+jobFrom+` WHERE j.id=$1`, id))
	return j, notFound(err)
}

func (s *Store) SetJobEnabled(ctx context.Context, id int64, enabled bool) error {
	_, err := s.db.Exec(ctx, `UPDATE jobs SET enabled=$2, last_scheduled_at=now() WHERE id=$1`, id, enabled)
	return err
}

// keepJobNameSQL records a job's name and ID on its runs before the job
// goes, so the history and the storage pages still name the backups of a
// deleted job (only removing an agent did that before, 0.65) and log backups
// stay with their full backup (C10).
const keepJobNameSQL = `UPDATE runs r SET job_name=j.name, job_ref=j.id FROM jobs j WHERE r.job_id=j.id AND `

func (s *Store) DeleteJob(ctx context.Context, id int64) error {
	// Its copy jobs go with it.
	if _, err := s.db.Exec(ctx, keepJobNameSQL+`(j.id=$1 OR j.source_job_id=$1)`, id); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx, `DELETE FROM jobs WHERE id=$1`, id)
	return err
}

// repoURL is the repository location of an agent on a target: every agent
// gets its own repository below the target's base location.
func repoURL(t Target, a Agent) string {
	if t.Kind == "local" {
		return strings.TrimRight(t.URL, `/\`) + "/" + a.RepoDir
	}
	// Insert the agent directory into the path, keeping any query (?tls=false).
	if u, err := url.Parse(t.URL); err == nil {
		u.Path = path.Join(u.Path, a.RepoDir)
		return u.String()
	}
	return t.URL + "/" + path.Clean(a.RepoDir)
}

// ErrRunActive is returned when a job already has a queued or running run.
var ErrRunActive = errors.New("job already has a queued or running backup")

// QueueBackup creates a queued backup run for a job.
func (s *Store) QueueBackup(ctx context.Context, jobID int64, trigger string) (int64, error) {
	j, err := s.GetJob(ctx, jobID)
	if err != nil {
		return 0, err
	}
	a, err := s.GetAgent(ctx, j.AgentID)
	if err != nil {
		return 0, err
	}
	t, err := s.GetTarget(ctx, j.TargetID)
	if err != nil {
		return 0, err
	}
	kind := api.KindBackup
	if j.Kind == JobImage {
		kind = api.KindImageBackup
	}
	if j.Kind == JobVM {
		kind = api.KindVMBackup
	}
	if j.Kind == JobSystem {
		kind = api.KindSystemBackup
	}
	if j.Kind == JobSQL {
		kind = api.KindSQLBackup
	}
	if j.Kind == JobCopy {
		return s.queueCopy(ctx, j, a, t, trigger)
	}
	// A job made before its agent reported user mode (#161).
	if err := userModeJobErr(a, j.Kind); err != nil {
		return 0, err
	}
	dir, err := s.jobRepoDir(ctx, j, a)
	if err != nil {
		return 0, err
	}
	repo := repoURL(t, Agent{RepoDir: dir})
	// A vCenter connection with further proxies: one run per proxy (V-1).
	// While it has them, even an unsplit start is a part of the connection's
	// proxy, so its retention leaves the other proxies' backups alone.
	if j.Kind == JobVM && j.VMwareHostID != nil {
		if h, err := s.GetVMwareHost(ctx, *j.VMwareHostID); err == nil && h.ProxyAgentID != nil && len(h.ExtraProxies) > 0 {
			var parts []vmwarePart
			if s.canSplit(ctx, t, repo) {
				parts = s.vmwareParts(ctx, h, j)
			}
			if parts == nil {
				parts = []vmwarePart{{agentID: *h.ProxyAgentID, paths: j.Paths, excludes: j.Excludes, primary: true}}
			}
			return s.queueVMwareParts(ctx, j, repo, t.ID, trigger, parts)
		}
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockJobRow(ctx, tx, j.ID); err != nil {
		return 0, err
	}
	if trigger == localTrigger {
		if err := checkLocalLimit(ctx, tx, j, time.Now()); err != nil {
			return 0, err
		}
	}
	// A log backup of the job in the queue or at work does not count: a full
	// SQL backup due in that minute waits behind it (claimRunIdle) instead
	// of being skipped until its next date (S2).
	var id int64
	err = tx.QueryRow(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, target_id, paths, excludes, image_disk, image_partitions, vmware_host_id, source_kind, source_ref)
		SELECT $1,$2,$8,$3,$4,$5,$6,$7,$9,$10,$11,$12,$13
		WHERE NOT EXISTS (SELECT 1 FROM runs WHERE job_id=$2 AND kind IN ('backup','image-backup','vm-backup','system-backup','sql-backup') AND status IN ('queued','running'))
		RETURNING id`,
		j.AgentID, j.ID, trigger, repo, t.ID, j.Paths, j.Excludes, kind, j.ImageDisk, j.ImagePartitions, j.VMwareHostID, j.Kind, j.sourceRef()).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrRunActive
	}
	if err != nil {
		return 0, err
	}
	if err := markNoChain(ctx, tx, id); err != nil {
		return 0, err
	}
	return id, tx.Commit(ctx)
}

// restoreOnOtherAgent tells whether the restore run is done by another
// agent than the one whose files the backup holds (0.78 review S4): the
// agent of the backup run of its snapshot, for a copy the agent of the
// copied job. Not found, or that job is gone, counts as another agent.
func (s *Store) restoreOnOtherAgent(ctx context.Context, run *Run) bool {
	var src int64
	err := s.db.QueryRow(ctx, `SELECT CASE WHEN r.kind='copy' THEN COALESCE((SELECT sj.agent_id FROM jobs cj JOIN jobs sj ON sj.id=cj.source_job_id
			WHERE cj.id=r.job_id), 0) ELSE r.agent_id END
		FROM runs r WHERE r.repo_url=$1 AND r.snapshot_id=$2 AND r.kind IN ('backup','system-backup','copy')
		ORDER BY r.id LIMIT 1`, run.RepoURL, run.SnapshotID).Scan(&src)
	return err != nil || src != run.AgentID
}

// QueueRestore creates a restore run from a successful backup run.
// agentID selects the agent that performs the restore; it may differ from
// the machine that was backed up.
func (s *Store) QueueRestore(ctx context.Context, backupRunID, agentID int64, target string, includes []string, verify bool) (int64, error) {
	b, err := s.GetRun(ctx, backupRunID)
	if err != nil {
		return 0, err
	}
	// VM and image backups have a snapshot too, but are restored on their
	// run page in the console (a whole VM, or files from a VM or an image):
	// say so instead of claiming there is no snapshot (B4).
	if (b.Kind == api.KindVMBackup || b.Kind == api.KindImageBackup) && b.SnapshotID != "" && !containerFiles(b) {
		return 0, errors.New("VM and image backups are restored on the run page in the console (Restore, or Browse files for single files); this call restores file, system and copy backups")
	}
	if (b.Kind != api.KindBackup && b.Kind != api.KindCopy && b.Kind != api.KindSystemBackup && !containerFiles(b)) || b.SnapshotID == "" {
		return 0, errors.New("run has no snapshot to restore")
	}
	// Like the API: the snapshot is gone (retention, a repair). The pages
	// hide the form, so only a crafted request gets here (L-7).
	if b.Expired {
		return 0, errExpiredBackup
	}
	unclear := s.copyUnclear(ctx, b)
	if b.Kind == api.KindCopy && !unclear && !s.copyOfFiles(ctx, b) && !s.copyOfSystem(ctx, b) && !containerFiles(b) {
		return 0, errCopyOfImages
	}
	a, err := s.GetAgent(ctx, agentID)
	if err != nil {
		return 0, errors.New("unknown agent")
	}
	if unclear && agentOlder(a, minSourceCheckVersion) {
		return 0, errCopyUnclearAgent
	}
	if target == "" && containerFiles(b) {
		// The paths are those inside the container (lxc/<ID>/rootfs/...),
		// not on the host the agent runs on.
		return 0, errors.New("files of a container are restored into a folder, not to the original location; to put the whole container back, restore the guest")
	}
	if target == "" && s.isM365Run(ctx, b) {
		return 0, errors.New("Microsoft 365 backups are restored into a folder (as .eml messages and files) or downloaded; enter a folder. Putting them back into Microsoft 365 is started from the backup's files")
	}
	if target == "" {
		if err := s.checkOriginal(ctx, b, a); err != nil {
			return 0, err
		}
	}
	for _, p := range includes {
		if comps, err := fsutil.ParseSnapshotPath(p); err == nil && fsutil.IsAgentConfigPath(comps) {
			return 0, errAgentConfig
		}
	}
	if includes == nil {
		includes = []string{}
	}
	var id int64
	err = s.db.QueryRow(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, target_id, paths, snapshot_id, restore_target, restore_verify, source_kind, source_ref)
		VALUES($1,$2,'restore','manual',$3,$4,$5,$6,$7,$8,$9,$10) RETURNING id`,
		agentID, b.JobID, b.RepoURL, b.TargetID, includes, b.SnapshotID, target, verify, s.sourceKind(ctx, b), b.SourceRef).Scan(&id)
	return id, err
}

type Run struct {
	ID      int64
	AgentID int64
	// Hostname is the name shown for the agent (its display name, else the
	// host name); ReportedHost is the host name the computer reports.
	Hostname     string
	ReportedHost string
	// Part tags a run of a VMware job split over several proxies
	// ("proxy:<agent>"); Batch is the first run of that start (0.55).
	Part  string
	Batch *int64
	// AgentRemoved marks runs of a removed agent kept for its backups.
	AgentRemoved bool
	// Progress is set for running runs whose agent reports it.
	Progress        *runProgress
	JobID           *int64
	JobName         *string
	Kind            string
	Status          string
	Trigger         string
	RepoURL         string
	TargetID        *int64
	Paths           []string
	Excludes        []string
	SnapshotID      string
	RestoreTarget   string
	RestoreVerify   bool
	ImageDisk       *int
	ImagePartitions []int
	TargetDisk      *int
	KeepOffline     bool
	Details         json.RawMessage
	Expired         bool
	// Copy runs: the repository copied from.
	SourceTargetID *int64
	SourceRepoURL  string
	// SourceKind and SourceRef tell what a backup or copy holds (runsource.go).
	SourceKind string
	SourceRef  string
	// RestoreNew is where a restore over the API makes its new folder
	// (api.RestoreBeside, api.RestoreElsewhere); "" for every other run.
	RestoreNew string
	// Anomaly explains why a backup looks like ransomware or mass deletion.
	Anomaly    string
	AnomalyAck bool
	// VMRestore holds the options of a vm-restore run (JSON api.VMRestore).
	VMRestore json.RawMessage
	// Image restore onto different hardware.
	NewHardware bool
	DriverPath  string
	// SystemRestore holds the options of a system-restore run (JSON).
	SystemRestore json.RawMessage
	QueuedAt      time.Time
	StartedAt     *time.Time
	FinishedAt    *time.Time
	Stats         json.RawMessage
	Errors        []string
	Message       string
	// Commands is the outcome and output of the commands run before and
	// after the backup (JSON list of api.CommandResult).
	Commands json.RawMessage
	// CancelReason is set while a cancel of the running run is pending.
	CancelReason *string
}

// RestoredTo is the folder such a restore made, once it has ended.
func (r Run) RestoredTo() string {
	var d api.RestoreNewDetails
	if r.RestoreNew == "" || json.Unmarshal(r.Details, &d) != nil {
		return ""
	}
	return d.RestoredTo
}

// Duration returns how long the run took (or has been running).
func (r Run) Duration() time.Duration {
	if r.StartedAt == nil {
		return 0
	}
	end := time.Now()
	if r.FinishedAt != nil {
		end = *r.FinishedAt
	}
	return end.Sub(*r.StartedAt).Round(time.Second)
}

const runCols = `r.id, r.agent_id, ` + agentNameSQL + `, a.removed_at IS NOT NULL, r.job_id, COALESCE(j.name, NULLIF(r.job_name,'')), r.kind, r.status, r.trigger, r.repo_url,
	r.target_id, r.paths, r.excludes, r.snapshot_id, r.restore_target, r.restore_verify, r.queued_at, r.started_at, r.finished_at,
	r.stats, r.errors, r.message, r.image_disk, r.image_partitions, r.target_disk, r.keep_offline, r.details, r.expired, r.source_target_id, r.source_repo_url, r.anomaly, r.anomaly_ack, r.vm_restore, r.new_hardware, r.driver_path, r.system_restore, r.commands, r.cancel_reason, a.hostname, r.part, r.batch, r.source_kind, r.source_ref, r.restore_new`

const runFrom = ` FROM runs r JOIN agents a ON a.id=r.agent_id LEFT JOIN jobs j ON j.id=r.job_id`

func scanRun(row pgx.Row) (Run, error) {
	var r Run
	err := row.Scan(&r.ID, &r.AgentID, &r.Hostname, &r.AgentRemoved, &r.JobID, &r.JobName, &r.Kind, &r.Status,
		&r.Trigger, &r.RepoURL, &r.TargetID, &r.Paths, &r.Excludes, &r.SnapshotID, &r.RestoreTarget, &r.RestoreVerify,
		&r.QueuedAt, &r.StartedAt, &r.FinishedAt, &r.Stats, &r.Errors, &r.Message,
		&r.ImageDisk, &r.ImagePartitions, &r.TargetDisk, &r.KeepOffline, &r.Details, &r.Expired, &r.SourceTargetID, &r.SourceRepoURL, &r.Anomaly, &r.AnomalyAck, &r.VMRestore, &r.NewHardware, &r.DriverPath, &r.SystemRestore, &r.Commands, &r.CancelReason, &r.ReportedHost, &r.Part, &r.Batch, &r.SourceKind, &r.SourceRef, &r.RestoreNew)
	return r, err
}

func (s *Store) GetRun(ctx context.Context, id int64) (Run, error) {
	r, err := scanRun(s.db.QueryRow(ctx, `SELECT `+runCols+runFrom+` WHERE r.id=$1`, id))
	return r, notFound(err)
}

// RunFilter narrows ListRuns.
// runStatuses are the statuses a run can have (REST API filter).
var runStatuses = []string{api.StatusQueued, api.StatusRunning, api.StatusSuccess, api.StatusWarning, api.StatusFailed, api.StatusCancelled}

type RunFilter struct {
	// JobKind keeps runs associated with jobs of this kind (empty: all).
	JobKind string
	JobID   int64
	AgentID int64
	// Since keeps runs queued at or after it (zero: all).
	Since time.Time
	// Status keeps runs with this status (one of runStatuses; empty: all),
	// before Limit.
	Status string
	Limit  int
	// Kinds keeps runs of these kinds (empty: all); ExcludeKinds drops
	// runs of these kinds (#171: run type filter; agent updates hidden on
	// the dashboard).
	Kinds, ExcludeKinds []string
	// Until keeps runs queued before it (zero: all).
	Until time.Time
	// Offset skips that many of the newest matching runs (paging).
	Offset int
}

// ListRuns lists runs, the newest first, without their details (listCols).
func (s *Store) ListRuns(ctx context.Context, f RunFilter) ([]Run, error) {
	if f.Limit <= 0 {
		f.Limit = 100
	}
	var since, until any
	if !f.Since.IsZero() {
		since = f.Since
	}
	if !f.Until.IsZero() {
		until = f.Until
	}
	kinds, notKinds := f.Kinds, f.ExcludeKinds
	if kinds == nil {
		kinds = []string{}
	}
	if notKinds == nil {
		notKinds = []string{}
	}
	q := `SELECT ` + listCols + runFrom + ` WHERE r.kind <> 'vmware-probe' AND ($1::bigint=0 OR r.job_id=$1) AND ($2::bigint=0 OR r.agent_id=$2)
		AND ($4::timestamptz IS NULL OR r.queued_at >= $4) AND ($5::text='' OR r.status=$5)
		AND (cardinality($6::text[])=0 OR r.kind = ANY($6::text[])) AND NOT (r.kind = ANY($7::text[]))
		AND ($8::timestamptz IS NULL OR r.queued_at < $8)
		AND ($10::text='' OR j.kind=$10)
		ORDER BY r.queued_at DESC, r.id DESC LIMIT $3 OFFSET $9`
	rows, err := s.db.Query(ctx, q, f.JobID, f.AgentID, f.Limit, since, f.Status, kinds, notKinds, until, max(f.Offset, 0), f.JobKind)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, boundedRun())
}

// ClaimRun atomically assigns the oldest queued run of an agent.
func (s *Store) ClaimRun(ctx context.Context, agentID int64) (*Run, error) {
	return s.claimRun(ctx, agentID, false)
}

// claimRun hands out the next queued run; onlyUpdate limits it to agent
// updates (an agent whose other runs are held).
func (s *Store) claimRun(ctx context.Context, agentID int64, onlyUpdate bool) (*Run, error) {
	return s.claimRunIdle(ctx, agentID, onlyUpdate, true, nil)
}

// jobBackupKinds are the runs that write a job's backups (one at a time).
const jobBackupKinds = `('backup','image-backup','vm-backup','system-backup','sql-backup','sql-log','copy')`

// claimRunIdle is claimRun for an agent that is idle or already runs
// something (then no agent update, which restarts the agent, and no
// uninstall, which stops it in the middle of its runs: LOW, agents that
// run several jobs at once). active are the runs the agent reports it is
// working on: a backup of a job whose run the console failed as stale but
// the agent still works on waits until that one ends, or the job had two
// backups at once (0.71 S30). A full and a log backup of one job never run
// together, although both can be queued (S2). The start of a replica waits for
// a running update of the job's replicas when its agent cannot tell.
func (s *Store) claimRunIdle(ctx context.Context, agentID int64, onlyUpdate, idle bool, active []int64) (*Run, error) {
	if s.startsHeld() {
		return nil, nil // the console is about to restart for an update
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Claims by agents with a queued VMware VM run take turns: two proxies
	// polling at the same moment would otherwise both pass the busy check
	// of the connection (vmwareBusySQL, L-N3). The lock ends with the
	// transaction; other agents are not held up.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(7316541) WHERE EXISTS (SELECT 1 FROM runs WHERE agent_id=$1 AND status='queued' AND vmware_host_id IS NOT NULL)`, agentID); err != nil {
		return nil, err
	}
	var id int64
	err = tx.QueryRow(ctx, `UPDATE runs SET status='running', started_at=now()
		WHERE id = (SELECT r.id FROM runs r LEFT JOIN jobs j ON j.id=r.job_id WHERE r.agent_id=$1 AND r.status='queued' AND (NOT $2 OR r.kind='agent-update')
			AND ($3 OR r.kind NOT IN ('agent-update','agent-uninstall')) AND NOT `+windowClosed(4)+` AND NOT `+vmwareBusySQL+`
			AND NOT (r.kind IN `+jobBackupKinds+` AND EXISTS (SELECT 1 FROM runs o WHERE o.id = ANY($5) AND o.agent_id=$1
				AND o.job_id=r.job_id AND o.kind IN `+jobBackupKinds+` AND o.status='failed' AND o.stale_failed))
			AND NOT (r.kind='vm-replica-start' AND COALESCE((r.vm_restore->>'wait')::boolean, false) AND EXISTS (SELECT 1 FROM runs o WHERE o.job_id=r.job_id
				AND o.agent_id=$1 AND o.kind='vm-replica' AND o.status='running'))
			AND NOT (r.kind IN ('sql-backup','sql-log') AND EXISTS (SELECT 1 FROM runs o WHERE o.job_id=r.job_id
				AND o.kind IN ('sql-backup','sql-log') AND o.status='running'))
			ORDER BY r.kind IN ('verify','repo-check'), r.queued_at LIMIT 1 FOR UPDATE OF r SKIP LOCKED)
		RETURNING id`, agentID, onlyUpdate, idle, time.Now().Hour(), active).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	r, err := s.GetRun(ctx, id)
	return &r, err
}

// FinishRun records the agent's result. Only runs of that agent in state
// running can be finished.
func (s *Store) FinishRun(ctx context.Context, agentID, runID int64, res api.RunResult) error {
	_, err := s.finishRun(ctx, agentID, runID, res)
	return err
}

// removesBackups are the kinds whose runs apply retention or remove restore
// points. What another run says it removed is not believed: an agent that only
// restores another computer's backup could hide that computer's backups.
var removesBackups = map[string]bool{api.KindBackup: true, api.KindImageBackup: true, api.KindVMBackup: true, api.KindSystemBackup: true,
	api.KindSQLBackup: true, api.KindSQLLog: true, api.KindCopy: true, api.KindRepoRepair: true}

// finishRun is FinishRun; failChained reports that the console had failed
// the run as stale and decided its chained jobs then, as after a failure
// (MED 10: a late success must still start the success-only ones).
func (s *Store) finishRun(ctx context.Context, agentID, runID int64, res api.RunResult) (failChained bool, err error) {
	switch res.Status {
	case api.StatusSuccess, api.StatusWarning, api.StatusFailed:
	default:
		return false, fmt.Errorf("invalid status %q", res.Status)
	}
	if res.SnapshotsListed {
		// A data check of immutable storage: backups missing there fail it (#99).
		s.compareCheckedSnapshots(ctx, agentID, runID, &res)
	}
	capResult(&res)
	var kind string
	if err := s.db.QueryRow(ctx, `SELECT kind FROM runs WHERE id=$1 AND agent_id=$2`, runID, agentID).Scan(&kind); err != nil {
		return false, notFound(err)
	}
	capDetails(kind, &res)
	if !removesBackups[kind] {
		res.Forgotten = nil
	}
	if res.Errors == nil {
		res.Errors = []string{}
	}
	var stats, details, commands any
	if len(res.Commands) > 0 {
		commands = res.Commands
	}
	if len(res.Stats) > 0 {
		stats = res.Stats
	}
	if len(res.Details) > 0 {
		details = res.Details
	}
	// A run a user cancelled ends as "cancelled" (the agent reports failed).
	// The run's flags before this answer come from "old".
	// The notification flags stay set ("nothing to send") until the steps
	// below have written what the run's notification must say (missing
	// VMs, a suspicious backup): a notification pass in between saw a plain
	// success before and marked the run sent (0.70 review L3). The flags
	// the run should have are put back at the end, whatever happens. A failed
	// run has its flags at once: no step changes what it says, a console that
	// stops in between must not lose the alert, and putting them back later
	// could send it twice.
	var notified, chatNotified bool
	err = s.db.QueryRow(ctx, `WITH old AS (SELECT id AS old_id, stale_failed AS was_stale, chained AS was_chained,
			notified AS was_notified, chat_notified AS was_chat FROM runs
			WHERE id=$2 AND agent_id=$1 AND (status='running' OR (status='failed' AND stale_failed)) FOR UPDATE)
		UPDATE runs SET status=CASE WHEN cancel_reason IS NOT NULL AND $3='failed' AND cancel_by<>'' THEN 'cancelled' ELSE $3 END,
		finished_at=now(), stats=$4, errors=$5,
		message=CASE WHEN cancel_reason IS NOT NULL AND $3='failed' THEN cancel_reason ELSE $6 END,
		notified=CASE WHEN $3<>'failed' THEN true WHEN cancel_reason IS NOT NULL THEN cancel_by<>'' ELSE notified AND NOT stale_failed END,
		snapshot_id=CASE WHEN kind IN ('backup','image-backup','vm-backup','system-backup','copy','sql-backup','sql-log') THEN $7 ELSE snapshot_id END, details=$8, commands=$9,
		chat_notified=CASE WHEN $3<>'failed' THEN true ELSE chat_notified AND NOT stale_failed END, stale_failed=false
		FROM old WHERE id=old.old_id AND agent_id=$1 AND (status='running' OR (status='failed' AND stale_failed))
		RETURNING old.was_stale AND old.was_chained,
			CASE WHEN cancel_reason IS NOT NULL AND $3='failed' THEN cancel_by<>'' ELSE old.was_notified AND NOT old.was_stale END,
			old.was_chat AND NOT old.was_stale`,
		agentID, runID, res.Status, stats, res.Errors, res.Message, res.SnapshotID, details, commands).Scan(&failChained, &notified, &chatNotified)
	if errors.Is(err, pgx.ErrNoRows) {
		// The console ended the run already (a stop the agent did not
		// confirm in time, a run it gave up). The result is not taken, but
		// the backups its retention removed are gone from the storage all
		// the same: they must not stay listed as restore points (0.71 S16).
		if len(res.Forgotten) > 0 {
			if _, err := s.db.Exec(ctx, `UPDATE runs r SET expired=true FROM runs e
				WHERE e.id=$2 AND e.agent_id=$3 AND e.status IN ('failed','cancelled')
				AND r.snapshot_id = ANY($1) AND r.repo_url IS NOT DISTINCT FROM e.repo_url
				AND r.target_id IS NOT DISTINCT FROM e.target_id`, res.Forgotten, runID, agentID); err != nil {
				slog.Error("mark the backups retention removed in a run the console ended", "run", runID, "err", err)
			}
		}
		return false, ErrNotFound
	}
	if err != nil {
		return false, err
	}
	defer func() {
		if res.Status == api.StatusFailed {
			return
		}
		if err := s.afterFinish(context.WithoutCancel(ctx), "notification flags", func(ctx context.Context) error {
			_, err := s.db.Exec(ctx, `UPDATE runs SET notified=$2, chat_notified=$3 WHERE id=$1`, runID, notified, chatNotified)
			return err
		}); err != nil {
			slog.Error("put back the notification flags of a finished run", "run", runID, "err", err)
		}
	}()
	// The result is saved: a step below that fails is logged and retried a
	// few times, never answered as an error (the agent's retry would only
	// get "not running", and the rest would never happen; 0.70 review L2).
	// With a warning too: the VM was moved, but not started again.
	if res.Status != api.StatusFailed {
		if err := s.afterFinish(ctx, "end instant recovery", func(ctx context.Context) error { return s.endInstant(ctx, runID) }); err != nil {
			slog.Error("end instant recovery after a finished run", "run", runID, "err", err)
		}
	}
	if res.RepoURL != "" {
		s.recordUSBDisk(ctx, runID, res.RepoURL)
	}
	if res.RepoBytes > 0 {
		var total, free any
		if res.StorageTotal > 0 {
			total, free = int64(res.StorageTotal), int64(res.StorageFree) // #nosec G115 -- sizes and counts for display and statistics, not negative
		}
		if err := s.afterFinish(ctx, "storage size", func(ctx context.Context) error {
			_, err := s.db.Exec(ctx, `UPDATE runs SET repo_bytes=$2, storage_total=$3, storage_free=$4 WHERE id=$1`,
				runID, int64(res.RepoBytes), total, free) // #nosec G115 -- sizes and counts for display and statistics, not negative
			return err
		}); err != nil {
			slog.Error("record the storage size of a finished run", "run", runID, "err", err)
		}
	}
	if len(res.Forgotten) > 0 {
		// Only runs of the same repository: copies on other storage keep the
		// snapshot IDs, and an agent must not hide other agents' backups.
		if err := s.afterFinish(ctx, "removed backups", func(ctx context.Context) error {
			_, err := s.db.Exec(ctx, `UPDATE runs SET expired=true WHERE snapshot_id = ANY($1)
			AND repo_url IS NOT DISTINCT FROM (SELECT repo_url FROM runs WHERE id=$2)
			AND target_id IS NOT DISTINCT FROM (SELECT target_id FROM runs WHERE id=$2)`, res.Forgotten, runID)
			return err
		}); err != nil {
			slog.Error("mark the backups retention removed", "run", runID, "err", err)
		}
	}
	// While retention is paused the job's backups get no retention rule:
	// their message says so (before checkAnomaly, which may pause it now
	// because of this very run). Only a note: it never fails the report.
	if res.Status != api.StatusFailed && len(res.Forgotten) == 0 {
		if err := s.noteRetentionHold(ctx, runID); err != nil {
			slog.Warn("note paused retention", "run", runID, "err", err)
		}
	}
	if err := s.noteMissingGuests(ctx, runID); err != nil {
		slog.Warn("check for missing VMs", "run", runID, "err", err)
	}
	s.checkFinished(ctx, runID)
	return failChained, nil
}

// staleMessage is the message of a run whose agent fell silent.
const staleMessage = "agent stopped responding while the run was in progress"

// FailStaleRuns marks running runs as failed when their agent stopped
// polling for longer than after. The silence counts from the console's own
// start at the earliest: while the console was down (a restart, an
// appliance update) no agent could poll. Such runs keep stale_failed, so
// the agent's result is still taken when it comes (FinishRun).
func (s *Store) FailStaleRuns(ctx context.Context, after time.Duration, consoleStart time.Time) ([]int64, error) {
	rows, err := s.db.Query(ctx, `UPDATE runs r SET status='failed', finished_at=now(), stale_failed=true,
		message='`+staleMessage+`'
		FROM agents a WHERE a.id=r.agent_id AND r.status='running'
		AND GREATEST(coalesce(a.last_seen_at, $2::timestamptz), $2::timestamptz) < now() - make_interval(secs => $1)
		RETURNING r.id`, after.Seconds(), consoleStart)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

// failStaleParts fails the queued parts of a split VMware start whose
// proxy has not polled for longer than after: they would never start and
// would hold up every later start of the job (M-N3). The parts are only
// given to proxies that poll, so this is a proxy that went away since.
func (s *Store) failStaleParts(ctx context.Context, after time.Duration) ([]int64, error) {
	rows, err := s.db.Query(ctx, `UPDATE runs r SET status='failed', finished_at=now(),
		message='the proxy agent did not pick up its part (it has not contacted the console since)'
		FROM agents a WHERE a.id=r.agent_id AND r.status='queued' AND r.batch IS NOT NULL
		AND r.queued_at < now() - make_interval(secs => $1)
		AND coalesce(a.last_seen_at, 'epoch'::timestamptz) < now() - make_interval(secs => $1)
		RETURNING r.id`, after.Seconds())
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

// Summary holds dashboard counters.
type Summary struct {
	Agents, AgentsOnline, Jobs, Targets     int
	Runs24h, Failed24h, Warning24h, Running int
	Suspicious                              int
}

// Summary counts the runs of the last 24 hours by when they finished: a
// backup that ran longer and failed must not go unseen (C9).
func (s *Store) Summary(ctx context.Context) (Summary, error) {
	var x Summary
	err := s.db.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM agents WHERE removed_at IS NULL),
		(SELECT count(*) FROM agents WHERE removed_at IS NULL AND last_seen_at > now() - interval '3 minutes'),
		(SELECT count(*) FROM jobs),
		(SELECT count(*) FROM storage_targets),
		(SELECT count(*) FROM runs WHERE finished_at > now() - interval '24 hours' AND kind<>'vmware-probe'),
		(SELECT count(*) FROM runs WHERE finished_at > now() - interval '24 hours' AND status='failed' AND kind<>'vmware-probe'),
		(SELECT count(*) FROM runs WHERE finished_at > now() - interval '24 hours' AND status='warning' AND kind<>'vmware-probe'),
		(SELECT count(*) FROM runs WHERE status IN ('queued','running') AND kind<>'vmware-probe'),
		(SELECT count(*) FROM runs WHERE anomaly<>'' AND NOT anomaly_ack)`).
		Scan(&x.Agents, &x.AgentsOnline, &x.Jobs, &x.Targets, &x.Runs24h, &x.Failed24h, &x.Warning24h, &x.Running, &x.Suspicious)
	return x, err
}

// NewRecoveryKey returns a random 160-bit key formatted for writing down,
// e.g. "K7QM-2XRD-...". It unlocks encrypted repositories.
func NewRecoveryKey() string {
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	s := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b) // 32 chars
	var parts []string
	for i := 0; i < len(s); i += 4 {
		parts = append(parts, s[i:i+4])
	}
	return strings.Join(parts, "-")
}

// parseRecoveryKey accepts a recovery key as written down (any case,
// with or without dashes and spaces) and formats it like NewRecoveryKey.
func parseRecoveryKey(s string) (string, error) {
	s = strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(strings.TrimSpace(s)))
	// The decoder skips line breaks: rebuild the key from its bytes, so the
	// groups below are always 8 x 4 letters.
	b, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(s)
	if err != nil || len(b) != 20 {
		return "", errors.New("the recovery key has 32 letters and digits in groups of four, e.g. K7QM-2XRD-…")
	}
	s = base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b)
	var parts []string
	for i := 0; i < len(s); i += 4 {
		parts = append(parts, s[i:i+4])
	}
	return strings.Join(parts, "-"), nil
}

// CommandResults are the commands run before and after the backup.
func (r Run) CommandResults() []api.CommandResult {
	var c []api.CommandResult
	if len(r.Commands) > 0 {
		_ = json.Unmarshal(r.Commands, &c)
	}
	return c
}

// commandOutputPrefix starts the run errors in which agents report the
// output of a failed command before or after the backup.
const commandOutputPrefix = "command output: "

// withoutCommandOutput is the run as users see it who may not see the
// commands (S22): the commands only ran and succeeded or failed, their
// output (which may print what the commands hold, such as passwords) is
// left out, also from the errors.
func (r Run) withoutCommandOutput() Run {
	if c := r.CommandResults(); len(c) > 0 {
		for i := range c {
			c[i].Output = ""
		}
		r.Commands, _ = json.Marshal(c)
	}
	if slices.ContainsFunc(r.Errors, func(e string) bool { return strings.HasPrefix(e, commandOutputPrefix) }) {
		errs := make([]string, 0, len(r.Errors))
		for _, e := range r.Errors {
			if !strings.HasPrefix(e, commandOutputPrefix) {
				errs = append(errs, e)
			}
		}
		r.Errors = errs
	}
	return r
}

// commandOutputNote stands in notifications for the output of a failed
// command (S22). English catalog key.
const commandOutputNote = "command output: see the run in the console"

// notifiedErrors are the run errors for notifications (mail, chat,
// webhooks): the output of a failed command before or after the backup,
// which may print what the command holds (such as passwords) and goes to
// people and services that may not see the commands, is replaced by one
// note.
func (r Run) notifiedErrors(note string) []string {
	if !slices.ContainsFunc(r.Errors, func(e string) bool { return strings.HasPrefix(e, commandOutputPrefix) }) {
		return r.Errors
	}
	out := make([]string, 0, len(r.Errors))
	noted := false
	for _, e := range r.Errors {
		if !strings.HasPrefix(e, commandOutputPrefix) {
			out = append(out, e)
		} else if !noted {
			out, noted = append(out, note), true
		}
	}
	return out
}

// RecoveryAgentTTL is how long an agent started from recovery media stays in
// the list after it was last online: it only existed for one restore.
const RecoveryAgentTTL = 7 * 24 * time.Hour

// RemoveStaleRecoveryAgents deletes recovery agents that have been offline
// longer than RecoveryAgentTTL and have no run queued or in progress. It
// returns their host names.
func (s *Store) RemoveStaleRecoveryAgents(ctx context.Context, now time.Time) ([]string, error) {
	rows, err := s.db.Query(ctx, `DELETE FROM agents a WHERE a.recovery AND COALESCE(a.last_seen_at, a.enrolled_at) < $1
		AND NOT EXISTS (SELECT 1 FROM runs r WHERE r.agent_id=a.id AND r.status IN ('queued','running'))
		RETURNING a.hostname`, now.Add(-RecoveryAgentTTL))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// minParallelVersion is the first agent version that runs several runs at
// once.
const minParallelVersion = "0.39.0"

// SetAgentMaxRuns sets how many runs an agent may execute at once (1–8).
func (s *Store) SetAgentMaxRuns(ctx context.Context, id int64, n int) error {
	if n < 1 || n > 8 {
		return errors.New("an agent runs 1 to 8 jobs at once")
	}
	ct, err := s.db.Exec(ctx, `UPDATE agents SET max_runs=$2 WHERE id=$1`, id, n)
	if err == nil && ct.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// Parallel reports whether the agent can run several runs at once.
func (a Agent) Parallel() bool { return !agentOlder(a, minParallelVersion) }

// afterFinish runs a step that follows a saved run result, with a few
// tries: a short database hiccup must not lose it, and the result is not
// reported back as failed because of it.
func (s *Store) afterFinish(ctx context.Context, what string, f func(context.Context) error) error {
	var err error
	for try := 0; try < 3; try++ {
		if try > 0 {
			select {
			case <-ctx.Done():
				return fmt.Errorf("%s: %w", what, err)
			case <-time.After(time.Duration(try) * time.Second):
			}
		}
		if err = f(ctx); err == nil {
			return nil
		}
	}
	return fmt.Errorf("%s: %w", what, err)
}

// expiredBackupReason says why a restore point can no longer be restored:
// its run is marked expired, which retention, deleting the restore point
// and deleting its storage target (#189) all do.
const expiredBackupReason = "no longer exists: it was removed by the retention policy, deleted, or its storage target was removed"

var errExpiredBackup = errors.New("this restore point " + expiredBackupReason)
