package server

import (
	"context"
	"time"
)

// Results stored before 0.86 may hold numbers PostgreSQL cannot write out any
// more (storableJSON): such a run breaks every list it is in. A long history
// takes minutes to look through, so that is not done by a migration, which
// the start (and an update, which waits for it) would have to wait for, but
// in the background, newest runs first, as the pages show those.

// settingRunNumbers holds how far that is.
const settingRunNumbers = "run_numbers_checked"

type runNumbers struct {
	// Below is the first run already looked at: those with smaller IDs remain.
	Below int64 `json:"below"`
	Done  bool  `json:"done"`
}

// runNumbersBatch is how many run IDs one statement covers; the first
// runNumbersFast IDs go without pauses. Variables for tests.
var (
	runNumbersBatch int64 = 500
	runNumbersFast  int64 = 5000
	runNumbersRetry       = time.Minute
)

// wildNumbersSQL tells whether a jsonb column holds a number that is not
// storable, without writing it out.
func wildNumbersSQL(col string) string {
	return `(` + col + ` IS NOT NULL AND EXISTS (SELECT 1 FROM jsonb_path_query(` + col + `, 'strict $.** ? (@.type() == "number")') v
		WHERE abs(v::numeric) > 1e40 OR scale(v::numeric) > 80))`
}

// StartRunNumbers looks through the stored runs once per installation.
func (s *Server) StartRunNumbers(ctx context.Context) {
	s.cleanups.Add(1)
	go func() {
		defer s.cleanups.Done()
		for wait := runNumbersRetry; ; wait = min(2*wait, time.Hour) {
			err := s.store.cleanRunNumbers(ctx)
			if err == nil || ctx.Err() != nil {
				return
			}
			s.log.Error("look through the stored run results", "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
		}
	}()
}

// cleanRunNumbers drops unreadable statistics and details of runs, from the
// newest run or where it stopped before down to the oldest.
func (s *Store) cleanRunNumbers(ctx context.Context) error {
	var st runNumbers
	if err := s.GetSetting(ctx, settingRunNumbers, &st); err != nil || st.Done {
		return err
	}
	if st.Below == 0 {
		// Later runs are bounded when they are stored (capResult).
		if err := s.db.QueryRow(ctx, `SELECT COALESCE(max(id), 0)+1 FROM runs`).Scan(&st.Below); err != nil {
			return err
		}
	}
	slowFrom := st.Below - runNumbersFast
	for !st.Done {
		began := time.Now()
		from := st.Below - runNumbersBatch
		for _, c := range [][2]string{
			{"stats", "the statistics the agent reported held numbers the console cannot store and are not kept"},
			{"details", "the details the agent reported held numbers the console cannot store and are not kept"},
		} {
			if _, err := s.db.Exec(ctx, `UPDATE runs SET `+c[0]+`=NULL, errors=array_append(coalesce(errors, '{}'), $3) WHERE id >= $1 AND id < $2 AND `+wildNumbersSQL(c[0]), // #nosec G202 -- two constant column names
				from, st.Below, c[1]); err != nil {
				return err
			}
		}
		if err := s.db.QueryRow(ctx, `SELECT COALESCE(max(id), 0)+1 FROM runs WHERE id < $1`, from).Scan(&st.Below); err != nil {
			return err
		}
		st.Done = st.Below <= 1
		if err := s.SetSetting(ctx, settingRunNumbers, st); err != nil {
			return err
		}
		if !st.Done && st.Below < slowFrom { // half of the time is for others
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Since(began)):
			}
		}
	}
	return nil
}
