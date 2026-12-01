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
	} {
		held, _ := weakens(c.kind, c.old, c.cur)
		if got := strings.Join(held, ","); got != c.want {
			t.Errorf("%s: held %q, want %q", c.name, got, c.want)
		}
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
