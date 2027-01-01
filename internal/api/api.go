// Package api defines the JSON messages exchanged between agents and the
// management server.
//
// All agent endpoints live under /api/agent/ and, except enroll, require
// "Authorization: Bearer <agent-uuid>:<secret>".
package api

import (
	"encoding/json"
	"time"

	"github.com/max-zit/backupzit/internal/leftover"
	"github.com/max-zit/backupzit/internal/repo"
)

const (
	PathEnroll = "/api/agent/enroll"
	PathPoll   = "/api/agent/poll"
	// PathRunStart and PathRunFinish take the run id as a suffix: /api/agent/runs/{id}/start
	PathRunsPrefix = "/api/agent/runs/"
	// PathRunKeep is the suffix of PathRunsPrefix+id under which an agent asks,
	// right before it removes backups, which ones must stay (KeepReply).
	PathRunKeep = "/keep"
	// PathDownloadPrefix serves agent installers to agents (self-update).
	PathDownloadPrefix = "/api/agent/download/"
)

// EnrollRequest registers a new agent using a tenant enrollment token.
type EnrollRequest struct {
	Token    string `json:"token"`
	Hostname string `json:"hostname"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	Version  string `json:"version"`
	// Recovery marks a temporary agent running from recovery media.
	Recovery bool `json:"recovery,omitempty"`
	// UserMode: a Linux agent run by an ordinary user, without root (0.76,
	// #161); see UserModeKind.
	UserMode bool `json:"user_mode,omitempty"`
}

// EnrollResponse carries the agent's permanent credentials.
type EnrollResponse struct {
	AgentUUID string `json:"agent_uuid"`
	Secret    string `json:"secret"`
}

// PollRequest is the agent heartbeat.
// RunProgress is how far a running run is, reported with each poll.
type RunProgress struct {
	RunID int64  `json:"run_id"`
	Done  uint64 `json:"done,omitempty"`  // bytes processed
	Total uint64 `json:"total,omitempty"` // bytes in all, 0 if not known
	Files uint64 `json:"files,omitempty"` // files processed
	// Scanned is the size of the files processed so far, changed or not
	// (file backups, 0.44.0 and newer); with the previous backup's size it
	// gives a better estimate than the file count alone.
	Scanned uint64 `json:"scanned,omitempty"`
	// FilesAll and SizeAll are what the agent counted in the sources beside a
	// first backup (Run.CountSource); 0 until it is done.
	FilesAll uint64 `json:"files_all,omitempty"`
	SizeAll  uint64 `json:"size_all,omitempty"`
	// Stage names a step after the data, with its own count (0.55): "locks"
	// is extending object locks (StageDone of StageTotal objects).
	Stage      string `json:"stage,omitempty"`
	StageDone  uint64 `json:"stage_done,omitempty"`
	StageTotal uint64 `json:"stage_total,omitempty"`
	// VM is the VM a VM backup works on (0.57); VMsDone of VMsTotal are
	// finished, VMsFinished lists them in order with their result.
	VM          string       `json:"vm,omitempty"`
	VMsDone     int          `json:"vms_done,omitempty"`
	VMsTotal    int          `json:"vms_total,omitempty"`
	VMsFinished []VMFinished `json:"vms_finished,omitempty"`
	// Backup is the time of the backup a copy run works on, and First marks
	// a copy run's first copy to its storage, which transfers everything
	// (0.62, #75).
	Backup *time.Time `json:"backup,omitempty"`
	First  bool       `json:"first,omitempty"`
	// M365SignIn is the sign-in of a restore into Microsoft 365 (0.80).
	M365SignIn *M365SignIn `json:"m365_sign_in,omitempty"`
	// Path is the file or folder a backup works on now (0.86, #222), at most
	// MaxProgressPath bytes.
	Path string `json:"path,omitempty"`
}

// MaxProgressPath bounds RunProgress.Path.
const MaxProgressPath = 1000

// M365SignIn is what a restore into Microsoft 365 waits for: somebody enters
// Code at URL before Until. Once done only Account is set, who signed in.
// The tokens never leave the agent.
type M365SignIn struct {
	Code    string     `json:"code,omitempty"`
	URL     string     `json:"url,omitempty"`
	Until   *time.Time `json:"until,omitempty"`
	Account string     `json:"account,omitempty"`
}

// VMFinished is a VM a running VM backup has finished.
type VMFinished struct {
	Name   string `json:"name"`
	Failed bool   `json:"failed,omitempty"`
}

type PollRequest struct {
	Hostname string `json:"hostname"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	Version  string `json:"version"`
	// Busy is true while the agent is executing a run; the server then
	// assigns no new work.
	Busy bool `json:"busy"`
	// Running is how many runs are in progress; Parallel tells that the agent
	// can run several at once (0.39.0 and newer).
	Running  int  `json:"running,omitempty"`
	Parallel bool `json:"parallel,omitempty"`
	// ConfigurableVMBlocks means the agent honors Repository.VMBlockSizeKiB.
	ConfigurableVMBlocks bool `json:"configurable_vm_blocks,omitempty"`
	// Runs are the IDs of the runs this agent process is working on, sent
	// with ReportsRuns (0.52.0 and newer). The console fails its runs that
	// are missing, e.g. after the agent was restarted in the middle of one.
	Runs        []int64 `json:"runs,omitempty"`
	ReportsRuns bool    `json:"reports_runs,omitempty"`
	// WantStatus asks for the job summary shown by the tray app.
	WantStatus bool `json:"want_status,omitempty"`
	// IPs are the agent's own network addresses (no loopback).
	IPs []string `json:"ips,omitempty"`
	// Progress tells how far the running runs are (0.42.8 and newer).
	Progress []RunProgress `json:"progress,omitempty"`
	// Instance is random per agent process. Two instances polling at the
	// same time mean two machines use one enrollment (a cloned or restored
	// copy of the machine is running).
	Instance string `json:"instance,omitempty"`
	// Disks is the disk inventory (JSON array of imaging.Disk). Agents send
	// it on start and periodically; nil means "unchanged / not included".
	Disks json.RawMessage `json:"disks,omitempty"`
	// Hypervisor is the Proxmox VE inventory (JSON pve.Inventory) of an agent
	// on a Proxmox node, sent like Disks.
	Hypervisor json.RawMessage `json:"hypervisor,omitempty"`
	// HypervisorError is why the agent could not read that inventory, "" when
	// it could (0.80, #197); nil: not in this poll. The console keeps the last
	// list and shows the reason.
	HypervisorError *string `json:"hypervisor_error,omitempty"`
	// Leftovers is the agent's list (JSON array of leftover.Item) of what
	// its backups left on a hypervisor and could not remove yet (0.56): sent
	// when it changes and with the inventory; nil means unchanged.
	Leftovers json.RawMessage `json:"leftovers,omitempty"`
	// MachineUUID is the BIOS UUID of the agent's machine (Linux in a VM,
	// 0.55): the console finds a VMware proxy's VM, and so its ESXi host.
	MachineUUID string `json:"machine_uuid,omitempty"`
	// FullDiskAccess is the macOS agent's Full Disk Access (granted, denied or
	// unknown; macOS agents 0.61 and newer, empty elsewhere): the console marks
	// a Mac without it (#62).
	FullDiskAccess string `json:"full_disk_access,omitempty"`
	// Relay: the agent reads storage for the console (RelayRequest, 0.61).
	Relay bool `json:"relay,omitempty"`
	// Time is the agent's clock in unix milliseconds when it sent the poll
	// (0.44.0 and newer); the console warns when it is off.
	Time int64 `json:"time,omitempty"`
	// TrayHidden is whether the tray icon is hidden on this computer
	// (Windows agents 0.72 and newer, #146; nil elsewhere).
	TrayHidden *bool `json:"tray_hidden,omitempty"`
	// UserMode: the agent runs without root (Linux, 0.76 and newer, #161)
	// and runs only the kinds UserModeKind allows. Sent with every poll, so
	// an agent installed as a system service later reports false again.
	UserMode bool `json:"user_mode,omitempty"`
	// Resources are the agent's disks (mounted file systems or drives) and
	// memory (0.76, #163), sent every few minutes; nil: not in this poll.
	Resources *AgentResources `json:"resources,omitempty"`
}

// MaxHypervisorError bounds PollRequest.HypervisorError in bytes.
const MaxHypervisorError = 500

// MaxAgentDisks bounds the disks an agent reports with its resources.
const MaxAgentDisks = 32

// MaxAgentStorages bounds the Proxmox VE storages an agent reports with its
// resources.
const MaxAgentStorages = 32

// AgentResources are the free space and memory of an agent's computer.
type AgentResources struct {
	Disks []DiskSpace `json:"disks,omitempty"`
	// Storages are the active storages of a Proxmox VE host (agents 0.77
	// and newer running as root): LVM-thin, ZFS pools, Ceph and the like
	// have no mount point of their own, so the disks do not show them.
	Storages []StorageSpace `json:"storages,omitempty"`
	// MemTotal and MemAvailable are the computer's memory in bytes (0:
	// unknown; macOS agents send no available memory).
	MemTotal     uint64 `json:"mem_total,omitempty"`
	MemAvailable uint64 `json:"mem_available,omitempty"`
}

// DiskSpace is a file system of an agent: its mount point (Linux, macOS)
// or drive ("D:\"), its size and the space free for the agent, in bytes.
type DiskSpace struct {
	Mount string `json:"mount"`
	Total uint64 `json:"total"`
	Free  uint64 `json:"free"`
}

// Low reports whether less than a tenth of the disk is free.
func (d DiskSpace) Low() bool { return d.Total > 0 && d.Free < d.Total/10 }

// UsedPercent is the used share of the disk in percent.
func (d DiskSpace) UsedPercent() int {
	if d.Total == 0 || d.Free >= d.Total {
		return 0
	}
	return int(float64(d.Total-d.Free) * 100 / float64(d.Total))
}

// StorageSpace is a Proxmox VE storage of an agent's host: its ID, its
// type ("lvmthin", "zfspool", "dir", ...), its size and free space in
// bytes.
type StorageSpace struct {
	Name  string `json:"name"`
	Type  string `json:"type"`
	Total uint64 `json:"total"`
	Free  uint64 `json:"free"`
}

// Low reports whether less than a tenth of the storage is free.
func (s StorageSpace) Low() bool { return s.space().Low() }

// UsedPercent is the used share of the storage in percent.
func (s StorageSpace) UsedPercent() int { return s.space().UsedPercent() }

func (s StorageSpace) space() DiskSpace { return DiskSpace{Total: s.Total, Free: s.Free} }

// PollResponse returns work for the agent.
type PollResponse struct {
	Run             *Run `json:"run,omitempty"`
	PollIntervalSec int  `json:"poll_interval_sec"`
	// Status is sent when the agent asks for it (WantStatus), for the tray
	// app on the machine.
	Status *AgentStatus `json:"status,omitempty"`
	// Cancel lists running runs of the agent to stop (cancelled in the
	// console or over their job's time limit).
	Cancel []int64 `json:"cancel,omitempty"`
	// CancelledByUser is the part of Cancel that a user cancelled: the
	// console shows those runs as cancelled, the others (time limit) as
	// failed. Only for the agent's log, which says the same (0.64; older
	// consoles send none, then the log says failed as before).
	CancelledByUser []int64 `json:"cancelled_by_user,omitempty"`
	// SendInventory asks the agent to send its disk and hypervisor inventory
	// with its next poll instead of waiting for the 15-minute interval
	// (Refresh on the Agents page; agents before 0.54.1 ignore it).
	SendInventory bool `json:"send_inventory,omitempty"`
	// Relay asks the agent to fetch the storage reads the console has waiting
	// for it (PathRelayNext, 0.61, #63).
	Relay bool `json:"relay,omitempty"`
	// HideTray hides (true) or shows (false) the tray icon of a Windows
	// agent (0.72, #146); nil keeps what the installation set (HIDETRAY).
	HideTray *bool `json:"hide_tray,omitempty"`
}

// Run kinds.
const (
	KindBackup       = "backup"        // files and folders
	KindRestore      = "restore"       // files and folders
	KindImageBackup  = "image-backup"  // whole disk or partitions
	KindImageRestore = "image-restore" // image onto a disk
	// KindImageFileRestore extracts files and folders from an image backup.
	KindImageFileRestore = "image-file-restore"
	// KindCopy copies the backups of a job to a second storage target.
	KindCopy = "copy"
	// KindVerify restores a random sample of a backup to prove it is restorable.
	KindVerify = "verify"
	// KindVMBackup backs up Proxmox VE virtual machines and containers from
	// the agent on the node, without agents in the guests.
	KindVMBackup = "vm-backup"
	// KindVMRestore recreates a guest from a vm-backup on a node.
	KindVMRestore = "vm-restore"
	// KindSystemBackup backs up a whole Linux system (files and disk layout);
	// KindSystemRestore recreates it on an empty disk or as a Proxmox VM.
	KindSystemBackup  = "system-backup"
	KindSystemRestore = "system-restore"
	// KindVMFileRestore copies files out of a VM disk in a Proxmox backup.
	KindVMFileRestore = "vm-file-restore"
	// Instant recovery (Proxmox): start a VM directly from a backup, then
	// move its disks to storage (finish) or delete it (discard).
	KindVMInstant        = "vm-instant"
	KindVMInstantFinish  = "vm-instant-finish"
	KindVMInstantDiscard = "vm-instant-discard"
	// Replication (Proxmox): keep stopped copies of the guests of a VM
	// backup up to date; start one (failover).
	KindVMReplica = "vm-replica"
	// Microsoft SQL Server: full and transaction log backups of databases,
	// and their restore.
	KindSQLBackup      = "sql-backup"
	KindSQLLog         = "sql-log"
	KindSQLRestore     = "sql-restore"
	KindVMReplicaStart = "vm-replica-start"
	// KindAgentUpdate installs a newer agent version from the console.
	KindAgentUpdate = "agent-update"
	// KindAgentUninstall removes the agent from its machine (when the agent
	// is removed in the console); it reports first, then uninstalls.
	KindAgentUninstall = "agent-uninstall"
	// KindAgentLog sends the agent's log to the console (PathRunsPrefix+id+"/log").
	KindAgentLog = "agent-log"
	// KindRepoCheck reads all data of a repository and verifies it.
	KindRepoCheck = "repo-check"
	// KindRepoRepair takes the damaged packs a data check found out of the
	// index, so that later backups store their data again (agents 0.54.2+).
	KindRepoRepair = "repo-repair"
	// KindRepoScan lists the repositories and their backups on a local or
	// USB disk of the agent (Details: RepoScan), 0.44.0 and newer; since
	// 0.60.0 also on network storage reachable by agents only, opened with
	// the credentials in Run.Repository.
	KindRepoScan = "repo-scan"
	// KindLeftoverCleanup removes what earlier backups left on a hypervisor:
	// the agent's ledger (Proxmox VE, Hyper-V; VMware with Run.VMware) and the
	// BackupZit snapshots in Run.Cleanup (agents 0.56+).
	KindLeftoverCleanup = "leftover-cleanup"
	// KindVMwareProbe connects to the VMware host of Run.VMware through the
	// proxy agent and returns what the console needs of it (Details:
	// VMwareProbe), so the console needs no route to the host (agents 0.56+).
	KindVMwareProbe = "vmware-probe"
	// KindTargetTest tests the connection to the storage of Run.Repository
	// from the agent, with the steps of the console's own test: write, read
	// back and remove a small file, only a listing on immutable storage
	// (Details: TargetTest). It serves storage the console cannot reach,
	// such as a NAS on a customer's network (agents 0.60.0+, #63).
	KindTargetTest = "target-test"
	// KindRecover adds what an interrupted files backup (Run.RecoverRun)
	// finished as one restore point (SnapshotID, Details: RecoverDetails),
	// or removes its recover notes (Run.RecoverDismiss); agents 0.73+, #151.
	KindRecover = "recover"
	// KindM365Restore puts parts of a Microsoft 365 backup back into the
	// tenant (Run.M365Restore), always into new places, after somebody
	// signed in for it (RunProgress.M365SignIn); agents 0.80+.
	KindM365Restore = "m365-restore"
)

// UserModeKind reports whether an agent in user mode (Linux, run by an
// ordinary user without root, #161) can run a run of this kind: files
// backups and their restores (as that user, without setting owners),
// copies, restore tests, files out of image and VM backups into a folder,
// and the storage work (data checks and repairs, finding backups,
// connection tests, recovering an interrupted backup), plus sending its
// log. What needs root (disk images, Linux systems, VMs, databases,
// connecting network shares, installing updates, removing the package) is
// refused by the console and by the agent itself.
func UserModeKind(kind string) bool {
	switch kind {
	case KindBackup, KindRestore, KindM365Restore, KindCopy, KindVerify, KindImageFileRestore, KindVMFileRestore,
		KindAgentLog, KindRepoCheck, KindRepoRepair, KindRepoScan, KindRecover, KindTargetTest:
		return true
	}
	return false
}

// RecoverableDetails are the Details of a files backup that ended without
// a snapshot (agents 0.73+): how many finished folders its recover note on
// the storage names (0: nothing to recover by name).
type RecoverableDetails struct {
	NotedFolders int `json:"noted_folders"`
}

// RecoverDetails are the Details of a recover run.
type RecoverDetails struct {
	Folders []RecoveredFolder `json:"folders,omitempty"`
	// Dismissed: the notes were removed (NotesRemoved of them).
	Dismissed    bool `json:"dismissed,omitempty"`
	NotesRemoved int  `json:"notes_removed,omitempty"`
}

// RecoveredFolder is one folder a recover run saved.
type RecoveredFolder struct {
	// Path is the folder's source path; Name its recovered-<id> name, used
	// in the restore point when the path is not known.
	Path       string `json:"path,omitempty"`
	Name       string `json:"name"`
	Files      uint64 `json:"files"`
	Bytes      uint64 `json:"bytes"`
	Incomplete uint64 `json:"incomplete,omitempty"`
}

// TargetTest is the result of a target-test run that passed; a failed one
// reports the failed step in RunResult.Message.
type TargetTest struct {
	// Immutable: the storage keeps what is written, so only a listing was
	// done.
	Immutable bool `json:"immutable,omitempty"`
	// RetentionChecked: the default Object Lock retention of the S3 bucket
	// was read (RetentionMode, RetentionDays), or RetentionError says why
	// it could not be.
	RetentionChecked bool   `json:"retention_checked,omitempty"`
	RetentionMode    string `json:"retention_mode,omitempty"`
	RetentionDays    int    `json:"retention_days,omitempty"`
	RetentionError   string `json:"retention_error,omitempty"`
	// VersioningError: whether the S3 bucket keeps versions could not be
	// read (agents 0.71 and newer).
	VersioningError string `json:"versioning_error,omitempty"`
	// Unsigned: the connection to the SMB share is not signed (agents 0.86
	// and newer).
	Unsigned bool `json:"unsigned,omitempty"`
}

// RepoScan is the result of a repo-scan run.
type RepoScan struct {
	// Base is the storage location searched; for rotating USB disks with
	// the label of the disk found.
	Base  string      `json:"base"`
	Repos []FoundRepo `json:"repos"`
}

// FoundRepo is a repository found by a repo-scan run.
type FoundRepo struct {
	Dir       string          `json:"dir"`
	Error     string          `json:"error,omitempty"`
	Snapshots []FoundSnapshot `json:"snapshots,omitempty"`
}

// FoundSnapshot is a backup of a found repository: its ID and the
// snapshot as stored (repo.Snapshot).
type FoundSnapshot struct {
	ID       string          `json:"id"`
	Snapshot json.RawMessage `json:"snapshot"`
}

// KeepReply are the backups no run may remove now, whatever Run.KeepSnapshots
// said when it was handed out, maybe hours ago (0.84).
type KeepReply struct {
	KeepSnapshots []string `json:"keep_snapshots"`
	// LockedSnapshots as in Run.
	LockedSnapshots []string `json:"locked_snapshots,omitempty"`
	// Hold: the console paused removing backups meanwhile.
	Hold bool `json:"hold,omitempty"`
}

// Where a restore over the API puts the files.
const (
	RestoreBeside    = "beside"    // in a new folder beside the original
	RestoreElsewhere = "elsewhere" // another computer: a folder only administrators can open
)

// RestoreNew is a restore into a folder that did not exist before.
type RestoreNew struct {
	Where    string `json:"where"`
	Name     string `json:"name"` // of the new folder
	MaxBytes uint64 `json:"max_bytes,omitempty"`
}

// RestoreNewDetails are the details of such a run.
type RestoreNewDetails struct {
	RestoredTo string `json:"restored_to"`
}

// Run is a unit of work assigned to an agent.
type Run struct {
	ID   int64  `json:"id"`
	Kind string `json:"kind"`
	// JobID and Retention: after a backup the agent removes snapshots of
	// this job that the policy no longer keeps and prunes the repository.
	JobID     int64                 `json:"job_id,omitempty"`
	Retention *repo.RetentionPolicy `json:"retention,omitempty"`
	// KeepSnapshots are never removed by retention or by a repair: VMs run from them
	// (instant recovery).
	KeepSnapshots []string `json:"keep_snapshots,omitempty"`
	// CountSource asks for RunProgress.FilesAll and SizeAll: there is no
	// earlier backup to estimate the percentage from (0.87, #223).
	CountSource bool `json:"count_source,omitempty"`
	// LockedSnapshots are those of KeepSnapshots somebody locked (0.84, #212):
	// they take no place of the retention rules, so that a lock does not push
	// another backup out. Older agents count them.
	LockedSnapshots []string `json:"locked_snapshots,omitempty"`
	// ForeignSnapshots are the backups in the run's repositories (for a
	// copy also in its source) that the console recorded as imported, found
	// on storage (0.78, G3): made by another console, they may carry its
	// tag job:N of a job with the same ID here. The agent never counts them
	// as the job's own: no retention, no parent, no copy. Older agents
	// ignore it.
	ForeignSnapshots []string `json:"foreign_snapshots,omitempty"`
	// ForeignCapped tells that the repositories hold more imported backups
	// than ForeignSnapshots names (the newest are named): the older ones
	// may count as the job's own if their tag matches (0.78 X7). The agent
	// logs it.
	ForeignCapped bool `json:"foreign_capped,omitempty"`
	// Origins are the console's records of the job's backups (0.83; of the
	// source job for a copy), at most MaxOrigins (and MaxLogOrigins log backups), the newest: retention tells by
	// them which backups are real and which were started on the computer
	// (repo.JobRetentionRemoveBy). Older agents ignore them and apply the
	// rules of before.
	Origins []repo.Origin `json:"origins,omitempty"`
	// StartedLocally: this backup was started on the computer itself.
	StartedLocally bool `json:"started_locally,omitempty"`
	// RecentStats are the statistics of the job's last clean backups (newest
	// first, 0.62): the agent compares the new backup with them before it
	// applies Retention and skips retention when the backup looks like
	// ransomware or mass deletion (anomaly.Detect, B5).
	RecentStats []repo.SnapshotStats `json:"recent_stats,omitempty"`
	// ScopeGrew: the job was edited to back up more since its last backup
	// (0.65, #111); KnownGuests are the guests of a VM job's last clean
	// backup, so that the agent sees new VMs. Either way the comparison
	// does not count the new data and new files (anomaly.Options).
	ScopeGrew   bool     `json:"scope_grew,omitempty"`
	KnownGuests []string `json:"known_guests,omitempty"`
	// UsualBytes: the amount of new data an administrator accepted as usual
	// for this job (0.83, #204; anomaly.Options). Older agents do not know it:
	// the console raises the amounts in RecentStats for them.
	UsualBytes uint64 `json:"usual_bytes,omitempty"`
	// UsualFiles are the numbers of new and changed files accepted as usual
	// (0.89, #231; repo.FileCounts). An older agent removes no backups after
	// a run with as many, as before.
	UsualFiles []repo.FileCounts `json:"usual_files,omitempty"`
	// CopyRetention is the job's retention when the console withholds it
	// from a copy run (0.80): it only chooses what is copied, nothing is
	// removed. Older agents ignore it and copy every backup.
	CopyRetention *repo.RetentionPolicy `json:"copy_retention,omitempty"`
	// AutoPrune lets the agent free, after this backup, what an earlier
	// backup to the same repository left when it failed or was cut off,
	// and sweep old temporary files (0.72, idea from gtawelt #143). The
	// console sets it only when no agent using the repository has a clock
	// its locks cannot be judged by (S29) and retention is not paused; an
	// older console never sets it, so the agent then leaves it alone.
	AutoPrune bool `json:"auto_prune,omitempty"`
	// Part: a VMware backup split over several proxies (0.55) tags its
	// snapshot with Part; retention (and a copy) deals with that part only,
	// and every policy applies to each part on its own.
	Part string `json:"part,omitempty"`
	// OnlyPart: this start of a split backup has no other part, so "none of
	// the job's VMs is here" means that nothing was backed up (0.82).
	OnlyPart bool `json:"only_part,omitempty"`
	// RepoHasBackups: the console knows backups in the run's repository. An
	// agent that finds no repository there (a share that is not mounted, an
	// exchanged disk) says so instead of quietly starting a new one (0.82).
	RepoHasBackups bool       `json:"repo_has_backups,omitempty"`
	JobName        string     `json:"job_name,omitempty"`
	Repository     Repository `json:"repository"`

	// Backup
	Paths    []string `json:"paths,omitempty"`
	Excludes []string `json:"excludes,omitempty"`
	// NAS: the agent mounts this network share and backs up Paths inside
	// it (relative; none = the whole share). Restores to the original
	// location mount it again, writable.
	NAS *NASShare `json:"nas,omitempty"`
	// VSSMode: how a Windows files backup uses VSS (0.64, #90): "" reads
	// from a snapshot and falls back to live reading with a warning,
	// VSSRequired fails instead, VSSDisabled reads live without a warning.
	// Older agents ignore it, so the console sends it only to 0.64 or newer.
	VSSMode string `json:"vss_mode,omitempty"`
	// FileReaders: how many files a files backup reads at once (0.67, #88);
	// 0: the agent's default.
	FileReaders int `json:"file_readers,omitempty"`
	// M365: the agent reads these Microsoft 365 accounts through Microsoft
	// Graph instead of local files (Paths are the accounts; none = all).
	M365 *M365Source `json:"m365,omitempty"`
	// M365Restore: what a KindM365Restore run puts where.
	M365Restore *M365Restore `json:"m365_restore,omitempty"`

	// Restore
	SnapshotID    string   `json:"snapshot_id,omitempty"`
	RestoreTarget string   `json:"restore_target,omitempty"` // "" = original location
	Includes      []string `json:"includes,omitempty"`
	Verify        bool     `json:"verify,omitempty"`
	// RestoreNew: into a folder the agent makes for this restore (0.84).
	RestoreNew *RestoreNew `json:"restore_new,omitempty"`
	// RestoreOtherAgent: the restoring agent is not the one the backup was
	// made on (0.78 review S4): set-user-ID programs and device nodes do
	// not come back, also at the original location. Older agents ignore it.
	RestoreOtherAgent bool `json:"restore_other_agent,omitempty"`
	// FilesOnly: the console does not know what the backup holds (a copy whose
	// job is gone, 0.81): the agent fails the restore of one with disk images
	// instead of restoring nothing. Only agents that know it get such a run.
	FilesOnly bool `json:"files_only,omitempty"`

	// Repair (KindRepoRepair): also remove the backups that need the data
	// of the damaged packs, so that later checks pass again.
	RepairForget bool `json:"repair_forget,omitempty"`

	// Recover (KindRecover): the interrupted files backup whose data is
	// recovered, or whose offer is dismissed (RecoverDismiss: its recover
	// notes are removed, so that prune no longer keeps its data).
	RecoverRun     int64 `json:"recover_run,omitempty"`
	RecoverDismiss bool  `json:"recover_dismiss,omitempty"`

	// Image backup: disk number and partitions (empty = whole disk).
	ImageDisk       int   `json:"image_disk,omitempty"`
	ImagePartitions []int `json:"image_partitions,omitempty"`
	// ImageExclude: the disks All disks leaves out (agents 0.64 and newer;
	// the console sends none to older ones).
	ImageExclude []DiskKey `json:"image_exclude,omitempty"`
	// ImageDiskKey names the disk and partitions of a one-disk job by serial
	// number or partition table ID (#113, agents 0.66 and newer): the agent
	// backs up the disk it names, never just the disk with number ImageDisk.
	ImageDiskKey *JobDisk `json:"image_disk_key,omitempty"`

	// Image restore: disk to overwrite, and which disk image of the backup
	// to write (index into the snapshot's images; 0 for single-disk backups).
	TargetDisk  int  `json:"target_disk,omitempty"`
	ImageIndex  int  `json:"image_index,omitempty"`
	KeepOffline bool `json:"keep_offline,omitempty"`
	// TargetIdentity is the target disk as the user chose it (agents 0.66
	// and newer): nothing is written when disk TargetDisk is another disk now.
	TargetIdentity *DiskIdentity `json:"target_identity,omitempty"`
	// NewHardware prepares the restored Windows for different hardware;
	// DriverPath lists extra driver folders (separated by ;).
	NewHardware bool   `json:"new_hardware,omitempty"`
	DriverPath  string `json:"driver_path,omitempty"`

	// Image file restore: partition to read; Includes lists paths inside it
	// (`\Users\ana`) and RestoreTarget the folder ("" = original location).
	ImagePartition int `json:"image_partition,omitempty"`

	// Copy: Source is the repository to copy from; snapshots tagged
	// SourceTag are copied into Repository.
	Source    *Repository `json:"source,omitempty"`
	SourceTag string      `json:"source_tag,omitempty"`

	// Restore test: sample size.
	VerifyFiles    int    `json:"verify_files,omitempty"`
	VerifyMaxBytes uint64 `json:"verify_max_bytes,omitempty"`
	VerifyBlocks   int    `json:"verify_blocks,omitempty"`
	// VerifyBootSeconds > 0: also start each Proxmox VM of the backup,
	// isolated, and wait up to this long for its guest agent (boot test).
	VerifyBootSeconds int `json:"verify_boot_seconds,omitempty"`
	// VerifyBootChecks run inside each booted VM through its QEMU guest
	// agent (service, file, port, command; 0.61). VerifyBootAlso is a second
	// backup whose VMs are boot-tested too: the oldest one the job keeps.
	VerifyBootChecks []BootCheck `json:"verify_boot_checks,omitempty"`
	VerifyBootAlso   string      `json:"verify_boot_also,omitempty"`
	// SQL: SQL Server backup and restore runs.
	SQL *SQLRun `json:"sql,omitempty"`
	// Replica: replication and failover runs.
	Replica *ReplicaRun `json:"replica,omitempty"`
	// Limit caps the upload speed of backups and copies.
	Limit *SpeedLimit `json:"limit,omitempty"`
	// PreCommand and PostCommand run on the agent before and after a
	// backup, each for at most CommandSeconds.
	PreCommand     string `json:"pre_command,omitempty"`
	PostCommand    string `json:"post_command,omitempty"`
	CommandSeconds int    `json:"command_seconds,omitempty"`

	// VM backup: guest IDs ("*" = all guests on the node) and guests to skip.
	VMs       []string `json:"vms,omitempty"`
	VMExclude []string `json:"vm_exclude,omitempty"`
	// HVCluster names the Hyper-V failover cluster of a cluster job: the node
	// backs up the clustered VMs it owns now and leaves the others to the
	// nodes that own them.
	HVCluster string `json:"hv_cluster,omitempty"`
	// AppConsistent: Hyper-V only takes application-consistent checkpoints
	// of running VMs; a VM without one is skipped and the run fails.
	AppConsistent bool `json:"app_consistent,omitempty"`
	// VMExcludeDisks are Hyper-V or VMware (agents 0.73 and newer, #152)
	// disk files left out of a VM backup: name patterns (*-data.vhdx,
	// *_1.vmdk) or full paths ("[datastore1] sql/sql_1.vmdk"),
	// case-insensitive.
	VMExcludeDisks []string `json:"vm_exclude_disks,omitempty"`
	// VMCrashConsistentOK lists Hyper-V VMs (names or patterns) whose
	// crash-consistent checkpoint is expected: no warning for them (0.53.0).
	VMCrashConsistentOK []string `json:"vm_crash_consistent_ok,omitempty"`
	// VMTempStorage: Proxmox VE storage for the temporary data of running VMs
	// on storage without snapshots (agents 0.87 and newer, #221).
	VMTempStorage string `json:"vm_temp_storage,omitempty"`
	// VMwareNoQuiesce: VMware snapshots of running VMs without VMware Tools
	// quiescing (crash-consistent), set in the job (0.58.0).
	VMwareNoQuiesce bool `json:"vmware_no_quiesce,omitempty"`
	// VMware: the ESXi host a vm-backup or vm-restore runs against (the
	// agent acts as proxy). Nil for Proxmox and Hyper-V, where the agent
	// runs on the hypervisor itself.
	VMware *VMwareHost `json:"vmware,omitempty"`
	// Cleanup: BackupZit snapshots a clean-up run removes (found by the
	// console in the VMware inventory).
	Cleanup []leftover.Item `json:"cleanup,omitempty"`
	// VM restore.
	VMRestore *VMRestore `json:"vm_restore,omitempty"`

	// VM file restore: files inside a guest disk.
	VMFiles *VMFileRestore `json:"vm_files,omitempty"`

	// System restore.
	SystemRestore *SystemRestore `json:"system_restore,omitempty"`

	// Agent update: installer file (downloaded from PathDownloadPrefix), its
	// SHA-256 and the version it installs.
	UpdateFile    string `json:"update_file,omitempty"`
	UpdateSHA256  string `json:"update_sha256,omitempty"`
	UpdateVersion string `json:"update_version,omitempty"`
	// UpdateManifest and UpdateManifestSig are the signed list of the agent
	// installers of UpdateVersion (update.AgentManifestName, 0.56). Agents
	// check the installer against it with the release keys built into them;
	// UpdateSHA256 alone only says what the console has.
	UpdateManifest    string `json:"update_manifest,omitempty"`
	UpdateManifestSig string `json:"update_manifest_sig,omitempty"`
}

// VSS modes of a files backup (Run.VSSMode).
const (
	VSSRequired = "required"
	VSSDisabled = "disabled"
)

// Repository tells the agent where and how to store data.
type Repository struct {
	URL          string `json:"url"`
	SFTPPassword string `json:"sftp_password,omitempty"`
	SFTPKey      string `json:"sftp_key,omitempty"` // PEM
	SFTPHostKey  string `json:"sftp_host_key,omitempty"`
	S3AccessKey  string `json:"s3_access_key,omitempty"`
	S3SecretKey  string `json:"s3_secret_key,omitempty"`
	S3Region     string `json:"s3_region,omitempty"`
	// S3LockDays makes every written object immutable for that many days.
	S3LockDays          int    `json:"s3_lock_days,omitempty"`
	SMBPassword         string `json:"smb_password,omitempty"`
	SMBDomain           string `json:"smb_domain,omitempty"`
	AzureKey            string `json:"azure_key,omitempty"`
	AzureSAS            string `json:"azure_sas,omitempty"`
	HardenedKey         string `json:"hardened_key,omitempty"`
	HardenedFingerprint string `json:"hardened_fingerprint,omitempty"`
	// Uploads is the storage target's upload count for object stores (0 = 4).
	Uploads int `json:"uploads,omitempty"`
	// Password unlocks (or, for a new repository, encrypts) the repository.
	Password string `json:"password,omitempty"`
	// Compression of new data: "" (default), "off", "fast" or "max" (job option).
	Compression string `json:"compression,omitempty"`
	// VMBlockSizeKiB applies to new virtual disk images only (0 = 1024).
	VMBlockSizeKiB int `json:"vm_block_size_kib,omitempty"`
	// NeedsVMBlocks is server-side only: the job uses, or once used, a
	// block size other than 1 MiB, so only agents with
	// ConfigurableVMBlocks may run it.
	NeedsVMBlocks bool `json:"-"`
}

// Run statuses.
const (
	StatusQueued  = "queued"
	StatusRunning = "running"
	StatusSuccess = "success"
	StatusWarning = "warning" // finished, but some files had errors
	StatusFailed  = "failed"
	// StatusCancelled: a user cancelled the run in the console (set by the
	// console; agents report failed).
	StatusCancelled = "cancelled"
)

// AgentStoppedMessage is the result of a run cut short because the agent
// itself stopped (service stop, shutdown or reboot, e.g. Windows Update).
// The console recognises it by this text (agents since 0.53.0 send it), to
// repeat such a backup for a job that asks for it (#91).
const AgentStoppedMessage = "The agent was stopped during the run (service stop, shutdown or reboot); the next run starts as scheduled"

// NASMountDir is where Linux agents mount network shares, one folder per
// share: the paths in the backups of a share are below it.
const NASMountDir = "/mnt/backupzit-nas"

// NASShare is a network share backed up through an agent, without
// software on the NAS.
type NASShare struct {
	URL      string `json:"url"` // smb://host/share or nfs://host/export
	User     string `json:"user,omitempty"`
	Domain   string `json:"domain,omitempty"`
	Password string `json:"password,omitempty"`
}

// M365Source is a Microsoft 365 tenant read through an app registration.
type M365Source struct {
	Tenant   string `json:"tenant"`
	Client   string `json:"client"`
	Secret   string `json:"secret"`
	Mail     bool   `json:"mail,omitempty"`
	OneDrive bool   `json:"onedrive,omitempty"`
	// Calendar adds calendars and contacts; SharePoint the document
	// libraries of Sites (none: every site).
	Calendar   bool     `json:"calendar,omitempty"`
	SharePoint bool     `json:"sharepoint,omitempty"`
	Sites      []string `json:"sites,omitempty"`
	// ExcludeUsers and ExcludeSites are skipped when every account or site
	// is backed up.
	ExcludeUsers []string `json:"exclude_users,omitempty"`
	ExcludeSites []string `json:"exclude_sites,omitempty"`
	// ExcludeOneDrive are accounts whose OneDrive is left out while their
	// other data is backed up (#195; agents 0.80 and newer).
	ExcludeOneDrive []string `json:"exclude_onedrive,omitempty"`
	// Ignore are paths of single items the job skips because they fail on
	// every run (#182; agents 0.77 and newer).
	Ignore []string `json:"ignore,omitempty"`
	// Forget are accounts and sites that are no longer in Microsoft 365 and
	// that somebody removed from the backups (0.84).
	Forget []string `json:"forget,omitempty"`
	// ToldRights are the permissions of the app beyond reading that a run
	// warned about already; RightsKnown: the console (0.88) keeps them, else
	// every run would warn.
	ToldRights  []string `json:"told_rights,omitempty"`
	RightsKnown bool     `json:"rights_known,omitempty"`
}

// M365Details are the details of a Microsoft 365 backup run: the paths of
// the single items that could not be read (each error line starts with
// one) and how many items were skipped as ignored.
type M365Details struct {
	ItemErrors []string `json:"m365_item_errors,omitempty"`
	Ignored    int      `json:"m365_ignored,omitempty"`
	// Gone are the accounts and sites that are no longer in Microsoft 365 and
	// whose last state the backup carries on; Back those of M365Source.Forget
	// that are there again. GoneKnown: the agent looks for them (0.84).
	Gone      []M365Gone `json:"m365_gone,omitempty"`
	Back      []string   `json:"m365_back,omitempty"`
	GoneKnown bool       `json:"m365_gone_known,omitempty"`
	// App is the client ID of the app whose permissions the agent looked at
	// (0.88), ExtraRights those that do more than read ("<API>: <name>"),
	// UnaskedAPIs the APIs that gave no answer.
	App         string   `json:"m365_app,omitempty"`
	ExtraRights []string `json:"m365_extra_rights,omitempty"`
	UnaskedAPIs []string `json:"m365_unasked_apis,omitempty"`
}

// M365Gone is an account (address) or site (web address) that is no longer in
// Microsoft 365; Since is when a backup saw it last.
type M365Gone struct {
	Name  string    `json:"name"`
	Since time.Time `json:"since"`
}

// M365Restore are the options of a restore into Microsoft 365.
type M365Restore struct {
	Tenant string `json:"tenant"`
	// Client is the application ID of the restore app registration: public,
	// it has no secret.
	Client string `json:"client"`
	// Paths are the chosen folders and files of the backup, components
	// joined with "/".
	Paths []string `json:"paths"`
	// Destination is another account or SharePoint site ("": the original).
	Destination string `json:"destination,omitempty"`
	// Holders are the IDs of the accounts that have the addresses of the
	// chosen mail now ("": none has it), as the console found them with the
	// app of the backup (0.86). An address that is missing was not looked up.
	Holders map[string]string `json:"holders,omitempty"`
}

// M365RestoreDetails are the Details of a KindM365Restore run.
type M365RestoreDetails struct {
	// Account is who signed in for the restore, TenantID in which tenant.
	Account  string `json:"m365_account,omitempty"`
	TenantID string `json:"m365_tenant_id,omitempty"`
	// Places are the folders and calendars the restore made.
	Places []string `json:"m365_places,omitempty"`
	// Total is how many items were chosen.
	Total uint64 `json:"m365_total,omitempty"`
}

// RunResult is reported by the agent when a run finishes.
type RunResult struct {
	Status     string          `json:"status"`
	SnapshotID string          `json:"snapshot_id,omitempty"`
	Stats      json.RawMessage `json:"stats,omitempty"`
	Errors     []string        `json:"errors,omitempty"`
	Message    string          `json:"message,omitempty"`
	// Details carries kind specific data, e.g. the disk layout of an image.
	Details json.RawMessage `json:"details,omitempty"`
	// Forgotten lists snapshot IDs removed by the retention policy.
	Forgotten []string `json:"forgotten,omitempty"`
	// RepoURL is the actual repository location when the run was given a
	// pattern (rotating USB disks: the label of the disk used).
	RepoURL string `json:"repo_url,omitempty"`
	// Commands is the outcome and output of the commands the job runs
	// before and after the backup.
	Commands []CommandResult `json:"commands,omitempty"`
	// RepoBytes is the space the repository takes after a backup and its
	// retention; StorageTotal and StorageFree the capacity of the storage
	// holding it, when it can tell (disks, SFTP, SMB).
	RepoBytes    uint64 `json:"repo_bytes,omitempty"`
	StorageTotal uint64 `json:"storage_total,omitempty"`
	StorageFree  uint64 `json:"storage_free,omitempty"`
	// CheckedSnapshots: a data check (0.64, #99) reports the snapshots the
	// repository lists, each as the first CheckedSnapshotDigits hex digits
	// of its ID (short enough for repositories with tens of thousands of
	// backups), and sets SnapshotsListed, also when there are none. On
	// immutable storage the console compares them with the backups that
	// should be there. Older agents report nothing and are not compared.
	CheckedSnapshots []string `json:"checked_snapshots,omitempty"`
	SnapshotsListed  bool     `json:"snapshots_listed,omitempty"`
}

// MaxOrigins bounds Run.Origins (about 110 bytes each). Older backups count as
// not known.
const MaxOrigins = 10000

// MaxLogOrigins bounds the log backups of a database job among them, on top.
const MaxLogOrigins = 5000

// CheckedSnapshotDigits is how many hex digits of a snapshot ID a data
// check reports (RunResult.CheckedSnapshots).
const CheckedSnapshotDigits = 16

// Error is returned by the server with non-2xx responses.
type Error struct {
	Error string `json:"error"`
}

// VMRestore are the options of a vm-restore run.
type VMRestore struct {
	VMID int `json:"vmid"` // guest in the backup
	// NewVMID: 0 = original ID, -1 = next free ID.
	NewVMID   int    `json:"new_vmid"`
	Name      string `json:"name,omitempty"`
	Storage   string `json:"storage,omitempty"` // "" = original storage
	Overwrite bool   `json:"overwrite,omitempty"`
	// RemoveFirst (Proxmox, with Overwrite): delete the existing guest
	// before the disks are written, as agents before 0.59 always did; by
	// default it is deleted only after all disks are restored.
	RemoveFirst bool `json:"remove_first,omitempty"`
	Start       bool `json:"start,omitempty"`
	// HVCluster: restore on a node of a Hyper-V failover cluster; the VM is
	// stopped and started through the cluster and a new VM becomes a role.
	HVCluster bool `json:"hv_cluster,omitempty"`
	// Node is the ESXi host to restore to when the VMware connection is a
	// vCenter ("" = the original VM's host or the first connected one).
	Node string `json:"node,omitempty"`
	// Instant recovery finish/discard: the guest started from the backup
	// and the vm-instant run that started it.
	// KeepHostKeys (Proxmox, 0.62): keep the settings that act on the host
	// (hook script, raw arguments, passed-through devices, raw LXC keys)
	// also when the guest is restored on another node than it was backed up
	// on; by default they are left out there. Older agents always keep them.
	KeepHostKeys bool  `json:"keep_host_keys,omitempty"`
	InstantVMID  int   `json:"instant_vmid,omitempty"`
	InstantRun   int64 `json:"instant_run,omitempty"`
	// Target (0.74): restore to another hypervisor than the backup was
	// made on: "proxmox", "hyperv" or "vmware" ("" = the backup's own).
	// Storage is then the target's storage (Proxmox storage ID, Hyper-V
	// folder, VMware datastore), NewVMID the Proxmox VM ID (-1 = next free).
	Target string `json:"target,omitempty"`
	// Network is the bridge (Proxmox), virtual switch (Hyper-V) or port
	// group (VMware) for every network adapter ("" = the target's first).
	Network string `json:"network,omitempty"`
	// Controller is the disk bus: Proxmox "sata" (default) or "scsi"
	// (VirtIO SCSI), VMware "lsisas" (default) or "pvscsi"; Hyper-V picks
	// IDE or SCSI from the firmware.
	Controller string `json:"controller,omitempty"`
	// NICModel: Proxmox "e1000e" (default) or "virtio", VMware "e1000e"
	// (default) or "vmxnet3"; Hyper-V has one model.
	NICModel string `json:"nic_model,omitempty"`
	// KeepMACs keeps the source's MAC addresses (default: new ones).
	KeepMACs bool `json:"keep_macs,omitempty"`
	// OS (cross restore, 0.74) overrides the OS family read from the stored
	// configuration: vmspec.OSWindows, OSLinux or OSOther; empty = as read
	// (Hyper-V records none, so its VMs without Secure Boot are "other").
	OS string `json:"os,omitempty"`
}

// PathJobRunPrefix lets an agent start one of its own jobs ("Back up now"
// in the tray app): POST PathJobRunPrefix + "{id}/run".
const PathJobRunPrefix = "/api/agent/jobs/"

// AgentStatus summarises the agent's jobs for the tray app.
type AgentStatus struct {
	Jobs []JobStatus `json:"jobs"`
	// ConsoleURL is the web console's address, which the tray app opens. It
	// differs from the agent address when that port serves agents only
	// (#62). Consoles before 0.61 leave it out.
	ConsoleURL string `json:"console_url,omitempty"`
}

// JobStatus is one job in AgentStatus.
type JobStatus struct {
	ID           int64      `json:"id"`
	Name         string     `json:"name"`
	Kind         string     `json:"kind"`
	Enabled      bool       `json:"enabled"`
	Schedule     string     `json:"schedule"` // human readable
	NextRun      *time.Time `json:"next_run,omitempty"`
	LastStatus   string     `json:"last_status,omitempty"`
	LastFinished *time.Time `json:"last_finished,omitempty"`
	LastMessage  string     `json:"last_message,omitempty"`
	Running      bool       `json:"running,omitempty"`
}

// SystemRestore are the options of a system-restore run.
type SystemRestore struct {
	// Mode "disk": overwrite Device on the agent; "pve-vm": create a new
	// Proxmox VM on the agent's node and restore into it.
	Mode   string `json:"mode"`
	Device string `json:"device,omitempty"`
	// NewHardware adapts network settings and the initramfs.
	NewHardware bool `json:"new_hardware,omitempty"`
	// Proxmox VM.
	VMID    int    `json:"vmid,omitempty"` // 0 or -1 = next free ID
	Name    string `json:"name,omitempty"`
	Storage string `json:"storage,omitempty"`
	Memory  int    `json:"memory,omitempty"` // MiB
	Cores   int    `json:"cores,omitempty"`
	Bridge  string `json:"bridge,omitempty"`
	Start   bool   `json:"start,omitempty"`
}

// VMFileRestore selects files inside a VM disk of a Proxmox backup.
type VMFileRestore struct {
	VMID   int      `json:"vmid"`
	Disk   string   `json:"disk"`
	Volume string   `json:"volume"`
	Paths  []string `json:"paths"`
	Target string   `json:"target"` // folder on the agent
}

// VMwareHost is how a proxy agent reaches an ESXi host. The certificate
// and SSH host key are pinned.
type VMwareHost struct {
	Name       string `json:"name"`
	Address    string `json:"address"`
	User       string `json:"user"`
	Password   string `json:"password"`
	Thumbprint string `json:"thumbprint"`
	SSHHostKey string `json:"ssh_host_key,omitempty"`
	// Method: "" automatic, "ssh" or "api" (see vmware.Conn).
	Method string `json:"method,omitempty"`
	// HotAdd: read the disks of running VMs through the proxy agent's own VM
	// (agents before 0.54 ignore it and copy them on the datastore).
	HotAdd bool `json:"hot_add,omitempty"`
	// FingerprintsOnly: a probe that only reads the certificate and the SSH
	// host key the host presents, without signing in, for the user to
	// confirm before the password is sent (0.62, B3).
	FingerprintsOnly bool `json:"fingerprints_only,omitempty"`
}

// DiskKey names a disk an All disks image job leaves out: its serial
// number, model and size, or for a disk without a serial number its GPT
// disk ID or MBR signature (imaging.DiskKey, which it converts to).
type DiskKey struct {
	Model        string `json:"model,omitempty"`
	Serial       string `json:"serial,omitempty"`
	Size         uint64 `json:"size"`
	GPTDiskID    string `json:"gpt_disk_id,omitempty"`
	MBRSignature uint32 `json:"mbr_signature,omitempty"`
}

// SpeedLimit caps the upload speed, between FromHour and ToHour o'clock
// (local time of the agent; equal hours: all day).
type SpeedLimit struct {
	BytesPerSec int64 `json:"bytes_per_sec"`
	FromHour    int   `json:"from_hour,omitempty"`
	ToHour      int   `json:"to_hour,omitempty"`
}

// Active reports whether the limit applies at hour h (0-23).
func (l *SpeedLimit) Active(h int) bool {
	if l == nil || l.BytesPerSec <= 0 {
		return false
	}
	if l.FromHour == l.ToHour {
		return true
	}
	if l.FromHour < l.ToHour {
		return h >= l.FromHour && h < l.ToHour
	}
	return h >= l.FromHour || h < l.ToHour // over midnight
}

// ReplicaRun describes a replication (or failover) run.
type ReplicaRun struct {
	Storage string `json:"storage,omitempty"` // for new replicas
	// Guests are the replicas known so far (VMs without one get one).
	Guests []ReplicaState `json:"guests,omitempty"`
	// A start (0.88): Ask says that the console can ask whether a replica that
	// does not hold one whole backup is started all the same, Confirmed that
	// the user said so. Wait: the agent cannot tell that an update is running,
	// so the console hands the start out after it.
	Ask       bool `json:"ask,omitempty"`
	Confirmed bool `json:"confirmed,omitempty"`
	Wait      bool `json:"wait,omitempty"`
}

// ReplicaState is the replica of one guest and the backup it holds.
type ReplicaState struct {
	VMID        int    `json:"vmid"`
	ReplicaVMID int    `json:"replica_vmid"`
	SnapshotID  string `json:"snapshot,omitempty"`
}

// SQLRun describes a SQL Server backup or restore run.
type SQLRun struct {
	// Engine is "postgres", "mysql" or "" for Microsoft SQL Server.
	Engine string `json:"engine,omitempty"`
	// Instance: SQL Server instance name, PostgreSQL/MySQL port ("" = default).
	Instance  string   `json:"instance,omitempty"`
	Databases []string `json:"databases,omitempty"` // empty: all user databases
	System    bool     `json:"system,omitempty"`    // with all: also master, model, msdb
	// Logs: the job also backs up transaction logs, so full backups start
	// the log chain (not COPY_ONLY).
	Logs bool `json:"logs,omitempty"`
	// NoData: MySQL/MariaDB "database.table" patterns (* and ?) of tables
	// backed up without their rows, structure and triggers only (#145).
	NoData  []string    `json:"no_data,omitempty"`
	Restore *SQLRestore `json:"restore,omitempty"`
}

// SQLRestore restores one database from a full backup (the run's
// SnapshotID) and the log backups after it.
type SQLRestore struct {
	Database string    `json:"database"`
	Target   string    `json:"target,omitempty"` // "" = original name
	Replace  bool      `json:"replace,omitempty"`
	StopAt   time.Time `json:"stop_at,omitempty"` // zero: as far as LogSnapshots reach
	// LogSnapshots are the log backups after the full backup, oldest first.
	LogSnapshots []string `json:"log_snapshots,omitempty"`
}

// CommandResult is the outcome of a command run before ("pre") or after
// ("post") a backup.
type CommandResult struct {
	Stage  string `json:"stage"`
	Error  string `json:"error,omitempty"` // empty: the command succeeded
	Output string `json:"output,omitempty"`
}

// AgentLog is the log an agent sends for a KindAgentLog run.
type AgentLog struct {
	Text string `json:"text"`
}

// VMwareProbe is the result of a vmware-probe run: what the proxy saw of
// the host. The console pins Thumbprint and SSHHostKey the first time and
// stores the VM list.
type VMwareProbe struct {
	// Inventory is the VM list (JSON pve.Inventory).
	Inventory  json.RawMessage `json:"inventory"`
	Version    string          `json:"version"`
	VCenter    bool            `json:"vcenter,omitempty"`
	APIWrites  bool            `json:"api_writes,omitempty"`
	UsesSSH    bool            `json:"uses_ssh,omitempty"`
	SSHError   string          `json:"ssh_error,omitempty"`
	Thumbprint string          `json:"thumbprint"`
	SSHHostKey string          `json:"ssh_host_key,omitempty"`
}

// BootCheck is a check inside a boot-tested VM (pve.Check).
type BootCheck struct {
	VMID  int    `json:"vmid,omitempty"` // only this VM; 0: every VM of the backup
	Kind  string `json:"kind"`           // service | file | port | command
	Value string `json:"value"`
}

// JobDisk names the disk of a one-disk image job and its partitions
// (imaging.JobDisk, #113).
type JobDisk struct {
	Model        string         `json:"model,omitempty"`
	Serial       string         `json:"serial,omitempty"`
	Size         uint64         `json:"size"`
	GPTDiskID    string         `json:"gpt_disk_id,omitempty"`
	MBRSignature uint32         `json:"mbr_signature,omitempty"`
	Partitions   []JobPartition `json:"partitions,omitempty"`
}

// JobPartition names a partition of a JobDisk (imaging.JobPartition).
type JobPartition struct {
	GPTID  string `json:"gpt_id,omitempty"`
	Offset uint64 `json:"offset,omitempty"`
}

// DiskIdentity is a disk as the user chose it for a restore
// (imaging.DiskIdentity, which it converts to).
type DiskIdentity struct {
	Size         uint64 `json:"size"`
	SectorSize   uint32 `json:"sector_size"`
	Model        string `json:"model,omitempty"`
	Serial       string `json:"serial,omitempty"`
	Bus          string `json:"bus,omitempty"`
	Style        string `json:"style"`
	GPTDiskID    string `json:"gpt_disk_id,omitempty"`
	MBRSignature uint32 `json:"mbr_signature,omitempty"`
}
