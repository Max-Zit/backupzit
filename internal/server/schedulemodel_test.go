package server

import (
	"fmt"
	"testing"
	"time"
)

// A daily job starts once on every calendar day, in every time zone, also
// when the clock changes, and never goes back.
func TestDailyScheduleOncePerDay(t *testing.T) {
	for _, zone := range []string{"Europe/Belgrade", "America/New_York", "America/St_Johns", "America/Sao_Paulo", "Australia/Lord_Howe", "Africa/Casablanca", "Asia/Tehran", "Pacific/Chatham", "America/Havana", "Asia/Beirut", "UTC"} {
		loc, err := time.LoadLocation(zone)
		if err != nil {
			t.Skip(err)
		}
		for _, hm := range []string{"0 0", "30 0", "0 1", "30 1", "0 2", "15 2", "30 2", "59 2", "0 3", "30 23"} {
			var m, h int
			_, _ = fmt.Sscan(hm, &m, &h)
			at := time.Date(2015, 12, 31, 12, 0, 0, 0, loc)
			day := at
			for at.Year() < 2027 {
				next := NextRun(hm+" * * *", at)
				if !next.After(at) {
					t.Fatalf("%s %s: after %s comes %s", zone, hm, at, next)
				}
				day = time.Date(day.Year(), day.Month(), day.Day()+1, 12, 0, 0, 0, loc)
				if day.Year() == 2016 && day.YearDay() == 1 && h == 23 { // the first start is still on the day before
					if next.In(loc).Year() == 2015 {
						day = day.AddDate(0, 0, -1)
					}
				}
				if n := next.In(loc); n.YearDay() != day.YearDay() {
					t.Errorf("%s %s: %s instead of a start on %s", zone, hm, n, day.Format("2006-01-02"))
					break
				}
				at = next
			}
		}
	}
}
