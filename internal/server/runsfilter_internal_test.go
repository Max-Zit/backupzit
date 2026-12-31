package server

import (
	"net/url"
	"slices"
	"testing"
	"time"
)

// TestParseRunsQuery: the Activity filter reads only known values (#171);
// the links of the pages keep the filter.
func TestParseRunsQuery(t *testing.T) {
	loc := time.FixedZone("test", 3600)
	cases := []struct {
		name, query string
		want        runsQuery
		check       func(t *testing.T, f RunFilter)
	}{
		{"empty", "", runsQuery{Page: 1}, func(t *testing.T, f RunFilter) {
			if f.Status != "" || f.Kinds != nil || f.JobID != 0 || f.AgentID != 0 || !f.Since.IsZero() || !f.Until.IsZero() || f.Offset != 0 {
				t.Errorf("filter %+v", f)
			}
		}},
		{"all", "status=failed&type=restore&job=7&agent=3&from=2026-12-01&to=2026-12-03&page=3",
			runsQuery{Status: "failed", Type: "restore", JobID: 7, AgentID: 3, From: "2026-12-01", To: "2026-12-03", Page: 3},
			func(t *testing.T, f RunFilter) {
				if f.Status != "failed" || f.JobID != 7 || f.AgentID != 3 || f.Offset != 2*runsPageSize {
					t.Errorf("filter %+v", f)
				}
				if !slices.Contains(f.Kinds, "vm-restore") || slices.Contains(f.Kinds, "backup") {
					t.Errorf("kinds %v", f.Kinds)
				}
				if want := time.Date(2026, 12, 1, 0, 0, 0, 0, loc); !f.Since.Equal(want) {
					t.Errorf("since %v", f.Since)
				}
				// To covers its whole day.
				if want := time.Date(2026, 12, 4, 0, 0, 0, 0, loc); !f.Until.Equal(want) {
					t.Errorf("until %v", f.Until)
				}
			}},
		{"page far back", "page=99999999", runsQuery{Page: runsMaxPages}, func(t *testing.T, f RunFilter) {
			if f.Offset != (runsMaxPages-1)*runsPageSize || f.Offset > 100000 {
				t.Errorf("offset %d", f.Offset)
			}
		}},
		{"last page", "page=1000", runsQuery{Page: 1000}, func(t *testing.T, f RunFilter) {
			if f.Offset != 999*runsPageSize {
				t.Errorf("offset %d", f.Offset)
			}
		}},
		{"bad values ignored", "status=x'--&type=nope&job=-1&agent=abc&from=2026-13-01&to=yesterday&page=-4",
			runsQuery{Page: 1}, func(t *testing.T, f RunFilter) {
				if f.Status != "" || f.Kinds != nil || f.JobID != 0 || f.AgentID != 0 || !f.Since.IsZero() || !f.Until.IsZero() || f.Offset != 0 {
					t.Errorf("filter %+v", f)
				}
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v, _ := url.ParseQuery(c.query)
			q, f := parseRunsQuery(v, loc)
			if q != c.want {
				t.Errorf("query %+v, want %+v", q, c.want)
			}
			c.check(t, f)
		})
	}
	q := runsQuery{Status: "failed", JobID: 7, From: "2026-12-01", Page: 2}
	if got := q.URL(3); got != "/runs?from=2026-12-01&job=7&page=3&status=failed" {
		t.Errorf("older: %s", got)
	}
	if got := q.URL(1); got != "/runs?from=2026-12-01&job=7&status=failed" {
		t.Errorf("newest: %s", got)
	}
	if got := (runsQuery{Page: 2}).URL(1); got != "/runs" {
		t.Errorf("unfiltered: %s", got)
	}
	if (runsQuery{Page: 4}).Filtered() || !q.Filtered() {
		t.Error("Filtered")
	}
}

// TestDashboardRunFilter: Recent activity hides agent updates unless asked
// for or the type is the agents' own.
func TestDashboardRunFilter(t *testing.T) {
	for _, c := range []struct {
		query   string
		typ     string
		updates bool
	}{
		{"", "", false},
		{"updates=1", "", true},
		{"type=backup", "backup", false},
		{"type=agent", "agent", true},
		{"type=bogus&updates=yes", "", false},
	} {
		v, _ := url.ParseQuery(c.query)
		typ, updates, f := dashboardRunFilter(v)
		if typ != c.typ || updates != c.updates {
			t.Errorf("%q: type %q updates %v", c.query, typ, updates)
		}
		if hidden := slices.Contains(f.ExcludeKinds, "agent-update"); hidden == updates {
			t.Errorf("%q: exclude %v", c.query, f.ExcludeKinds)
		}
		if f.Limit != 15 {
			t.Errorf("%q: limit %d", c.query, f.Limit)
		}
	}
	// Job categories are independent of run types: files, NAS and M365
	// all use the same backup run kind.
	for _, jt := range jobTypes {
		v := url.Values{"job_type": {jt.Key}, "type": {"restore"}, "updates": {"1"}}
		q, f := parseRunsQuery(v, time.UTC)
		if q.JobType != jt.Key || f.JobKind != jt.Key || !q.Filtered() {
			t.Errorf("%s: activity query %+v, filter %+v", jt.Key, q, f)
		}
		typ, updates, f := dashboardRunFilter(v)
		if f.JobKind != jt.Key || typ != "restore" || !updates || f.Limit != 15 || !slices.Contains(f.Kinds, "restore") {
			t.Errorf("%s: dashboard type %q, updates %v, filter %+v", jt.Key, typ, updates, f)
		}
	}
	for _, bad := range []string{"bogus", "backup", "FILES", "files'--"} {
		v := url.Values{"job_type": {bad}}
		q, f := parseRunsQuery(v, time.UTC)
		if q.JobType != "" || f.JobKind != "" || q.Filtered() {
			t.Errorf("invalid job type %q: query %+v, filter %+v", bad, q, f)
		}
		_, _, f = dashboardRunFilter(v)
		if f.JobKind != "" {
			t.Errorf("invalid dashboard job type %q: filter %+v", bad, f)
		}
	}
	q := runsQuery{JobType: JobNAS}
	if !q.Filtered() || q.URL(1) != "/runs?job_type=nas" || q.URL(2) != "/runs?job_type=nas&page=2" {
		t.Errorf("job type not preserved: %+v, %s", q, q.URL(2))
	}
	// Every run type has a title in the catalogs (checked by the i18n
	// tests) and only known kinds.
	for _, rt := range runTypes {
		for _, k := range rt.Kinds {
			if kindTitleEN(k) == "" {
				t.Errorf("%s: kind %q has no title", rt.Key, k)
			}
		}
	}
}
