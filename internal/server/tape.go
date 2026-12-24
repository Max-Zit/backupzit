package server

// Tape (LTO) storage targets (branch feature/lto): the console side. A tape
// target is bound to one Linux agent, the computer the drive (and the
// changer, if any) is connected to. Only copy jobs write to it: each copy
// run is a session of a tape set, which starts with a full copy and takes
// incremental sessions until the copy job starts the next set. The agent
// reports what it wrote (Details "tape"), what is in the library
// ("tape_inventory") and the tapes it labeled ("tape_label"); the console
// keeps the catalog (tape_sets, tape_sessions, tape_media) and decides the
// rotation and which tapes may be overwritten.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/backend"
)

// TapeTarget holds the settings of a tape storage target (Target.Kind
// "tape"); other targets leave it empty.
type TapeTarget struct {
	// TapeAgentID is the agent the drive is connected to: it runs every
	// copy, restore and tape run of the target.
	TapeAgentID int64
	// TapeDrive is the non-rewinding drive device (/dev/nstN); TapeChanger
	// the SCSI generic device of the changer (/dev/sgN), "" for a
	// standalone drive; TapeDriveIndex the drive's number in the changer.
	TapeDrive      string
	TapeChanger    string
	TapeDriveIndex int
	// TapeBlockSize in bytes (64 KiB to 1 MiB).
	TapeBlockSize int
	// TapePools are the names of the target's pools; copy jobs choose one.
	TapePools []string
	// TapeMirrorDir is the folder on the agent that keeps the metadata of
	// the sets written (the agent's default when empty).
	TapeMirrorDir string
	// TapeKeepSets is how many tape sets of each copy job are kept; older
	// ones are recycled.
	TapeKeepSets int
	// TapeBufferDir is a folder on a fast disk of the agent where a copy
	// collects TapeBufferGiB of data before it writes them to tape in one go
	// (empty: in memory, #124).
	TapeBufferDir string
	TapeBufferGiB int
}

const (
	defaultTapeBlockSize = 262144
	defaultTapePool      = "default"
	defaultTapeKeepSets  = 2
	defaultTapeBufferGiB = 5
	maxTapeBufferGiB     = 200
	defaultTapeFullEvery = 7
	// maxQueuedTapeLabels caps the tape runs of one kind queued at once.
	maxQueuedTapeLabels = 50
	maxTapeFullEvery    = 365
	maxTapeKeepSets     = 1000
	maxTapePools        = 16
	// maxTapeWaitBody limits the body of a tape-wait report.
	maxTapeWaitBody = 16 << 10
)

// tapeBlockSizes are the block sizes a tape target may use.
var tapeBlockSizes = []int{65536, 131072, 262144, 524288, 1048576}

var (
	// The agent resolves a /dev/tape/by-id or by-path link and opens it only
	// when it leads to a tape or SCSI generic device (#124).
	tapeDriveRe   = regexp.MustCompile(`^(/dev/nst[0-9]{1,4}|/dev/tape/by-(id|path)/[A-Za-z0-9._:+-]{1,200}-nst)$`)
	tapeChangerRe = regexp.MustCompile(`^(/dev/(sg|sch)[0-9]{1,4}|/dev/tape/by-(id|path)/[A-Za-z0-9._:+-]{1,200})$`)
	tapePoolRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,63}$`)
	tapeBarcodeRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,32}$`)
	// tapeIDRe matches the set and tape UUIDs the agent reports.
	tapeIDRe = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
	// tapeSnapshotRe matches snapshot IDs.
	tapeSnapshotRe = regexp.MustCompile(`^[0-9a-f]{8,128}$`)
)

var (
	errTapeNoCheck  = errors.New("tapes are not checked by a data check: restore files from them to test them")
	errTapeNoTest   = errors.New("tapes get no restore tests: restore files from them to test them")
	errTapeCopyOnly = errors.New("a tape target takes backup copies only: create a backup job to disk or network storage, then a copy job to the tape")
)

// Tape media states and locations (tape_media).
const (
	TapeBlank      = "blank"
	TapeInSet      = "in_set"
	TapeFull       = "full"
	TapeRecyclable = "recyclable"
	TapeForeign    = "foreign"
	TapeDamaged    = "damaged"

	TapeInSlot  = "slot"
	TapeInDrive = "drive"
	TapeOffline = "offline"
	TapeOffsite = "offsite"
)

// IsTape reports whether t is a tape target.
func (t Target) IsTape() bool { return t.Kind == "tape" }

// TapeDefaultPool is the pool of copy jobs that choose none.
func (t Target) TapeDefaultPool() string {
	if len(t.TapePools) > 0 {
		return t.TapePools[0]
	}
	return defaultTapePool
}

// TapeBlockKiB is the block size in KiB, for the page.
func (t Target) TapeBlockKiB() int {
	if t.TapeBlockSize <= 0 {
		return defaultTapeBlockSize / 1024
	}
	return t.TapeBlockSize / 1024
}

// TapeKeep is how many sets of a copy job the target keeps.
func (t Target) TapeKeep() int {
	if t.TapeKeepSets <= 0 {
		return defaultTapeKeepSets
	}
	return t.TapeKeepSets
}

func tapePoolsOrEmpty(p []string) []string {
	if p == nil {
		return []string{}
	}
	return p
}

// parseTapePools reads the pool names of the form: separated by commas or
// lines, without duplicates.
func parseTapePools(s string) []string {
	var out []string
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == '\n' || r == '\r' }) {
		f = strings.TrimSpace(f)
		if f != "" && !slices.ContainsFunc(out, func(o string) bool { return strings.EqualFold(o, f) }) {
			out = append(out, f)
		}
	}
	return out
}

// checkTapePools validates pool names (empty: the default pool).
func checkTapePools(pools []string) ([]string, error) {
	if len(pools) == 0 {
		return []string{defaultTapePool}, nil
	}
	if len(pools) > maxTapePools {
		return nil, fmt.Errorf("a tape target has at most %d pools", maxTapePools)
	}
	for _, p := range pools {
		if !tapePoolRe.MatchString(p) {
			return nil, fmt.Errorf("%q is not a pool name: letters, digits, spaces, dots, dashes and underscores, up to 64 characters", p)
		}
	}
	return pools, nil
}

// checkTapeMirrorDir validates the mirror folder on the agent ("" is the
// default).
func checkTapeMirrorDir(p string) error {
	if p == "" {
		return nil
	}
	if len(p) > 255 || !strings.HasPrefix(p, "/") || path.Clean(p) != p || p == "/" || strings.ContainsFunc(p, unicode.IsControl) {
		return errors.New("the mirror folder must be an absolute Linux path such as /var/lib/backupzit/tape")
	}
	for _, sys := range []string{"/proc", "/sys", "/dev", "/run", "/boot", "/etc"} {
		if p == sys || strings.HasPrefix(p, sys+"/") {
			return fmt.Errorf("the mirror folder cannot be below %s", sys)
		}
	}
	return nil
}

// checkTapeBuffer checks the buffer folder and its chunk size. The agent
// checks the folder itself again: it must exist and only root may write there.
func checkTapeBuffer(t *Target) error {
	t.TapeBufferDir = strings.TrimSpace(t.TapeBufferDir)
	if t.TapeBufferGiB == 0 {
		t.TapeBufferGiB = defaultTapeBufferGiB
	}
	if t.TapeBufferGiB < 1 || t.TapeBufferGiB > maxTapeBufferGiB {
		return fmt.Errorf("the buffer chunk is 1 to %d GiB", maxTapeBufferGiB)
	}
	if t.TapeBufferDir != "" && checkTapeMirrorDir(t.TapeBufferDir) != nil {
		return errors.New("the buffer folder must be an absolute Linux path such as /mnt/ssd/tape-buffer, not a system folder")
	}
	return nil
}

// checkTapeTarget validates a new tape target and fills its defaults. The
// drive is on a Linux agent (the agent reads and writes the tapes with the
// Linux tape driver), which must be installed (no recovery system).
func (s *Store) checkTapeTarget(ctx context.Context, t *Target) error {
	if t.TapeAgentID <= 0 {
		return errors.New("choose the agent the tape drive is connected to")
	}
	a, err := s.GetAgent(ctx, t.TapeAgentID)
	if err != nil || a.RemovedAt != nil {
		return errors.New("choose the agent the tape drive is connected to")
	}
	if a.Recovery {
		return errors.New("a recovery system cannot use a tape drive: choose an installed agent")
	}
	if !isLinuxAgent(a) {
		return fmt.Errorf("%s is not a Linux computer: tape drives are used by Linux agents only", a.Name())
	}
	if a.Arch != "" && a.Arch != "amd64" {
		return fmt.Errorf("%s runs on %s: tape drives are used by Linux agents on amd64 (x86-64) only", a.Name(), a.Arch)
	}
	t.TapeDrive, t.TapeChanger = strings.TrimSpace(t.TapeDrive), strings.TrimSpace(t.TapeChanger)
	if !tapeDriveRe.MatchString(t.TapeDrive) {
		return errors.New("the tape drive must be a non-rewinding device such as /dev/nst0 or a /dev/tape/by-id/...-nst name")
	}
	if t.TapeChanger != "" && !tapeChangerRe.MatchString(t.TapeChanger) {
		return errors.New("the changer must be a device such as /dev/sg3, /dev/sch0 or a /dev/tape/by-id/...-changer name (empty for a standalone drive)")
	}
	if t.TapeDriveIndex < 0 || t.TapeDriveIndex > 255 {
		return errors.New("the drive number in the changer is 0 to 255")
	}
	if t.TapeChanger == "" {
		t.TapeDriveIndex = 0
	}
	if t.TapeBlockSize == 0 {
		t.TapeBlockSize = defaultTapeBlockSize
	}
	if !slices.Contains(tapeBlockSizes, t.TapeBlockSize) {
		return errors.New("the block size is 64, 128, 256, 512 or 1024 KiB")
	}
	if t.TapePools, err = checkTapePools(t.TapePools); err != nil {
		return err
	}
	if err := s.checkSharedTapeDrive(ctx, *t, a); err != nil {
		return err
	}
	t.TapeMirrorDir = strings.TrimSpace(t.TapeMirrorDir)
	if err := checkTapeMirrorDir(t.TapeMirrorDir); err != nil {
		return err
	}
	if err := checkTapeBuffer(t); err != nil {
		return err
	}
	if t.TapeKeepSets == 0 {
		t.TapeKeepSets = defaultTapeKeepSets
	}
	if t.TapeKeepSets < 1 || t.TapeKeepSets > maxTapeKeepSets {
		return fmt.Errorf("keep 1 to %d tape sets", maxTapeKeepSets)
	}
	t.URL = "tape://" + t.TapeDrive
	t.AgentsOnly = false
	return nil
}

// isTapeTarget reports whether the target with id is a tape target.
func (s *Store) isTapeTarget(ctx context.Context, id int64) bool {
	var kind string
	_ = s.db.QueryRow(ctx, `SELECT kind FROM storage_targets WHERE id=$1`, id).Scan(&kind)
	return kind == "tape"
}

// tapeBusySQL keeps a run of a tape target waiting while another run of
// the same target runs: one drive does one thing at a time (an inventory
// moving tapes in the middle of a copy would break it). Alias r is the run.
const tapeBusySQL = `(r.target_id IS NOT NULL AND EXISTS (SELECT 1 FROM storage_targets tt WHERE tt.id=r.target_id AND tt.kind='tape')
	AND EXISTS (SELECT 1 FROM runs tb WHERE tb.target_id=r.target_id AND tb.status='running' AND tb.id<>r.id))`

// tapeClaimLockSQL takes a transaction lock per tape target that has a
// queued run of agent $1, in target order: two claims at the same moment
// would otherwise both pass tapeBusySQL and run on one drive at once
// (review L6).
const tapeClaimLockSQL = `SELECT pg_advisory_xact_lock(7316542, (x.target_id % 2147483647)::int) FROM (
	SELECT DISTINCT r.target_id FROM runs r JOIN storage_targets tt ON tt.id=r.target_id AND tt.kind='tape'
	WHERE r.agent_id=$1 AND r.status='queued' ORDER BY r.target_id) x`

// checkTapeJob: only copy jobs write to tape, and they run on the agent of
// the drive; their pool and rotation are checked and filled. Jobs to other
// storage carry no tape options.
func (s *Store) checkTapeJob(ctx context.Context, j *Job) error {
	t, err := s.GetTarget(ctx, j.TargetID)
	if err != nil || !t.IsTape() {
		j.Options.TapePool, j.Options.TapeFullEvery = "", 0
		return nil
	}
	if j.Kind != JobCopy {
		return errTapeCopyOnly
	}
	if t.TapeAgentID == 0 {
		return errors.New("the agent of the tape drive was removed: add the tape target again with its new agent")
	}
	if j.AgentID != t.TapeAgentID {
		name := fmt.Sprintf("agent %d", t.TapeAgentID)
		if a, err := s.GetAgent(ctx, t.TapeAgentID); err == nil {
			name = a.Name()
		}
		return fmt.Errorf("the tape drive of %s is connected to %s: choose it as the agent that copies (it must reach the source job's storage)", t.Name, name)
	}
	if j.Options.TapePool == "" {
		j.Options.TapePool = t.TapeDefaultPool()
	}
	if !slices.Contains(t.TapePools, j.Options.TapePool) && !(len(t.TapePools) == 0 && j.Options.TapePool == defaultTapePool) {
		return fmt.Errorf("the tape target %s has no pool %q", t.Name, j.Options.TapePool)
	}
	if j.Options.TapeFullEvery == 0 {
		j.Options.TapeFullEvery = defaultTapeFullEvery
	}
	if j.Options.TapeFullEvery < 1 || j.Options.TapeFullEvery > maxTapeFullEvery {
		return fmt.Errorf("a new tape set starts every 1 to %d runs", maxTapeFullEvery)
	}
	return nil
}

// ---- what the agent gets

// tapeBackendOptions are the backend options of t for the agent (the
// fields LTO agents read, backend.Options).
func tapeBackendOptions(t Target, pool string) backend.Options {
	if pool == "" {
		pool = t.TapeDefaultPool()
	}
	bs := t.TapeBlockSize
	if bs == 0 {
		bs = defaultTapeBlockSize
	}
	return backend.Options{
		TapeDrive: t.TapeDrive, TapeChanger: t.TapeChanger, TapeBlockSize: bs, TapePool: pool,
		TapeMirrorDir:  t.TapeMirrorDir, // empty: the agent's default
		TapeDriveIndex: t.TapeDriveIndex,
		TapeBufferDir:  t.TapeBufferDir, TapeBufferGiB: t.TapeBufferGiB,
	}
}

// tapeRunParams are the tape fields of a run for the agent
// (api.Repository and api.Run tape fields).
type tapeRunParams struct {
	Repo backend.Options
	// SetID "" asks a copy to start a new set (a full copy); the agent may
	// start one by itself too, so the console takes the set of each copy
	// from its result.
	SetID      string
	FullEvery  int
	Recyclable []string
	// tape_label runs: Force overwrites the recyclable tape whose label has
	// ExpectUUID ("": a tape without a BackupZit label, by its barcode).
	Barcode    string
	Force      bool
	ExpectUUID string
	// Foreign: the user confirmed overwriting a tape that holds data of
	// another program (no BackupZit label).
	Foreign bool
	// LiveSets (Prune): the sets of the target the console keeps; the agent
	// removes its mirrors of the others (copies and inventories).
	Prune    bool
	LiveSets []string
}

func newTapeRunParams(t Target, pool string) *tapeRunParams {
	return &tapeRunParams{Repo: tapeBackendOptions(t, pool), Recyclable: []string{}}
}

// apply puts p into the run the agent gets.
func (p *tapeRunParams) apply(ar *api.Run) {
	o := p.Repo
	ar.Repository.TapeDrive, ar.Repository.TapeChanger, ar.Repository.TapeBlockSize = o.TapeDrive, o.TapeChanger, o.TapeBlockSize
	ar.Repository.TapePool, ar.Repository.TapeMirrorDir, ar.Repository.TapeDriveIndex = o.TapePool, o.TapeMirrorDir, o.TapeDriveIndex
	ar.Repository.TapeBufferDir, ar.Repository.TapeBufferGiB = o.TapeBufferDir, o.TapeBufferGiB
	ar.TapeSetID, ar.TapeFullEvery, ar.TapeRecyclable = p.SetID, p.FullEvery, p.Recyclable
	ar.TapePruneMirrors, ar.TapeLiveSets = p.Prune, p.LiveSets
	if ar.Kind == api.RunTapeLabel {
		ar.TapeBarcode, ar.TapePool, ar.TapeForce, ar.TapeExpectUUID = p.Barcode, o.TapePool, p.Force, p.ExpectUUID
		ar.TapeForeign = p.Foreign
	}
}

// tapeRunKinds are the runs that may use a tape target: tapes restore
// files and folders only (no images, VMs, systems or databases, no
// restore tests or data checks).
var tapeRunKinds = []string{api.KindCopy, api.RunTapeInventory, api.RunTapeLabel, api.KindRestore}

// tapeOnlyFiles takes the restore forms a backup on tape cannot serve out
// of the form data: tapes restore files and folders only.
func (s *Server) tapeOnlyFiles(ctx context.Context, run Run, data map[string]any) {
	if run.TargetID == nil || !s.store.isTapeTarget(ctx, *run.TargetID) {
		return
	}
	data["TapeOnlyFiles"] = true
	data["VM"], data["System"], data["SQLPoints"] = (*vmBackupDetails)(nil), (*systemDetails)(nil), nil
	data["Browsable"], data["Containers"] = false, false
}

// errTapeFilesOnly refuses restores of a backup on tape other than files.
var errTapeFilesOnly = errors.New("this backup is on tape: tapes restore files and folders only; restore VMs, systems, disks and databases from the backup on disk")

// refuseTapeRestore tells why backup run id cannot be restored with kind
// (a restore form other than files), nil when it can.
func (s *Server) refuseTapeRestore(ctx context.Context, id int64, kind string) error {
	b, err := s.store.GetRun(ctx, id)
	if err != nil || b.TargetID == nil || !s.store.isTapeTarget(ctx, *b.TargetID) {
		return nil
	}
	if kind != "" && kind != "files" {
		return errTapeFilesOnly
	}
	return nil
}

// checkTapeRun refuses a run of tape target t that another agent than the
// drive's would get, or that cannot use tapes.
func (s *Server) checkTapeRun(ctx context.Context, t Target, run *Run) error {
	if !slices.Contains(tapeRunKinds, run.Kind) {
		return fmt.Errorf("a %s cannot use the tape target %s", strings.ToLower(kindTitleEN(run.Kind)), t.Name)
	}
	if t.TapeAgentID == 0 {
		return fmt.Errorf("the agent of the tape drive of %s was removed", t.Name)
	}
	if run.AgentID != t.TapeAgentID {
		name := fmt.Sprintf("agent %d", t.TapeAgentID)
		if a, err := s.store.GetAgent(ctx, t.TapeAgentID); err == nil {
			name = a.Name()
		}
		return fmt.Errorf("the tape drive of %s is connected to %s: only that agent reads and writes its tapes", t.Name, name)
	}
	return nil
}

// tapeParams are the tape fields of run for its agent, nil when the run
// does not use a tape target.
func (s *Server) tapeParams(ctx context.Context, run Run) (*tapeRunParams, error) {
	if run.TargetID == nil {
		return nil, nil
	}
	t, err := s.store.GetTarget(ctx, *run.TargetID)
	if err != nil || !t.IsTape() {
		return nil, nil
	}
	switch run.Kind {
	case api.KindCopy:
		if run.JobID == nil {
			return nil, errors.New("copy job was deleted")
		}
		j, err := s.store.GetJob(ctx, *run.JobID)
		if err != nil {
			return nil, errors.New("copy job was deleted")
		}
		p := newTapeRunParams(t, j.Options.TapePool)
		p.FullEvery = j.Options.TapeFullEvery
		if p.FullEvery <= 0 {
			p.FullEvery = defaultTapeFullEvery
		}
		if p.SetID, err = s.store.tapeSetToContinue(ctx, t.ID, j.ID, p.FullEvery); err != nil {
			return nil, err
		}
		if p.Recyclable, err = s.store.tapeRecyclable(ctx, t.ID, p.Repo.TapePool); err != nil {
			return nil, err
		}
		if p.LiveSets, err = s.store.tapeLiveSets(ctx, t.ID); err != nil {
			return nil, err
		}
		p.Prune = true
		return p, nil
	case api.RunTapeLabel:
		var barcode, pool string
		if len(run.Paths) > 0 {
			barcode = run.Paths[0]
		}
		if len(run.Paths) > 1 {
			pool = run.Paths[1]
		}
		p := newTapeRunParams(t, pool)
		p.Barcode = barcode
		p.Foreign = len(run.Paths) > 3 && run.Paths[3] == "foreign"
		// Overwriting is decided now, not when the run was queued: the tape
		// must still be recyclable, and the agent overwrites only the tape
		// whose label is the one recycled (review H3).
		if p.Force, p.ExpectUUID, err = s.store.tapeLabelForce(ctx, t.ID, barcode); err != nil {
			return nil, err
		}
		return p, nil
	case api.RunTapeInventory:
		p := newTapeRunParams(t, "")
		if p.LiveSets, err = s.store.tapeLiveSets(ctx, t.ID); err != nil {
			return nil, err
		}
		p.Prune = true
		return p, nil
	}
	// A restore: the set that holds the snapshot.
	set, pool := s.store.tapeSetOfSnapshot(ctx, t.ID, run.SnapshotID)
	if set == "" {
		return nil, errors.New("the console has no tape set with this backup: run an inventory of the tapes or restore from another copy")
	}
	p := newTapeRunParams(t, pool)
	p.SetID = set
	return p, nil
}

// tapeLiveSets are the sets of target the console keeps (not recycled):
// the agent keeps their mirrors (review L1).
func (s *Store) tapeLiveSets(ctx context.Context, targetID int64) ([]string, error) {
	rows, err := s.db.Query(ctx, `SELECT id FROM tape_sets WHERE target_id=$1 AND state<>'expired' ORDER BY started_at`, targetID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// tapeLabelForce tells whether a labeling of the tape with barcode may
// overwrite it: only while it is marked recyclable. uuid is the label it
// had then ("": it had no BackupZit label).
func (s *Store) tapeLabelForce(ctx context.Context, targetID int64, barcode string) (bool, string, error) {
	if barcode == "" {
		return false, "", nil
	}
	var uuid string
	err := s.db.QueryRow(ctx, `SELECT uuid FROM tape_media WHERE target_id=$1 AND barcode=$2 AND state='recyclable'`, targetID, barcode).Scan(&uuid)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, "", nil
	}
	return err == nil, uuid, err
}

// tapeSetToContinue is the open set of the copy job that takes the next
// session, "" when the next copy starts a new set (none yet, or the open
// one has fullEvery sessions).
func (s *Store) tapeSetToContinue(ctx context.Context, targetID, jobID int64, fullEvery int) (string, error) {
	var id string
	var sessions int
	err := s.db.QueryRow(ctx, `SELECT s.id, (SELECT count(*) FROM tape_sessions x WHERE x.set_id=s.id) FROM tape_sets s
		WHERE s.target_id=$1 AND s.job_id=$2 AND s.state='open' ORDER BY s.started_at DESC LIMIT 1`, targetID, jobID).Scan(&id, &sessions)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if sessions >= fullEvery {
		return "", nil
	}
	return id, nil
}

// tapeRecyclable lists the tapes of the pool the agent may overwrite (see
// api.Run.TapeRecyclable): a labelled tape by the UUID of the label it had
// when it was recycled ("uuid:"), a tape without a label of this console
// by its barcode ("barcode:"). A barcode alone never lets the agent
// overwrite a tape that carries a BackupZit label: that label may be newer
// than the console knows (review H2).
func (s *Store) tapeRecyclable(ctx context.Context, targetID int64, pool string) ([]string, error) {
	rows, err := s.db.Query(ctx, `SELECT uuid, barcode FROM tape_media WHERE target_id=$1 AND state='recyclable' AND (pool=$2 OR pool='') ORDER BY id`, targetID, pool)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var u, b string
		if err := rows.Scan(&u, &b); err != nil {
			return nil, err
		}
		v := "uuid:" + u
		if u == "" {
			v = "barcode:" + b
		}
		if v != "barcode:" && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out, rows.Err()
}

// tapeSetOfSnapshot is the newest set of target that holds the snapshot,
// and its pool.
func (s *Store) tapeSetOfSnapshot(ctx context.Context, targetID int64, snapshot string) (set, pool string) {
	if snapshot == "" {
		return "", ""
	}
	_ = s.db.QueryRow(ctx, `SELECT s.id, s.pool FROM tape_sessions x JOIN tape_sets s ON s.id=x.set_id
		WHERE s.target_id=$1 AND s.state<>'expired' AND ($2 = ANY(x.snapshots) OR x.run_id IN (SELECT id FROM runs WHERE snapshot_id=$2 AND target_id=$1))
		ORDER BY x.created_at DESC LIMIT 1`, targetID, snapshot).Scan(&set, &pool)
	return set, pool
}

// ---- results

// tapeDetails are the tape parts of a run's Details.
type tapeDetails struct {
	Tape      *api.TapeSession   `json:"tape"`
	Inventory *api.TapeInventory `json:"tape_inventory"`
	Label     *api.TapeMedia     `json:"tape_label"`
}

// checkTapeMedia validates a tape as an agent reports it.
func checkTapeMedia(m api.TapeMedia) error {
	if m.Barcode != "" && !tapeBarcodeRe.MatchString(m.Barcode) {
		return fmt.Errorf("invalid barcode %q", m.Barcode)
	}
	if m.UUID != "" && !tapeIDRe.MatchString(m.UUID) {
		return fmt.Errorf("invalid tape ID %q", m.UUID)
	}
	if m.SetID != "" && !tapeIDRe.MatchString(m.SetID) {
		return fmt.Errorf("invalid set ID %q", m.SetID)
	}
	if m.Pool != "" && !tapePoolRe.MatchString(m.Pool) {
		return fmt.Errorf("invalid pool %q", m.Pool)
	}
	if m.Seq < 0 || m.Seq > 1000000 || m.Slot < 0 || m.Slot > 100000 || m.BytesWritten < 0 {
		return errors.New("invalid tape numbers")
	}
	return nil
}

// recordTapeResult stores what a finished run of a tape target reports in
// the catalog; then the sets of its copy job past the retention are
// recycled. A wait for a tape ends with the run.
func (s *Store) recordTapeResult(ctx context.Context, runID int64, res api.RunResult) {
	run, err := s.GetRun(ctx, runID)
	if err != nil || run.TargetID == nil {
		return
	}
	t, err := s.GetTarget(ctx, *run.TargetID)
	if err != nil || !t.IsTape() {
		return
	}
	if _, err := s.db.Exec(ctx, `DELETE FROM tape_waits WHERE run_id=$1`, runID); err != nil {
		slog.Error("end the wait for a tape", "run", runID, "err", err)
	}
	defer func() {
		if err := s.expireEmptyTapeSets(ctx, t); err != nil {
			slog.Error("tape set retention", "target", t.ID, "err", err)
		}
	}()
	if res.Status == api.StatusFailed || len(res.Details) == 0 {
		return
	}
	var d tapeDetails
	if err := json.Unmarshal(res.Details, &d); err != nil {
		slog.Warn("tape results unreadable", "run", runID, "err", err)
		return
	}
	switch {
	case run.Kind == api.KindCopy && d.Tape != nil:
		var jobID int64
		if run.JobID != nil {
			jobID = *run.JobID
		}
		if err := s.recordTapeSession(ctx, t, run, jobID, *d.Tape); err != nil {
			slog.Error("record the tape session", "run", runID, "err", err)
			return
		}
		if jobID != 0 {
			if err := s.applyTapeRetention(ctx, t, jobID); err != nil {
				slog.Error("tape set retention", "target", t.ID, "job", jobID, "err", err)
			}
		}
	case run.Kind == api.RunTapeInventory && d.Inventory != nil:
		if err := s.recordTapeInventory(ctx, t, *d.Inventory); err != nil {
			slog.Error("record the tape inventory", "run", runID, "err", err)
		}
	case run.Kind == api.RunTapeLabel && d.Label != nil:
		if err := checkTapeMedia(*d.Label); err != nil {
			slog.Warn("tape label result refused", "run", runID, "err", err)
			return
		}
		m := *d.Label
		if m.Pool == "" && len(run.Paths) > 1 {
			m.Pool = run.Paths[1]
		}
		m.SetID, m.Seq = "", 0
		if _, err := s.upsertTapeMedia(ctx, s.db, t.ID, m, TapeBlank, true); err != nil {
			slog.Error("record the labeled tape", "run", runID, "err", err)
		}
	}
}

// txBeginner is a pool or a transaction: upsertTapeMedia works in a
// transaction (a savepoint) of its own.
type txBeginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// upsertTapeMedia adds or updates a tape of target, found by its UUID or
// barcode, and returns its row (0: a tape that cannot be told apart).
// state "" keeps the stored state (new tapes: blank); force sets the state
// even when the tape was marked recyclable or damaged. It runs in a
// savepoint of db: a failure leaves the caller's transaction usable.
func (s *Store) upsertTapeMedia(ctx context.Context, db txBeginner, targetID int64, m api.TapeMedia, state string, force bool) (int64, error) {
	if m.UUID == "" && m.Barcode == "" {
		return 0, nil // a tape without a label or barcode cannot be told apart
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	id, err := upsertTapeMediaTx(ctx, tx, targetID, m, state, force)
	if err != nil {
		return 0, err
	}
	return id, tx.Commit(ctx)
}

func upsertTapeMediaTx(ctx context.Context, db pgx.Tx, targetID int64, m api.TapeMedia, state string, force bool) (int64, error) {
	loc, slot := "", 0
	switch {
	case m.InDrive:
		loc = TapeInDrive
	case m.Slot > 0:
		loc, slot = TapeInSlot, m.Slot
	}
	// The rows of the label (uuid) and of the cartridge (barcode) may be two
	// (a tape labelled on a standalone drive, then found in the library; a
	// cartridge relabelled): they are merged, as both unique indexes would
	// refuse the update and lose the whole session record (review M4).
	var byUUID, byBarcode int64
	if m.UUID != "" {
		if err := db.QueryRow(ctx, `SELECT id FROM tape_media WHERE target_id=$1 AND uuid=$2`, targetID, m.UUID).Scan(&byUUID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return 0, err
		}
	}
	if m.Barcode != "" {
		if err := db.QueryRow(ctx, `SELECT id FROM tape_media WHERE target_id=$1 AND barcode=$2`, targetID, m.Barcode).Scan(&byBarcode); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return 0, err
		}
	}
	id := byUUID
	if id == 0 {
		id = byBarcode
	}
	if byUUID != 0 && byBarcode != 0 && byUUID != byBarcode {
		// The barcode is on the cartridge with this label now. Its other row
		// without a label of its own is this tape: removed; one with another
		// label is that older label, gone from the cartridge: it keeps its
		// history without the barcode.
		if _, err := db.Exec(ctx, `DELETE FROM tape_media WHERE id=$1 AND uuid=''`, byBarcode); err != nil {
			return 0, err
		}
		if _, err := db.Exec(ctx, `UPDATE tape_media SET barcode='', location=CASE WHEN location IN ('slot','drive') THEN 'offline' ELSE location END, slot=0, updated_at=now() WHERE id=$1`, byBarcode); err != nil {
			return 0, err
		}
	}
	if id == 0 {
		if state == "" {
			state = TapeBlank
		}
		err := db.QueryRow(ctx, `INSERT INTO tape_media(target_id, barcode, uuid, pool, set_id, seq, state, location, slot, bytes_written, last_seen)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,now()) RETURNING id`,
			targetID, m.Barcode, m.UUID, m.Pool, m.SetID, m.Seq, state, loc, slot, m.BytesWritten).Scan(&id)
		return id, err
	}
	err := db.QueryRow(ctx, `UPDATE tape_media SET
		barcode=CASE WHEN $2<>'' THEN $2 ELSE barcode END,
		uuid=CASE WHEN $3<>'' THEN $3 ELSE uuid END,
		pool=CASE WHEN $4<>'' THEN $4 ELSE pool END,
		set_id=CASE WHEN $5<>'' OR $11 OR ($7 IN ('blank','foreign') AND state NOT IN ('recyclable','damaged')) THEN $5 ELSE set_id END,
		seq=CASE WHEN $5<>'' OR $11 OR ($7 IN ('blank','foreign') AND state NOT IN ('recyclable','damaged')) THEN $6 ELSE seq END,
		state=CASE WHEN $7='' THEN state WHEN $11 OR state NOT IN ('recyclable','damaged') THEN $7 ELSE state END,
		location=CASE WHEN $8<>'' THEN $8 ELSE location END,
		slot=CASE WHEN $8<>'' THEN $9 ELSE slot END,
		bytes_written=GREATEST(bytes_written, $10),
		last_seen=now(), updated_at=now()
		WHERE id=$1 RETURNING id`, id, m.Barcode, m.UUID, m.Pool, m.SetID, m.Seq, state, loc, slot, m.BytesWritten, force).Scan(&id)
	return id, err
}

// recordTapeSession stores a copy run's session: its set (new sets close
// the job's older open ones), the session and its tapes.
func (s *Store) recordTapeSession(ctx context.Context, t Target, run Run, jobID int64, x api.TapeSession) error {
	if !tapeIDRe.MatchString(x.SetID) || x.Session < 1 || x.Session > 1000000 || len(x.Tapes) > 1000 || len(x.Snapshots) > 100000 || x.Records < 0 || x.Bytes < 0 {
		return errors.New("invalid tape session")
	}
	for _, m := range x.Tapes {
		if err := checkTapeMedia(m); err != nil {
			return err
		}
		if m.SetID != "" && m.SetID != x.SetID {
			return errors.New("a tape of the session belongs to another set")
		}
	}
	snaps := []string{}
	for _, sn := range x.Snapshots {
		if !tapeSnapshotRe.MatchString(sn) {
			return fmt.Errorf("invalid snapshot ID %q", sn)
		}
		snaps = append(snaps, sn)
	}
	tapes, err := json.Marshal(x.Tapes)
	if err != nil {
		return err
	}
	pool := ""
	if j, err := s.GetJob(ctx, jobID); err == nil {
		pool = j.Options.TapePool
	}
	if pool == "" {
		pool = t.TapeDefaultPool()
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var owner int64
	err = tx.QueryRow(ctx, `SELECT target_id FROM tape_sets WHERE id=$1 FOR UPDATE`, x.SetID).Scan(&owner)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		if _, err := tx.Exec(ctx, `INSERT INTO tape_sets(id, target_id, job_id, pool, state) VALUES($1,$2,NULLIF($3::bigint,0),$4,'open')`, x.SetID, t.ID, jobID, pool); err != nil {
			return err
		}
		// A new set: the job's older sets take no more sessions.
		if _, err := tx.Exec(ctx, `UPDATE tape_sets SET state='closed', closed_at=now() WHERE target_id=$1 AND job_id=$2 AND id<>$3 AND state='open'`, t.ID, jobID, x.SetID); err != nil {
			return err
		}
	case err != nil:
		return err
	case owner != t.ID:
		return errors.New("the tape set belongs to another storage target")
	}
	if _, err := tx.Exec(ctx, `INSERT INTO tape_sessions(set_id, session, run_id, full_session, tapes, records, bytes, snapshots)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8)
		ON CONFLICT (set_id, session) DO UPDATE SET run_id=EXCLUDED.run_id, full_session=EXCLUDED.full_session, tapes=EXCLUDED.tapes,
			records=EXCLUDED.records, bytes=EXCLUDED.bytes, snapshots=EXCLUDED.snapshots`,
		x.SetID, x.Session, run.ID, x.Full, tapes, x.Records, x.Bytes, snaps); err != nil {
		return err
	}
	for _, m := range x.Tapes {
		m.SetID = x.SetID
		if m.Pool == "" {
			m.Pool = pool
		}
		state := TapeInSet
		if m.Full {
			state = TapeFull
		}
		// A tape the catalog cannot take is logged; the session (the restore
		// point) is recorded all the same (review M4).
		if _, err := s.upsertTapeMedia(ctx, tx, t.ID, m, state, true); err != nil {
			slog.Error("record a tape of the session", "run", run.ID, "set", x.SetID, "barcode", m.Barcode, "uuid", m.UUID, "err", err)
		}
	}
	return tx.Commit(ctx)
}

// recordTapeInventory stores what the agent found in the library or the
// drive. A changer's inventory is complete: catalog tapes it did not list
// are no longer in the library.
func (s *Store) recordTapeInventory(ctx context.Context, t Target, inv api.TapeInventory) error {
	if len(inv.Media) > 10000 {
		return errors.New("too many tapes in the inventory")
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	others := s.otherTargetPools(ctx, t)
	var seen []int64
	for _, m := range inv.Media {
		if err := checkTapeMedia(m); err != nil {
			slog.Warn("tape in the inventory skipped", "target", t.ID, "err", err)
			continue
		}
		if m.Labeled && m.Pool != "" && others[m.Pool] {
			continue // a tape of another target on the same drive
		}
		// Only what the agent read changes a tape's state: a tape in a slot
		// it never read, or whose label it could not read, keeps its state;
		// a tape of a set becomes blank only when it was read blank or
		// labelled again without a set (review M2).
		state := ""
		switch {
		case m.Foreign:
			state = TapeForeign
		case m.Blank:
			state = TapeBlank
		case !m.Labeled:
		case m.SetID == "":
			state = TapeBlank
		case m.SetID != "" && m.Full:
			state = TapeFull
		case m.SetID != "":
			state = TapeInSet
		}
		id, err := s.upsertTapeMedia(ctx, tx, t.ID, m, state, false)
		if err != nil {
			slog.Warn("tape in the inventory not recorded", "target", t.ID, "barcode", m.Barcode, "err", err)
			continue
		}
		if id != 0 {
			seen = append(seen, id)
		}
	}
	if inv.Changer && inv.Error == "" {
		if seen == nil {
			seen = []int64{}
		}
		if _, err := tx.Exec(ctx, `UPDATE tape_media SET location='offline', slot=0, updated_at=now() WHERE target_id=$1 AND location IN ('slot','drive') AND NOT (id = ANY($2))`, t.ID, seen); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// applyTapeRetention recycles the sets of a copy job past the target's
// "keep N sets" (never the open one), and sets whose restore points are
// all gone.
func (s *Store) applyTapeRetention(ctx context.Context, t Target, jobID int64) error {
	rows, err := s.db.Query(ctx, `SELECT id, state FROM tape_sets WHERE target_id=$1 AND job_id=$2 AND state<>'expired' ORDER BY started_at DESC`, t.ID, jobID)
	if err != nil {
		return err
	}
	type set struct{ id, state string }
	sets, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (set, error) {
		var x set
		return x, r.Scan(&x.id, &x.state)
	})
	if err != nil {
		return err
	}
	for i, x := range sets {
		if i >= t.TapeKeep() && x.state == "closed" {
			if err := s.expireTapeSet(ctx, t, x.id, fmt.Sprintf("more than %d tape sets of the copy job", t.TapeKeep())); err != nil {
				return err
			}
		}
	}
	return s.expireEmptyTapeSets(ctx, t)
}

// expireEmptyTapeSets recycles the closed sets of t whose restore points
// are all expired or gone.
func (s *Store) expireEmptyTapeSets(ctx context.Context, t Target) error {
	rows, err := s.db.Query(ctx, `SELECT s.id FROM tape_sets s WHERE s.target_id=$1 AND s.state='closed'
		AND NOT EXISTS (SELECT 1 FROM tape_sessions x JOIN runs r ON r.id=x.run_id WHERE x.set_id=s.id AND NOT r.expired)`, t.ID)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := s.expireTapeSet(ctx, t, id, "all its restore points expired"); err != nil {
			return err
		}
	}
	return nil
}

// expireAllEmptyTapeSets runs expireEmptyTapeSets for every tape target
// (the scheduler: restore points also expire outside tape runs).
func (s *Store) expireAllEmptyTapeSets(ctx context.Context) {
	rows, err := s.db.Query(ctx, `SELECT id FROM storage_targets WHERE kind='tape'`)
	if err != nil {
		slog.Error("tape set retention", "err", err)
		return
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		slog.Error("tape set retention", "err", err)
		return
	}
	for _, id := range ids {
		t, err := s.GetTarget(ctx, id)
		if err != nil {
			continue
		}
		if err := s.expireEmptyTapeSets(ctx, t); err != nil {
			slog.Error("tape set retention", "target", id, "err", err)
		}
	}
}

// expireTapeSet ends a set: its restore points expire and its tapes may be
// overwritten. why goes to the audit log.
func (s *Store) expireTapeSet(ctx context.Context, t Target, id, why string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	ct, err := tx.Exec(ctx, `UPDATE tape_sets SET state='expired', expired_at=now(), closed_at=COALESCE(closed_at, now()) WHERE id=$1 AND target_id=$2 AND state<>'expired'`, id, t.ID)
	if err != nil || ct.RowsAffected() == 0 {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE runs SET expired=true WHERE id IN (SELECT run_id FROM tape_sessions WHERE set_id=$1) AND target_id=$2`, id, t.ID); err != nil {
		return err
	}
	ct, err = tx.Exec(ctx, `UPDATE tape_media SET state='recyclable', updated_at=now() WHERE target_id=$1 AND set_id=$2 AND state IN ('in_set','full')`, t.ID, id)
	if err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if _, err := s.AppendAudit(ctx, "", "tape.set_expired", fmt.Sprintf("tape set %s of storage %s recycled (%s): its restore points expired, %d tapes may be overwritten", id, t.Name, why, ct.RowsAffected()), ""); err != nil {
		slog.Error("audit log", "err", err)
	}
	return nil
}

// ---- catalog for the pages

// TapeMediaRow is a tape of a target for the tape page.
type TapeMediaRow struct {
	ID           int64
	Barcode      string
	UUID         string
	Pool         string
	SetID        string
	Seq          int
	State        string
	Location     string
	Slot         int
	BytesWritten int64
	LastSeen     *time.Time
}

// Name is how the page names the tape: its barcode, else the start of its
// ID.
func (m TapeMediaRow) Name() string {
	if m.Barcode != "" {
		return m.Barcode
	}
	if len(m.UUID) > 8 {
		return m.UUID[:8]
	}
	return m.UUID
}

// Size is BytesWritten for the page.
func (m TapeMediaRow) Size() uint64 { return uint64(max(m.BytesWritten, 0)) } // #nosec G115 -- not negative

// shortTapeID is the start of a set or tape UUID, for the pages.
func shortTapeID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// tapeStateTitle names a tape state for people (English catalog text).
func tapeStateTitle(s string) string {
	return map[string]string{TapeBlank: "blank", TapeInSet: "in a set", TapeFull: "full", TapeRecyclable: "recyclable",
		TapeForeign: "foreign", TapeDamaged: "damaged"}[s]
}

// tapeLocationTitle names where a tape is (English catalog text).
func tapeLocationTitle(s string) string {
	return map[string]string{TapeInSlot: "slot", TapeInDrive: "drive", TapeOffline: "not in the library", TapeOffsite: "off-site", "": "unknown"}[s]
}

// tapeSetStateTitle names the state of a tape set (English catalog text).
func tapeSetStateTitle(s string) string {
	return map[string]string{"open": "open", "closed": "closed", "expired": "recycled"}[s]
}

func (s *Store) tapeMedia(ctx context.Context, targetID int64) ([]TapeMediaRow, error) {
	rows, err := s.db.Query(ctx, `SELECT id, barcode, uuid, pool, set_id, seq, state, location, slot, bytes_written, last_seen FROM tape_media
		WHERE target_id=$1 ORDER BY (barcode=''), barcode, uuid`, targetID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (TapeMediaRow, error) {
		var m TapeMediaRow
		return m, r.Scan(&m.ID, &m.Barcode, &m.UUID, &m.Pool, &m.SetID, &m.Seq, &m.State, &m.Location, &m.Slot, &m.BytesWritten, &m.LastSeen)
	})
}

func (s *Store) tapeMediaByID(ctx context.Context, targetID, id int64) (TapeMediaRow, error) {
	list, err := s.tapeMedia(ctx, targetID)
	if err != nil {
		return TapeMediaRow{}, err
	}
	for _, m := range list {
		if m.ID == id {
			return m, nil
		}
	}
	return TapeMediaRow{}, ErrNotFound
}

// TapeSetRow is a tape set with its sessions (restore points).
type TapeSetRow struct {
	ID        string
	JobID     *int64
	JobName   string
	Pool      string
	State     string
	StartedAt time.Time
	ClosedAt  *time.Time
	Sessions  []TapeSessionRow
	Tapes     []TapeMediaRow
}

// TapeSessionRow is a copy run of a set.
type TapeSessionRow struct {
	Session  int
	RunID    int64 // 0: the run was deleted
	Full     bool
	Records  int
	Bytes    int64
	At       time.Time
	Expired  bool
	Snapshot string
}

func (s *Store) tapeSets(ctx context.Context, targetID int64) ([]TapeSetRow, error) {
	rows, err := s.db.Query(ctx, `SELECT s.id, s.job_id, COALESCE(j.name,''), s.pool, s.state, s.started_at, s.closed_at FROM tape_sets s
		LEFT JOIN jobs j ON j.id=s.job_id WHERE s.target_id=$1 ORDER BY s.started_at DESC LIMIT 200`, targetID)
	if err != nil {
		return nil, err
	}
	sets, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (TapeSetRow, error) {
		var x TapeSetRow
		return x, r.Scan(&x.ID, &x.JobID, &x.JobName, &x.Pool, &x.State, &x.StartedAt, &x.ClosedAt)
	})
	if err != nil {
		return nil, err
	}
	media, err := s.tapeMedia(ctx, targetID)
	if err != nil {
		return nil, err
	}
	for i := range sets {
		rows, err := s.db.Query(ctx, `SELECT x.session, COALESCE(x.run_id,0), x.full_session, x.records, x.bytes, x.created_at, COALESCE(r.expired, true), COALESCE(r.snapshot_id,'')
			FROM tape_sessions x LEFT JOIN runs r ON r.id=x.run_id WHERE x.set_id=$1 ORDER BY x.session`, sets[i].ID)
		if err != nil {
			return nil, err
		}
		if sets[i].Sessions, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (TapeSessionRow, error) {
			var x TapeSessionRow
			return x, r.Scan(&x.Session, &x.RunID, &x.Full, &x.Records, &x.Bytes, &x.At, &x.Expired, &x.Snapshot)
		}); err != nil {
			return nil, err
		}
		for _, m := range media {
			if m.SetID == sets[i].ID {
				sets[i].Tapes = append(sets[i].Tapes, m)
			}
		}
		sort.Slice(sets[i].Tapes, func(a, b int) bool { return sets[i].Tapes[a].Seq < sets[i].Tapes[b].Seq })
	}
	return sets, nil
}

// Size is Bytes for the page.
func (x TapeSessionRow) Size() uint64 { return uint64(max(x.Bytes, 0)) } // #nosec G115 -- not negative

// TapeNeeded is a tape a restore reads.
type TapeNeeded struct {
	Name     string
	Seq      int
	Location string
	Slot     int
	State    string
}

// tapesNeeded lists the tapes a restore of run (a copy to tape, or a
// restore from one) reads: those of its set up to its session (a session
// may need data written by the sessions before it), in order.
func (s *Store) tapesNeeded(ctx context.Context, run Run) []TapeNeeded {
	if run.TargetID == nil {
		return nil
	}
	t, err := s.GetTarget(ctx, *run.TargetID)
	if err != nil || !t.IsTape() {
		return nil
	}
	var set string
	var session int
	err = s.db.QueryRow(ctx, `SELECT x.set_id, x.session FROM tape_sessions x JOIN tape_sets s ON s.id=x.set_id
		WHERE s.target_id=$1 AND (x.run_id=$2 OR ($3<>'' AND $3 = ANY(x.snapshots))) ORDER BY COALESCE(x.run_id=$2, false) DESC, x.created_at DESC LIMIT 1`,
		t.ID, run.ID, run.SnapshotID).Scan(&set, &session)
	if err != nil {
		return nil
	}
	rows, err := s.db.Query(ctx, `SELECT tapes FROM tape_sessions WHERE set_id=$1 AND session<=$2 ORDER BY session`, set, session)
	if err != nil {
		return nil
	}
	lists, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
	if err != nil {
		return nil
	}
	media, _ := s.tapeMedia(ctx, t.ID)
	var out []TapeNeeded
	for _, b := range lists {
		var tapes []api.TapeMedia
		_ = json.Unmarshal(b, &tapes)
		for _, m := range tapes {
			if slices.ContainsFunc(out, func(n TapeNeeded) bool { return n.Seq == m.Seq }) {
				continue
			}
			n := TapeNeeded{Name: m.Barcode, Seq: m.Seq}
			for _, c := range media {
				if (m.UUID != "" && c.UUID == m.UUID) || (m.Barcode != "" && c.Barcode == m.Barcode) {
					n.Name, n.Location, n.Slot, n.State = c.Name(), c.Location, c.Slot, c.State
				}
			}
			if n.Name == "" && len(m.UUID) >= 8 {
				n.Name = m.UUID[:8]
			}
			out = append(out, n)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Seq < out[b].Seq })
	return out
}

// TapeSessionInfo is the session a copy run wrote, for its run page.
type TapeSessionInfo struct {
	SetID    string
	Session  int
	Full     bool
	Records  int
	Bytes    int64
	SetState string
}

// tapeSessionOf is the tape session of a copy run, nil for other runs.
func (s *Store) tapeSessionOf(ctx context.Context, run Run) *TapeSessionInfo {
	if run.Kind != api.KindCopy {
		return nil
	}
	var x TapeSessionInfo
	if err := s.db.QueryRow(ctx, `SELECT x.set_id, x.session, x.full_session, x.records, x.bytes, s.state FROM tape_sessions x
		JOIN tape_sets s ON s.id=x.set_id WHERE x.run_id=$1 ORDER BY x.created_at DESC LIMIT 1`, run.ID).Scan(&x.SetID, &x.Session, &x.Full, &x.Records, &x.Bytes, &x.SetState); err != nil {
		return nil
	}
	return &x
}

// ---- waiting for a tape

// TapeWait is a run that waits for a tape.
type TapeWait struct {
	RunID       int64
	Pool        string
	WantUUID    string
	WantBarcode string
	WantSeq     int
	Reason      string
	Since       time.Time
	Answer      string
	JobName     string
	TargetName  string
	Hostname    string
}

// Text says which tape the run waits for (English, a catalog text with
// its arguments: see TextIn).
func (w TapeWait) Text() (string, []any) {
	if w.Reason == "tape" {
		name := w.WantBarcode
		if name == "" && len(w.WantUUID) >= 8 {
			name = w.WantUUID[:8]
		}
		if w.WantSeq > 0 {
			return "insert tape %s (number %d of its set)", []any{name, w.WantSeq}
		}
		return "insert tape %s", []any{name}
	}
	return "insert a blank or recyclable tape of pool %s", []any{w.Pool}
}

// TextIn is Text in l's language.
func (w TapeWait) TextIn(l *language) string {
	f, args := w.Text()
	return l.T(f, args...)
}

// TextEN is Text in English.
func (w TapeWait) TextEN() string {
	f, args := w.Text()
	return fmt.Sprintf(f, args...)
}

const tapeWaitCols = `w.run_id, w.pool, w.want_uuid, w.want_barcode, w.want_seq, w.reason, w.since, w.answer, COALESCE(j.name, NULLIF(r.job_name,''), ''), COALESCE(t.name,''), ` + agentNameSQL

const tapeWaitFrom = ` FROM tape_waits w JOIN runs r ON r.id=w.run_id JOIN agents a ON a.id=r.agent_id LEFT JOIN jobs j ON j.id=r.job_id LEFT JOIN storage_targets t ON t.id=r.target_id`

func scanTapeWait(r pgx.CollectableRow) (TapeWait, error) {
	var w TapeWait
	return w, r.Scan(&w.RunID, &w.Pool, &w.WantUUID, &w.WantBarcode, &w.WantSeq, &w.Reason, &w.Since, &w.Answer, &w.JobName, &w.TargetName, &w.Hostname)
}

// tapeWaits lists the running runs that wait for a tape (nobody answered
// yet).
func (s *Store) tapeWaits(ctx context.Context) ([]TapeWait, error) {
	rows, err := s.db.Query(ctx, `SELECT `+tapeWaitCols+tapeWaitFrom+` WHERE r.status='running' AND r.cancel_reason IS NULL AND w.answer='' ORDER BY w.since`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanTapeWait)
}

// tapeWaitOf is the wait of run, if it waits for a tape.
func (s *Store) tapeWaitOf(ctx context.Context, runID int64) *TapeWait {
	rows, err := s.db.Query(ctx, `SELECT `+tapeWaitCols+tapeWaitFrom+` WHERE w.run_id=$1 AND r.status='running' AND r.cancel_reason IS NULL AND w.answer=''`, runID)
	if err != nil {
		return nil
	}
	w, err := pgx.CollectExactlyOneRow(rows, scanTapeWait)
	if err != nil {
		return nil
	}
	return &w
}

// checkTapeWait validates a wait an agent reports for run id.
func checkTapeWait(id int64, w api.TapeWait) error {
	if w.RunID != 0 && w.RunID != id {
		return errors.New("the wait names another run")
	}
	switch w.Reason {
	case "blank", "tape":
	default:
		return errors.New(`reason must be "blank" or "tape"`)
	}
	if w.Pool != "" && !tapePoolRe.MatchString(w.Pool) {
		return errors.New("invalid pool")
	}
	if w.WantUUID != "" && !tapeIDRe.MatchString(w.WantUUID) {
		return errors.New("invalid tape ID")
	}
	if w.WantBarcode != "" && !tapeBarcodeRe.MatchString(w.WantBarcode) {
		return errors.New("invalid barcode")
	}
	if w.WantSeq < 0 || w.WantSeq > 1000000 {
		return errors.New("invalid tape number")
	}
	if w.Reason == "tape" && w.WantUUID == "" && w.WantBarcode == "" {
		return errors.New("name the tape: want_uuid or want_barcode")
	}
	return nil
}

// setTapeWait records that run waits for a tape (a new wait replaces the
// previous one of the run, answered or not) and tells whether it is a new
// wait. The same wait reported again while nobody answered it stays as it
// is: the alert channels are told once (review L3).
func (s *Store) setTapeWait(ctx context.Context, runID int64, w api.TapeWait) (bool, error) {
	var isNew bool
	err := s.db.QueryRow(ctx, `INSERT INTO tape_waits(run_id, pool, want_uuid, want_barcode, want_seq, reason) VALUES($1,$2,$3,$4,$5,$6)
		ON CONFLICT (run_id) DO UPDATE SET pool=EXCLUDED.pool, want_uuid=EXCLUDED.want_uuid, want_barcode=EXCLUDED.want_barcode,
			want_seq=EXCLUDED.want_seq, reason=EXCLUDED.reason, since=now(), answer='', answered_by='', notified=false
		WHERE NOT (tape_waits.answer='' AND tape_waits.pool=EXCLUDED.pool AND tape_waits.want_uuid=EXCLUDED.want_uuid
			AND tape_waits.want_barcode=EXCLUDED.want_barcode AND tape_waits.want_seq=EXCLUDED.want_seq AND tape_waits.reason=EXCLUDED.reason)
		RETURNING true`,
		runID, w.Pool, w.WantUUID, w.WantBarcode, w.WantSeq, w.Reason).Scan(&isNew)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil // the same wait, unanswered
	}
	return isNew, err
}

// tapeWaitAnswer is what the agent polling a wait gets.
type tapeWaitAnswer struct {
	Continue bool `json:"continue,omitempty"`
	Cancel   bool `json:"cancel,omitempty"`
}

// tapeWaitAnswerOf answers the agent's poll of run's wait: continue once a
// user said the tape is in, cancel when the run was cancelled or ended.
func (s *Store) tapeWaitAnswerOf(ctx context.Context, run Run) tapeWaitAnswer {
	if run.Status != api.StatusRunning || run.CancelReason != nil {
		return tapeWaitAnswer{Cancel: true}
	}
	var answer string
	_ = s.db.QueryRow(ctx, `SELECT answer FROM tape_waits WHERE run_id=$1`, run.ID).Scan(&answer)
	switch answer {
	case "continue":
		return tapeWaitAnswer{Continue: true}
	case "cancel":
		return tapeWaitAnswer{Cancel: true}
	}
	return tapeWaitAnswer{}
}

// continueTapeWait records that a user inserted the tape run waits for.
func (s *Store) continueTapeWait(ctx context.Context, runID int64, by string) error {
	ct, err := s.db.Exec(ctx, `UPDATE tape_waits w SET answer='continue', answered_by=$2 FROM runs r
		WHERE w.run_id=$1 AND r.id=w.run_id AND r.status='running' AND r.cancel_reason IS NULL AND w.answer=''`, runID, by)
	if err != nil {
		return err
	}
	if ct.RowsAffected() == 0 {
		return errors.New("the run no longer waits for a tape")
	}
	return nil
}

// tapeWaitsToNotify lists the waits the alert channels were not told of.
func (s *Store) tapeWaitsToNotify(ctx context.Context) ([]TapeWait, error) {
	rows, err := s.db.Query(ctx, `SELECT `+tapeWaitCols+tapeWaitFrom+` WHERE r.status='running' AND r.cancel_reason IS NULL AND w.answer='' AND NOT w.notified ORDER BY w.since`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanTapeWait)
}

// tapeWaitAlerts tells the alert channels (email and chat, those that
// report failures) that a run waits for a tape: someone has to insert it.
func (n *Notifier) tapeWaitAlerts(ctx context.Context, l *language, e EmailSettings, chat ChatSettings) {
	waits, err := n.store.tapeWaitsToNotify(ctx)
	if err != nil || len(waits) == 0 {
		return
	}
	for _, w := range waits {
		what := w.TextIn(l)
		subject := "[BackupZit] " + l.T("Waiting for a tape: %s", w.TargetName)
		text := l.T("Run %d (%s) on %s waits for a tape in %s: %s. Insert it, then click Tape inserted, continue on the run page.", w.RunID, w.JobName, w.Hostname, w.TargetName, what)
		var b strings.Builder
		b.WriteString(text + "\n")
		if u := n.publicURL(); u != "" {
			fmt.Fprintf(&b, "\n%s %s/runs/%d\n", l.T("Details:"), u, w.RunID)
		}
		if e.Enabled && e.OnFailure && e.Host != "" && len(e.To) > 0 {
			if err := n.send(ctx, e, subject, b.String()); err != nil {
				n.log.Warn("send tape wait notification", "run", w.RunID, "err", err)
				continue // again on the next pass
			}
		}
		for _, c := range chat.Channels {
			if !c.OnFailure {
				continue
			}
			if err := n.sendChatText(ctx, l, c, strings.TrimPrefix(subject, "[BackupZit] "), text, fmt.Sprintf("/runs/%d", w.RunID), map[string]any{
				"event": "tape.wait", "run_id": w.RunID, "job": w.JobName, "target": w.TargetName, "reason": w.Reason, "pool": w.Pool,
				"barcode": w.WantBarcode, "seq": w.WantSeq, "since": w.Since}); err != nil {
				n.log.Warn("send tape wait chat notification", "run", w.RunID, "channel", c.Name, "err", err)
			}
		}
		if _, err := n.store.db.Exec(ctx, `UPDATE tape_waits SET notified=true WHERE run_id=$1 AND since=$2`, w.RunID, w.Since); err != nil {
			n.log.Error("mark the tape wait notified", "run", w.RunID, "err", err)
		}
	}
}

// ---- tape runs queued from the tape page

// queueTapeRun queues an inventory or a labeling on the drive's agent.
// paths carry a labeling's barcode, pool and "force".
func (s *Store) queueTapeRun(ctx context.Context, t Target, kind string, paths []string) (int64, Agent, error) {
	if !t.IsTape() {
		return 0, Agent{}, errors.New("not a tape target")
	}
	a, err := s.GetAgent(ctx, t.TapeAgentID)
	if err != nil || a.RemovedAt != nil {
		return 0, a, fmt.Errorf("the agent of the tape drive of %s was removed", t.Name)
	}
	if paths == nil {
		paths = []string{}
	}
	// Labelings of different tapes of a library queue one after another
	// (#124): the agent gives the drive to one run at a time. One run per
	// barcode; a stand-alone drive (no barcode) labels one tape at a time.
	barcode := ""
	if kind == api.RunTapeLabel && len(paths) > 0 {
		barcode = paths[0]
	}
	var queued int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM runs WHERE target_id=$1 AND kind=$2 AND status IN ('queued','running')`, t.ID, kind).Scan(&queued); err != nil {
		return 0, a, err
	}
	if queued >= maxQueuedTapeLabels {
		return 0, a, fmt.Errorf("%d tape runs are already queued: wait until some have finished", queued)
	}
	var id int64
	// notified: the user waits for the result on the tape page; no alert.
	err = s.db.QueryRow(ctx, `INSERT INTO runs(agent_id, kind, trigger, repo_url, target_id, paths, notified)
		SELECT $1,$2,'manual',$3,$4,$5,true
		WHERE NOT EXISTS (SELECT 1 FROM runs WHERE target_id=$4 AND kind=$2 AND status IN ('queued','running')
			AND ($6 = '' OR coalesce(paths[1], '') = $6))
		RETURNING id`, a.ID, kind, t.URL, t.ID, paths, barcode).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		if barcode != "" {
			return 0, a, fmt.Errorf("the tape %s is already queued for labelling", barcode)
		}
		return 0, a, errors.New("this tape run is already queued")
	}
	return id, a, err
}

// lastTapeInventory is the newest inventory of t that the agent reported,
// and the run that is queued or running for a new one (0: none).
func (s *Store) lastTapeInventory(ctx context.Context, t Target) (*api.TapeInventory, *time.Time, int64) {
	var pending int64
	_ = s.db.QueryRow(ctx, `SELECT id FROM runs WHERE target_id=$1 AND kind=$2 AND status IN ('queued','running') ORDER BY id DESC LIMIT 1`, t.ID, api.RunTapeInventory).Scan(&pending)
	var details []byte
	var at *time.Time
	if err := s.db.QueryRow(ctx, `SELECT details, finished_at FROM runs WHERE target_id=$1 AND kind=$2 AND status IN ('success','warning') AND details IS NOT NULL
		ORDER BY finished_at DESC LIMIT 1`, t.ID, api.RunTapeInventory).Scan(&details, &at); err != nil {
		return nil, nil, pending
	}
	var d tapeDetails
	if json.Unmarshal(details, &d) != nil || d.Inventory == nil {
		return nil, at, pending
	}
	return d.Inventory, at, pending
}

// recycleTape marks a tape recyclable. A tape of a set recycles the whole
// set: its restore points expire, as a set is only restorable complete.
func (s *Store) recycleTape(ctx context.Context, t Target, mediaID int64) (string, error) {
	m, err := s.tapeMediaByID(ctx, t.ID, mediaID)
	if err != nil {
		return "", err
	}
	var busy bool
	if err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs WHERE target_id=$1 AND status IN ('queued','running'))`, t.ID).Scan(&busy); err != nil {
		return "", err
	}
	if busy {
		return "", errors.New("a run of this tape target is queued or running: recycle tapes when it has ended")
	}
	if m.SetID != "" {
		var state string
		if s.db.QueryRow(ctx, `SELECT state FROM tape_sets WHERE id=$1 AND target_id=$2`, m.SetID, t.ID).Scan(&state) == nil && state != "expired" {
			if err := s.expireTapeSet(ctx, t, m.SetID, "marked recyclable by a user"); err != nil {
				return "", err
			}
			return m.SetID, nil
		}
	}
	_, err = s.db.Exec(ctx, `UPDATE tape_media SET state='recyclable', updated_at=now() WHERE id=$1 AND target_id=$2`, m.ID, t.ID)
	return "", err
}

// tapeRecyclePayload names the tape of a tape.recycle request.
// tapeOverwritePayload is a request to label a tape that holds data of
// another program, waiting for four-eyes approval.
type tapeOverwritePayload struct {
	Target  int64  `json:"target"`
	Barcode string `json:"barcode"`
	Pool    string `json:"pool"`
}

type tapeRecyclePayload struct {
	Target int64  `json:"target"`
	Media  int64  `json:"media"`
	Name   string `json:"name"`
	// SetID is the set the tape was in when the request was made: an
	// approval does not recycle another set (review L2).
	SetID string `json:"set_id"`
}

// tapeKeepPayload is a tape.keep_sets request: fewer sets kept.
type tapeKeepPayload struct {
	Keep  int      `json:"keep"`
	Pools []string `json:"pools"`
}

// setTapeSettings saves the pools and the number of sets kept of t; sets
// past the new number are recycled.
func (s *Store) setTapeSettings(ctx context.Context, t Target, keep int, pools []string) error {
	pools, err := checkTapePools(pools)
	if err != nil {
		return err
	}
	if keep < 1 || keep > maxTapeKeepSets {
		return fmt.Errorf("keep 1 to %d tape sets", maxTapeKeepSets)
	}
	// A pool a copy job uses stays.
	rows, err := s.db.Query(ctx, `SELECT DISTINCT COALESCE(options->>'tape_pool','') FROM jobs WHERE target_id=$1 AND kind='copy'`, t.ID)
	if err != nil {
		return err
	}
	used, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, p := range used {
		if p != "" && !slices.Contains(pools, p) {
			return fmt.Errorf("the pool %q is used by a copy job: choose another pool in the job first", p)
		}
	}
	if _, err := s.db.Exec(ctx, `UPDATE storage_targets SET tape_keep_sets=$2, tape_pools=$3 WHERE id=$1 AND kind='tape'`, t.ID, keep, pools); err != nil {
		return err
	}
	t.TapeKeepSets, t.TapePools = keep, pools
	rows, err = s.db.Query(ctx, `SELECT DISTINCT job_id FROM tape_sets WHERE target_id=$1 AND job_id IS NOT NULL`, t.ID)
	if err != nil {
		return err
	}
	jobs, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, j := range jobs {
		if err := s.applyTapeRetention(ctx, t, j); err != nil {
			return err
		}
	}
	return nil
}

// tapePoolsOf are the pools of t, its default pool when none is set.
func tapePoolsOf(t Target) []string {
	if len(t.TapePools) > 0 {
		return t.TapePools
	}
	return []string{defaultTapePool}
}

// sharedTapeTargets are the other tape targets on the same drive (or
// library) of the same agent as t.
func (s *Store) sharedTapeTargets(ctx context.Context, t Target) ([]Target, error) {
	all, err := s.ListTargets(ctx)
	if err != nil {
		return nil, err
	}
	var out []Target
	for _, o := range all {
		if !o.IsTape() || o.ID == t.ID || o.TapeAgentID != t.TapeAgentID {
			continue
		}
		if o.TapeDrive == t.TapeDrive || (t.TapeChanger != "" && o.TapeChanger == t.TapeChanger) {
			out = append(out, o)
		}
	}
	return out, nil
}

// checkSharedTapeDrive allows several tape targets on one drive (one
// encrypted, one not; #124) when they are the same drive and keep their
// tapes apart by pool: the agent gives the drive to one run at a time, and
// a target never takes, lists or recycles the tapes of another target's
// pools. Different drives of one library stay one target (review M1: two
// targets would move tapes in the library at once).
func (s *Store) checkSharedTapeDrive(ctx context.Context, t Target, a Agent) error {
	others, err := s.sharedTapeTargets(ctx, t)
	if err != nil {
		return err
	}
	mine := tapePoolsOf(t)
	for _, o := range others {
		if o.TapeDrive != t.TapeDrive || o.TapeChanger != t.TapeChanger || o.TapeDriveIndex != t.TapeDriveIndex {
			return fmt.Errorf("the storage target %s already uses this tape library of %s with another drive: use that target (pools keep tapes apart)", o.Name, a.Name())
		}
		for _, p := range tapePoolsOf(o) {
			if slices.Contains(mine, p) {
				return fmt.Errorf("the storage target %s uses the same tape drive with the pool %q: give this target other pool names, so the two never take each other's tapes", o.Name, p)
			}
		}
	}
	return nil
}

// otherTargetPools are the pools of the other tape targets on t's drive:
// their tapes are not this target's.
func (s *Store) otherTargetPools(ctx context.Context, t Target) map[string]bool {
	out := map[string]bool{}
	others, err := s.sharedTapeTargets(ctx, t)
	if err != nil {
		return out
	}
	for _, o := range others {
		for _, p := range tapePoolsOf(o) {
			out[p] = true
		}
	}
	return out
}

// TapeDevices are the settings of a tape target that may change after it
// is made (#124): the names of the drive and the changer change when the
// computer is rebuilt or the devices are renamed (/dev/nstN after a
// reboot, /dev/tape/by-id instead), and the tape folder while the target
// has no tape sets. The agent changes when the drive moved to another
// computer or its computer was enrolled again; the copy jobs of the target
// go with it. The block size stays: the tapes are written with it.
type TapeDevices struct {
	// AgentID is the agent of the drive, 0: unchanged.
	AgentID        int64
	Drive, Changer string
	DriveIndex     int
	MirrorDir      string
	// BufferDir and BufferGiB: see TapeTarget.
	BufferDir string
	BufferGiB int
}

// tapeJobsFor returns the copy jobs of tape target t as they are when agent
// copies them: only it reaches the drive. A job whose source is on a disk of
// another agent's computer cannot move and is named in the error.
func (s *Store) tapeJobsFor(ctx context.Context, t Target, agent int64) ([]Job, error) {
	all, err := s.ListJobs(ctx)
	if err != nil {
		return nil, err
	}
	var out []Job
	for _, j := range all {
		if j.TargetID != t.ID || j.Kind != JobCopy || j.SourceJobID == nil {
			continue
		}
		src, err := s.GetJob(ctx, *j.SourceJobID)
		if err != nil {
			return nil, err
		}
		j.Options.CopyAgentID = agent
		if err := s.setCopyAgent(ctx, &j, src); err != nil {
			return nil, fmt.Errorf("the copy job %s cannot move to the new agent: %w", j.Name, err)
		}
		out = append(out, j)
	}
	return out, nil
}

// setTapeDevices changes the devices of tape target t while none of its
// runs is queued or running.
func (s *Store) setTapeDevices(ctx context.Context, t Target, d TapeDevices) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The claim of a tape run takes the same lock (tapeClaimLockSQL).
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(7316542, ($1 % 2147483647)::int)`, t.ID); err != nil {
		return err
	}
	var busy bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs WHERE target_id=$1 AND status IN ('queued','running'))`, t.ID).Scan(&busy); err != nil {
		return err
	}
	if busy {
		return errors.New("a run of this tape target is queued or running: change the devices when it has ended")
	}
	n := t
	n.TapeDrive, n.TapeChanger, n.TapeDriveIndex = strings.TrimSpace(d.Drive), strings.TrimSpace(d.Changer), d.DriveIndex
	n.TapeMirrorDir = strings.TrimSpace(d.MirrorDir)
	n.TapeBufferDir, n.TapeBufferGiB = d.BufferDir, d.BufferGiB
	var moved []Job
	if d.AgentID != 0 && d.AgentID != t.TapeAgentID {
		n.TapeAgentID = d.AgentID
		if moved, err = s.tapeJobsFor(ctx, t, d.AgentID); err != nil {
			return err
		}
	}
	if n.TapeMirrorDir != t.TapeMirrorDir {
		var sets bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM tape_sets WHERE target_id=$1 AND state<>'expired')`, t.ID).Scan(&sets); err != nil {
			return err
		}
		if sets {
			return errors.New("the tape folder holds the catalogs of this target's tape sets: it can change only while the target has no tape sets")
		}
	}
	url := t.URL // the target's identity in its runs stays
	if err := s.checkTapeTarget(ctx, &n); err != nil {
		return err
	}
	n.URL = url
	if _, err := tx.Exec(ctx, `UPDATE storage_targets SET tape_drive=$2, tape_changer=$3, tape_drive_index=$4, tape_mirror_dir=$5, tape_agent_id=$6, tape_buffer_dir=$7, tape_buffer_gib=$8 WHERE id=$1 AND kind='tape'`,
		t.ID, n.TapeDrive, n.TapeChanger, n.TapeDriveIndex, n.TapeMirrorDir, n.TapeAgentID, n.TapeBufferDir, n.TapeBufferGiB); err != nil {
		return err
	}
	for _, j := range moved {
		if _, err := tx.Exec(ctx, `UPDATE jobs SET agent_id=$2, options=$3 WHERE id=$1 AND kind='copy'`, j.ID, j.AgentID, j.Options); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
