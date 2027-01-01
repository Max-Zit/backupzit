package server

import (
	"encoding/json"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/max-zit/backupzit/internal/api"
)

// Lists of runs. What an agent reports of one run may take megabytes, and a
// list holds up to tens of thousands of runs: lists read only what they show,
// row by row, and keep large fields only as long as there is room.

// listCols are runCols without the details, which only a run's own page needs
// (and the folder a restore made, which the REST API lists).
var listCols = strings.Replace(runCols, "r.details,", "CASE WHEN r.restore_new<>'' THEN r.details END,", 1)

// reportCols are runCols without what no report shows; the details only where
// they name the guests of a backup.
var reportCols = strings.NewReplacer(
	"r.details,", "CASE WHEN r.kind IN ('vm-backup','copy') AND r.status IN ('success','warning') THEN r.details END,",
	"r.errors,", "'{}'::text[],", "r.commands,", "NULL::jsonb,", "r.vm_restore,", "NULL::jsonb,", "r.system_restore,", "NULL::jsonb,",
	"r.paths, r.excludes,", "'{}'::text[], '{}'::text[],").Replace(runCols)

// Limits of one list; variables for tests.
var (
	// maxListBytes is how much the large fields of a list may take together.
	// Beyond it those larger than maxListField are left out.
	maxListBytes = 64 << 20
	maxListField = 64 << 10
)

// listLeftOut stands for the errors of a run a list has no room for.
const listLeftOut = "left out of this list because of their size: see the run"

// boundedRun is scanRun for the rows of one list.
func boundedRun() pgx.RowToFunc[Run] {
	used, told := 0, false
	return func(row pgx.CollectableRow) (Run, error) {
		r, err := scanRun(row)
		if err != nil {
			return r, err
		}
		errs := 0
		for _, e := range r.Errors {
			errs += len(e) + 16
		}
		size := errs + len(r.Stats) + len(r.Details) + len(r.Commands)
		if used+size <= maxListBytes {
			used += size
			return r, nil
		}
		if !told {
			told = true
			slog.Warn("a list of runs leaves out large results", "from_run", r.ID, "agent", r.AgentID)
		}
		for _, f := range []*json.RawMessage{&r.Stats, &r.Details, &r.Commands} {
			if len(*f) > maxListField {
				*f = nil
			}
		}
		if errs > maxListField {
			r.Errors = []string{listLeftOut}
		}
		return r, nil
	}
}

// Limits of a report; variables for tests.
var (
	maxRunGuests    = 2000   // guests of one run
	maxReportGuests = 100000 // guest lines of a whole report
)

// maxReportMessage and maxGuestName bound texts of a report.
const (
	maxReportMessage = 2000
	maxGuestName     = 200
)

// reportRun is scanRun for a report: of the statistics and the guests only
// what the report shows stays in memory.
func reportRun() pgx.RowToFunc[Run] {
	guests := 0
	return func(row pgx.CollectableRow) (Run, error) {
		r, err := scanRun(row)
		if err != nil {
			return r, err
		}
		if len(r.Message) > maxReportMessage {
			r.Message = clip(r.Message, maxReportMessage) + "…"
		}
		if len(r.Stats) > 0 {
			var st runStats
			_ = json.Unmarshal(r.Stats, &st)
			r.Stats, _ = json.Marshal(st)
		}
		if len(r.Details) > 0 {
			d := reportGuests(r, max(maxReportGuests-guests, 0))
			r.Details = nil
			if d != nil {
				guests += len(d.Guests)
				r.Details, _ = json.Marshal(d)
			}
		}
		return r, nil
	}
}

// reportDetails are the guests of a run as a report keeps them.
type reportDetails struct {
	Guests []reportGuest `json:"guests"`
	// LeftOut is how many more the run has.
	LeftOut int `json:"left_out,omitempty"`
}

type reportGuest struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Consistency string `json:"consistency"`
	Disks       int    `json:"disks"`
	Size        uint64 `json:"size"`
	Stored      uint64 `json:"stored"`
}

// reportGuests are the guests of a VM backup or a copy of one, at most
// maxRunGuests and limit; nil for other runs.
func reportGuests(r Run, limit int) *reportDetails {
	if (r.Kind != api.KindVMBackup && r.Kind != api.KindCopy) || len(r.Details) == 0 {
		return nil
	}
	var d reportDetails
	if json.Unmarshal(r.Details, &d) != nil || len(d.Guests) == 0 {
		return nil
	}
	d.LeftOut = max(d.LeftOut, 0)
	if n := min(maxRunGuests, limit); len(d.Guests) > n {
		d.LeftOut += len(d.Guests) - n
		d.Guests = append([]reportGuest(nil), d.Guests[:n]...)
	}
	for i := range d.Guests {
		g := &d.Guests[i]
		g.Name, g.Type, g.Consistency = clip(g.Name, maxGuestName), clip(g.Type, 32), clip(g.Consistency, maxGuestName)
	}
	return &d
}
