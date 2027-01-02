package server

import (
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/api"
)

// Only backups and copies are asked about as such.
func TestStopQuestion(t *testing.T) {
	l := languageByCode("en")
	for kind, want := range map[string]string{
		api.KindBackup: "Stop this backup?", api.KindSQLLog: "Stop this backup?", api.KindCopy: "Stop this copy?", api.KindRepoCheck: "Stop this data check?",
		api.KindRepoRepair: "Stop this repair?", api.KindVerify: "Stop this restore test?", api.KindVMRestore: "Stop this restore?", api.KindTargetTest: "Stop this run?",
	} {
		q := stopQuestion(l, kind)
		if !strings.HasPrefix(q, want) {
			t.Errorf("%s: %q", kind, q)
		}
		if want != "Stop this backup?" && strings.Contains(q, "A backup stopped") {
			t.Errorf("%s speaks of a backup: %q", kind, q)
		}
	}
}
