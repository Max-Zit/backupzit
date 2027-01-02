package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

// What a suspicious backup of a job does (#231). Less than the default is set on
// a page of its own only: not in the form of the job, in a template, in a job
// for several agents or over the REST API, so that none of them switches the
// check off in passing. A new job always starts with the default.
const (
	anomalyHold = ""     // flag it, tell people, pause retention
	anomalyWarn = "warn" // flag it and tell people; retention goes on
	anomalyOff  = "off"  // not checked
)

var anomalyModes = []string{anomalyHold, anomalyWarn, anomalyOff}

// anomalyModeTitle is the mode as English text, translated by the caller.
func anomalyModeTitle(mode string) string {
	switch mode {
	case anomalyHold:
		return "On: warn and pause retention"
	case anomalyWarn:
		return "Only warn: retention goes on"
	}
	return "Off: backups are not checked"
}

// anomalyChecked tells whether backups of a job of this kind are checked at all
// (anomaly.Checked for the runs it makes).
func anomalyChecked(kind string) bool { return kind != JobSQL && kind != JobCopy }

// anomalyModeChange is a requested change, also as the payload of an approval.
type anomalyModeChange struct {
	Before string `json:"before"`
	Mode   string `json:"mode"`
}

// weaker tells whether the change checks less than before.
func (c anomalyModeChange) weaker() bool {
	return slices.Index(anomalyModes, c.Mode) > slices.Index(anomalyModes, c.Before)
}

var (
	errAnomalyModeChanged = errors.New("the check for suspicious backups of this job was changed meanwhile; look at it again")
	errNeedSecondFactor   = errors.New("This needs two-factor sign-in: turn it on under My account first.")
)

// setAnomalyMode changes the mode if it is still the one before.
func (s *Store) setAnomalyMode(ctx context.Context, id int64, c anomalyModeChange) error {
	if !slices.Contains(anomalyModes, c.Mode) {
		return fmt.Errorf("unknown mode %q", c.Mode)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockJobRow(ctx, tx, id); err != nil { // as flagAnomaly and the release
		return err
	}
	ct, err := tx.Exec(ctx, `UPDATE jobs SET anomaly_mode=$3 WHERE id=$1 AND anomaly_mode=$2`, id, c.Before, c.Mode)
	if err != nil {
		return err
	}
	if ct.RowsAffected() == 0 {
		return errAnomalyModeChanged
	}
	if c.Before == "warn" && c.Mode == "" {
		// A backup flagged while the job only warned counted as reviewed at
		// once. Whoever switches the check on after such a warning expects the
		// older backups to stay: the newest one waits for a review again.
		if _, err := tx.Exec(ctx, `WITH r AS (UPDATE runs SET anomaly_ack=false WHERE id=(SELECT id FROM runs WHERE job_id=$1 AND anomaly<>''
			AND NOT expired AND finished_at > now() - interval '30 days' ORDER BY finished_at DESC LIMIT 1) RETURNING job_id)
			UPDATE jobs SET retention_hold=true WHERE id IN (SELECT job_id FROM r)`, id); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// confirmSecondFactor is confirmAdmin for what a password alone must not do:
// the code of the second factor, or a new sign-in at the identity provider.
func (s *Server) confirmSecondFactor(r *http.Request) error {
	if !hasSecondFactor(currentUser(r)) {
		return errNeedSecondFactor
	}
	return s.confirmAdmin(r)
}

func hasSecondFactor(u *User) bool { return u != nil && (u.TwoFactor || u.Source == "sso") }

// handleAnomalyModePage serves GET /jobs/{id}/suspicious.
func (s *Server) handleAnomalyModePage(w http.ResponseWriter, r *http.Request, user string) {
	id, _ := pathID(r)
	j, err := s.store.GetJob(r.Context(), id)
	if err != nil || !anomalyChecked(j.Kind) {
		http.NotFound(w, r)
		return
	}
	type choice struct{ Value, Title string }
	var choices []choice
	for _, m := range anomalyModes {
		choices = append(choices, choice{m, anomalyModeTitle(m)})
	}
	s.render(w, r, "job_suspicious", pageData{Title: "Check for suspicious backups", Nav: "jobs", User: user, Data: map[string]any{
		"Job": j, "Choices": choices, "HasFactor": hasSecondFactor(currentUser(r))}})
}

// handleAnomalyMode serves POST /jobs/{id}/suspicious.
func (s *Server) handleAnomalyMode(w http.ResponseWriter, r *http.Request, user string) {
	id, _ := pathID(r)
	ctx := r.Context()
	j, err := s.store.GetJob(ctx, id)
	if err != nil || !anomalyChecked(j.Kind) {
		http.NotFound(w, r)
		return
	}
	job, back := fmt.Sprintf("/jobs/%d", id), fmt.Sprintf("/jobs/%d/suspicious", id)
	c := anomalyModeChange{Before: r.FormValue("before"), Mode: r.FormValue("mode")}
	switch {
	case !slices.Contains(anomalyModes, c.Mode):
		redirectErr(w, r, back, errors.New("Choose one of the three."))
		return
	case c.Before != j.AnomalyMode: // the page is old: what it reduces is not what was shown
		redirectErr(w, r, back, errAnomalyModeChanged)
		return
	case c.Mode == c.Before:
		redirectMsg(w, r, job, "Saved.")
		return
	}
	if c.weaker() {
		// Ransomware is then not noticed, or removes the good backups with the
		// retention: more than a password, also when somebody else approves it.
		if err := s.confirmSecondFactor(r); err != nil {
			redirectErr(w, r, back, err)
			return
		}
		if s.needsApproval(w, r, job, "job.anomaly_mode", id, j.Name, c) {
			return
		}
	}
	if err := s.store.setAnomalyMode(ctx, id, c); errors.Is(err, errAnomalyModeChanged) {
		redirectErr(w, r, back, err)
		return
	} else if err != nil {
		s.serverError(w, err)
		return
	}
	s.audit(r, "job.anomaly_mode", "job %d (%s): %s → %s", id, j.Name, anomalyModeTitle(c.Before), anomalyModeTitle(c.Mode))
	if c.weaker() {
		// Also when the browser has gone meanwhile.
		mctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		s.mailAnomalyMode(mctx, j, c, user, "")
	}
	if now, err := s.store.GetJob(ctx, id); err == nil && now.RetentionHold && !j.RetentionHold {
		redirectMsg(w, r, job, "Saved. A suspicious backup of the last 30 days waits for your review, so retention is paused.")
		return
	}
	redirectMsg(w, r, job, "Saved.")
}

// executeAnomalyMode carries out an approved change.
func (s *Server) executeAnomalyMode(ctx context.Context, a Approval) error {
	var c anomalyModeChange
	if err := json.Unmarshal(a.Payload, &c); err != nil {
		return err
	}
	j, err := s.store.GetJob(ctx, a.ObjectID)
	if err != nil {
		return err
	}
	if err := s.store.setAnomalyMode(ctx, a.ObjectID, c); err != nil {
		return err
	}
	by := ""
	if a.DecidedBy != nil {
		by = *a.DecidedBy
	}
	mctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	s.mailAnomalyMode(mctx, j, c, a.RequestedBy, by)
	return nil
}

// mailAnomalyMode tells every administrator that a job is checked less: whoever
// took over one account cannot do it quietly.
func (s *Server) mailAnomalyMode(ctx context.Context, j Job, c anomalyModeChange, by, approved string) {
	var e EmailSettings
	if err := s.store.GetSetting(ctx, settingEmail, &e); err != nil || !e.Enabled || e.Host == "" {
		return
	}
	admins, err := s.store.enabledAdmins(ctx)
	if err != nil {
		s.log.Error("list the administrators", "err", err)
	}
	to := slices.Clone(e.To)
	for _, a := range admins {
		if a = strings.TrimSpace(a); a != "" && !slices.ContainsFunc(to, func(x string) bool { return strings.EqualFold(x, a) }) {
			to = append(to, a)
		}
	}
	if len(to) == 0 {
		return
	}
	e.To = to
	l := notifyLanguage(e)
	body := l.T("%s changed the check for suspicious backups of the job %s (%s):", by, j.Name, j.Hostname) + "\n\n" +
		l.T(anomalyModeTitle(c.Before)) + " → " + l.T(anomalyModeTitle(c.Mode)) + "\n\n"
	if approved != "" {
		body += l.T("Approved by %s.", approved) + "\n\n"
	}
	body += l.T("If this was not agreed, switch it on again on the page of the job and check the accounts of the administrators:") + "\n" +
		fmt.Sprintf("%s/jobs/%d", s.ConsoleURL(), j.ID)
	subject := "BackupZit: " + l.T("suspicious backups are checked less: %s", j.Name)
	if err := sendMail(ctx, e, subject, body); err != nil {
		s.log.Error("email", "subject", subject, "err", err)
	}
}

// anomalyNote is what a notification says about a suspicious backup. One that
// counts as reviewed already is of a job that only warns.
func anomalyNote(l *language, r Run) string {
	if r.AnomalyAck {
		return l.T("%s — retention of the job goes on.", r.Anomaly)
	}
	return l.T("%s — retention of the job is paused.", r.Anomaly)
}
