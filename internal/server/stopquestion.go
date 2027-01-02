package server

import "github.com/max-zit/backupzit/internal/api"

// stopQuestion asks before a run is stopped and says what stopping means for
// this kind of run: the one text about backups was wrong for a data check
// (#206).
func stopQuestion(l *language, kind string) string {
	switch kind {
	case api.KindBackup, api.KindImageBackup, api.KindSystemBackup, api.KindVMBackup, api.KindSQLBackup, api.KindSQLLog:
		return l.T("Stop this backup? A backup stopped halfway is not used for restores.")
	case api.KindCopy:
		return l.T("Stop this copy? A copy stopped halfway is not used for restores.")
	case api.KindRepoCheck:
		return l.T("Stop this data check? The backups stay as they are; what was not read yet stays unchecked.")
	case api.KindRepoRepair:
		return l.T("Stop this repair? Run it again later: until then the damaged data can still be in use.")
	case api.KindVerify:
		return l.T("Stop this restore test? The backups stay as they are.")
	case api.KindRestore, api.KindImageFileRestore, api.KindVMFileRestore, api.KindM365Restore:
		return l.T("Stop this restore? What was restored so far stays, the rest is missing.")
	case api.KindImageRestore, api.KindSystemRestore, api.KindVMRestore, api.KindSQLRestore:
		return l.T("Stop this restore? It is then incomplete and has to be started again; the backup stays as it is.")
	}
	return l.T("Stop this run?")
}
