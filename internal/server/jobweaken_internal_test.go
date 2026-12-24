package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/imaging"
	"github.com/max-zit/backupzit/internal/repo"
)

func TestWeakens(t *testing.T) {
	games := imaging.DiskKey{Model: "Games NVMe", Serial: "GAME-7", Size: 2 << 40}
	daily := `{"kind":"daily","times":["21:00"],"days":[1,2,3,4,5]}`
	chain := `{"kind":"chain","after_job":3}`
	after := `{"kind":"after"}`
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
		// 0.78 F1: after each backup is the most frequent schedule; another
		// job to follow is held.
		{"after each backup to monthly", JobCopy, protectSet{Schedule: after}, protectSet{Schedule: `{"kind":"monthly","times":["21:00"],"day_of_month":1}`}, "schedule"},
		{"after each backup to every 15 min", JobCopy, protectSet{Schedule: after}, protectSet{Schedule: `{"kind":"interval","every_minutes":15}`}, "schedule"},
		{"daily to after each backup", JobCopy, protectSet{Schedule: daily}, protectSet{Schedule: after}, ""},
		{"chain to after each backup", JobCopy, protectSet{Schedule: chain}, protectSet{Schedule: after}, ""},
		{"another job to follow", JobFiles, protectSet{Schedule: chain}, protectSet{Schedule: `{"kind":"chain","after_job":4}`}, "schedule"},
		{"no longer after failed runs", JobFiles, protectSet{Schedule: `{"kind":"chain","after_job":3,"after_any":true}`}, protectSet{Schedule: chain}, "schedule"},
		{"also after failed runs", JobFiles, protectSet{Schedule: chain}, protectSet{Schedule: `{"kind":"chain","after_job":3,"after_any":true}`}, ""},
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
		// 0.72 review R2-2: fewer runs, a start window added or narrowed.
		{"daily to monthly", JobFiles, protectSet{Schedule: daily}, protectSet{Schedule: `{"kind":"monthly","times":["21:00"],"day_of_month":1}`}, "schedule"},
		{"every 15 min to 12 h", JobFiles, protectSet{Schedule: `{"kind":"interval","every_minutes":15}`}, protectSet{Schedule: `{"kind":"interval","every_minutes":720}`}, "schedule"},
		{"interval limited to hours", JobFiles, protectSet{Schedule: `{"kind":"interval","every_minutes":60}`}, protectSet{Schedule: `{"kind":"interval","every_minutes":60,"from_hour":8,"to_hour":9}`}, "schedule"},
		{"one more time a day", JobFiles, protectSet{Schedule: daily}, protectSet{Schedule: `{"kind":"daily","times":["21:00","09:00"],"days":[1,2,3,4,5]}`}, ""},
		{"another time", JobFiles, protectSet{Schedule: daily}, protectSet{Schedule: `{"kind":"daily","times":["23:00"],"days":[1,2,3,4,5]}`}, ""},
		{"window added", JobFiles, protectSet{}, protectSet{Window: &startWindow{From: 22, To: 23}}, "window"},
		{"window narrowed", JobFiles, protectSet{Window: &startWindow{From: 22, To: 6}}, protectSet{Window: &startWindow{From: 22, To: 2}}, "window"},
		{"window widened", JobFiles, protectSet{Window: &startWindow{From: 22, To: 2}}, protectSet{Window: &startWindow{From: 20, To: 6}}, ""},
		{"window removed", JobFiles, protectSet{Window: &startWindow{From: 22, To: 2}}, protectSet{}, ""},
		// 0.72 review R2-1: Microsoft 365, NAS and SQL Server.
		{"M365 account excluded", JobM365, protectSet{M365: &m365Scope{}}, protectSet{M365: &m365Scope{ExcludeUsers: []string{"ceo@x"}}}, "m365"},
		{"M365 OneDrive of an account left out", JobM365, protectSet{M365: &m365Scope{}}, protectSet{M365: &m365Scope{ExcludeOneDrive: []string{"ceo@x"}}}, "m365"},
		{"M365 exclusion taken back", JobM365, protectSet{M365: &m365Scope{ExcludeUsers: []string{"ceo@x"}}}, protectSet{M365: &m365Scope{}}, ""},
		{"M365 mail off", JobM365, protectSet{M365: &m365Scope{}}, protectSet{M365: &m365Scope{NoMail: true}}, "m365"},
		{"M365 OneDrive off", JobM365, protectSet{M365: &m365Scope{}}, protectSet{M365: &m365Scope{NoOneDrive: true}}, "m365"},
		{"M365 calendar off", JobM365, protectSet{M365: &m365Scope{Calendar: true}}, protectSet{M365: &m365Scope{}}, "m365"},
		{"M365 calendar on", JobM365, protectSet{M365: &m365Scope{}}, protectSet{M365: &m365Scope{Calendar: true}}, ""},
		{"M365 SharePoint off", JobM365, protectSet{M365: &m365Scope{SharePoint: true}}, protectSet{M365: &m365Scope{}}, "m365"},
		{"M365 all sites to a list", JobM365, protectSet{M365: &m365Scope{SharePoint: true}}, protectSet{M365: &m365Scope{SharePoint: true, Sites: []string{"hr"}}}, "m365"},
		{"M365 site removed", JobM365, protectSet{M365: &m365Scope{SharePoint: true, Sites: []string{"hr", "it"}}}, protectSet{M365: &m365Scope{SharePoint: true, Sites: []string{"hr"}}}, "m365"},
		{"M365 site excluded", JobM365, protectSet{M365: &m365Scope{SharePoint: true}}, protectSet{M365: &m365Scope{SharePoint: true, ExcludeSites: []string{"hr"}}}, "m365"},
		{"NAS another share", JobNAS, protectSet{NASURL: "smb://nas/docs"}, protectSet{NASURL: "smb://nas/empty"}, "nas_url"},
		{"NAS same share", JobNAS, protectSet{NASURL: "smb://nas/docs"}, protectSet{NASURL: "smb://nas/docs"}, ""},
		{"SQL system databases off", JobSQL, protectSet{SQLSystem: true}, protectSet{SQLSystem: false}, "sql_system"},
		{"SQL system databases on", JobSQL, protectSet{}, protectSet{SQLSystem: true}, ""},
		// 0.73: a Proxmox replica switched off.
		{"replica off", JobVM, protectSet{Paths: []string{"*"}, Replica: &replicaTarget{Agent: 4}}, protectSet{Paths: []string{"*"}}, "replica"},
		{"replica on", JobVM, protectSet{Paths: []string{"*"}}, protectSet{Paths: []string{"*"}, Replica: &replicaTarget{Agent: 4}}, ""},
		// 0.73 second review R73-5: another node or storage leaves the kept
		// replica behind.
		{"replica to another node", JobVM, protectSet{Replica: &replicaTarget{Agent: 4}}, protectSet{Replica: &replicaTarget{Agent: 5, Storage: "fast"}}, "replica"},
		{"replica to another storage", JobVM, protectSet{Replica: &replicaTarget{Agent: 4, Storage: "local-zfs"}}, protectSet{Replica: &replicaTarget{Agent: 4, Storage: "fast"}}, "replica"},
		// 0.80 S9: starts outside the window, another database server or
		// tenant, log backups, open files.
		{"interval outside a moved window", JobFiles, protectSet{Schedule: `{"kind":"interval","every_minutes":60,"from_hour":8,"to_hour":18}`, Window: &startWindow{From: 8, To: 18}},
			protectSet{Schedule: `{"kind":"interval","every_minutes":60,"from_hour":8,"to_hour":18}`, Window: &startWindow{From: 19, To: 5}}, "window"},
		{"interval moved outside the window", JobFiles, protectSet{Schedule: `{"kind":"interval","every_minutes":60,"from_hour":8,"to_hour":18}`, Window: &startWindow{From: 8, To: 18}},
			protectSet{Schedule: `{"kind":"interval","every_minutes":60,"from_hour":0,"to_hour":7}` + " ", Window: &startWindow{From: 8, To: 18}}, "schedule"},
		{"more runs, all outside the window", JobFiles, protectSet{Schedule: `{"kind":"interval","every_minutes":60,"from_hour":8,"to_hour":10}`, Window: &startWindow{From: 8, To: 18}},
			protectSet{Schedule: `{"kind":"interval","every_minutes":15,"from_hour":0,"to_hour":7}`, Window: &startWindow{From: 8, To: 18}}, "schedule"},
		{"interval and window moved together", JobFiles, protectSet{Schedule: `{"kind":"interval","every_minutes":60,"from_hour":8,"to_hour":18}`, Window: &startWindow{From: 8, To: 18}},
			protectSet{Schedule: `{"kind":"interval","every_minutes":60,"from_hour":10,"to_hour":20}`, Window: &startWindow{From: 10, To: 20}}, ""},
		{"window of a chained job moved", JobFiles, protectSet{Schedule: chain, Window: &startWindow{From: 22, To: 6}}, protectSet{Schedule: chain, Window: &startWindow{From: 8, To: 18}}, "window"},
		{"daily and a narrower window moved together", JobFiles, protectSet{Schedule: daily, Window: &startWindow{From: 20, To: 6}},
			protectSet{Schedule: `{"kind":"daily","times":["09:00"],"days":[1,2,3,4,5]}`, Window: &startWindow{From: 8, To: 12}}, "window,schedule"},
		{"monthly on another day", JobFiles, protectSet{Schedule: `{"kind":"monthly","times":["21:00"],"day_of_month":1}`}, protectSet{Schedule: `{"kind":"monthly","times":["21:00"],"day_of_month":28}`}, ""},
		{"SQL another instance", JobSQL, protectSet{SQL: &sqlSource{}}, protectSet{SQL: &sqlSource{Instance: "EMPTY"}}, "sql_server"},
		{"SQL instance in other letters", JobSQL, protectSet{SQL: &sqlSource{Instance: "SQLEXPRESS"}}, protectSet{SQL: &sqlSource{Instance: "sqlexpress"}}, ""},
		{"PostgreSQL default port written out", JobSQL, protectSet{SQL: &sqlSource{Engine: "postgres"}}, protectSet{SQL: &sqlSource{Engine: "postgres", Instance: "5432"}}, ""},
		{"SQL another engine", JobSQL, protectSet{SQL: &sqlSource{}}, protectSet{SQL: &sqlSource{Engine: "mysql"}}, "sql_server"},
		{"SQL another instance with its databases", JobSQL, protectSet{Paths: []string{"shop"}, SQL: &sqlSource{LogMinutes: 15}}, protectSet{Paths: []string{"shop", "x"}, SQL: &sqlSource{Instance: "B", LogMinutes: 5}}, "sql_server,sql_logs,paths"},
		{"SQL log backups off", JobSQL, protectSet{SQL: &sqlSource{LogMinutes: 15}}, protectSet{SQL: &sqlSource{}}, "sql_logs"},
		{"SQL log backups less often", JobSQL, protectSet{SQL: &sqlSource{LogMinutes: 15}}, protectSet{SQL: &sqlSource{LogMinutes: 60}}, "sql_logs"},
		{"SQL log backups more often", JobSQL, protectSet{SQL: &sqlSource{LogMinutes: 60}}, protectSet{SQL: &sqlSource{LogMinutes: 15}}, ""},
		{"SQL log backups on", JobSQL, protectSet{SQL: &sqlSource{}}, protectSet{SQL: &sqlSource{LogMinutes: 15}}, ""},
		{"M365 another tenant", JobM365, protectSet{M365App: &m365App{Tenant: "a", Client: "c"}}, protectSet{M365App: &m365App{Tenant: "b", Client: "c"}}, "m365_app"},
		{"M365 another tenant with its accounts", JobM365, protectSet{Paths: []string{}, M365: &m365Scope{}, M365App: &m365App{Tenant: "a"}},
			protectSet{Paths: []string{"x@b"}, M365: &m365Scope{Calendar: true}, M365App: &m365App{Tenant: "b"}}, "m365,m365_app,paths"},
		{"NAS another share with its folders", JobNAS, protectSet{Paths: []string{"a"}, NASURL: "smb://nas/docs"}, protectSet{Paths: []string{"a", "b"}, NASURL: "smb://nas/other"}, "nas_url,paths"},
		{"M365 another app", JobM365, protectSet{M365App: &m365App{Tenant: "a", Client: "c"}}, protectSet{M365App: &m365App{Tenant: "A", Client: "d"}}, ""},
		{"GWS Gmail off", JobGWS, protectSet{GWS: &gwsScope{}}, protectSet{GWS: &gwsScope{NoGmail: true}}, "gws"},
		{"GWS Spam and Trash off", JobGWS, protectSet{GWS: &gwsScope{SpamTrash: true}}, protectSet{GWS: &gwsScope{}}, "gws"},
		{"GWS more parts", JobGWS, protectSet{GWS: &gwsScope{NoDrive: true}}, protectSet{GWS: &gwsScope{Calendar: true, SharedDrives: true}}, ""},
		{"GWS all shared drives to a list", JobGWS, protectSet{GWS: &gwsScope{SharedDrives: true}}, protectSet{GWS: &gwsScope{SharedDrives: true, DriveIDs: []string{"d1"}}}, "gws"},
		{"GWS shared drive excluded", JobGWS, protectSet{GWS: &gwsScope{SharedDrives: true}}, protectSet{GWS: &gwsScope{SharedDrives: true, ExcludeDriveIDs: []string{"d1"}}}, "gws"},
		{"GWS account excluded", JobGWS, protectSet{GWS: &gwsScope{}}, protectSet{GWS: &gwsScope{ExcludeUsers: []string{"a@b.c"}}}, "gws"},
		{"GWS Drive of an account left out", JobGWS, protectSet{GWS: &gwsScope{}}, protectSet{GWS: &gwsScope{ExcludeDrive: []string{"a@b.c"}}}, "gws"},
		{"GWS all accounts to a list", JobGWS, protectSet{Paths: []string{}}, protectSet{Paths: []string{"a@b.c"}}, "paths"},
		{"GWS another service account", JobGWS, protectSet{GWSApp: &gwsApp{Admin: "x@a.com", Client: "1"}}, protectSet{GWSApp: &gwsApp{Admin: "y@a.com", Client: "2"}}, ""},
		{"GWS another domain with its accounts", JobGWS, protectSet{Paths: []string{}, GWS: &gwsScope{}, GWSApp: &gwsApp{Admin: "x@a.com", Client: "1"}},
			protectSet{Paths: []string{"u@b.com"}, GWS: &gwsScope{Calendar: true}, GWSApp: &gwsApp{Admin: "x@b.com", Client: "2"}}, "gws,gws_app,paths"},
		{"VSS disabled", JobFiles, protectSet{}, protectSet{Consistency: consistency{VSS: "disabled"}}, "consistency"},
		{"VSS required", JobFiles, protectSet{}, protectSet{Consistency: consistency{VSS: "required"}}, ""},
		{"no longer application-consistent", JobVM, protectSet{Consistency: consistency{AppConsistent: true}}, protectSet{}, "consistency"},
		{"VMware without quiescing", JobVM, protectSet{}, protectSet{Consistency: consistency{NoQuiesce: true}}, "consistency"},
		{"replica unchanged", JobVM, protectSet{Replica: &replicaTarget{Agent: 4, Storage: "fast"}}, protectSet{Replica: &replicaTarget{Agent: 4, Storage: "fast"}}, ""},
	} {
		held, _ := weakens(c.kind, c.old, c.cur)
		if got := strings.Join(held, ","); got != c.want {
			t.Errorf("%s: held %q, want %q", c.name, got, c.want)
		}
	}
}

// S9: the new settings stay as they were until the approval, which carries
// them out; a job changed meanwhile is refused.
func TestHoldWeakenedServerAndLogs(t *testing.T) {
	old := Job{Kind: JobSQL, Name: "db", Paths: []string{}, Excludes: []string{}, Options: JobOptions{SQLInstance: "PROD", SQLLogMinutes: 15}}
	cur := old
	cur.Name, cur.Options.SQLInstance, cur.Options.SQLLogMinutes = "db2", "EMPTY", 0
	c, ok := holdWeakened(old, &cur)
	if !ok || cur.Options.SQLInstance != "PROD" || cur.Options.SQLLogMinutes != 15 || cur.Name != "db2" {
		t.Fatalf("saved now: %+v (%v)", cur.Options, c.Held)
	}
	b, _ := json.Marshal(c)
	var stored jobChange
	if err := json.Unmarshal(b, &stored); err != nil {
		t.Fatal(err)
	}
	j := cur
	if err := applyHeld(&j, stored); err != nil || j.Options.SQLInstance != "EMPTY" || j.Options.SQLLogMinutes != 0 {
		t.Errorf("approved: %+v %v", j.Options, err)
	}
	j = cur
	j.Options.SQLLogMinutes = 5
	if err := applyHeld(&j, stored); err == nil {
		t.Error("overwrote a newer edit")
	}

	old = Job{Kind: JobM365, Name: "m", Options: JobOptions{M365Tenant: "a", M365Client: "c", M365Secret: "enc", VSSMode: "required"}}
	cur = old
	cur.Options.M365Tenant, cur.Options.M365Client, cur.Options.M365Secret, cur.Options.VSSMode = "b", "d", "topsecret", ""
	c, _ = holdWeakened(old, &cur)
	if cur.Options.M365Tenant != "a" || cur.Options.M365Client != "c" || cur.Options.M365Secret != "enc" || cur.Options.VSSMode != "required" {
		t.Errorf("saved now: %+v", cur.Options)
	}
	if b, _ := json.Marshal(c); strings.Contains(string(b), "topsecret") {
		t.Error("the request holds the secret")
	}
	if err := applyHeld(&cur, c); err != nil || cur.Options.M365Tenant != "b" || cur.Options.M365Client != "d" || cur.Options.VSSMode != "" {
		t.Errorf("approved: %+v %v", cur.Options, err)
	}
}

// S9: a job for several agents compares every setting a single job does.
func TestGroupWeakened(t *testing.T) {
	old := JobGroup{Kind: JobVM, Scope: GroupHVCluster, Paths: []string{"*"}, Options: JobOptions{AppConsistent: true}}
	cur := old
	cur.Options.AppConsistent, cur.Options.ExcludeDisks = false, []string{"*-data.vhdx"}
	held, _ := weakens(old.Kind, groupProtect(old), groupProtect(cur))
	if got := strings.Join(held, ","); got != "consistency,exclude_disks" {
		t.Errorf("held %q", got)
	}
	for _, c := range []struct {
		old, cur string
		want     bool
	}{{GroupAll, GroupAgents, true}, {GroupAll, GroupWindows, true}, {GroupWindows, GroupAll, false}, {GroupAgents, GroupWindows, false}, {GroupLinux, GroupLinux, false}} {
		if got := scopeNarrowed(JobGroup{Scope: c.old}, JobGroup{Scope: c.cur}); got != c.want {
			t.Errorf("%s to %s: narrowed %v", c.old, c.cur, got)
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

// 0.72 review R2-1: M365 accounts excluded and another NAS share wait for
// the second user; the NAS account stays with the share until then.
func TestHoldWeakenedM365NAS(t *testing.T) {
	old := Job{Kind: JobM365, Name: "m365", Options: JobOptions{M365Calendar: true}}
	cur := old
	cur.Name = "tenant"
	cur.Options.M365ExcludeUsers = []string{"a@x", "b@x"}
	cur.Options.M365Calendar = false
	c, ok := holdWeakened(old, &cur)
	if !ok || strings.Join(c.Held, ",") != "m365" || len(c.Reasons) != 2 {
		t.Fatalf("held %v %v %+v", c.Held, ok, c.Reasons)
	}
	if len(cur.Options.M365ExcludeUsers) != 0 || !cur.Options.M365Calendar || cur.Name != "tenant" {
		t.Errorf("saved now: %+v %q", cur.Options, cur.Name)
	}
	if c.After.M365 == nil || strings.Join(c.After.M365.ExcludeUsers, ",") != "a@x,b@x" {
		t.Errorf("request: %+v", c.After.M365)
	}

	nas := Job{Kind: JobNAS, Name: "nas", Options: JobOptions{NASURL: "smb://nas/docs", NASUser: "bob", NASPassword: "enc-old"}}
	cur = nas
	cur.Options.NASURL, cur.Options.NASUser, cur.Options.NASPassword = "smb://other/x", "eve", "new"
	c, ok = holdWeakened(nas, &cur)
	if !ok || strings.Join(c.Held, ",") != "nas_url" {
		t.Fatalf("NAS held %v %v", c.Held, ok)
	}
	if o := cur.Options; o.NASURL != "smb://nas/docs" || o.NASUser != "bob" || o.NASPassword != "enc-old" {
		t.Errorf("NAS saved now: %+v", o)
	}
	if b, _ := json.Marshal(c); strings.Contains(string(b), "new") || strings.Contains(string(b), "enc-old") {
		t.Errorf("request holds a password: %s", b)
	}
	// Approved: the old server's account never goes to the other one.
	approved := cur
	if err := applyHeld(&approved, c); err != nil {
		t.Fatal(err)
	}
	if o := approved.Options; o.NASURL != "smb://other/x" || o.NASUser != "" || o.NASPassword != "" {
		t.Errorf("NAS after the approval: %+v", o)
	}
	share := nas
	share.Options.NASURL = "smb://NAS/other"
	cur = share
	if c, ok = holdWeakened(nas, &cur); !ok {
		t.Fatal("another share of the same server not held")
	}
	if err := applyHeld(&cur, c); err != nil || cur.Options.NASPassword != "enc-old" {
		t.Errorf("another share of the same server lost its account: %+v %v", cur.Options, err)
	}
}

// 0.72 review R2-2: a chained job moved behind a job that never starts by
// itself waits for the second user.
func TestHoldWeakenedChainToIdleJob(t *testing.T) {
	idle := func(id int64) bool { return id == 9 }
	old := Job{Kind: JobFiles, Name: "c", Schedule: `{"kind":"chain","after_job":3}`}
	cur := old
	cur.Schedule = `{"kind":"chain","after_job":9}`
	c, ok := holdWeakenedIdle(old, &cur, idle)
	if !ok || strings.Join(c.Held, ",") != "schedule" || cur.Schedule != old.Schedule {
		t.Fatalf("held %v %v, saved %s", c.Held, ok, cur.Schedule)
	}
	if c.Reasons[0].Format != "Runs only after a job that does not start by itself from now on" {
		t.Errorf("reason %q", c.Reasons[0].Format)
	}
	// 0.78 F1: any other job to follow waits too.
	cur.Schedule = `{"kind":"chain","after_job":4}`
	if c, ok := holdWeakenedIdle(old, &cur, idle); !ok || c.Reasons[0].Format != "Runs only after another job from now on" {
		t.Errorf("chain to a running job: held %v %+v", ok, c.Reasons)
	}
}

// 0.73: a Proxmox replica switched off waits for the second user; the
// approval switches it off, unless the replica was changed meanwhile.
func TestHoldWeakenedReplicaOff(t *testing.T) {
	old := Job{Kind: JobVM, Name: "pve", Paths: []string{"*"}, Options: JobOptions{ReplicaAgentID: 4, ReplicaStorage: "local-zfs"}}
	cur := old
	cur.Name = "proxmox"
	cur.Options.ReplicaAgentID, cur.Options.ReplicaStorage = 0, ""
	c, ok := holdWeakened(old, &cur)
	if !ok || strings.Join(c.Held, ",") != "replica" || len(c.Reasons) != 1 || c.Reasons[0].Format != "No replicas are kept from now on" {
		t.Fatalf("held %v %v %+v", c.Held, ok, c.Reasons)
	}
	if o := cur.Options; o.ReplicaAgentID != 4 || o.ReplicaStorage != "local-zfs" || cur.Name != "proxmox" {
		t.Errorf("saved now: %+v %q", o, cur.Name)
	}
	// The request survives the payload's JSON round trip.
	b, _ := json.Marshal(c)
	var got jobChange
	if err := json.Unmarshal(b, &got); err != nil || got.Before.Replica == nil || got.After.Replica != nil {
		t.Fatalf("payload %s: %v", b, err)
	}

	saved := cur
	if err := applyHeld(&saved, got); err != nil {
		t.Fatal(err)
	}
	if saved.Options.ReplicaAgentID != 0 || saved.Options.ReplicaStorage != "" || saved.Name != "proxmox" {
		t.Errorf("approved: %+v", saved.Options)
	}

	// Moved to another node meanwhile: the approval is refused.
	moved := cur
	moved.Options.ReplicaAgentID = 5
	if err := applyHeld(&moved, got); err != errJobChangedMeanwhile {
		t.Errorf("stale request: %v", err)
	}
}

// 0.73 second review R73-5: a replica moved to another node or storage
// waits for the second user too (the replica kept so far is no longer
// updated); the approval moves it.
func TestHoldWeakenedReplicaMoved(t *testing.T) {
	old := Job{Kind: JobVM, Name: "pve", Paths: []string{"*"}, Options: JobOptions{ReplicaAgentID: 4, ReplicaStorage: "local-zfs"}}
	cur := old
	cur.Options.ReplicaAgentID, cur.Options.ReplicaStorage = 5, "fast"
	c, ok := holdWeakened(old, &cur)
	if !ok || strings.Join(c.Held, ",") != "replica" || len(c.Reasons) != 1 || c.Reasons[0].Format != "Replicas are kept on another node or storage from now on" {
		t.Fatalf("held %v %v %+v", c.Held, ok, c.Reasons)
	}
	if o := cur.Options; o.ReplicaAgentID != 4 || o.ReplicaStorage != "local-zfs" {
		t.Errorf("saved now: %+v", o)
	}
	b, _ := json.Marshal(c)
	var got jobChange
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	saved := cur
	if err := applyHeld(&saved, got); err != nil {
		t.Fatal(err)
	}
	if saved.Options.ReplicaAgentID != 5 || saved.Options.ReplicaStorage != "fast" {
		t.Errorf("approved: %+v", saved.Options)
	}
}
