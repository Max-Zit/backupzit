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

// isAgentConfigNameOrAlias is IsAgentConfigName, also for the 8.3 short
// names Windows gives these files (AGENT~1.JSO, PENDIN~1.JSO, AGENTJ~1.REP
// for agent.json.replaced-…): a job made before agents resolved long names
// (0.72) may hold them when it named the file that way.
func isAgentConfigNameOrAlias(name string) bool {
	if IsAgentConfigName(name) || isShortAlias(name, "agent.json") || isShortAlias(name, "pending-enrollment.json") {
		return true
	}
	// agent.json.<anything>: AGENTJ~1 and the start of the last part.
	base, ext, _ := strings.Cut(strings.ToLower(name), ".")
	return ext != "" && strings.HasPrefix(base, "agentj") && isShortAlias(base, "agentjson")
}

// sameName tells whether comp, a component of a path in a backup, is the
// folder or file name long, ignoring case, or an 8.3 short name of it
// (PROGRA~3 for ProgramData, BACKUP~1 for backupzit). Folders that a job
// named by short names are recorded so by agents older than 0.72.
func sameName(comp, long string) bool {
	return strings.EqualFold(comp, long) || isShortAlias(comp, long)
}

// isShortAlias tells whether comp has the form of an 8.3 short name
// Windows generates for long: up to six characters of the name (without
// spaces and dots) or two of them and four hex digits, "~" and a number,
// and up to three characters of the extension. Case is ignored.
func isShortAlias(comp, long string) bool {
	comp, long = strings.ToLower(comp), strings.ToLower(long)
	base, ext, _ := strings.Cut(comp, ".")
	if len(base) > 8 || len(ext) > 3 || strings.Contains(ext, ".") {
		return false
	}
	i := strings.LastIndexByte(base, '~')
	if i < 1 || i > 6 || i == len(base)-1 || strings.Trim(base[i+1:], "0123456789") != "" {
		return false
	}
	pre := base[:i]
	lbase, lext := long, ""
	if j := strings.LastIndexByte(long, '.'); j > 0 {
		lbase, lext = long[:j], long[j+1:]
	}
	lbase = strings.NewReplacer(" ", "", ".", "").Replace(lbase)
	lext = strings.ReplaceAll(lext, " ", "")
	if len(lext) > 3 {
		lext = lext[:3]
	}
	if ext != lext {
		return false
	}
	if strings.HasPrefix(lbase, pre) {
		return true
	}
	// Many similar names: two characters and a hash (PRA1B2~1).
	return len(pre) == 6 && strings.HasPrefix(lbase, pre[:2]) && strings.Trim(pre[2:], "0123456789abcdef") == ""
}

// IsAgentConfigPath tells whether comps, a path in a file backup split into
// its components (on Windows first the drive: "C" or "C:"), is a
// configuration file of a BackupZit agent at its default location (X2) or
// in user mode (…/.config/backupzit, 0.78 review S1): it
// holds the agent's secret, with which anyone could act as that agent and
// get its jobs' storage keys, so it is never handed out by a download or a
// restore. File backups of agents 0.71 and newer leave it out; older ones
// and system backups (which keep it, so a whole system comes back
// enrolled) hold it. Case is ignored (Windows and macOS). In a backup of
// containers the files of a volume are below lxc/<ID>/<volume>/: the
// configuration of an agent in a container is matched there too (0.75
// review S2).
func IsAgentConfigPath(comps []string) bool {
	if len(comps) > 3 && strings.EqualFold(comps[0], "lxc") && isAgentConfigPath(comps[3:]) {
		return true
	}
	return isAgentConfigPath(comps)
}

// isAgentConfigPath is IsAgentConfigPath without container volumes.
func isAgentConfigPath(comps []string) bool {
	if len(comps) < 2 || !isAgentConfigNameOrAlias(comps[len(comps)-1]) {
		return false
	}
	dir := comps[:len(comps)-1]
	if d := dir[0]; (len(d) == 1 || len(d) == 2 && d[1] == ':') && len(dir) > 1 && sameName(dir[1], "programdata") {
		dir = dir[1:]
	}
	// The agent in user mode (0.76, doc_agents): ~/.config/backupzit, below
	// any home folder (0.78 review S1).
	if n := len(dir); n >= 2 && sameName(dir[n-2], ".config") && sameName(dir[n-1], "backupzit") {
		return true
	}
	for _, want := range agentConfigDirs {
		if len(dir) != len(want) {
			continue
		}
		same := true
		for i := range want {
			if !sameName(dir[i], want[i]) {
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
// configuration file of a BackupZit agent at its default location or in
// user mode, or an NTFS stream of one ("agent.json:name"). Disk-image,
// system and VM backups keep the file, so that a whole machine comes back
// enrolled; it is only never handed out file by file (X2). Case is ignored.
func IsAgentConfigVolumePath(p string) bool {
	p = path.Clean("/" + strings.ReplaceAll(p, `\`, "/"))
	comps := strings.Split(strings.TrimPrefix(p, "/"), "/")
	last := comps[len(comps)-1]
	if i := strings.IndexByte(last, ':'); i > 0 {
		comps[len(comps)-1] = last[:i]
	}
	return IsAgentConfigPath(comps)
}
