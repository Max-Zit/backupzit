package server

import (
	"strings"
	"testing"
	"time"
)

// 0.71 S27: names an agent reports lose their control characters, and a
// syslog line of the audit log stays one line whatever an entry holds.
func TestAgentNamesWithoutControlCharacters(t *testing.T) {
	for in, want := range map[string]string{
		"PC-17":                        "PC-17",
		"PC-17\r\n<37>1 forged entry":  "PC-17<37>1 forged entry",
		"web\x1b[31m01\x00":            "web[31m01",
		"host line par\u0085x":         "hostlineparx",
		"Ubuntu 24.04.1 LTS":           "Ubuntu 24.04.1 LTS",
		"Windows 11 Pro (build 26100)": "Windows 11 Pro (build 26100)",
		"čvor-01 节点":                   "čvor-01 节点",
	} {
		if got := clipName(in, 255); got != want {
			t.Errorf("clipName(%q) = %q, want %q", in, got, want)
		}
	}
	if h, os, arch, v := clipAgentNames(strings.Repeat("a", 300), "Linux\n", "amd64\t", "0.71.0\r"); len(h) != 255 || os != "Linux" || arch != "amd64" || v != "0.71.0" {
		t.Errorf("clipAgentNames: %d %q %q %q", len(h), os, arch, v)
	}
	line := syslogLine("console", AuditEntry{ID: 7, At: time.Now(), Username: "ad\rmin", Action: "agent.enroll",
		Remote: "10.0.0.1", Detail: "agent PC-17\r<37>1 2026-12-07T00:00:00Z evil backupzit - audit forged x\n"})
	if strings.ContainsAny(line, "\r\n ") || !strings.Contains(line, `user="ad min"`) || !strings.Contains(line, "PC-17 <37>1") {
		t.Errorf("syslog line %q", line)
	}
}
