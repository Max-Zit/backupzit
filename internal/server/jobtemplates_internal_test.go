package server

import (
	"errors"
	"reflect"
	"testing"

	"github.com/max-zit/backupzit/internal/imaging"
)

// Only jobs whose sources mean the same on every machine can be templates,
// and the options of one machine stay out of them (0.79).
func TestTemplateKinds(t *testing.T) {
	all, one := imaging.AllDisks, 0
	for _, c := range []struct {
		j  Job
		ok bool
	}{
		{Job{Kind: JobFiles, Paths: []string{"/srv"}, Schedule: "0 1 * * *"}, true},
		{Job{Kind: JobSystem, Schedule: "0 1 * * *"}, true},
		{Job{Kind: JobImage, ImageDisk: &all, Schedule: "0 1 * * *"}, true},
		{Job{Kind: JobImage, ImageDisk: &one, Schedule: "0 1 * * *"}, false},
		{Job{Kind: JobImage, Schedule: "0 1 * * *"}, false},
		{Job{Kind: JobVM, Paths: []string{"100"}, Schedule: "0 1 * * *"}, false},
		{Job{Kind: JobSQL, Schedule: "0 1 * * *"}, false},
		{Job{Kind: JobNAS, Schedule: "0 1 * * *"}, false},
		{Job{Kind: JobM365, Schedule: "0 1 * * *"}, false},
		{Job{Kind: JobGWS, Schedule: "0 1 * * *"}, false},
		{Job{Kind: JobCopy, Schedule: "0 1 * * *"}, false},
		{Job{Kind: JobFiles, Paths: []string{"/srv"}, Schedule: Schedule{Kind: SchedChain, AfterJob: 7}.Encode()}, false},
	} {
		if got := c.j.TemplateOK(); got != c.ok {
			t.Errorf("%s %v %q: TemplateOK %v, want %v", c.j.Kind, c.j.ImageDisk, c.j.Schedule, got, c.ok)
		}
	}

	o := JobOptions{LimitMBps: 10, PreCommand: "echo a", MaxHours: 3, VSSMode: "required", Window: true, WindowFrom: 20, WindowTo: 6,
		ImageExclude: []imaging.DiskKey{{Serial: "S1"}}, ImageDiskKey: &imaging.JobDisk{}, ReplicaAgentID: 4, ReplicaStorage: "local",
		CopyAgentID: 5, HVCluster: "HVC", NASURL: "smb://nas/x", NASPassword: "sealed", M365Tenant: "t", M365Secret: "s", GWSKey: "k", GWSAdmin: "a@b.c", SQLInstance: "i",
		BootChecks: []string{"tcp:22"}, ExcludeDisks: []string{"*.vhdx"}}
	o.PostCommand, o.CommandMinutes = "echo b", 20
	want := JobOptions{LimitMBps: 10, MaxHours: 3, VSSMode: "required", Window: true, WindowFrom: 20, WindowTo: 6}
	if got := templateOptions(o); !reflect.DeepEqual(got, want) {
		t.Errorf("templateOptions:\n%+v\nwant\n%+v", got, want)
	}
	tpl, err := templateFromJob(Job{Kind: JobImage, ImageDisk: &all, Schedule: "0 1 * * *", Options: templateOptions(o)}, " PCs ", "")
	if err != nil || tpl.Name != "PCs" || tpl.Options.ImageExclude != nil || tpl.Options.ReplicaAgentID != 0 {
		t.Errorf("template of an all-disks job: %+v %v", tpl, err)
	}
	if j := tpl.job(9, "pc"); j.ImageDisk == nil || *j.ImageDisk != imaging.AllDisks || j.AgentID != 9 || j.TemplateID == nil {
		t.Errorf("job of the template: %+v", j)
	}
	if _, err := templateFromJob(Job{Kind: JobFiles, Paths: []string{"/srv"}, Schedule: "0 1 * * *"}, "", ""); err == nil {
		t.Error("template without a name")
	}
	// Commands before or after the backup never get into a template: a
	// stolen token would run them on any agent it picks.
	for _, c := range []JobOptions{{PreCommand: "echo a"}, {PostCommand: "echo b"}} {
		j := Job{Kind: JobFiles, Paths: []string{"/srv"}, Schedule: "0 1 * * *", Options: c}
		if _, err := templateFromJob(j, "x", ""); !errors.Is(err, errTemplateCommands) || j.TemplateOK() {
			t.Errorf("job with commands %+v as a template: %v", c, err)
		}
		tpl := JobTemplate{Name: "x", Kind: JobFiles, Paths: []string{"/srv"}, Options: c}
		if err := tpl.check(); !errors.Is(err, errTemplateCommands) {
			t.Errorf("template with commands %+v: %v", c, err)
		}
	}
}
