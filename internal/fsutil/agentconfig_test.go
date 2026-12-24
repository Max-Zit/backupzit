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
		{[]string{"home", "bob", "agent.json"}, false},
		{[]string{"home", "bob", "backupzit", "agent.json"}, false},
		// At any depth: the same folder under another path (0.80 S7).
		{[]string{"home", "bob", "etc", "backupzit", "agent.json"}, true},
		{[]string{"proc", "1", "root", "etc", "backupzit", "agent.json"}, true},
		{[]string{"@", "etc", "backupzit", "agent.json"}, true},
		{[]string{".snapshots", "7", "snapshot", "etc", "backupzit", "agent.json"}, true},
		{[]string{"C", "Users", "All Users", "backupzit", "agent.json"}, true},
		{[]string{"C", "Users", "All Users", "Application Data", "backupzit", "agent.json"}, true},
		{[]string{"C", "Windows.old", "ProgramData", "backupzit", "agent.json"}, true},
		{[]string{"C", "Users", "bob", "backupzit", "agent.json"}, false},
		{[]string{"etc", "backupzit-repo", "agent.json"}, false},
		{nil, false},
		// 8.3 short names, as a job naming them recorded them before 0.72.
		{[]string{"C", "PROGRA~3", "backupzit", "agent.json"}, true},
		{[]string{"C:", "progra~1", "BACKUP~1", "AGENT~1.JSO"}, true},
		{[]string{"C", "ProgramData", "backupzit", "PENDIN~1.JSO"}, true},
		{[]string{"C", "ProgramData", "backupzit", "AGENTJ~1.REP"}, true},
		{[]string{"C", "PRA1B2~1", "backupzit", "agent.json"}, true}, // hashed form
		{[]string{"C", "PROGRA~3", "backupzit", "agent.txt"}, false},
		{[]string{"C", "PROGRA~3", "backupzit", "AGENT~1.TXT"}, false},
		{[]string{"C", "PROGRE~1", "backupzit", "agent.json"}, false},
		{[]string{"C", "PROGRA~", "backupzit", "agent.json"}, false},
		{[]string{"C", "PROGRA~X", "backupzit", "agent.json"}, false},
		{[]string{"C", "Users", "PROGRA~1", "backupzit", "agent.json"}, true},
		{[]string{"C", "PROGRA~3", "BACKUQ~1", "agent.json"}, false},
		// The file volumes of a container backup (0.75 review S2).
		{[]string{"lxc", "105", "rootfs", "etc", "backupzit", "agent.json"}, true},
		{[]string{"LXC", "105", "mp0", "etc", "BackupZit", "pending-enrollment.json"}, true},
		{[]string{"lxc", "105", "rootfs", "etc", "backupzit", "server.env"}, false},
		{[]string{"srv", "105", "rootfs", "etc", "backupzit", "agent.json"}, true},
		// The agent in user mode: ~/.config/backupzit (0.78 review S1).
		{[]string{"home", "u", ".config", "backupzit", "agent.json"}, true},
		{[]string{"home", "u", ".config", "backupzit", "pending-enrollment.json"}, true},
		{[]string{"home", "u", ".config", "backupzit", "agent.json.replaced-20261201-120000"}, true},
		{[]string{"root", ".Config", "BackupZit", "AGENT.JSON"}, true},
		{[]string{".config", "backupzit", "agent.json"}, true},
		{[]string{"lxc", "105", "rootfs", "home", "u", ".config", "backupzit", "agent.json"}, true},
		{[]string{"home", "u", ".config", "backupzit", "agent.log"}, false},
		{[]string{"home", "u", ".config", "other", "agent.json"}, false},
		{[]string{"home", "u", ".config", "backupzit", "sub", "agent.json"}, false},
		{[]string{"home", "u", "config", "backupzit", "agent.json"}, false},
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
		{`\PROGRA~3\BACKUP~1\AGENT~1.JSO:secret`, true},
		{`\Users\bob\agent.json`, false},
		{"/home/bob/etc/backupzit/agent.json", true},
		{"/@/etc/backupzit/agent.json", true},
		{`\Windows.old\ProgramData\backupzit\agent.json`, true},
		{"/srv/app/agent.json", false},
		{"/home/u/.config/backupzit/agent.json", true},
		{`\Users\u\.config\backupzit\agent.json`, true},
		{"/home/u/.config/other/agent.json", false},
		{"/", false},
		{"", false},
	} {
		if got := IsAgentConfigVolumePath(c.p); got != c.want {
			t.Errorf("%q: %v, want %v", c.p, got, c.want)
		}
	}
}
