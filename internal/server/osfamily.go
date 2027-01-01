package server

import (
	"context"
	"fmt"
)

// The operating system family of an agent is pinned at its first poll
// (0.71 X1): jobs for all Windows, Linux or macOS agents, disk images and
// Linux system backups go by it. An agent that reports another family
// later keeps the jobs of the first; the change is audited and the users
// are told, as a reinstalled computer enrolls anew but a compromised agent
// would claim another system to get another storage's access.

// familyName names an OS family for people.
func familyName(f string) string {
	switch f {
	case GroupWindows:
		return "Windows"
	case GroupLinux:
		return "Linux"
	case GroupMacOS:
		return "macOS"
	}
	return f
}

// OtherOS reports whether the agent reports a system of another family
// than the one it reported first.
func (a Agent) OtherOS() bool {
	now := osFamily(a.OS)
	return a.OSFamily != "" && now != "" && now != a.OSFamily
}

// noteOtherOS audits and mails a poll that reports a system of another
// family than the pinned one (once per change, one email a day).
func (s *Server) noteOtherOS(ctx context.Context, a Agent, ch agentChange, ip string) {
	if !ch.reportsOtherOS() {
		return
	}
	name := a.Name()
	first, now := familyName(ch.OSFamily), familyName(osFamily(ch.OS))
	s.log.Warn("an agent reports another operating system family", "agent", name, "first", first, "now", ch.OS)
	s.auditAgent(ctx, a.ID, "agent.os_family", fmt.Sprintf("agent %s (agent %d) reports %q (%s) now, but reported a %s system first; jobs for several agents keep going by %s", name, a.ID, ch.OS, now, first, first), ip)
	if ok, _ := s.agentNotices.take(a.ID, "mail os", 1, s.clock()); !ok {
		return // told within the last day; the dashboard shows it
	}
	go s.mailAdmins(context.WithoutCancel(ctx), func(l *language) (string, string) {
		return "[BackupZit] " + l.T("Agent %s reports another operating system", name),
			l.T("The agent %s reports %s now, but reported a %s system when it started. Jobs for several agents keep treating it as %s, so it gets no access to the storage of other systems' jobs.", name, ch.OS, first, first) + "\n\n" +
				l.T("If the computer was set up again with another system, remove the agent and enroll it anew. Otherwise check the computer: an agent does not change its system by itself.") + "\n"
	})
}

// osFamilyAttention lists the agents that report a system of another
// family than the one they reported first.
func osFamilyAttention(l *language, agents []Agent) []Attention {
	var out []Attention
	for _, a := range agents {
		if a.Recovery || !a.OtherOS() {
			continue
		}
		first := familyName(a.OSFamily)
		out = append(out, Attention{"warning", a.Name(),
			l.T("reports %s now, but reported a %s system first: jobs for several agents keep treating it as %s. If the computer was set up again, remove the agent and enroll it anew.", a.OS, first, first),
			fmt.Sprintf("/agents/%d", a.ID), "", "", "", "", ""})
	}
	return out
}
