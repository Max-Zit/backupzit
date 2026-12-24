package gws

import (
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

// Folder names below an account and at the top of a snapshot.
const (
	GmailDir        = "Gmail"
	DriveDir        = "Drive"
	CalendarDir     = "Calendar"
	ContactsDir     = "Contacts"
	SharedDrivesDir = "Shared drives"
	// Tag marks Google Workspace snapshots.
	Tag = "gws"
)

// Options of a backup.
type Options struct {
	// Admin is an account of the domain that may read its users and shared
	// drives (an administrator); the service account acts as it for the lists.
	Admin string
	// Users are addresses; none means every account of the domain that is
	// not suspended or archived.
	Users    []string
	Gmail    bool
	Drive    bool
	Calendar bool // calendars and contacts
	// SharedDrives backs up the shared drives with these IDs (none: all).
	SharedDrives   bool
	SharedDriveIDs []string
	// ExcludeUsers are skipped when every account is backed up; NoDrive are
	// accounts whose Drive is left out; ExcludeDriveIDs are shared drives
	// left out when all are backed up.
	ExcludeUsers    []string
	NoDrive         []string
	ExcludeDriveIDs []string
	// SpamTrash backs up the folders Spam and Trash of Gmail as well.
	SpamTrash bool
	// Ignore are paths of single items (Result.ItemErrors) to skip.
	Ignore []string
	// Parent is the previous backup of the same job (nil: full backup).
	Parent   *repo.Snapshot
	Hostname string
	Version  string
	Tags     []string
	// Accounts is how many accounts are read at once (default 6), Workers
	// how many downloads run at once per account (default 4).
	Accounts int
	Workers  int
	// MailBudget ends the download of new messages after this time (default
	// 12 hours; a run that is interrupted starts over): the snapshot is saved with what there is and the next run
	// goes on. Gmail gives about 100 messages a minute per account.
	MailBudget time.Duration
	Progress   func(s *repo.SnapshotStats)
}

// Result of a backup.
type Result struct {
	Snapshot *repo.Snapshot
	// Accounts and Drives (names of shared drives) were backed up; Skipped
	// are accounts without any of the chosen data.
	Accounts []string
	Drives   []string
	Skipped  []string
	// ItemErrors are the paths of single items that could not be read, as
	// their lines in the snapshot's errors start; at most MaxItemErrors.
	ItemErrors []string
	Ignored    int
	// NotExported counts Google files that have no downloadable form (forms,
	// sites, maps); they are not errors.
	NotExported int
	// MailLeft counts messages left for the next run (MailBudget).
	MailLeft int
}

// MaxItemErrors bounds Result.ItemErrors; paths longer than MaxItemPath
// bytes are not listed.
const (
	MaxItemErrors = 1000
	MaxItemPath   = 2048
)
