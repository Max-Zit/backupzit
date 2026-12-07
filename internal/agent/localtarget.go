package agent

import (
	"strings"

	"github.com/max-zit/backupzit/internal/backend"
)

// localTargetWarning is a warning for a backup into a local folder that
// every user of the computer may change (S20, Windows: Everyone,
// Authenticated Users or Users may write there), so any of them could
// change or delete the backups. Folders BackupZit creates get access for
// SYSTEM and the Administrators only; a folder made before is left as it
// is and named here until its access is limited.
func localTargetWarning(repoURL string) string {
	dir := strings.TrimPrefix(repoURL, "local:")
	if dir == "" || strings.Contains(dir, "://") {
		return ""
	}
	l, err := backend.OpenLocal(dir)
	if err != nil || !l.OpenToAllUsers() {
		return ""
	}
	return "Every user of this computer may change the storage folder " + l.Location() +
		" (Everyone, Authenticated Users or Users may write there): limit its access to SYSTEM and Administrators."
}
