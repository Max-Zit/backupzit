package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/imaging"
	"github.com/max-zit/backupzit/internal/pve"
	"github.com/max-zit/backupzit/internal/repo"
)

// JobOptions are optional settings of a job.
type JobOptions struct {
	// LimitMBps limits the upload speed to the storage (MB/s; 0 = no
	// limit), between LimitFrom and LimitTo o'clock on the agent (equal:
	// all day).
	LimitMBps int `json:"limit_mbps,omitempty"`
	// FileReaders: how many files a files job reads at once (0.67, #88); 0:
	// automatic (archiver.FileReaders), 1: one after another.
	FileReaders int `json:"file_readers,omitempty"`
	LimitFrom   int `json:"limit_from,omitempty"`
	LimitTo     int `json:"limit_to,omitempty"`
	// PreCommand and PostCommand run on the agent before and after the
	// backup (sh -c on Linux, cmd /c on Windows), as the agent's account.
	PreCommand  string `json:"pre_command,omitempty"`
	PostCommand string `json:"post_command,omitempty"`
	// CommandMinutes is the time limit of each command (default 30).
	CommandMinutes int `json:"command_minutes,omitempty"`
	// ReplicaAgentID: Proxmox VM jobs keep replicas of their guests on the
	// node of this agent, on ReplicaStorage ("" = original storage).
	ReplicaAgentID int64  `json:"replica_agent,omitempty"`
	ReplicaStorage string `json:"replica_storage,omitempty"`
	// HVCluster: VM jobs of a Hyper-V failover cluster (members of a job for
	// the cluster) back up its clustered VMs on whichever node owns them, into
	// one repository of the cluster. Set when the job is created.
	HVCluster string `json:"hv_cluster,omitempty"`
	// AppConsistent: Hyper-V VM jobs back up a running VM only from an
	// application-consistent checkpoint (VSS in the guest); when that fails
	// the VM is skipped and the run fails, without a crash-consistent copy.
	AppConsistent bool `json:"app_consistent,omitempty"`
	// ExcludeDisks: Hyper-V and VMware (#152) VM jobs leave these disk
	// files out (name patterns such as *-data.vhdx or *_1.vmdk, or full
	// paths such as "[datastore1] sql/sql_1.vmdk").
	ExcludeDisks []string `json:"exclude_disks,omitempty"`
	// ImageExclude: All disks image jobs leave these disks out (#83), named
	// by serial number, model and size, never by number (agents 0.64 and
	// newer).
	ImageExclude []imaging.DiskKey `json:"image_exclude,omitempty"`
	// ImageDiskKey: the disk (and partitions) of an image job for one disk,
	// by serial number or partition table ID, never only by its number
	// (#113, 0.66). Jobs from before 0.66 get it from the disk their backups
	// show (imageDiskFromHistory) at their next run.
	ImageDiskKey *imaging.JobDisk `json:"image_disk_key,omitempty"`
	// CrashConsistentOK: Hyper-V VMs (names or patterns) that cannot prepare
	// a checkpoint themselves; a crash-consistent one is no warning for them.
	CrashConsistentOK []string `json:"crash_consistent_ok,omitempty"`
	// PVETempStorage: Proxmox VE storage for the temporary data while a
	// running VM on storage without snapshots is backed up (#221; "": chosen
	// by the agent).
	PVETempStorage string `json:"pve_temp_storage,omitempty"`
	// VMwareNoQuiesce: VMware VM jobs take their snapshots without VMware
	// Tools quiescing (crash-consistent), for guests whose quiescing fails
	// or misbehaves (#59). Off by default: application-consistent.
	VMwareNoQuiesce bool `json:"vmware_no_quiesce,omitempty"`
	// SQL Server jobs: the instance ("" = default), whether system
	// databases are included when all are backed up, and how often the
	// transaction logs are backed up (minutes, 0 = never).
	// SQLEngine is "postgres", "mysql" or "" for Microsoft SQL Server.
	SQLEngine     string `json:"sql_engine,omitempty"`
	SQLInstance   string `json:"sql_instance,omitempty"`
	SQLSystem     bool   `json:"sql_system,omitempty"`
	SQLLogMinutes int    `json:"sql_log_minutes,omitempty"`
	// NAS jobs: the share (smb://host/share or nfs://host/export) and the
	// account the agent connects with; the password is stored encrypted.
	NASURL      string `json:"nas_url,omitempty"`
	NASUser     string `json:"nas_user,omitempty"`
	NASDomain   string `json:"nas_domain,omitempty"`
	NASPassword string `json:"nas_password,omitempty"`
	// Microsoft 365 jobs: the app registration (directory and application
	// ID, client secret stored encrypted) and what is backed up.
	M365Tenant     string `json:"m365_tenant,omitempty"`
	M365Client     string `json:"m365_client,omitempty"`
	M365Secret     string `json:"m365_secret,omitempty"`
	M365NoMail     bool   `json:"m365_no_mail,omitempty"`
	M365NoOneDrive bool   `json:"m365_no_onedrive,omitempty"`
	// M365Calendar adds calendars and contacts; M365SharePoint the
	// document libraries of M365Sites (none: every site of the tenant).
	M365Calendar   bool     `json:"m365_calendar,omitempty"`
	M365SharePoint bool     `json:"m365_sharepoint,omitempty"`
	M365Sites      []string `json:"m365_sites,omitempty"`
	// M365ExcludeUsers and M365ExcludeSites are skipped when every account
	// or site is backed up (Paths or M365Sites empty).
	M365ExcludeUsers []string `json:"m365_exclude_users,omitempty"`
	M365ExcludeSites []string `json:"m365_exclude_sites,omitempty"`
	// M365ExcludeOneDrive are accounts whose OneDrive is left out while their
	// mail, calendars and contacts are backed up (#195; every account mode).
	M365ExcludeOneDrive []string `json:"m365_exclude_onedrive,omitempty"`
	// m365PickNone notes a form that chose "only these" without ticking any
	// account or site (not stored).
	m365PickNone struct{ users, sites bool }
	// Compression of new data: "" (default), "off", "fast" or "max".
	Compression string `json:"compression,omitempty"`
	// VMBlockSizeKiB is the block size of new VM disk images (0 = 1024).
	VMBlockSizeKiB int `json:"vm_block_size_kib,omitempty"`
	// VMBlocksCustom stays set once a size other than 1 MiB was chosen:
	// the repository may then hold such images, which agents without
	// configurable block sizes cannot use as a base, even after the job
	// returns to 1 MiB.
	VMBlocksCustom bool `json:"vm_blocks_custom,omitempty"`
	// MaxHours stops a backup or copy that runs longer (0 = no limit).
	MaxHours int `json:"max_hours,omitempty"`
	// RPOHours is the recovery point objective: the newest good backup
	// should not be older (0 = none).
	RPOHours int `json:"rpo_hours,omitempty"`
	// Window limits when scheduled and chained backups and copies may
	// start: from WindowFrom to WindowTo o'clock (console time; may span
	// midnight). Those that could not start in time are cancelled when it
	// closes. Restore tests and data checks are queued only while it is
	// open; SQL log backups and replicas ignore it (MED 9).
	Window     bool `json:"window,omitempty"`
	WindowFrom int  `json:"window_from,omitempty"`
	WindowTo   int  `json:"window_to,omitempty"`
	// CatchUp queues a backup that was cut off (the machine was shut down
	// or the agent stopped during it) once more, to start when the agent is
	// back, unless the next scheduled backup is within an hour (#91).
	CatchUp bool `json:"catch_up,omitempty"`
	// AttachReport attaches the report of each backup or copy run (PDF,
	// CSV and for VMs the CSV of the guests) to the run's email (#107).
	// Off by default.
	AttachReport bool `json:"attach_report,omitempty"`
	// BootChecks run inside the VMs of a Proxmox job's boot test (pve.Check,
	// one per line); BootOldest also boot-tests the oldest backup the job keeps
	// (0.61). Both only act when the boot test is on (Settings → Restore tests).
	BootChecks []string `json:"boot_checks,omitempty"`
	BootOldest bool     `json:"boot_oldest,omitempty"`
	// VSSMode: files jobs of Windows agents (#90). "" (Automatic) reads
	// from a VSS snapshot and falls back to reading without one with a
	// warning; api.VSSRequired fails the backup instead; api.VSSDisabled
	// reads without a snapshot and without a warning. Needs agent 0.64.
	VSSMode string `json:"vss_mode,omitempty"`
	// CopyAgentID: the agent that runs a copy job (#82); 0 is the agent of
	// the source job, as before 0.64. Another agent gets the source
	// storage's credentials and recovery key for each run.
	CopyAgentID int64 `json:"copy_agent,omitempty"`
}

func (o JobOptions) Validate() error {
	if o.LimitMBps < 0 || o.LimitMBps > 100000 {
		return errors.New("the speed limit is between 1 and 100000 MB/s (0 for none)")
	}
	if o.LimitFrom < 0 || o.LimitFrom > 23 || o.LimitTo < 0 || o.LimitTo > 24 {
		return errors.New("the speed limit hours are between 0 and 24")
	}
	for _, c := range []string{o.PreCommand, o.PostCommand} {
		if len(c) > 4000 || strings.ContainsRune(c, 0) {
			return errors.New("commands have at most 4000 characters")
		}
	}
	switch o.SQLEngine {
	case "", "postgres", "mysql":
	default:
		return errors.New("unknown database engine")
	}
	if o.SQLEngine == "postgres" && o.SQLInstance != "" {
		if p, err := strconv.Atoi(o.SQLInstance); err != nil || p < 1 || p > 65535 {
			return errors.New("enter the PostgreSQL port, e.g. 5432 (empty: 5432)")
		}
	}
	if o.SQLLogMinutes != 0 && (o.SQLLogMinutes < 5 || o.SQLLogMinutes > 1440) {
		return errors.New("log backups run every 5 to 1440 minutes")
	}
	if len(o.SQLInstance) > 100 || strings.ContainsAny(o.SQLInstance, " \\/:;\"'\x00") {
		return errors.New("enter the instance name only, e.g. SQLEXPRESS (empty for the default instance)")
	}
	switch o.Compression {
	case repo.CompressionDefault, repo.CompressionOff, repo.CompressionFast, repo.CompressionMax:
	default:
		return errors.New("unknown compression level")
	}
	if err := repo.ValidateVMBlockSizeKiB(o.VMBlockSizeKiB); err != nil {
		return err
	}
	if len(o.ExcludeDisks) > 500 {
		return errors.New("list at most 500 disks to exclude")
	}
	for _, p := range o.ExcludeDisks {
		if len(p) > 1000 || strings.ContainsFunc(p, unicode.IsControl) {
			return fmt.Errorf("%q is not a disk file or pattern (one per line)", p)
		}
	}
	if o.PVETempStorage != "" && !pveStorageName.MatchString(o.PVETempStorage) {
		return errors.New("the storage for temporary data must be the name of a Proxmox VE storage, e.g. local-lvm")
	}
	if len(o.CrashConsistentOK) > 200 {
		return errors.New("list at most 200 VMs that may be crash-consistent")
	}
	for _, p := range o.CrashConsistentOK {
		if _, err := path.Match(p, ""); err != nil || len(p) > 200 || strings.ContainsFunc(p, unicode.IsControl) {
			return fmt.Errorf("%q is not a VM name or pattern (one per line, * and ? allowed)", p)
		}
	}
	if o.Window && (o.WindowFrom < 0 || o.WindowFrom > 23 || o.WindowTo < 0 || o.WindowTo > 23 || o.WindowFrom == o.WindowTo) {
		return errors.New("the backup window needs a start and a different end hour")
	}
	if o.RPOHours < 0 || o.RPOHours > 8760 {
		return errors.New("the RPO is between 1 and 8760 hours (0 for none)")
	}
	if o.MaxHours < 0 || o.MaxHours > 720 {
		return errors.New("the time limit of a run is between 1 and 720 hours (0 for none)")
	}
	if o.CommandMinutes < 0 || o.CommandMinutes > 1440 {
		return errors.New("the command time limit is between 1 and 1440 minutes")
	}
	if _, err := pve.ParseChecks(o.BootChecks); err != nil {
		return err
	}
	if o.FileReaders < 0 || o.FileReaders > 16 {
		return errors.New("files read at once: 0 (automatic) to 16")
	}
	switch o.VSSMode {
	case "", api.VSSRequired, api.VSSDisabled:
	default:
		return errors.New("unknown VSS mode")
	}
	if len(o.ImageExclude) > maxImageExclude {
		return fmt.Errorf("leave out at most %d disks", maxImageExclude)
	}
	if k := o.ImageDiskKey; k != nil {
		if len(k.Model) > 200 || len(k.Serial) > 200 || len(k.GPTDiskID) > 64 || len(k.Partitions) > 256 || strings.ContainsFunc(k.Model+k.Serial+k.GPTDiskID, unicode.IsControl) || !k.Usable() {
			return errors.New("invalid disk of the image job")
		}
		for _, p := range k.Partitions {
			if len(p.GPTID) > 64 || strings.ContainsFunc(p.GPTID, unicode.IsControl) {
				return errors.New("invalid partition of the image job")
			}
		}
	}
	for _, k := range o.ImageExclude {
		if len(k.Model) > 200 || len(k.Serial) > 200 || len(k.GPTDiskID) > 64 || strings.ContainsFunc(k.Model+k.Serial+k.GPTDiskID, unicode.IsControl) {
			return errors.New("invalid disk to leave out")
		}
		if !k.Usable() {
			return errors.New("a disk to leave out needs a serial number or a disk ID (GPT disk GUID or MBR signature): without them it cannot be told apart from other disks")
		}
	}
	return nil
}

// maxImageExclude bounds the disks a job leaves out.
const maxImageExclude = 64

// HasCommands reports whether the job runs commands on the agent.
func (o JobOptions) HasCommands() bool { return o.PreCommand != "" || o.PostCommand != "" }

// LimitText describes the speed limit for the job page.
func (o JobOptions) LimitText() string {
	if o.LimitMBps == 0 {
		return "no limit"
	}
	s := fmt.Sprintf("%d MB/s", o.LimitMBps)
	if o.LimitFrom != o.LimitTo {
		s += fmt.Sprintf(" from %02d:00 to %02d:00, unlimited otherwise", o.LimitFrom, o.LimitTo)
	}
	return s
}

// apiOptions are the job options an agent needs for a run.
func (o JobOptions) apply(ar *api.Run, kind string) {
	if o.LimitMBps > 0 {
		ar.Limit = &api.SpeedLimit{BytesPerSec: int64(o.LimitMBps) << 20, FromHour: o.LimitFrom, ToHour: o.LimitTo}
	}
	ar.Repository.Compression = o.Compression
	if kind == api.KindBackup {
		ar.FileReaders = o.FileReaders
	}
	if kind == api.KindVMBackup {
		ar.Repository.VMBlockSizeKiB = o.VMBlockSizeKiB
		ar.Repository.NeedsVMBlocks = o.VMBlocksCustom || (o.VMBlockSizeKiB != 0 && o.VMBlockSizeKiB != 1024)
	}
	if kind != api.KindCopy && o.HasCommands() {
		min := o.CommandMinutes
		if min == 0 {
			min = 30
		}
		ar.PreCommand, ar.PostCommand, ar.CommandSeconds = o.PreCommand, o.PostCommand, min*60
	}
}

// UpdateJob changes the editable settings of a job: name, what it backs
// up (not the disk of image jobs), schedule, retention and options. Agent,
// storage and kind stay.
func (s *Store) UpdateJob(ctx context.Context, j Job) error {
	old, err := s.GetJob(ctx, j.ID)
	if err != nil {
		return err
	}
	j.Kind, j.AgentID, j.TargetID, j.SourceJobID, j.VMwareHostID = old.Kind, old.AgentID, old.TargetID, old.SourceJobID, old.VMwareHostID
	// The disk of an image job changes only by the disk choice of the edit
	// page, which sets a new key (#113).
	diskChanged := j.Kind == JobImage && j.Options.ImageDiskKey != nil && j.ImageDisk != nil && !sameDiskChoice(diskChoiceOf(old), diskChoiceOf(j))
	if !diskChanged {
		j.ImageDisk, j.ImagePartitions = old.ImageDisk, old.ImagePartitions
	}
	switch j.Kind {
	case JobImage, JobCopy:
		j.Paths, j.Excludes = old.Paths, old.Excludes
	}
	if j.Kind == JobCopy {
		j.Options.PreCommand, j.Options.PostCommand = "", ""
		// On network storage the copies stay in the same repository (one
		// per source), so another agent can take over; on a disk of the
		// agent's computer it cannot (#82).
		if j.Options.CopyAgentID != old.Options.CopyAgentID {
			if why := s.copyAgentFixed(ctx, old); why != "" {
				return errors.New(why)
			}
		}
	}
	if err := s.checkJob(ctx, &j); err != nil {
		return err
	}
	// A copy job's agent follows its options (#82); other jobs keep theirs.
	// A job that backs up more from now on is marked (#111).
	_, err = s.db.Exec(ctx, `UPDATE jobs SET name=$2, paths=$3, excludes=$4, schedule=$5, retention=$6, options=$7,
		agent_id=CASE WHEN kind='copy' THEN $8 ELSE agent_id END,
		scope_grew_at=CASE WHEN $9 THEN now() ELSE scope_grew_at END,
		last_scheduled_at=CASE WHEN schedule IS DISTINCT FROM $5 THEN now() ELSE last_scheduled_at END WHERE id=$1`,
		j.ID, j.Name, j.Paths, j.Excludes, j.Schedule, j.Retention, j.Options, j.AgentID, scopeGrew(old, j))
	if err == nil && diskChanged {
		err = s.SetJobImageDisk(ctx, j.ID, *j.ImageDisk, j.ImagePartitions, j.Options.ImageDiskKey)
	}
	return err
}

// scopeGrew tells whether an edit makes a job back up more: a source added
// (a folder, VM, database, user; a selection replaced by "all"), an
// exclusion or a left-out disk taken back.
func scopeGrew(old, cur Job) bool {
	switch {
	case cur.Kind == JobImage && cur.Options.ImageDiskKey != nil && !sameDiskChoice(diskChoiceOf(old), diskChoiceOf(cur)):
		return true // another disk (#113)
	case allSources(cur.Kind, cur.Paths) && !allSources(old.Kind, old.Paths):
		return true
	case !allSources(cur.Kind, cur.Paths) && len(missing(cur.Paths, old.Paths)) > 0:
		return true
	case len(missing(old.Excludes, cur.Excludes)) > 0, len(missing(old.Options.ExcludeDisks, cur.Options.ExcludeDisks)) > 0:
		return true
	}
	for _, k := range old.Options.ImageExclude {
		if !slices.Contains(cur.Options.ImageExclude, k) {
			return true
		}
	}
	return false
}

// jobForm fills the retention, schedule and options fields of the job forms
// (templates/_jobform.html).
type jobForm struct {
	J           Job
	S           Schedule
	Edit        bool
	CanCommands bool
	// StepUpRetention: an edit that shortens the retention, switches the RPO
	// off or removes the command before the backup asks for the password or
	// two-factor code (four-eyes approval is off, 0.78 S3, 0.88).
	StepUpRetention bool
	Times           [3]string
	Days            map[int]bool
	Window          bool
	From, To        int
	MonthTime       string
	LimitFrom       int
	LimitTo         int
	// ReplicaAgents are the Proxmox nodes replicas can go to.
	ReplicaAgents []pveAgent
	// ChainJobs are the jobs this one can run after.
	ChainJobs []Job
	// HyperV: an edited VM job of a Hyper-V host or cluster (the options
	// for checkpoints and excluded disks apply to Hyper-V only).
	HyperV bool
	// VMware: an edited VM job of a VMware host (quiescing option).
	VMware bool
	// VMDiskChoices are the disks of an edited VMware VM job's VMs, to
	// leave out (#152); ExcludeDiskLines are the job's "Exclude disks"
	// entries that do not name one of them exactly (shown as text).
	VMDiskChoices    []vmDiskChoice
	ExcludeDiskLines []string
	// Proxmox: an edited VM job of a Proxmox node (boot test checks).
	Proxmox bool
	// Windows: an edited files job of a Windows agent, or a files job for
	// several agents that may include Windows ones (the VSS choice, #90).
	Windows bool
	// CopyAgents are the agents that can run a copy job (#82);
	// CopyAgentFixed says why an edited copy job keeps its agent.
	CopyAgents     []Agent
	CopyAgentFixed string
}

// newJobForm prepares the form for job j (a new job: defaults).
func newJobForm(j Job, edit, canCommands bool) jobForm {
	f := jobForm{J: j, Edit: edit, CanCommands: canCommands, Days: map[int]bool{}, From: 8, To: 18, MonthTime: "22:00", LimitFrom: 8, LimitTo: 18,
		ExcludeDiskLines: j.Options.ExcludeDisks}
	if !edit {
		f.J.Retention = repo.RetentionPolicy{KeepLast: 3, KeepDaily: 7, KeepWeekly: 4, KeepMonthly: 6}
		f.S = Schedule{Kind: SchedDaily, Times: []string{"22:00"}, EveryMinutes: 240, DayOfMonth: 1}
	} else if sc, err := ParseSchedule(j.Schedule); err == nil {
		f.S = sc
	} else {
		f.S = Schedule{Kind: SchedManual}
	}
	if f.S.Kind == "cron" {
		f.S = Schedule{Kind: SchedDaily, Times: []string{"22:00"}} // shown as a new choice
	}
	if f.S.EveryMinutes == 0 {
		f.S.EveryMinutes = 240
	}
	if f.S.DayOfMonth == 0 {
		f.S.DayOfMonth = 1
	}
	if f.S.Kind == SchedMonthly && len(f.S.Times) > 0 {
		f.MonthTime = f.S.Times[0]
	} else {
		copy(f.Times[:], f.S.Times)
	}
	if f.Times[0] == "" {
		f.Times[0] = "22:00"
	}
	for _, d := range f.S.Days {
		f.Days[d] = true
	}
	if len(f.S.Days) == 0 {
		for d := 0; d < 7; d++ {
			f.Days[d] = true
		}
	}
	if f.S.FromHour != f.S.ToHour {
		f.Window, f.From, f.To = true, f.S.FromHour, f.S.ToHour
	}
	if o := j.Options; o.LimitFrom != o.LimitTo {
		f.LimitFrom, f.LimitTo = o.LimitFrom, o.LimitTo
		if f.LimitTo == 0 {
			f.LimitTo = 24
		}
	}
	return f
}

// optionsFromForm reads the speed limit and commands of a job form. Users
// who may not change commands keep the job's current ones.
func optionsFromForm(r *http.Request, old JobOptions, canCommands bool) JobOptions {
	o := JobOptions{LimitMBps: atoiDefault(r.FormValue("limit_mbps")), MaxHours: atoiDefault(r.FormValue("max_hours")), RPOHours: atoiDefault(r.FormValue("rpo_hours")),
		Window: r.FormValue("window") == "on", WindowFrom: atoiDefault(r.FormValue("window_from")), WindowTo: atoiDefault(r.FormValue("window_to"))}
	if o.LimitMBps > 0 && r.FormValue("limit_window") == "on" {
		o.LimitFrom, o.LimitTo = atoiDefault(r.FormValue("limit_from")), atoiDefault(r.FormValue("limit_to"))
		if o.LimitTo == 24 {
			o.LimitTo = 0
		}
	}
	if canCommands {
		o.PreCommand = strings.TrimSpace(strings.ReplaceAll(r.FormValue("pre_command"), "\r\n", "\n"))
		o.PostCommand = strings.TrimSpace(strings.ReplaceAll(r.FormValue("post_command"), "\r\n", "\n"))
		if o.HasCommands() {
			o.CommandMinutes = atoiDefault(r.FormValue("command_minutes"))
			if o.CommandMinutes == 30 {
				o.CommandMinutes = 0
			}
		}
	} else {
		o.PreCommand, o.PostCommand, o.CommandMinutes = old.PreCommand, old.PostCommand, old.CommandMinutes
	}
	// Checks inside boot-tested VMs run as root/SYSTEM in the copy: like the
	// commands, only users who may change commands set them.
	if canCommands {
		o.BootChecks = lines(r.FormValue("boot_checks"))
	} else {
		o.BootChecks = old.BootChecks
	}
	o.BootOldest = r.FormValue("boot_oldest") == "on"
	o.CatchUp = r.FormValue("catch_up") == "on"
	o.AttachReport = r.FormValue("attach_report") == "on"
	o.SQLEngine = r.FormValue("sql_engine")
	o.SQLInstance = strings.TrimSpace(r.FormValue("sql_instance"))
	o.SQLSystem = r.FormValue("sql_system") == "on"
	o.SQLLogMinutes = atoiDefault(r.FormValue("sql_log_minutes"))
	o.AppConsistent = r.FormValue("app_consistent") == "on"
	o.ExcludeDisks = lines(r.FormValue("exclude_disks"))
	if r.FormValue("vmw_disk_form") != "" {
		// The disks ticked on the edit page of a VMware VM job (#152).
		o.ExcludeDisks = mergeDiskPicks(o.ExcludeDisks, r.Form["vmw_exclude_disk"])
	}
	// Disks left out of All disks (#83): the ticked ones of a form that
	// offers the choice; other forms keep the job's.
	o.ImageDiskKey = old.ImageDiskKey // changed only by the disk choice of the edit page (#113)
	o.ImageExclude = old.ImageExclude
	if r.FormValue("image_exclude_form") != "" {
		o.ImageExclude = diskKeysFromForm(r.Form["image_exclude"])
	}
	o.CrashConsistentOK = lines(r.FormValue("crash_consistent_ok"))
	o.PVETempStorage = strings.TrimSpace(r.FormValue("pve_temp_storage"))
	o.VMwareNoQuiesce = r.FormValue("vmware_no_quiesce") == "on"
	// Only files jobs of Windows agents show the choice; other forms keep
	// Automatic.
	o.VSSMode = r.FormValue("vss_mode")
	o.FileReaders = old.FileReaders
	if v, ok := r.Form["file_readers"]; ok && len(v) > 0 {
		o.FileReaders = atoiDefault(strings.TrimSpace(v[0]))
	}
	// The agent that copies (copy jobs); a form without the field keeps it.
	// Another agent that copies receives the source storage's credentials and
	// recovery key for every run, which operators are not meant to see: it is
	// chosen by users who may manage storage (N-1); for others the job keeps
	// its agent.
	o.CopyAgentID = old.CopyAgentID
	if _, ok := r.Form["copy_agent"]; ok && currentUser(r).Can(string(PermStorage)) {
		o.CopyAgentID = formID(r, "copy_agent")
	}
	if r.FormValue("replicate") == "on" {
		o.ReplicaAgentID, o.ReplicaStorage = formID(r, "replica_agent"), r.FormValue("replica_storage")
	}
	o.Compression = r.FormValue("compression")
	// Preserve the setting for clients that omit the new field. Malformed
	// values must not silently become the default through atoiDefault.
	o.VMBlockSizeKiB = old.VMBlockSizeKiB
	if values, ok := r.Form["vm_block_size_kib"]; ok && len(values) > 0 {
		var err error
		o.VMBlockSizeKiB, err = strconv.Atoi(values[0])
		if err != nil {
			o.VMBlockSizeKiB = -1 // rejected by Validate
		}
	}
	o.VMBlocksCustom = old.VMBlocksCustom || (o.VMBlockSizeKiB > 0 && o.VMBlockSizeKiB != 1024)
	o.NASURL = strings.TrimSpace(r.FormValue("nas_url"))
	o.NASUser = strings.TrimSpace(r.FormValue("nas_user"))
	o.NASDomain = strings.TrimSpace(r.FormValue("nas_domain"))
	o.NASPassword = r.FormValue("nas_password")
	// An empty password keeps the stored one while the server and the user
	// stay the same (another share or folder on it may be chosen); it is
	// never sent to another server.
	if o.NASPassword == "" && o.NASUser != "" && o.NASUser == old.NASUser && sameNASServer(o.NASURL, old.NASURL) {
		o.NASPassword = old.NASPassword // kept (encrypted)
	}
	if r.FormValue("m365_form") != "" {
		o.M365Tenant = strings.TrimSpace(r.FormValue("m365_tenant"))
		o.M365Client = strings.TrimSpace(r.FormValue("m365_client"))
		o.M365Secret = strings.TrimSpace(r.FormValue("m365_secret"))
		o.M365NoMail = r.FormValue("m365_mail") != "on"
		o.M365NoOneDrive = r.FormValue("m365_onedrive") != "on"
		o.M365Calendar = r.FormValue("m365_calendar") == "on"
		o.M365SharePoint = r.FormValue("m365_sharepoint") == "on"
		// "all" backs up every site, also later ones, except the excluded;
		// "list" only the ticked ones. Forms without the choice: an empty
		// list means all.
		if r.FormValue("m365_sites_mode") == "all" {
			o.M365ExcludeSites = lines(r.FormValue("m365_sites_exclude"))
		} else {
			o.M365Sites = lines(r.FormValue("m365_sites"))
			o.m365PickNone.sites = r.FormValue("m365_sites_mode") == "list" && len(o.M365Sites) == 0
		}
		if r.FormValue("m365_users_mode") == "all" {
			o.M365ExcludeUsers = lines(r.FormValue("m365_users_exclude"))
			o.M365ExcludeOneDrive = lines(r.FormValue("m365_onedrive_exclude"))
		} else {
			o.m365PickNone.users = r.FormValue("m365_users_mode") == "list" && len(lines(r.FormValue("m365_users"))) == 0
		}
		// An empty secret keeps the stored one for the same app.
		if o.M365Secret == "" && strings.EqualFold(o.M365Tenant, old.M365Tenant) && strings.EqualFold(o.M365Client, old.M365Client) {
			o.M365Secret = old.M365Secret
		}
	} else {
		o.M365Tenant, o.M365Client, o.M365Secret, o.M365NoMail, o.M365NoOneDrive = old.M365Tenant, old.M365Client, old.M365Secret, old.M365NoMail, old.M365NoOneDrive
		o.M365Calendar, o.M365SharePoint, o.M365Sites = old.M365Calendar, old.M365SharePoint, old.M365Sites
		o.M365ExcludeUsers, o.M365ExcludeSites, o.M365ExcludeOneDrive = old.M365ExcludeUsers, old.M365ExcludeSites, old.M365ExcludeOneDrive
	}
	o.HVCluster = old.HVCluster
	return o
}

// sameNASServer reports whether two share addresses point to the same
// server with the same protocol.
func sameNASServer(a, b string) bool {
	ua, err1 := url.Parse(a)
	ub, err2 := url.Parse(b)
	return err1 == nil && err2 == nil && ua.Scheme == ub.Scheme && ua.Host != "" && strings.EqualFold(ua.Host, ub.Host)
}

func retentionFromForm(r *http.Request) repo.RetentionPolicy {
	return repo.RetentionPolicy{
		KeepLast:    atoiDefault(r.FormValue("keep_last")),
		KeepDaily:   atoiDefault(r.FormValue("keep_daily")),
		KeepWeekly:  atoiDefault(r.FormValue("keep_weekly")),
		KeepMonthly: atoiDefault(r.FormValue("keep_monthly")),
		KeepYearly:  atoiDefault(r.FormValue("keep_yearly")),
	}
}

func canCommands(r *http.Request) bool { return currentUser(r).Can(string(PermSettings)) }

// commandsChanged reports whether a job form adds or changes what runs as
// root / SYSTEM: the commands before and after the backup or the checks of
// the boot test. Removing them, or saving them unchanged, is not a change.
func commandsChanged(old, cur JobOptions) bool {
	return (cur.PreCommand != "" && cur.PreCommand != old.PreCommand) ||
		(cur.PostCommand != "" && cur.PostCommand != old.PostCommand) ||
		(len(cur.BootChecks) > 0 && !slices.Equal(cur.BootChecks, old.BootChecks))
}

// confirmCommands asks for the password or two-factor code (like the other
// step-up actions) when a job form adds or changes commands: otherwise a
// stolen admin session runs anything as root / SYSTEM on the agents (X3).
// A normal save with the commands unchanged asks nothing.
func (s *Server) confirmCommands(r *http.Request, old, cur JobOptions) error {
	if !commandsChanged(old, cur) {
		return nil
	}
	return s.confirmAdmin(r)
}

// confirmJobEdit is confirmCommands for an edit of a job or of a job for
// several agents that also asks for the password or two-factor code when
// the edit shortens the retention while four-eyes approval is off: a
// stolen session would otherwise have the next run delete backups (0.78
// S3). Switching the RPO off (or raising it a lot) and removing the command
// before the backup ask too: both make backups worse without anybody being told (0.88). With
// four-eyes approval such an edit waits for a second user
// instead. One confirmation covers all (a two-factor code is used once).
func (s *Server) confirmJobEdit(r *http.Request, old, cur JobOptions, oldRet, curRet repo.RetentionPolicy) error {
	less := shorterRetention(oldRet, curRet) || rpoWeaker(old.RPOHours, cur.RPOHours) || preCommandGone(old, cur)
	if commandsChanged(old, cur) || less && !s.store.fourEyes(r.Context()) {
		return s.confirmAdmin(r)
	}
	return nil
}

// handleJobEdit serves POST /jobs/{id}/edit.
func (s *Server) handleJobEdit(w http.ResponseWriter, r *http.Request, _ string) {
	_ = r.ParseForm()
	id, _ := pathID(r)
	back := fmt.Sprintf("/jobs/%d", id)
	old, err := s.store.GetJob(r.Context(), id)
	if err != nil {
		redirectErr(w, r, back, err)
		return
	}
	if s.memberOfGroup(w, r, old) {
		return
	}
	sched, err := scheduleFromForm(r)
	if err != nil {
		redirectErr(w, r, back+"/edit", err)
		return
	}
	j := old
	j.Name, j.Schedule, j.Retention = r.FormValue("name"), sched, retentionFromForm(r)
	j.Options = optionsFromForm(r, old.Options, canCommands(r))
	if err := s.confirmJobEdit(r, old.Options, j.Options, old.Retention, j.Retention); err != nil {
		redirectErr(w, r, back+"/edit", err)
		return
	}
	switch old.Kind {
	case JobFiles:
		j.Paths, j.Excludes = lines(r.FormValue("paths")), lines(r.FormValue("excludes"))
	case JobSystem:
		j.Excludes = lines(r.FormValue("excludes"))
	case JobSQL:
		j.Paths, j.Excludes = lines(r.FormValue("sql_databases")), lines(r.FormValue("sql_nodata"))
	case JobNAS:
		j.Paths, j.Excludes = lines(r.FormValue("paths")), lines(r.FormValue("excludes"))
	case JobM365:
		j.Paths = m365FormUsers(r)
	case JobVM:
		j.Paths, j.Excludes = vmFormSelection(r)
	case JobImage:
		// Another disk for an image job of one disk (#113): chosen from the
		// agent's disk list and named by its key from now on.
		if d, err := strconv.Atoi(r.FormValue("image_disk_choice")); err == nil && old.ImageDisk != nil && *old.ImageDisk != imaging.AllDisks && d >= 0 {
			parts := s.partitionSelectionNamed(r, old.AgentID, d, fmt.Sprintf("image_parts_%d", d))
			k, err := s.store.jobDiskOfAgent(r.Context(), old.AgentID, d, parts)
			if err != nil {
				redirectErr(w, r, back+"/edit", err)
				return
			}
			j.ImageDisk, j.ImagePartitions, j.Options.ImageDiskKey = &d, parts, k
		}
	}
	// With four-eyes approval the settings that weaken the job (a shorter
	// retention, a schedule that runs less, fewer sources, more excludes)
	// wait for a second user; the other changes are saved now (B1).
	var change jobChange
	held, wanted := false, j
	if s.store.fourEyes(r.Context()) {
		change, held = holdWeakenedIdle(old, &j, func(id int64) bool {
			p, err := s.store.GetJob(r.Context(), id)
			return err != nil || !p.Enabled || scheduleRank(p.Schedule) == 0
		})
	}
	// A second weakening edit while one waits would be refused after the
	// rest of it was saved: refuse it as a whole (0.72 review R2-3).
	if held && s.store.approvalPending(r.Context(), "job.update", id) {
		redirectErr(w, r, back+"/edit", errAlreadyRequested)
		return
	}
	// The app to check is the one asked for, also when it waits: a mistake
	// shows now and not at the approval (K2).
	check := j
	if held && slices.Contains(change.Held, "m365_app") {
		check = wanted
	}
	note, rights, err := s.m365Precheck(r.Context(), requestLanguage(r), check, &old)
	if err != nil {
		redirectErr(w, r, back+"/edit", err)
		return
	}
	if held && slices.Contains(change.Held, "m365_app") {
		change.M365Secret = s.store.seal(ctxM365Secret, wanted.Options.M365Secret)
	}
	if held {
		s.store.sealPreCommand(&change, wanted.Options.PreCommand)
	}
	if err := s.store.UpdateJob(r.Context(), j); err != nil {
		redirectErr(w, r, back+"/edit", err)
		return
	}
	if rights != nil && sameM365App(check.Options, j.Options) {
		if err := s.store.noteM365Rights(r.Context(), id, j.Options.M365Client, rights.Extra, rights.Unasked, false); err != nil {
			s.log.Error("note the permissions of a Microsoft 365 app", "job", id, "err", err)
		}
	}
	copyNote := ""
	if saved, err := s.store.GetJob(r.Context(), id); err == nil {
		copyNote = s.store.copyAgentAudit(r.Context(), &old, saved)
	}
	s.audit(r, "job.update", "#%d %s%s%s", id, j.Name, commandsAudit(old.Options, j.Options), copyNote)
	if held && s.needsApproval(w, r, back, "job.update", id, j.Name, change) {
		return
	}
	redirectMsg(w, r, back, joinNote(requestLanguage(r), "Job saved.", note))
}

// commandsAudit notes changed commands in the audit log.
func commandsAudit(old, cur JobOptions) string {
	out := ""
	if old.PreCommand != cur.PreCommand || old.PostCommand != cur.PostCommand {
		out = "; commands changed: before " + commandMark(cur.PreCommand) + ", after " + commandMark(cur.PostCommand)
	}
	// The checks of a boot test are commands too, inside the VMs.
	if !slices.Equal(old.BootChecks, cur.BootChecks) {
		out += "; boot test checks changed: " + commandMark(strings.Join(cur.BootChecks, "\n"))
	}
	return out
}

// commandMark stands for a command in the audit log: enough to compare it
// with the one on the job's page. The text may hold a password, and more
// people read the log, its CSV, the syslog and the diagnostics (C15).
func commandMark(c string) string {
	if c == "" {
		return "none"
	}
	h := sha256.Sum256([]byte(c))
	return "sha256:" + hex.EncodeToString(h[:4])
}

func everyChoices() []int { return []int{15, 30, 60, 120, 180, 240, 360, 480, 720} }

func minutesText(m int) string { return minutesTextIn(languages[0], m) }

func minutesTextIn(l *language, m int) string {
	if m < 60 {
		return l.T("%d minutes", m)
	}
	if m == 60 {
		return l.T("1 hour")
	}
	return l.T("%d hours", m/60)
}

// jobForm prepares the shared job form fields for request r.
func (s *Server) jobForm(r *http.Request, j Job, edit bool, agents []Agent) jobForm {
	f := newJobForm(j, edit, canCommands(r))
	f.StepUpRetention = edit && !s.store.fourEyes(r.Context())
	if agents == nil {
		agents, _ = s.store.ListAgents(r.Context())
	}
	f.ReplicaAgents = pveAgents(agents)
	f.VMware = edit && j.Kind == JobVM && j.VMwareHostID != nil
	if f.VMware {
		f.VMDiskChoices, f.ExcludeDiskLines = vmDiskChoices(s.jobGuests(r.Context(), j), j)
	}
	if edit && j.Kind == JobVM && j.VMwareHostID == nil {
		f.HyperV = j.Options.HVCluster != ""
		for _, a := range agents {
			if a.ID == j.AgentID && a.Platform() == "hyperv" {
				f.HyperV = true
			}
			if a.ID == j.AgentID && a.Platform() == "proxmox" {
				f.Proxmox = true
			}
		}
	}
	if edit && j.Kind == JobFiles {
		for _, a := range agents {
			if a.ID == j.AgentID && agentPlatform(a) == GroupWindows {
				f.Windows = true
			}
		}
	}
	if !edit || j.Kind == JobCopy {
		for _, a := range agents {
			if !a.Recovery {
				f.CopyAgents = append(f.CopyAgents, a)
			}
		}
		if edit {
			f.CopyAgentFixed = s.store.copyAgentFixed(r.Context(), j)
		}
		if f.CopyAgentFixed == "" && !currentUser(r).Can(string(PermStorage)) {
			f.CopyAgentFixed = "Only users who may manage storage choose another agent: it receives the storage credentials."
		}
	}
	if jobs, err := s.store.ListJobs(r.Context()); err == nil {
		f.ChainJobs = chainTargets(jobs, j.ID)
	}
	return f
}

// inWindow reports whether hour h (0–23) lies in the job's backup window
// (always true without one).
func (o JobOptions) inWindow(h int) bool {
	if !o.Window {
		return true
	}
	if o.WindowFrom < o.WindowTo {
		return h >= o.WindowFrom && h < o.WindowTo
	}
	return h >= o.WindowFrom || h < o.WindowTo
}

// WindowText is e.g. "22:00–06:00".
func (o JobOptions) WindowText() string {
	return fmt.Sprintf("%02d:00–%02d:00", o.WindowFrom, o.WindowTo)
}
