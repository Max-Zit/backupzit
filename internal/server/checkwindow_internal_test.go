package server

import (
	"testing"
	"time"
)

func TestCheckOpen(t *testing.T) {
	at := func(s string) time.Time {
		v, err := time.Parse("2006-01-02 15:04", s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	night := RestoreTestSettings{CheckWindow: true, CheckDays: []int{6}, CheckFrom: 22, CheckTo: 6} // Saturday night
	day := RestoreTestSettings{CheckWindow: true, CheckDays: []int{0, 3}, CheckFrom: 9, CheckTo: 17}
	whole := RestoreTestSettings{CheckWindow: true, CheckDays: []int{0}}
	for _, c := range []struct {
		x    RestoreTestSettings
		at   string // 2027-01-02 is a Saturday
		want bool
	}{
		{night, "2027-01-02 21:59", false}, {night, "2027-01-02 22:00", true}, {night, "2027-01-03 05:59", true},
		{night, "2027-01-03 06:00", false}, {night, "2027-01-02 05:00", false}, {night, "2027-01-03 22:30", false},
		{day, "2027-01-03 09:00", true}, {day, "2027-01-03 17:00", false}, {day, "2027-01-04 12:00", false}, {day, "2027-01-06 16:59", true},
		{whole, "2027-01-03 00:00", true}, {whole, "2027-01-03 23:59", true}, {whole, "2027-01-04 00:00", false},
		{RestoreTestSettings{}, "2027-01-04 00:00", true},
	} {
		if got := c.x.checkOpen(at(c.at)); got != c.want {
			t.Errorf("%v at %s: %v", c.x.CheckDays, c.at, got)
		}
	}
	if (RestoreTestSettings{CheckWindow: true}).validateCheckWindow() == nil || (RestoreTestSettings{CheckFrom: 24}).validateCheckWindow() == nil {
		t.Error("a window without days or a wrong hour was accepted")
	}
}

func TestNeverChecked(t *testing.T) {
	job := func(name string, on, window bool, from, to int) Job {
		return Job{Name: name, Enabled: on, Options: JobOptions{Window: window, WindowFrom: from, WindowTo: to}}
	}
	jobs := []Job{job("night", true, true, 22, 6), job("day", true, true, 8, 16), job("any", true, false, 0, 0), job("off", false, true, 8, 16), job("touches", true, true, 6, 8)}
	x := RestoreTestSettings{CheckEvery: "monthly", CheckWindow: true, CheckDays: []int{6}, CheckFrom: 22, CheckTo: 7}
	got := x.neverChecked(jobs)
	if len(got) != 1 || got[0].Name != "day" {
		t.Errorf("never checked: %+v", got)
	}
	x.CheckEvery = "off"
	if len(x.neverChecked(jobs)) != 0 {
		t.Error("checks are off: nothing to warn about")
	}
}
