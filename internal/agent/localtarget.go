package agent

import (
	"strings"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/backend"
)

// localTargetNote is a note for a backup into a local folder that every
// user of the computer may change (S20, Windows: Everyone, Authenticated
// Users or Users may write there), so any of them could change or delete
// the backups. Folders BackupZit creates get access for SYSTEM and the
// Administrators only; a folder made before is left as it is and named
// here until its access is limited.
func localTargetNote(repoURL string) string {
	dir := strings.TrimPrefix(repoURL, "local:")
	if dir == "" || strings.Contains(dir, "://") {
		return ""
	}
	l, err := backend.OpenLocal(dir)
	if err != nil || !l.OpenToAllUsers() {
		return ""
	}
	return "Note: every user of this computer may change the storage folder " + l.Location() +
		" (Everyone, Authenticated Users or Users may write there); limiting its access to SYSTEM and Administrators protects the backups."
}

// noteLocalTarget adds localTargetNote to the message of a backup. It is
// a note, not a warning: the backup itself is good and keeps its status
// (a successful backup stays successful).
func noteLocalTarget(res *api.RunResult, repoURL string) {
	if n := localTargetNote(repoURL); n != "" {
		res.Message = strings.TrimSpace(res.Message + " " + n)
	}
}
