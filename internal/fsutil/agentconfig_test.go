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

func TestIsAgentConfigVolumePath(t *testing.T) {
	for _, c := range []struct {
		p    string
		want bool
	}{
		{`\ProgramData\backupzit\agent.json`, true},
		{`\PROGRAMDATA\BackupZit\Agent.JSON`, true},
		{`\ProgramData\backupzit\agent.json:secret`, true},
		{`\ProgramData\backupzit\agent.json.replaced-20261201-120000`, true},
		{`\ProgramData\backupzit\pending-enrollment.json`, true},
		{`ProgramData/backupzit/agent.json`, true},
		{"/etc/backupzit/agent.json", true},
		{"/etc//backupzit/./agent.json", true},
		{"/tmp/../etc/backupzit/agent.json", true},
		{"/etc/backupzit/pending-enrollment.json", true},
		{"/Library/Application Support/BackupZit/agent.json", true},
		{"/System/Volumes/Data/Library/Application Support/BackupZit/agent.json", true},
		{"/etc/backupzit/server.env", false},
		{`\ProgramData\backupzit\agent.log`, false},
		{`\Users\bob\agent.json`, false},
		{"/home/bob/etc/backupzit/agent.json", false},
		{"/", false},
		{"", false},
	} {
		if got := IsAgentConfigVolumePath(c.p); got != c.want {
			t.Errorf("%q: %v, want %v", c.p, got, c.want)
		}
	}
}
