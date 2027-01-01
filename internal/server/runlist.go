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

// listLeftOut is added to the errors of a run that is not whole in a list.
const listLeftOut = "statistics, errors or command output are left out of this list because of their size: see the run"

// boundedRun is scanRun for the rows of one list. Only for lists people or
// programs look at, where a run says what is missing: never where something is
// decided by the details.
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
		left := false
		for _, f := range []*json.RawMessage{&r.Stats, &r.Details, &r.Commands} {
			if len(*f) > maxListField {
				*f, left = nil, true
			}
		}
		if errs > maxListField {
			r.Errors, left = nil, true
		}
		if left {
			r.Errors = append(r.Errors, listLeftOut)
		}
		return r, nil
	}
}

// wizardRun keeps of a restore point only what the restore wizard goes by: the
// guests, databases, file systems of the disks and the size. The form of the
// chosen one reads the whole run again.
func wizardRun(r Run) Run {
	var st struct {
		Bytes     uint64 `json:"bytes"`
		BytesRead uint64 `json:"bytes_read"`
	}
	if json.Unmarshal(r.Stats, &st) != nil {
		r.Stats = nil
	} else {
		r.Stats, _ = json.Marshal(st)
	}
	var d any
	type guest struct {
		VMID     int    `json:"vmid"`
		Type     string `json:"type"`
		Name     string `json:"name"`
		Platform string `json:"platform"`
		Size     uint64 `json:"size"`
	}
	type database struct {
		Name string `json:"name"`
		Size uint64 `json:"size"`
	}
	type partition struct {
		Included   bool   `json:"included"`
		FileSystem string `json:"file_system"`
	}
	if v := vmDetails(r); v != nil {
		guests := make([]guest, len(v.Guests))
		for i, g := range v.Guests {
			guests[i] = guest{g.VMID, g.Type, g.Name, g.Platform, g.Size}
		}
		d = map[string]any{"guests": guests}
	} else if v := sqlDetails(r); v != nil {
		dbs := make([]database, len(v.Databases))
		for i, db := range v.Databases {
			dbs[i] = database{db.Name, db.Size}
		}
		d = map[string]any{"sql": map[string]any{"engine": v.Engine, "instance": v.Instance, "kind": v.Kind, "databases": dbs}}
	} else if sysDetails(r) != nil {
		d = map[string]any{"system": struct{}{}}
	} else if v := imageDetails(r); v != nil {
		disks := make([]map[string][]partition, len(v))
		for i, img := range v {
			parts := make([]partition, len(img.Partitions))
			for k, p := range img.Partitions {
				parts[k] = partition{p.Included, p.FileSystem}
			}
			disks[i] = map[string][]partition{"partitions": parts}
		}
		d = disks
	}
	r.Details = nil
	if d != nil {
		r.Details, _ = json.Marshal(d)
	}
	r.Errors, r.Commands, r.VMRestore, r.SystemRestore = nil, nil, nil, nil
	return r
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
