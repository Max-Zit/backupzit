package fsutil

import (
	"path"
	"strings"
)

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
// restore. File backups of agents 0.71 and newer leave it out; older ones
// and system backups (which keep it, so a whole system comes back
// enrolled) hold it. Case is ignored (Windows and macOS).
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

// IsAgentConfigVolumePath tells whether p, a path inside the file system of
// a disk image or a VM disk (`\ProgramData\backupzit\agent.json`,
// "/etc/backupzit/agent.json": without a drive or volume), is a
// configuration file of a BackupZit agent at its default location, or an
// NTFS stream of one ("agent.json:name"). Disk-image, system and VM backups
// keep the file, so that a whole machine comes back enrolled; it is only
// never handed out file by file (X2). Case is ignored.
func IsAgentConfigVolumePath(p string) bool {
	p = path.Clean("/" + strings.ReplaceAll(p, `\`, "/"))
	comps := strings.Split(strings.TrimPrefix(p, "/"), "/")
	last := comps[len(comps)-1]
	if i := strings.IndexByte(last, ':'); i > 0 {
		comps[len(comps)-1] = last[:i]
	}
	return IsAgentConfigPath(comps)
}
