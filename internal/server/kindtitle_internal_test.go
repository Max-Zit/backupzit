package server

import (
	"testing"

	"github.com/max-zit/backupzit/internal/api"
)

// Every run kind that Activity and the run page show has a title, the same
// one the notifications use: the run page of an agent uninstall had an
// empty heading.
func TestKindTitles(t *testing.T) {
	for _, k := range []string{api.KindBackup, api.KindRestore, api.KindImageBackup, api.KindImageRestore, api.KindImageFileRestore,
		api.KindCopy, api.KindVerify, api.KindVMBackup, api.KindVMRestore, api.KindSystemBackup, api.KindSystemRestore,
		api.KindVMFileRestore, api.KindVMInstant, api.KindVMInstantFinish, api.KindVMInstantDiscard, api.KindVMReplica,
		api.KindSQLBackup, api.KindSQLLog, api.KindSQLRestore, api.KindVMReplicaStart, api.KindAgentUpdate,
		api.KindAgentUninstall, api.KindAgentLog, api.KindRepoCheck, api.KindRepoRepair, api.KindRepoScan,
		api.KindLeftoverCleanup, api.KindTargetTest, api.RunTapeInventory, api.RunTapeLabel} {
		if got := kindTitleEN(k); got == "" || got != kindName(k) {
			t.Errorf("%s: title %q, notifications %q", k, got, kindName(k))
		}
	}
}
