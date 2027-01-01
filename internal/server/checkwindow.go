package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// When the scheduled checks of the stored data may start (#224): days of the
// week and hours, for storage that is busy with other work the rest of the
// time. Without a window a check starts as soon as it is due.

// validateCheckWindow checks the window's fields.
func (x RestoreTestSettings) validateCheckWindow() error {
	if x.CheckFrom < 0 || x.CheckFrom > 23 || x.CheckTo < 0 || x.CheckTo > 23 {
		return errors.New("the hours of the data check are between 0 and 23")
	}
	for _, d := range x.CheckDays {
		if d < 0 || d > 6 {
			return errors.New("choose days of the week for the data check")
		}
	}
	if x.CheckWindow && len(x.CheckDays) == 0 {
		return errors.New("choose at least one day of the week for the data check")
	}
	return nil
}

// checkOpen tells whether a scheduled check may start at t (the console's
// time). The day is the one the window begins on: Saturday 22:00 to 06:00
// goes on into Sunday morning. The same hour twice means the whole day.
func (x RestoreTestSettings) checkOpen(t time.Time) bool {
	return !x.CheckWindow || x.checkOpenAt(int(t.Weekday()), t.Hour())
}

func (x RestoreTestSettings) checkOpenAt(day, hour int) bool {
	on := func(d int) bool { return slices.Contains(x.CheckDays, d) }
	switch {
	case x.CheckFrom == x.CheckTo:
		return on(day)
	case x.CheckFrom < x.CheckTo:
		return on(day) && hour >= x.CheckFrom && hour < x.CheckTo
	case hour >= x.CheckFrom:
		return on(day)
	default:
		return hour < x.CheckTo && on((day+6)%7)
	}
}

// losesCheckHours tells whether there is an hour of the week in which checks
// may start with cur but not with x.
func (x RestoreTestSettings) losesCheckHours(cur RestoreTestSettings) bool {
	for h := range 7 * 24 {
		open := !cur.CheckWindow || cur.checkOpenAt(h/24, h%24)
		if open && x.CheckWindow && !x.checkOpenAt(h/24, h%24) {
			return true
		}
	}
	return false
}

// neverChecked are the enabled jobs whose backup window is never open while
// data checks may start: their storage would never be checked, and nothing
// else would say so.
func (x RestoreTestSettings) neverChecked(jobs []Job) []Job {
	if !x.CheckWindow || x.repoCheckInterval() == 0 {
		return nil
	}
	var out []Job
	for _, j := range jobs {
		o := j.Options
		if !j.Enabled || !o.Window {
			continue
		}
		meet := false
		for h := 0; h < 7*24 && !meet; h++ {
			hour := h % 24
			open := hour >= o.WindowFrom && hour < o.WindowTo
			if o.WindowFrom >= o.WindowTo {
				open = hour >= o.WindowFrom || hour < o.WindowTo
			}
			meet = open && x.checkOpenAt(h/24, hour)
		}
		if !meet {
			out = append(out, j)
		}
	}
	return out
}

// checkWindowForm reads the window from the settings form; a form without it
// keeps the current one.
func (x *RestoreTestSettings) checkWindowForm(r *http.Request, cur RestoreTestSettings) {
	x.CheckWindow, x.CheckDays, x.CheckFrom, x.CheckTo = cur.CheckWindow, cur.CheckDays, cur.CheckFrom, cur.CheckTo
	if r.FormValue("check_window_form") == "" {
		return
	}
	x.CheckWindow = r.FormValue("check_window") == "on"
	x.CheckDays = nil
	for _, v := range r.Form["check_days"] {
		if d, err := strconv.Atoi(v); err == nil && !slices.Contains(x.CheckDays, d) {
			x.CheckDays = append(x.CheckDays, d)
		}
	}
	slices.Sort(x.CheckDays)
	hour := func(k string) int {
		h, err := strconv.Atoi(r.FormValue(k))
		if err != nil {
			return -1 // rejected by Validate
		}
		return h
	}
	x.CheckFrom, x.CheckTo = hour("check_from"), hour("check_to")
}

// expireRepoChecks cancels scheduled checks that are still queued when the
// window closes (the agent was off or busy): they would start at any time
// later. Cancelled by the console they do not count as done, so they are
// queued again when the window opens. A running check goes on.
func (s *Store) expireRepoChecks(ctx context.Context, now time.Time) (int64, error) {
	if x := s.restoreTestSettings(ctx); x.checkOpen(now) {
		return 0, nil
	}
	tag, err := s.db.Exec(ctx, `UPDATE runs SET status='cancelled', finished_at=now(), notified=true,
		message='Not started within the hours for data checks (Settings → Restore tests); it is queued again when they begin'
		WHERE kind='repo-check' AND trigger='schedule' AND status='queued'`)
	return tag.RowsAffected(), err
}

// overdueCheck is a repository nobody checked for twice the interval.
type overdueCheck struct {
	JobID int64
	Job   string
	Repo  string     // repoRunKey
	Last  *time.Time // the last check that ended with a result
}

// overdueChecks lists the repositories whose data check is overdue: their agent
// is off or busy whenever one may start, or a check never ends.
func (s *Store) overdueChecks(ctx context.Context, now time.Time) ([]overdueCheck, error) {
	x := s.restoreTestSettings(ctx)
	every := x.repoCheckInterval()
	cut := now.Add(-2 * every)
	if every == 0 || x.CheckSince.After(cut) {
		return nil, nil
	}
	rows, err := s.db.Query(ctx, `WITH stored AS MATERIALIZED (`+storedSQL+`), done AS MATERIALIZED (
			SELECT c.target_id, c.repo_url, max(c.finished_at) AS last FROM runs c WHERE c.kind='repo-check'
			AND c.status IN ('success','warning','failed') AND NOT `+interrupted("c")+` GROUP BY c.target_id, c.repo_url)
		SELECT d.job_id, d.name, d.target_id, d.repo_url, d.last FROM (
			SELECT DISTINCT ON (r.target_id, r.repo_url) r.job_id, j.name, r.target_id, r.repo_url, c.last
			FROM stored r JOIN jobs j ON j.id=r.job_id JOIN storage_targets t ON t.id=r.target_id
			LEFT JOIN done c ON c.target_id=r.target_id AND c.repo_url=r.repo_url
			WHERE j.enabled AND ($1 OR t.kind NOT IN ('s3','azure')) AND (c.last IS NULL OR c.last < $2)
			ORDER BY r.target_id, r.repo_url, r.newest DESC) d
		WHERE EXISTS (SELECT 1 FROM stored o WHERE o.target_id=d.target_id AND o.repo_url=d.repo_url AND o.oldest < $2)
		AND EXISTS (SELECT 1 FROM stored p WHERE p.target_id=d.target_id AND p.repo_url=d.repo_url AND p.kept)
		ORDER BY d.last NULLS FIRST, d.name`, x.CheckCloud, cut)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (o overdueCheck, err error) {
		var target int64
		var url string
		err = r.Scan(&o.JobID, &o.Job, &target, &url, &o.Last)
		o.Repo = repoRunKey(target, url)
		return o, err
	})
}

// maxOverdueShown is how many of them the dashboard names.
const maxOverdueShown = 10

// overdueCheckAttention names them on the dashboard, without those somebody
// cancelled last (cancelledCheckAttention says so).
func (s *Server) overdueCheckAttention(ctx context.Context, l *language, now time.Time, cancelled map[string]bool) []Attention {
	list, err := s.store.overdueChecks(ctx, now)
	list = slices.DeleteFunc(list, func(o overdueCheck) bool { return cancelled[o.Repo] })
	if err != nil {
		s.log.Error("dashboard: read the overdue data checks", "err", err)
		return nil
	}
	var out []Attention
	for i, o := range list {
		if i == maxOverdueShown {
			out = append(out, Attention{Severity: "warning", Title: l.T("Data checks"), Detail: l.T("%d more storages were not checked for long", len(list)-i), Link: "/settings/tests"})
			break
		}
		text := l.T("data check overdue: the stored data was never read completely. Is the computer on and free when checks may start?")
		if o.Last != nil {
			text = l.T("data check overdue: the last one ended %s ago. Is the computer on and free when checks may start?", humanAge(l, now.Sub(*o.Last)))
		}
		out = append(out, Attention{Severity: "warning", Title: o.Job, Detail: text, Link: fmt.Sprintf("/jobs/%d", o.JobID)})
	}
	return out
}

// neverCheckedJobs is neverChecked for the settings page.
func (s *Server) neverCheckedJobs(ctx context.Context, tab string) []Job {
	x := s.store.restoreTestSettings(ctx)
	if tab != "tests" || !x.CheckWindow {
		return nil
	}
	jobs, err := s.store.ListJobs(ctx)
	if err != nil {
		s.log.Error("list jobs", "err", err)
		return nil
	}
	return x.neverChecked(jobs)
}

// CheckDayOn tells the form whether a day is chosen: all of them until a
// window was saved.
func (x RestoreTestSettings) CheckDayOn(day int) bool {
	return len(x.CheckDays) == 0 || slices.Contains(x.CheckDays, day)
}
