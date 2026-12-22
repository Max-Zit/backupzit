package server

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// agentFullDiskAccess records the Full Disk Access a macOS agent reports with
// its polls (0.61, #62). The Agents page marks a Mac without it. When it goes
// from granted to denied (an update of the unsigned package makes macOS ask
// again, or someone switched it off), the administrators get one email and
// the audit log one entry; nothing repeats per poll or per run, and an
// agent whose state flaps causes at most one of each a day (S24). Only
// macOS agents have the permission: other agents' reports are ignored.
func (s *Server) agentFullDiskAccess(ctx context.Context, a Agent, state, ip string) {
	switch state {
	case "granted", "denied", "unknown":
	default:
		return
	}
	if cur, err := s.store.GetAgent(ctx, a.ID); err == nil {
		a = cur // the system as stored with this poll
	}
	if agentPlatform(a) != GroupMacOS {
		return
	}
	prev, changed, err := s.store.setFullDiskAccess(ctx, a.ID, state)
	if err != nil {
		s.log.Error("store the Full Disk Access of an agent", "agent", a.Hostname, "err", err)
		return
	}
	if !changed || prev != "granted" || state != "denied" {
		return
	}
	name := a.Name()
	s.log.Warn("a Mac agent lost Full Disk Access", "agent", name)
	if !s.store.fdaNoticeDue(ctx, a.ID) {
		return // told within the last day
	}
	if _, err := s.store.AppendAudit(ctx, "", "agent.full_disk_access", fmt.Sprintf("agent %s no longer has Full Disk Access", name), ip); err != nil {
		s.log.Error("audit log", "err", err)
	}
	go s.mailAdmins(context.WithoutCancel(ctx), func(l *language) (string, string) {
		return "[BackupZit] " + l.T("Full Disk Access missing on %s", name),
			l.T("The BackupZit agent on the Mac %s no longer has Full Disk Access. Until it has it again, backups skip the folders macOS protects (Mail, Messages, Safari, Desktop, Documents, other apps' data).", name) + "\n\n" +
				l.T("This usually happens once, with the update to version 0.79.1 or newer: from then on the package is signed with an Apple Developer ID, and later updates keep the access.") + " " +
				l.T("The user of the Mac turns BackupZit Agent on again in System Settings → Privacy & Security → Full Disk Access; the menu bar app shows the steps.") + "\n"
	})
}

// fdaNoticeDue marks that the administrators are told now that the agent
// lost Full Disk Access, unless they were within the last day (false).
func (s *Store) fdaNoticeDue(ctx context.Context, id int64) bool {
	var got int64
	err := s.db.QueryRow(ctx, `UPDATE agents SET fda_notified_at=now()
		WHERE id=$1 AND (fda_notified_at IS NULL OR fda_notified_at < now() - interval '1 day') RETURNING id`, id).Scan(&got)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return true // better one email too many than a lost one
	}
	return err == nil
}
