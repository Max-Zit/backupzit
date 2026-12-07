package fsutil

import "strings"

// agentConfigDirs are the folders of the configuration of a BackupZit agent
// at its default location (agent.DefaultConfigPath), as components of a
// path in a backup in lower case: Linux, macOS (also as seen on its data
// volume) and Windows (after the drive).
var agentConfigDirs = [][]string{
	{"etc", "backupzit"},
	{"library", "application support", "backupzit"},
	{"system", "volumes", "data", "library", "application support", "backupzit"},
	{"programdata", "backupzit"},
}

// IsAgentConfigName tells whether name is a configuration file of a
// BackupZit agent in its folder: agent.json (the agent's secret and its
// console), the enrollments set aside next to it (agent.json.replaced-…,
// .original) and pending-enrollment.json (an enrollment token).
func IsAgentConfigName(name string) bool {
	n := strings.ToLower(name)
	return n == "agent.json" || strings.HasPrefix(n, "agent.json.") || n == "pending-enrollment.json"
}

// IsAgentConfigPath tells whether comps, a path in a file backup split into
// its components (on Windows first the drive: "C" or "C:"), is a
// configuration file of a BackupZit agent at its default location (X2): it
// holds the agent's secret, with which anyone could act as that agent and
// get its jobs' storage keys, so it is never handed out by a download or a
// restore. Agents leave it out of their backups since 0.71; older backups
// still hold it. Case is ignored (Windows and macOS).
func IsAgentConfigPath(comps []string) bool {
	if len(comps) < 2 || !IsAgentConfigName(comps[len(comps)-1]) {
		return false
	}
	dir := comps[:len(comps)-1]
	if d := dir[0]; (len(d) == 1 || len(d) == 2 && d[1] == ':') && len(dir) > 1 && strings.EqualFold(dir[1], "programdata") {
		dir = dir[1:]
	}
	for _, want := range agentConfigDirs {
		if len(dir) != len(want) {
			continue
		}
		same := true
		for i := range want {
			if !strings.EqualFold(dir[i], want[i]) {
				same = false
				break
			}
		}
		if same {
			return true
		}
	}
	return false
}
