package server

import (
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/imaging"
	"github.com/max-zit/backupzit/internal/repo"
)

func TestWeakens(t *testing.T) {
	games := imaging.DiskKey{Model: "Games NVMe", Serial: "GAME-7", Size: 2 << 40}
	daily := `{"kind":"daily","times":["21:00"],"days":[1,2,3,4,5]}`
	chain := `{"kind":"chain","after_job":3}`
	for _, c := range []struct {
		name     string
		kind     string
		old, cur protectSet
		want     string // held, comma separated
	}{
		{"same", JobFiles, protectSet{Schedule: daily, Paths: []string{"/a"}}, protectSet{Schedule: daily, Paths: []string{"/a"}}, ""},
		{"to chain", JobFiles, protectSet{Schedule: daily}, protectSet{Schedule: chain}, "schedule"},
		{"chain to daily", JobFiles, protectSet{Schedule: chain}, protectSet{Schedule: daily}, ""},
		{"to manual", JobFiles, protectSet{Schedule: chain}, protectSet{Schedule: ""}, "schedule"},
		{"folder added", JobFiles, protectSet{Paths: []string{"/a"}}, protectSet{Paths: []string{"/a", "/b"}}, ""},
		{"folder removed", JobFiles, protectSet{Paths: []string{"/a", "/b"}}, protectSet{Paths: []string{"/a"}}, "paths"},
		{"all VMs to a list", JobVM, protectSet{Paths: []string{"*"}}, protectSet{Paths: []string{"100", "101"}}, "paths"},
		{"list to all VMs", JobVM, protectSet{Paths: []string{"100"}}, protectSet{Paths: []string{"*"}}, ""},
		{"all VMs except one", JobVM, protectSet{Paths: []string{"*"}}, protectSet{Paths: []string{"*"}, Excludes: []string{"102"}}, "excludes"},
		{"all databases to one", JobSQL, protectSet{}, protectSet{Paths: []string{"shop"}}, "paths"},
		{"one database to all", JobSQL, protectSet{Paths: []string{"shop"}}, protectSet{}, ""},
		{"exclude removed", JobFiles, protectSet{Excludes: []string{"*.tmp"}}, protectSet{}, ""},
		{"shorter retention", JobFiles, protectSet{Retention: repo.RetentionPolicy{KeepLast: 5}}, protectSet{Retention: repo.RetentionPolicy{KeepLast: 3}}, "retention"},
		{"disk left out", JobImage, protectSet{}, protectSet{ImageExclude: []imaging.DiskKey{games}}, "image_exclude"},
		{"disk taken back", JobImage, protectSet{ImageExclude: []imaging.DiskKey{games}}, protectSet{}, ""},
		{"VM disk left out", JobVM, protectSet{Paths: []string{"*"}}, protectSet{Paths: []string{"*"}, ExcludeDisks: []string{"*-data.vhdx"}}, "exclude_disks"},
		{"VM disk taken back", JobVM, protectSet{ExcludeDisks: []string{"*-data.vhdx", "temp.vhdx"}}, protectSet{ExcludeDisks: []string{"temp.vhdx"}}, ""},
		{"time limit set", JobFiles, protectSet{}, protectSet{MaxHours: 4}, "max_hours"},
		{"time limit shorter", JobFiles, protectSet{MaxHours: 8}, protectSet{MaxHours: 2}, "max_hours"},
		{"time limit longer", JobFiles, protectSet{MaxHours: 2}, protectSet{MaxHours: 8}, ""},
		{"time limit removed", JobFiles, protectSet{MaxHours: 2}, protectSet{}, ""},
		{"speed limit set", JobFiles, protectSet{}, protectSet{Limit: &speedLimit{MBps: 1}}, "limit"},
		{"speed limit lower", JobFiles, protectSet{Limit: &speedLimit{MBps: 50}}, protectSet{Limit: &speedLimit{MBps: 5}}, "limit"},
		{"speed limit higher", JobFiles, protectSet{Limit: &speedLimit{MBps: 5}}, protectSet{Limit: &speedLimit{MBps: 50}}, ""},
		{"speed limit removed", JobFiles, protectSet{Limit: &speedLimit{MBps: 5}}, protectSet{}, ""},
		{"speed limit all day", JobFiles, protectSet{Limit: &speedLimit{MBps: 5, From: 8, To: 18}}, protectSet{Limit: &speedLimit{MBps: 5}}, "limit"},
		{"speed limit shorter window", JobFiles, protectSet{Limit: &speedLimit{MBps: 5, From: 8, To: 18}}, protectSet{Limit: &speedLimit{MBps: 5, From: 9, To: 17}}, ""},
		{"speed limit until midnight", JobFiles, protectSet{Limit: &speedLimit{MBps: 5, From: 8, To: 18}}, protectSet{Limit: &speedLimit{MBps: 5, From: 8, To: 0}}, "limit"},
	} {
		held, _ := weakens(c.kind, c.old, c.cur)
		if got := strings.Join(held, ","); got != c.want {
			t.Errorf("%s: held %q, want %q", c.name, got, c.want)
		}
	}
}

// S23: a shorter time limit and a lower speed limit wait for the second
// user; the request holds the new values.
func TestHoldWeakenedLimits(t *testing.T) {
	old := Job{Kind: JobFiles, Name: "docs", Paths: []string{"/a"}, Options: JobOptions{MaxHours: 10}}
	cur := old
	cur.Name = "documents"
	cur.Options.MaxHours, cur.Options.LimitMBps, cur.Options.LimitFrom, cur.Options.LimitTo = 1, 2, 8, 18
	c, ok := holdWeakened(old, &cur)
	if !ok || strings.Join(c.Held, ",") != "max_hours,limit" || len(c.Reasons) != 2 {
		t.Fatalf("held %v %v %+v", c.Held, ok, c.Reasons)
	}
	if o := cur.Options; o.MaxHours != 10 || o.LimitMBps != 0 || o.LimitFrom != 0 || o.LimitTo != 0 || cur.Name != "documents" {
		t.Errorf("saved now: %+v %q", o, cur.Name)
	}
	if c.After.MaxHours != 1 || c.After.Limit == nil || *c.After.Limit != (speedLimit{MBps: 2, From: 8, To: 18}) || c.Reasons[1].Value != "2 (08:00–18:00)" {
		t.Errorf("request: %+v %+v", c.After, c.Reasons)
	}
}

// F6: disk files newly left out of a Hyper-V VM job wait for the second
// user; the rest of the edit is saved at once.
func TestHoldWeakenedVMDisks(t *testing.T) {
	old := Job{Kind: JobVM, Name: "vms", Paths: []string{"*"}, Options: JobOptions{ExcludeDisks: []string{"temp.vhdx"}}}
	cur := old
	cur.Name = "all VMs"
	cur.Options.ExcludeDisks = []string{"temp.vhdx", "*-data.vhdx"}
	c, ok := holdWeakened(old, &cur)
	if !ok || strings.Join(c.Held, ",") != "exclude_disks" {
		t.Fatalf("held %v %v", c.Held, ok)
	}
	if strings.Join(cur.Options.ExcludeDisks, ",") != "temp.vhdx" || cur.Name != "all VMs" {
		t.Errorf("saved now: %v %q", cur.Options.ExcludeDisks, cur.Name)
	}
	if strings.Join(c.After.ExcludeDisks, ",") != "temp.vhdx,*-data.vhdx" || len(c.Reasons) != 1 || c.Reasons[0].Value != "*-data.vhdx" {
		t.Errorf("request: %+v", c)
	}
}

// #145: MySQL/MariaDB tables newly backed up without data are excludes of
// the job, so they wait for the second user; fewer of them do not.
func TestHoldWeakenedSQLNoData(t *testing.T) {
	old := Job{Kind: JobSQL, Name: "db", Excludes: []string{"shop.sessions"}, Options: JobOptions{SQLEngine: "mysql"}}
	cur := old
	cur.Excludes = []string{"shop.sessions", "*.cache_*"}
	c, ok := holdWeakened(old, &cur)
	if !ok || strings.Join(c.Held, ",") != "excludes" || strings.Join(cur.Excludes, ",") != "shop.sessions" || c.Reasons[0].Value != "*.cache_*" {
		t.Fatalf("held %v %v, saved now %v", c.Held, ok, cur.Excludes)
	}
	cur = old
	cur.Excludes = nil
	if _, ok := holdWeakened(old, &cur); ok {
		t.Error("removing a table without data was held")
	}
}
