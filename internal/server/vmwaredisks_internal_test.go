package server

import (
	"fmt"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/pve"
)

// #152: the edit page offers the disks of the job's VMs; exact entries tick
// them, patterns mark them, other entries stay text.
func TestVMDiskChoices(t *testing.T) {
	guests := []pve.Guest{
		{VMID: 1, Name: "sql", Disks: []pve.InvDisk{
			{Key: "scsi0:0", File: "[ds1] sql/sql.vmdk"},
			{Key: "scsi0:1", Label: "Hard disk 2", File: "[ds1] sql/sql_1.vmdk"},
			{Key: "scsi0:2", File: "[ds1] sql/sql_2.vmdk", Independent: true},
		}},
		{VMID: 2, Name: "web", Disks: []pve.InvDisk{{Key: "scsi0:0", File: "[ds1] web/web.vmdk"}}},
	}
	show := func(cs []vmDiskChoice) string {
		var s []string
		for _, c := range cs {
			s = append(s, fmt.Sprintf("%s:%s:%v:%v:%v", c.VM, c.Key, c.Left, c.ByPattern, c.Independent))
		}
		return strings.Join(s, " ")
	}
	j := Job{Kind: JobVM, Paths: []string{"1"}, Options: JobOptions{ExcludeDisks: []string{"[DS1] sql/SQL_1.vmdk", "*_9.vmdk", "sql.vmdk", "[ds9] gone/gone.vmdk"}}}
	cs, rest := vmDiskChoices(guests, j)
	if got := show(cs); got != "sql:scsi0:0:false:true:false sql:scsi0:1:true:false:false sql:scsi0:2:false:false:true" {
		t.Errorf("choices: %s", got)
	}
	if strings.Join(rest, "|") != "*_9.vmdk|sql.vmdk|[ds9] gone/gone.vmdk" {
		t.Errorf("rest: %q", rest)
	}
	// A disk ticked earlier that is independent now cannot be ticked: its
	// entry stays in the text, so a save keeps it (0.73 review L9).
	j = Job{Kind: JobVM, Paths: []string{"1"}, Options: JobOptions{ExcludeDisks: []string{"[ds1] sql/sql_2.vmdk", "[ds1] sql/sql_1.vmdk"}}}
	cs, rest = vmDiskChoices(guests, j)
	if got := show(cs); got != "sql:scsi0:0:false:false:false sql:scsi0:1:true:false:false sql:scsi0:2:true:false:true" {
		t.Errorf("choices with an independent disk ticked earlier: %s", got)
	}
	if strings.Join(rest, "|") != "[ds1] sql/sql_2.vmdk" {
		t.Errorf("rest with an independent disk ticked earlier: %q", rest)
	}
	if got := mergeDiskPicks(rest, []string{"[ds1] sql/sql_1.vmdk"}); strings.Join(got, "|") != "[ds1] sql/sql_2.vmdk|[ds1] sql/sql_1.vmdk" {
		t.Errorf("saved again: %q", got)
	}
	// All VMs except web: only sql's disks.
	j = Job{Kind: JobVM, Paths: []string{"*"}, Excludes: []string{"2"}}
	if cs, _ := vmDiskChoices(guests, j); len(cs) != 3 || cs[0].VM != "sql" {
		t.Errorf("all but web: %s", show(cs))
	}
	if got := mergeDiskPicks([]string{"*_9.vmdk", "[ds1] a/a.vmdk"}, []string{" [DS1] a/A.vmdk ", "", "[ds1] b/b.vmdk", "[ds1] b/b.vmdk"}); strings.Join(got, "|") != "*_9.vmdk|[ds1] a/a.vmdk|[ds1] b/b.vmdk" {
		t.Errorf("merged: %q", got)
	}
}
