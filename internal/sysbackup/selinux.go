package sysbackup

import "strings"

// selinuxActive reports whether the contents of an SELinux config file
// (etc/selinux/config) turn SELinux on (enforcing or permissive).
func selinuxActive(config []byte) bool {
	for line := range strings.Lines(string(config)) {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok && strings.TrimSpace(k) == "SELINUX" {
			v = strings.ToLower(strings.Trim(strings.TrimSpace(v), `"'`))
			return v == "enforcing" || v == "permissive"
		}
	}
	return false
}
