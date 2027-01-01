package server

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/api"
)

// Stalled runs (#75 for copies, #190 for backups). A copy run that moves
// no data for copyStallAfter, or a backup that makes no progress for
// backupStallAfter, while its agent still polls gets a warning on the run
// page and one notice (email and chat, with the failure notifications).
// The run is not failed: slow storage may pause and recover, and a run
// whose agent stops answering is failed by FailStaleRuns anyway.

const settingCopyStalls = "copy_stalls"

// copyStall is a stalled copy run waiting for its notice.
type copyStall struct {
	Since    time.Time `json:"since"`
	Notified bool      `json:"notified,omitempty"`
	// MailPending: the chat notice went out but the email failed; it is
	// tried again on the next pass (0.78 F1).
	MailPending bool `json:"mail_pending,omitempty"`
}

// stallCandidate is a run whose numbers have not moved for a while.
type stallCandidate struct {
	movedAt time.Time
	stage   string
	kind    string // "" until noteCopyStalls looked it up
}

// stallCandidates returns the runs that have made no progress for at least
// copyStallAfter (the shortest threshold) and were not noted before.
func (p *liveProgress) stallCandidates(now time.Time) map[int64]stallCandidate {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out map[int64]stallCandidate
	for id, e := range p.m {
		if e.stallNoted || now.Sub(e.movedAt) < copyStallAfter {
			continue
		}
		if out == nil {
			out = map[int64]stallCandidate{}
		}
		out[id] = stallCandidate{movedAt: e.movedAt, stage: e.Stage, kind: e.kind}
	}
	return out
}

// noteKind keeps the run's kind, so it is looked up only once.
func (p *liveProgress) noteKind(id int64, kind string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.m[id]; ok {
		e.kind = kind
		p.m[id] = e
	}
}

// noteStall marks the run as reported, so it is noted only once.
func (p *liveProgress) noteStall(id int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.m[id]; ok {
		e.stallNoted = true
		p.m[id] = e
	}
}

// noteCopyStalls records the stalled runs for their notice.
func (s *Server) noteCopyStalls(ctx context.Context) {
	cands := s.live.stallCandidates(s.clock())
	if len(cands) == 0 {
		return
	}
	now := s.clock()
	add := map[string]copyStall{}
	for id, c := range cands {
		if c.kind == "" {
			run, err := s.store.GetRun(ctx, id)
			if err != nil {
				continue
			}
			c.kind = run.Kind
			s.live.noteKind(id, run.Kind)
		}
		after, watched := stallAfter(c.kind, c.stage)
		if !watched || now.Sub(c.movedAt) < after {
			continue
		}
		run, err := s.store.GetRun(ctx, id)
		if err != nil || run.Status != "running" {
			continue
		}
		s.live.noteStall(id)
		s.log.Warn("run makes no progress, the agent still answers", "run", id, "kind", run.Kind, "since", c.movedAt)
		add[strconv.FormatInt(id, 10)] = copyStall{Since: c.movedAt}
	}
	if len(add) == 0 {
		return
	}
	// Added to what is stored, in one transaction (polls of several agents
	// and the notifier write it at the same time).
	if err := updateSettingMap(ctx, s.store, settingCopyStalls, func(m map[string]copyStall) bool {
		for k, x := range add {
			m[k] = x
		}
		return true
	}); err != nil {
		s.log.Error("save stalled copies", "err", err)
	}
}

// copyStallAlerts sends the notices of stalled copy runs and forgets the
// runs that ended.
func (n *Notifier) copyStallAlerts(ctx context.Context, l *language, e EmailSettings, chat ChatSettings) {
	m := map[string]copyStall{}
	if err := n.store.GetSetting(ctx, settingCopyStalls, &m); err != nil || len(m) == 0 {
		return
	}
	var drop, notified, mailPending []string
	mailBroken := false // the mail server failed in this pass: no further tries
	for key, x := range m {
		id, err := strconv.ParseInt(key, 10, 64)
		if err != nil {
			drop = append(drop, key)
			continue
		}
		run, err := n.store.GetRun(ctx, id)
		if err != nil && !errors.Is(err, ErrNotFound) {
			continue // the database did not answer: again on the next pass
		}
		if err != nil || run.Status != "running" {
			drop = append(drop, key) // ended (or gone): nothing to report any more
			continue
		}
		if x.Notified && !x.MailPending {
			continue
		}
		name := ""
		if run.JobName != nil {
			name = *run.JobName
		}
		since := x.Since.Local().Format("2006-01-02 15:04")
		subject := "[BackupZit] " + l.T("Copy moves no data: %s", name)
		text := l.T("The copy run %d of %s has moved no data since %s, although its agent still answers. It keeps running; check the source and destination storage and the agent log.", run.ID, name, since)
		event := "copy.stalled"
		if run.Kind != api.KindCopy {
			subject = "[BackupZit] " + l.T("Backup makes no progress: %s", name)
			text = l.T("The backup run %d of %s has made no progress since %s, although its agent still answers. It keeps running; check the source, the storage and the agent log, and stop the run if it does not go on.", run.ID, name, since)
			event = "run.stalled"
		}
		if run.Kind == api.KindRepoCheck {
			subject = "[BackupZit] " + l.T("Data check makes no progress: %s", name)
			text = l.T("The data check run %d of %s has made no progress since %s, although its agent still answers. It keeps running, and meanwhile other checks of this storage may have to wait; check the storage and the agent log, and stop the run if it does not go on.", run.ID, name, since)
		}
		var b strings.Builder
		b.WriteString(text + "\n")
		if u := n.publicURL(); u != "" {
			fmt.Fprintf(&b, "\n%s %s/runs/%d\n", l.T("Details:"), u, run.ID)
		}
		// Email and chat go apart: a failing mail server does not hold back
		// the chat notice, and is tried once per pass (0.78 F1).
		pending := false
		if e.Enabled && e.OnFailure && e.Host != "" && len(e.To) > 0 {
			if mailBroken {
				pending = true
			} else if err := n.send(ctx, e, subject, b.String()); err != nil {
				n.log.Warn("send stalled copy notification", "run", run.ID, "err", err)
				mailBroken, pending = true, true
			}
		}
		for _, c := range chat.Channels {
			if !c.OnFailure || x.Notified {
				continue
			}
			if err := n.sendChatText(ctx, l, c, strings.TrimPrefix(subject, "[BackupZit] "), text, fmt.Sprintf("/runs/%d", run.ID), map[string]any{
				"event": event, "run_id": run.ID, "job": name, "since": x.Since}); err != nil {
				n.log.Warn("send stalled copy chat notification", "run", run.ID, "channel", c.Name, "err", err)
			}
		}
		if pending {
			mailPending = append(mailPending, key)
		} else {
			notified = append(notified, key)
		}
	}
	// Only what this pass did is written: stalls noted meanwhile stay.
	if err := settleNotices(ctx, n.store, settingCopyStalls, m, drop, notified,
		func(x copyStall) time.Time { return x.Since }, func(x copyStall) copyStall { x.Notified, x.MailPending = true, false; return x }); err != nil {
		n.log.Error("save stalled copies", "err", err)
	}
	if err := settleNotices(ctx, n.store, settingCopyStalls, m, nil, mailPending,
		func(x copyStall) time.Time { return x.Since }, func(x copyStall) copyStall { x.Notified, x.MailPending = true, true; return x }); err != nil {
		n.log.Error("save stalled copies", "err", err)
	}
}
