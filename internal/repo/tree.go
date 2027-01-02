package repo

import (
	"sort"
	"time"
)

// Node types.
const (
	NodeFile    = "file"
	NodeDir     = "dir"
	NodeSymlink = "symlink"
	// NodeDev is a character or block device (Unix), NodeFifo a named pipe.
	NodeDev  = "dev"
	NodeFifo = "fifo"
)

// Node is one entry of a directory.
type Node struct {
	Name    string    `json:"name"`
	Type    string    `json:"type"`
	Mode    uint32    `json:"mode"` // fs.FileMode bits
	ModTime time.Time `json:"mtime"`
	Size    uint64    `json:"size,omitempty"`
	// Content lists the data blobs of a file in order.
	Content []ID `json:"content,omitempty"`
	// Subtree is the tree blob of a directory.
	Subtree *ID `json:"subtree,omitempty"`
	// LinkTarget is the target of a symlink.
	LinkTarget string `json:"link_target,omitempty"`
	// WinAttrs holds Windows file attribute flags (FILE_ATTRIBUTE_*).
	WinAttrs uint32 `json:"win_attrs,omitempty"`
	// Unix holds owner, extended attributes and link information on Unix
	// systems.
	Unix *UnixMeta `json:"unix,omitempty"`
	// CTime is the status change time (st_ctime) of a file on Linux and
	// macOS, in nanoseconds since 1970: it changes with every write, also
	// one that sets the modification time back (cp -p, rsync -t, a
	// VeraCrypt container). The next backup reads a file again when it
	// differs. Zero (absent from the JSON) on Windows, for other entries
	// and in snapshots made before 0.78. Restores do not use it.
	CTime int64 `json:"ctime,omitempty"`
}

// Tree is the content of a directory, sorted by name.
type Tree struct {
	Nodes []Node `json:"nodes"`
}

// Sort orders nodes by name.
func (t *Tree) Sort() {
	sort.Slice(t.Nodes, func(i, j int) bool { return t.Nodes[i].Name < t.Nodes[j].Name })
}

// Has tells whether the tree, sorted or not, has an entry of this name.
func (t *Tree) Has(name string) bool {
	for i := range t.Nodes {
		if t.Nodes[i].Name == name {
			return true
		}
	}
	return false
}

// Find returns the node with the given name, or nil.
func (t *Tree) Find(name string) *Node {
	i := sort.Search(len(t.Nodes), func(i int) bool { return t.Nodes[i].Name >= name })
	if i < len(t.Nodes) && t.Nodes[i].Name == name {
		return &t.Nodes[i]
	}
	return nil
}

// Snapshot records one backup run.
type Snapshot struct {
	ID       ID        `json:"-"`
	Time     time.Time `json:"time"`
	Hostname string    `json:"hostname"`
	Username string    `json:"username,omitempty"`
	// Paths are the source paths as given by the user (absolute).
	Paths []string `json:"paths"`
	Tags  []string `json:"tags,omitempty"`
	// Tree is the root tree. Source paths are stored under their full path,
	// with the volume as first component ("C" for C:\, "" root for Unix).
	Tree   ID            `json:"tree"`
	Parent *ID           `json:"parent,omitempty"`
	Stats  SnapshotStats `json:"stats"`
	// ProgramVersion is the agent version that created the snapshot.
	ProgramVersion string `json:"program_version"`
	// VSSVolumes lists volumes read from a Volume Shadow Copy snapshot.
	VSSVolumes []string `json:"vss_volumes,omitempty"`
	// Images is set for disk image backups (the file tree is then empty).
	Images []DiskImage `json:"images,omitempty"`
	// Guests is set for hypervisor backups of virtual machines and
	// containers; their disks are in Images.
	Guests []Guest `json:"guests,omitempty"`
	// System is set for Linux system backups: the disk layout needed to
	// recreate the machine; the files are in Tree.
	System *SystemLayout `json:"system,omitempty"`
	// SQL is set for SQL Server backups: which files hold which databases.
	SQL *SQLBackup `json:"sql,omitempty"`
	// RecoveredTrees are the folders of interrupted backups a recovered
	// snapshot holds (SaveRecovered, 0.73): not offered again.
	RecoveredTrees []ID `json:"recovered_trees,omitempty"`
	// M365Sites are the addresses of the SharePoint sites of a Microsoft 365
	// backup by their folder name below SharePoint (0.80): a restore into
	// the tenant needs them.
	M365Sites map[string]string `json:"m365_sites,omitempty"`
	// M365IDs are the IDs in Microsoft 365 of the accounts and sites by their
	// folder: a renamed one is recognized. M365Gone are those that are no
	// longer there, with the time a backup saw them last (0.84).
	M365IDs  map[string]string    `json:"m365_ids,omitempty"`
	M365Gone map[string]time.Time `json:"m365_gone,omitempty"`
}

// SnapshotStats summarises a backup run.
type SnapshotStats struct {
	Files        uint64        `json:"files"`
	Dirs         uint64        `json:"dirs"`
	Bytes        uint64        `json:"bytes"`         // total size of files in the snapshot
	FilesNew     uint64        `json:"files_new"`     // files not in parent
	FilesChanged uint64        `json:"files_changed"` // files read again
	FilesSkipped uint64        `json:"files_unchanged"`
	BytesRead    uint64        `json:"bytes_read"`
	BytesAdded   uint64        `json:"bytes_added"`  // new unique data, uncompressed
	BytesStored  uint64        `json:"bytes_stored"` // new unique data, as uploaded
	Duration     time.Duration `json:"duration_ns"`
	Errors       []string      `json:"errors,omitempty"`
	// Failed names the guests of a VM backup that could not be backed up in
	// this run: they have no restore point in it.
	Failed []string `json:"failed,omitempty"`
	// Missing names what the job should have backed up and did not find
	// (MissingGuest, MissingDisk).
	Missing []string `json:"missing,omitempty"`
	// CloudOnlyFiles and CloudOnlyBytes count the files whose content is
	// only in the cloud (iCloud Drive with Optimize Mac Storage, OneDrive
	// Files On-Demand) and was not in the previous backup: they were not
	// opened and are not in this snapshot. CloudOnly sums them up per
	// folder, at most MaxCloudOnlyFolders of them.
	CloudOnlyFiles uint64            `json:"cloud_only_files,omitempty"`
	CloudOnlyBytes uint64            `json:"cloud_only_bytes,omitempty"`
	CloudOnly      []CloudOnlyFolder `json:"cloud_only,omitempty"`
	// FilesChangedWhileRead counts the files whose size changed while they
	// were read (no snapshot of their volume): what was read is stored, and
	// may be inconsistent. A note, not an error.
	FilesChangedWhileRead uint64 `json:"files_changed_while_read,omitempty"`
	// FilesVanished counts the files that were deleted or renamed after
	// their folder was listed and before they were read. A note, not an
	// error: a renamed file is in the backup under its new name.
	FilesVanished uint64 `json:"files_vanished,omitempty"`
	// FilesMoved counts those of FilesNew whose whole content the backup before
	// this one held: moved, renamed or copied files (0.89). Empty files are not
	// among them. It is only counted when so many files are new or changed that
	// the check for suspicious backups looks at them.
	FilesMoved uint64 `json:"files_moved,omitempty"`
}

// FileCounts is what a backup did to the files of a job since the one before.
type FileCounts struct {
	New     uint64 `json:"new"` // without moved ones
	Changed uint64 `json:"changed"`
	Gone    uint64 `json:"gone"` // also those moved away
}

// MaxCloudOnlyFolders bounds SnapshotStats.CloudOnly; files of further
// folders are counted in the totals only.
const MaxCloudOnlyFolders = 50

// CloudOnlyUnlisted is the number of cloud-only files in folders beyond
// those CloudOnly lists.
func (s SnapshotStats) CloudOnlyUnlisted() uint64 {
	n := s.CloudOnlyFiles
	for _, f := range s.CloudOnly {
		n -= min(n, f.Files)
	}
	return n
}

// CloudOnlyFolder is one folder of SnapshotStats.CloudOnly.
type CloudOnlyFolder struct {
	Path  string `json:"path"`
	Files uint64 `json:"files"`
	Bytes uint64 `json:"bytes"`
}

// UnixMeta is the Unix specific metadata of a node.
type UnixMeta struct {
	UID   uint32 `json:"uid"`
	GID   uint32 `json:"gid"`
	User  string `json:"user,omitempty"`
	Group string `json:"group,omitempty"`
	// Rdev is the device number of NodeDev nodes.
	Rdev uint64 `json:"rdev,omitempty"`
	// Char is true for character devices (false: block device).
	Char bool `json:"char,omitempty"`
	// Xattrs are extended attributes (security.capability, security.selinux,
	// system.posix_acl_access, user.*, ...).
	Xattrs map[string][]byte `json:"xattrs,omitempty"`
	// LinkKey identifies files with several hard links within a snapshot
	// ("device:inode"); restore links the later ones to the first.
	LinkKey string `json:"link_key,omitempty"`
	// Flags are the BSD file flags of macOS (st_flags: UF_HIDDEN,
	// UF_NODUMP, UF_IMMUTABLE, SF_APPEND, ...) as read. The restore sets
	// only those a user or root may set again: never UF_COMPRESSED (the
	// stored data is the decompressed content) nor the flags the kernel
	// manages (SIP, iCloud, document tracking). Zero, and absent from
	// the JSON, on Linux.
	Flags uint32 `json:"flags,omitempty"`
	// Birthtime is the creation time of the entry (macOS); zero, and
	// absent from the JSON, where the system does not record one (Linux).
	Birthtime time.Time `json:"birthtime,omitzero"`
}
