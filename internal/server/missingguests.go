package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/max-zit/backupzit/internal/runinfo"
)

// VMs that drop out of a job (#107): a VM backup is compared with the job's
// previous good VM backup of the same part (the proxies of a split VMware
// backup back up different VMs). A guest the previous backup held that is
// neither in this backup nor named in its errors was renamed, moved to
// another host or excluded by mistake — or removed on purpose. The run
// becomes a warning and says so; the dashboard lists it until someone
// confirms. The next backup compares with this one, so the run warns only
// once; VMs nobody confirmed are carried into the newer backup while still
// missing, so the dashboard keeps them.

// missingGuestsNote starts the message part that lists them.
const missingGuestsNote = "VMs missing compared with the previous backup: "

type guestRef struct {
	key, name string
}

// guestRefs lists the guests of a VM backup's details by their key (as
// runinfo.GuestKeys) and name.
func guestRefs(details []byte) []guestRef {
	var d struct {
		Guests []runinfo.GuestSummary `json:"guests"`
	}
	if len(details) == 0 || json.Unmarshal(details, &d) != nil {
		return nil
	}
	var out []guestRef
	for _, g := range d.Guests {
		k := g.Name
		if g.VMID != 0 {
			k = strconv.Itoa(g.VMID)
		}
		out = append(out, guestRef{k, g.Name})
	}
	return out
}

// missingGuests are the guests of prev that cur lacks, without those the
// run reports errors for (their failure is reported already).
func missingGuests(prev, cur []byte, errs []string) []string {
	have := map[string]bool{}
	for _, g := range guestRefs(cur) {
		have[g.key] = true
	}
	var out []string
	for _, g := range guestRefs(prev) {
		if have[g.key] {
			continue
		}
		failed := false
		for _, e := range errs {
			if g.name != "" && strings.HasPrefix(e, g.name+":") {
				failed = true
				break
			}
		}
		if !failed {
			out = append(out, g.name)
		}
	}
	sort.Strings(out)
	return out
}

// noteMissingGuests checks a finished VM backup for guests that dropped out
// and records them.
func (s *Store) noteMissingGuests(ctx context.Context, runID int64) error {
	var jobID *int64
	var kind, part, status, message string
	var details []byte
	var errs []string
	err := s.db.QueryRow(ctx, `SELECT job_id, kind, part, status, COALESCE(message,''), details, errors FROM runs WHERE id=$1`, runID).
		Scan(&jobID, &kind, &part, &status, &message, &details, &errs)
	if err != nil {
		return err
	}
	if jobID == nil || kind != "vm-backup" || (status != "success" && status != "warning") || len(details) == 0 {
		return nil
	}
	var prev, prevMissing []byte
	var prevAck bool
	err = s.db.QueryRow(ctx, `SELECT details, missing_guests, missing_ack FROM runs WHERE job_id=$1 AND id<>$2 AND id<$2 AND kind='vm-backup' AND part=$3
		AND status IN ('success','warning') AND details IS NOT NULL ORDER BY finished_at DESC LIMIT 1`, *jobID, runID, part).Scan(&prev, &prevMissing, &prevAck)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	missing := missingGuests(prev, details, errs)
	listed := missing
	if !prevAck {
		// VMs the previous backup already missed and nobody confirmed stay
		// listed while they are still missing: comparing with that backup
		// alone would drop them from the dashboard after one more backup
		// (0.70 review L1).
		// Only newly missing VMs make the run a warning (one alert each).
		listed = carryMissing(missing, prevMissing, details, errs)
	}
	if len(listed) == 0 {
		return nil
	}
	b, _ := json.Marshal(listed)
	if len(missing) == 0 {
		_, err = s.db.Exec(ctx, `UPDATE runs SET missing_guests=$2 WHERE id=$1`, runID, b)
		return err
	}
	note := missingGuestsNote + strings.Join(missing, ", ") + " (renamed, moved or excluded?)"
	if message != "" {
		note = message + ". " + note
	}
	_, err = s.db.Exec(ctx, `UPDATE runs SET missing_guests=$2, status=CASE WHEN status='success' THEN 'warning' ELSE status END, message=$3 WHERE id=$1`,
		runID, b, note)
	return err
}

// missingGuestAttention lists, per job and part, the newest VM backup whose
// missing VMs nobody confirmed yet.
func (s *Server) missingGuestAttention(ctx context.Context, l *language) []Attention {
	rows, err := s.store.db.Query(ctx, `SELECT r.id, COALESCE(j.name, r.job_name, ''), r.missing_guests FROM (
			SELECT DISTINCT ON (job_id, part) id, job_id, job_name, missing_guests, missing_ack FROM runs
			WHERE kind='vm-backup' AND status IN ('success','warning') AND job_id IS NOT NULL
			ORDER BY job_id, part, finished_at DESC) r
		JOIN jobs j ON j.id=r.job_id
		WHERE r.missing_guests IS NOT NULL AND NOT r.missing_ack ORDER BY r.id`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []Attention
	for rows.Next() {
		var id int64
		var job string
		var raw []byte
		if rows.Scan(&id, &job, &raw) != nil {
			continue
		}
		var names []string
		_ = json.Unmarshal(raw, &names)
		out = append(out, Attention{Severity: "warning", Title: job,
			Detail: l.T("VMs missing compared with the previous backup: %s (renamed, moved or excluded?)", strings.Join(names, ", ")),
			Link:   fmt.Sprintf("/runs/%d", id), Action: fmt.Sprintf("/runs/%d/missing-ack", id),
			ActionLabel: "Removed on purpose", ActionTitle: "Confirm that these VMs left the job on purpose; the next backup compares with this one", ActionPerm: "jobs"})
	}
	return out
}

// handleMissingAck serves POST /runs/{id}/missing-ack: the missing VMs of
// that backup left on purpose.
func (s *Server) handleMissingAck(w http.ResponseWriter, r *http.Request, _ string) {
	id, err := pathID(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	tag, err := s.store.db.Exec(r.Context(), `UPDATE runs SET missing_ack=true WHERE id=$1 AND missing_guests IS NOT NULL`, id)
	if err != nil {
		s.serverError(w, err)
		return
	}
	if tag.RowsAffected() == 0 {
		http.NotFound(w, r)
		return
	}
	s.audit(r, "run.missing_ack", "run %d: missing VMs confirmed as removed on purpose", id)
	redirectMsg(w, r, "/", "Confirmed: the next backup compares with this one.")
}

// carryMissing adds the names of prevMissing (the previous backup's
// unconfirmed missing VMs, JSON) that the backup with details still lacks
// and does not report errors for.
func carryMissing(missing []string, prevMissing, details []byte, errs []string) []string {
	missing = append([]string(nil), missing...) // never the caller's array
	var names []string
	if len(prevMissing) == 0 || json.Unmarshal(prevMissing, &names) != nil {
		return missing
	}
	have := map[string]bool{}
	for _, g := range guestRefs(details) {
		have[g.name] = true
	}
	for _, m := range missing {
		have[m] = true // listed already
	}
	for _, n := range names {
		if n == "" || have[n] {
			continue
		}
		failed := false
		for _, e := range errs {
			if strings.HasPrefix(e, n+":") {
				failed = true
				break
			}
		}
		if !failed {
			missing = append(missing, n)
			have[n] = true
		}
	}
	sort.Strings(missing)
	return missing
}
