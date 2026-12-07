package fsutil

import "testing"

func TestIsAgentConfigPath(t *testing.T) {
	for _, c := range []struct {
		comps []string
		want  bool
	}{
		{[]string{"etc", "backupzit", "agent.json"}, true},
		{[]string{"etc", "backupzit", "agent.json.replaced-20261201-120000"}, true},
		{[]string{"etc", "backupzit", "agent.json.original"}, true},
		{[]string{"etc", "backupzit", "pending-enrollment.json"}, true},
		{[]string{"C", "ProgramData", "backupzit", "agent.json"}, true},
		{[]string{"C:", "ProgramData", "BackupZit", "AGENT.JSON"}, true},
		{[]string{"D", "programdata", "backupzit", "agent.json"}, true},
		{[]string{"Library", "Application Support", "BackupZit", "agent.json"}, true},
		{[]string{"System", "Volumes", "Data", "Library", "Application Support", "BackupZit", "agent.json"}, true},
		{[]string{"etc", "backupzit", "server.env"}, false},
		{[]string{"etc", "backupzit", "agent.log"}, false},
		{[]string{"etc", "backupzit", "agent.jsonx"}, false},
		{[]string{"etc", "backupzit"}, false},
		{[]string{"agent.json"}, false},
		{[]string{"home", "bob", "etc", "backupzit", "agent.json"}, false},
		{[]string{"C", "Users", "bob", "backupzit", "agent.json"}, false},
		{[]string{"etc", "backupzit-repo", "agent.json"}, false},
		{nil, false},
	} {
		if got := IsAgentConfigPath(c.comps); got != c.want {
			t.Errorf("%q: %v, want %v", c.comps, got, c.want)
		}
	}
}
