package server_test

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/pve"
	"github.com/max-zit/backupzit/internal/server"
)

// vmRun records a VM backup of guest 100 made by agent.
func (x *sourceEnv) vmRun(t *testing.T, agent int64, name string) int64 {
	t.Helper()
	var id int64
	if err := x.pool.QueryRow(x.ctx, `INSERT INTO runs(agent_id, kind, status, repo_url, target_id, snapshot_id, source_kind, details)
		SELECT $1,'vm-backup','success','sftp://bk@192.0.2.1/a/'||repo_dir,$2,'ab','vm',$3 FROM agents WHERE id=$1 RETURNING id`,
		agent, x.target, `{"guests":[{"vmid":100,"type":"qemu","name":"`+name+`","platform":"proxmox","disks":1,"size":10}]}`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (x *sourceEnv) inventory(t *testing.T, agent int64, node string, cluster bool, names ...string) {
	t.Helper()
	inv := pve.Inventory{Platform: "proxmox", Node: node, Cluster: cluster}
	for i, n := range names {
		inv.Guests = append(inv.Guests, pve.Guest{VMID: 100 + i, Name: n, Type: "qemu", Node: node})
	}
	b, _ := json.Marshal(inv)
	x.exec(t, `UPDATE agents SET hypervisor=$2 WHERE id=$1`, agent, b)
}

var srcLink = regexp.MustCompile(`href="(/restore\?type=[a-z]+&amp;src=[^"]*)"><b>`)

// sources are the links of the wizard's second step.
func (x *sourceEnv) sources(t *testing.T, typ string) []string {
	t.Helper()
	_, _, p := x.admin.do("GET", "/restore?type="+typ, nil)
	var out []string
	for _, m := range srcLink.FindAllStringSubmatch(p, -1) {
		out = append(out, strings.ReplaceAll(m[1], "&amp;", "&"))
	}
	return out
}

// C3: VM 100 of one Proxmox VE host is not VM 100 of another; one that moves
// between the nodes of a cluster stays one source.
func TestWizardSeparatesHosts(t *testing.T) {
	x := newSourceEnv(t)
	const os = "Debian GNU/Linux 13"
	single, other := x.enroll(t, "pve", os, "0.80.0"), x.enroll(t, "pve", os, "0.80.0")
	n1, n2 := x.enroll(t, "node1", os, "0.80.0"), x.enroll(t, "node2", os, "0.80.0")
	x.inventory(t, single, "pve", false, "web")
	x.inventory(t, other, "pve", false, "web")
	x.inventory(t, n1, "node1", true, "db", "mail", "dc")
	x.inventory(t, n2, "node2", true, "db", "mail", "dc", "new")
	a, b := x.vmRun(t, single, "web"), x.vmRun(t, other, "web")
	c, d := x.vmRun(t, n1, "db"), x.vmRun(t, n2, "db")
	links := x.sources(t, "vm")
	if len(links) != 3 {
		t.Fatalf("sources %q, want the VMs of two hosts and of the cluster", links)
	}
	for _, l := range links {
		_, _, p := x.admin.do("GET", l, nil)
		var has []int64
		for _, id := range []int64{a, b, c, d} {
			if strings.Contains(p, fmt.Sprintf(`href="/runs/%d"`, id)) {
				has = append(has, id)
			}
		}
		switch got := fmt.Sprint(has); got {
		case fmt.Sprint([]int64{a}), fmt.Sprint([]int64{b}):
		case fmt.Sprint([]int64{c, d}):
			if !strings.Contains(p, "<td>db</td><td>node1</td>") || !strings.Contains(p, "<td>db</td><td>node2</td>") {
				t.Error("step 3 does not show guest and host")
			}
		default:
			t.Errorf("%s: restore points %s", l, got)
		}
	}
	// A link from before 0.81 (also from a bookmark) goes to its run's VM.
	if _, _, p := x.admin.do("GET", fmt.Sprintf("/restore?type=vm&src=vm:proxmox:100&run=%d", b), nil); !strings.Contains(p, `name="vmid"`) {
		t.Error("the link with a run does not open the options")
	}
	if _, _, p := x.admin.do("GET", "/restore?type=vm&src=vm:proxmox:100", nil); !strings.Contains(p, "Which VM or container?") {
		t.Error("an ambiguous link picked a VM")
	}
}

// C3: databases of the same name in different engines on one computer.
func TestWizardSeparatesEngines(t *testing.T) {
	x := newSourceEnv(t)
	for _, engine := range []string{"postgres", "mysql"} {
		x.exec(t, `INSERT INTO runs(agent_id, kind, status, repo_url, target_id, snapshot_id, source_kind, details) VALUES($1,'sql-backup','success','sftp://x/a',$2,'ab','sql',$3)`,
			x.agent, x.target, `{"sql":{"engine":"`+engine+`","kind":"full","databases":[{"name":"shop:R&D","size":5}]}}`)
	}
	links := x.sources(t, "sql")
	if len(links) != 2 {
		t.Fatalf("sources %q, want one per engine", links)
	}
	for _, l := range links {
		_, _, p := x.admin.do("GET", l, nil)
		m := regexp.MustCompile(`href="(/restore\?type=sql[^"]*run=\d+)"><b>`).FindAllStringSubmatch(p, -1)
		if len(m) != 1 {
			t.Fatalf("%s: %d restore points", l, len(m))
		}
		if _, _, p := x.admin.do("GET", strings.ReplaceAll(m[0][1], "&amp;", "&"), nil); !strings.Contains(p, "shop:R&amp;D") || !strings.Contains(p, "<b>") {
			t.Errorf("%s: the options step lost the database", m[0][1])
		}
	}
}

// C12: the wizard says that it lists the newest restore points only, and the
// older ones can be reached.
func TestWizardOlderPoints(t *testing.T) {
	x := newSourceEnv(t)
	defer server.SetMaxWizardPoints(2)()
	old := x.job(t, server.Job{Kind: server.JobFiles, Name: "archive", Paths: []string{"/old"}})
	first := x.done(t, old)
	busy := x.job(t, server.Job{Kind: server.JobFiles, Name: "busy", Paths: []string{"/srv"}})
	for range 2 {
		x.done(t, busy)
	}
	_, _, p := x.admin.do("GET", "/restore?type=files", nil)
	if !strings.Contains(p, "Only the newest 2 restore points") || strings.Contains(p, "archive") {
		t.Fatal("the page does not say that older restore points are left out")
	}
	m := regexp.MustCompile(`href="(/restore\?before=[^"]*)"`).FindStringSubmatch(p)
	if m == nil {
		t.Fatal("no link to the older restore points")
	}
	older := strings.ReplaceAll(m[1], "&amp;", "&")
	if _, _, p = x.admin.do("GET", older, nil); !strings.Contains(p, "archive") || strings.Contains(p, "busy") || !strings.Contains(p, "Back to the newest") {
		t.Fatalf("%s does not list the older ones", older)
	}
	l := srcLink.FindStringSubmatch(p)
	if l == nil {
		t.Fatal("no source")
	}
	u, _ := url.Parse(strings.ReplaceAll(l[1], "&amp;", "&"))
	if _, _, p = x.admin.do("GET", fmt.Sprintf("%s&run=%d", u, first), nil); !strings.Contains(p, `value="folder"`) || !strings.Contains(p, "before=") {
		t.Error("an older restore point cannot be chosen")
	}
	// With room for all of them the page says nothing.
	server.SetMaxWizardPoints(3)
	if _, _, p = x.admin.do("GET", "/restore?type=files", nil); strings.Contains(p, "Only the newest") {
		t.Error("the note is shown although all restore points are listed")
	}
}
