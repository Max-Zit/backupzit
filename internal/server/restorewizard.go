package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
)

// The restore wizard guides through: what to restore → which machine, job
// or VM → which restore point → restore options. Every step is a plain GET
// page, so steps can be bookmarked and the browser's back button works; the
// options step submits the same forms as the run page.

// restoreType is one choice of the wizard's first step.
type restoreType struct {
	Key, Title, Desc, Icon string
	// Count is the number of restore points available for it.
	Count int
}

var restoreTypes = []restoreType{
	{Key: "vm", Title: "Whole VM or container", Desc: "Proxmox VE virtual machines (QEMU) and containers (LXC), Hyper-V and VMware ESXi VMs, as a new guest or in place of the original.", Icon: "vm"},
	{Key: "vmfiles", Title: "Files from a VM or container", Desc: "Browse the disks of a VM backup (NTFS, ext4, XFS, btrfs, LVM) or the files of a Proxmox container, download files or restore them to an agent.", Icon: "folder"},
	{Key: "files", Title: "Files and folders", Desc: "From file backups and Linux system backups, into a folder or to their original location.", Icon: "folder"},
	{Key: "m365", Title: "Microsoft 365", Desc: "Mail (.eml), OneDrive and SharePoint files, events (.ics) and contacts (.vcf) from Microsoft 365 backups: browse and download them, restore them into a folder or put them back into Microsoft 365.", Icon: "folder"},
	{Key: "image", Title: "Disk image / bare metal", Desc: "A Windows disk or its partitions onto a disk, also on different hardware or as a VM, from the recovery ISO.", Icon: "disk"},
	{Key: "imagefiles", Title: "Files from a disk image", Desc: "Browse the NTFS partitions of a disk image and restore single files.", Icon: "folder"},
	{Key: "sql", Title: "Database", Desc: "A SQL Server, PostgreSQL or MySQL/MariaDB database (or a whole PostgreSQL cluster), under a new name or in place, to any point in time covered by log backups.", Icon: "storage"},
	{Key: "system", Title: "Whole Linux system", Desc: "Onto an empty disk or bare metal (Linux recovery ISO), or as a new Proxmox VM (P2V).", Icon: "agents"},
}

// restoreSource is one choice of the second step: a job, or a single VM
// across the VM backup jobs.
type restoreSource struct {
	Key string
	// Alias is the key of the source before 0.81, still in links with a run.
	Alias  string
	Title  string
	Detail string
	// Machine groups the list where Detail says more ("": Detail).
	Machine  string
	Platform string
	Latest   time.Time
	Count    int
	// VMID and DB are what the options step selects within the backup.
	VMID int
	DB   string
}

// restorePoint is one backup the user can restore from.
type restorePoint struct {
	Run    Run
	Size   uint64
	Target string
	// Copy marks backups in a backup copy job (secondary storage).
	Copy bool
	// Guest is the VM within a VM backup.
	Guest string
	// Host is the hypervisor host the VM was backed up on.
	Host string
}

func restoreTypeByKey(k string) (restoreType, bool) {
	for _, t := range restoreTypes {
		if t.Key == k {
			return t, true
		}
	}
	return restoreType{}, false
}

// maxWizardPoints is how many restore points the wizard looks at at once.
var maxWizardPoints = 5000 // a variable for the tests

// ListRestorePoints returns the successful, not expired backups, newest first,
// and failed VM backups that still hold VMs (jobs requiring application-
// consistent checkpoints keep the VMs that had one). At most maxWizardPoints,
// those older than the run before (0: the newest), fewer when they name very
// many guests or databases; more tells whether there are older ones still (C12).
func (s *Store) ListRestorePoints(ctx context.Context, before int64) (runs []Run, more bool, err error) {
	rows, err := s.db.Query(ctx, `SELECT `+runCols+runFrom+` WHERE r.kind = ANY($1) AND COALESCE(r.snapshot_id,'') <> ''
		AND NOT r.expired AND (r.status IN ('success','warning') OR (r.status='failed' AND r.kind='vm-backup'))
		AND ($2=0 OR (r.queued_at, r.id) < (SELECT b.queued_at, b.id FROM runs b WHERE b.id=$2))
		ORDER BY r.queued_at DESC, r.id DESC LIMIT $3`,
		[]string{api.KindBackup, api.KindImageBackup, api.KindVMBackup, api.KindSystemBackup, api.KindCopy, api.KindSQLBackup}, before, maxWizardPoints+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	size := 0
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, false, err
		}
		r = wizardRun(r)
		size += len(r.Details)
		// The page ends at the first one there is no room for, so that none is
		// missing between others; the link to the older ones goes on there.
		if len(runs) == maxWizardPoints || size > maxListBytes && len(runs) > 0 {
			return runs, true, nil
		}
		runs = append(runs, r)
	}
	return runs, false, rows.Err()
}

// wizardEntry is a restore point as one source of one restore type.
type wizardEntry struct {
	src   restoreSource
	point restorePoint
}

// wizardEntries expands the restore points older than the run before (0: the
// newest) into (type, source, point); older is the run to go on from when
// there are more (0: these were the last), n how many runs these are.
func (s *Server) wizardEntries(ctx context.Context, before int64) (out map[string][]wizardEntry, older int64, n int, err error) {
	runs, more, err := s.store.ListRestorePoints(ctx, before)
	if err != nil {
		return nil, 0, 0, err
	}
	if more {
		older = runs[len(runs)-1].ID
	}
	jobs, err := s.store.ListJobs(ctx)
	if err != nil {
		return nil, 0, 0, err
	}
	targets, err := s.store.ListTargets(ctx)
	if err != nil {
		return nil, 0, 0, err
	}
	hosts, err := s.store.pveScopes(ctx)
	if err != nil {
		return nil, 0, 0, err
	}
	jobByID := map[int64]Job{}
	for _, j := range jobs {
		jobByID[j.ID] = j
	}
	targetName := map[int64]string{}
	for _, t := range targets {
		targetName[t.ID] = t.Name
	}
	out = map[string][]wizardEntry{}
	for _, run := range runs {
		p := restorePoint{Run: run, Target: run.RepoURL}
		if run.TargetID != nil && targetName[*run.TargetID] != "" {
			p.Target = targetName[*run.TargetID]
		}
		var st repo.SnapshotStats
		if json.Unmarshal(run.Stats, &st) == nil {
			p.Size = st.Bytes
			if run.Kind != api.KindBackup && run.Kind != api.KindSystemBackup {
				p.Size = st.BytesRead
			}
		}
		// A job's backups are one source; runs of deleted jobs are grouped
		// by machine.
		src := restoreSource{Key: "agent:" + strconv.FormatInt(run.AgentID, 10), Title: run.Hostname, Detail: "backups of a deleted job"}
		if run.JobID == nil && run.JobName != nil { // job of a removed agent, or a deleted or imported (#154) one of an agent
			src = restoreSource{Key: "agent:" + strconv.FormatInt(run.AgentID, 10) + ":" + *run.JobName, Title: *run.JobName, Detail: run.Hostname}
			if run.AgentRemoved {
				src.Detail += " (removed agent)"
			}
		}
		// What the backup holds: kept with the run, so also without the job.
		holds := run.SourceKind
		if holds == "" {
			holds = reportedKind(run)
		}
		host, dataAgent := run.Hostname, run.AgentID
		if run.JobID != nil {
			j := jobByID[*run.JobID]
			if run.SourceKind == "" && j.Kind != JobCopy {
				holds = j.Kind
			}
			src = restoreSource{Key: "job:" + strconv.FormatInt(*run.JobID, 10), Title: deref(run.JobName), Detail: run.Hostname}
			if run.Kind == api.KindCopy {
				// Copies are restore points of the source job.
				srcJob, ok := jobByID[derefID(j.SourceJobID)]
				if !ok {
					continue
				}
				holds, host, dataAgent = srcJob.Kind, srcJob.Hostname, srcJob.AgentID
				src = restoreSource{Key: "job:" + strconv.FormatInt(srcJob.ID, 10), Title: srcJob.Name, Detail: srcJob.Hostname}
			}
		} else if run.Kind == api.KindCopy {
			// The repository folder names the computer the data came from.
			if h, ok := hosts.byFolder[repoFolder(run.RepoURL)]; ok {
				host, dataAgent = h.name, h.id
			}
		}
		if run.Kind == api.KindCopy {
			// Only copies of file, Linux system and VM backups are restored
			// in the console; one of unknown content on its run page (K1).
			switch holds {
			case JobFiles, JobNAS, JobM365, JobSystem:
			case JobVM:
				if vmDetails(run) == nil {
					continue // copied before copies listed their guests
				}
			default:
				continue
			}
			p.Copy = true
		}
		add := func(typ string, src restoreSource, p restorePoint) {
			out[typ] = append(out[typ], wizardEntry{src: src, point: p})
		}
		kind := run.Kind
		if kind == api.KindCopy {
			// A copy restores like what it copied.
			kind = api.KindBackup
			if vmDetails(run) != nil {
				kind = api.KindVMBackup
			} else if holds == JobSystem {
				kind = api.KindSystemBackup // #167
			}
		}
		switch kind {
		case api.KindBackup:
			if holds == JobM365 {
				add("m365", src, p)
			} else {
				add("files", src, p)
			}
		case api.KindSQLBackup:
			d := sqlDetails(run)
			if d == nil {
				continue
			}
			server := "SQL Server " + d.Instance
			switch {
			case d.Engine == "postgres":
				server = "PostgreSQL"
			case d.Engine == "mysql":
				server = "MySQL/MariaDB"
			case d.Instance == "":
				server = "SQL Server default instance"
			}
			for _, db := range d.Databases {
				title := db.Name
				switch db.Name {
				case "(globals)":
					continue
				case "(cluster)":
					title = "Whole PostgreSQL cluster"
				}
				gp := p
				gp.Guest, gp.Size = title, db.Size
				old := run.Hostname + ":" + d.Instance + ":" + db.Name
				add("sql", restoreSource{Key: "sql:" + cmp.Or(d.Engine, "mssql") + ":" + old, Alias: "sql:" + old, Title: title,
					Detail: server + " on " + run.Hostname, Machine: run.Hostname, DB: db.Name}, gp)
			}
		case api.KindSystemBackup:
			add("files", src, p)
			add("system", src, p)
		case api.KindImageBackup:
			add("image", src, p)
		browse:
			for _, img := range imageDetails(run) {
				for _, part := range img.Partitions {
					if part.Included && part.FileSystem == "NTFS" {
						add("imagefiles", src, p)
						break browse
					}
				}
			}
		case api.KindVMBackup:
			d := vmDetails(run)
			if d == nil {
				continue
			}
			for _, g := range d.Guests {
				platform := g.Platform
				if platform == "" {
					platform = "proxmox"
				}
				title := g.Name
				if platform == "proxmox" {
					title = fmt.Sprintf("%d — %s", g.VMID, g.Name)
				}
				kind := "VM"
				switch {
				case g.Type == "lxc":
					kind = "container (LXC)"
				case platform == "proxmox":
					kind = "VM (QEMU)"
				}
				// Hyper-V and VMware numbers are made from the VM's own ID; those
				// of Proxmox VE repeat from one host or cluster to the next (C3).
				key := fmt.Sprintf("vm:%s:%d", platform, g.VMID)
				vs := restoreSource{Key: key, Alias: key, Title: title,
					Detail: fmt.Sprintf("%s on %s", kind, host), Machine: host, Platform: platformLabel(platform), VMID: g.VMID}
				if platform == "proxmox" {
					vs.Key = fmt.Sprintf("vm:%s:%d:%d", platform, hosts.scope(dataAgent), g.VMID)
				}
				if run.AgentRemoved && !p.Copy {
					vs.Detail += " (removed agent)"
				}
				gp := p
				gp.Guest, gp.Host = g.Name, host
				gp.Size = g.Size
				add("vm", vs, gp)
				add("vmfiles", vs, gp)
			}
		}
	}
	return out, older, len(runs), nil
}

func derefID(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func (s *Server) handleRestoreWizard(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	q := r.URL.Query()
	before, _ := strconv.ParseInt(q.Get("before"), 10, 64)
	entries, older, n, err := s.wizardEntries(ctx, max(before, 0))
	if err != nil {
		s.serverError(w, err)
		return
	}
	data := map[string]any{"Step": 1, "Before": max(before, 0), "Older": older, "Limit": n}
	page := pageData{Title: "Restore", Nav: "restore", User: user, Data: data}

	// Step 1: what to restore.
	types := make([]restoreType, len(restoreTypes))
	copy(types, restoreTypes)
	for i := range types {
		seen := map[int64]bool{}
		for _, e := range entries[types[i].Key] {
			if !seen[e.point.Run.ID] {
				seen[e.point.Run.ID] = true
				types[i].Count++
			}
		}
	}
	data["Types"] = types
	typ, ok := restoreTypeByKey(q.Get("type"))
	if !ok {
		s.render(w, r, "restore", page)
		return
	}
	data["Type"], data["Step"] = typ, 2

	// Step 2: which job, machine or VM.
	bySrc := map[string]*restoreSource{}
	var sources []*restoreSource
	for _, e := range entries[typ.Key] {
		src, ok := bySrc[e.src.Key]
		if !ok {
			c := e.src
			src = &c
			bySrc[c.Key] = src
			sources = append(sources, src)
		}
		src.Count++
		if t := e.point.Run.QueuedAt; t.After(src.Latest) {
			src.Latest = t
		}
	}
	sort.SliceStable(sources, func(i, j int) bool { return strings.ToLower(sources[i].Title) < strings.ToLower(sources[j].Title) })
	data["Sources"] = sources
	runID, _ := strconv.ParseInt(q.Get("run"), 10, 64)
	srcKey := wizardSource(entries[typ.Key], q.Get("src"), runID)
	src, ok := bySrc[srcKey]
	if !ok {
		s.render(w, r, "restore", page)
		return
	}
	data["Source"], data["Step"] = src, 3

	// Step 3: which restore point.
	var points []restorePoint
	for _, e := range entries[typ.Key] {
		if e.src.Key == srcKey {
			points = append(points, e.point)
		}
	}
	data["Points"] = points
	vmid := src.VMID
	data["VMID"] = vmid
	var point *restorePoint
	for i := range points {
		if points[i].Run.ID == runID {
			point = &points[i]
		}
	}
	if point == nil {
		s.render(w, r, "restore", page)
		return
	}

	// Step 4: options, with the forms of the run page.
	if point.Run, err = s.store.GetRun(ctx, point.Run.ID); err != nil { // whole (wizardRun)
		s.serverError(w, err)
		return
	}
	form, err := s.restoreFormData(ctx, point.Run)
	if err != nil {
		s.serverError(w, err)
		return
	}
	for k, v := range form {
		data[k] = v
	}
	data["Point"], data["Step"], data["SelectedVMID"] = point, 4, vmid
	if src.DB != "" {
		data["SelectedDB"] = src.DB
	}
	data["Image"] = imageDetails(point.Run)
	back := url.Values{"type": {typ.Key}, "src": {srcKey}, "run": {strconv.FormatInt(runID, 10)}}
	if before > 0 {
		back.Set("before", strconv.FormatInt(before, 10))
	}
	data["Back"] = "/restore?" + back.Encode()
	s.render(w, r, "restore", page)
}

// wizardSource is the key of the source a link names. Links with a key from
// before 0.81 go to the source of their run, or to the only one it can mean.
func wizardSource(entries []wizardEntry, key string, run int64) string {
	found := ""
	for _, e := range entries {
		if e.src.Key == key {
			return key
		}
		if e.src.Alias != key || run != 0 && e.point.Run.ID != run {
			continue
		}
		if found != "" && found != e.src.Key {
			return key // more than one: the user picks
		}
		found = e.src.Key
	}
	return found
}

// pveHost is an agent, with its Proxmox VE node when it runs on one.
type pveHost struct {
	id      int64
	name    string
	removed bool
	node    string
	cluster bool
	guests  map[string]bool // of the whole cluster
}

// pveScopes tells which agents share the VM numbers of a Proxmox VE cluster.
type pveScopes struct {
	first    map[int64]int64    // agent -> the first agent of its cluster
	byFolder map[string]pveHost // by repository folder
}

// scope is the first agent of the cluster or host an agent is on.
func (p pveScopes) scope(agent int64) int64 {
	if f, ok := p.first[agent]; ok {
		return f
	}
	return agent
}

// pveScopes groups the agents, removed ones too, by Proxmox VE cluster: a VM
// that moves between the nodes stays one source, VMs of the same number on
// other hosts are others (C3). Nodes report the guests of the whole cluster,
// but no name for it, so two agents on different nodes are in one cluster
// when most of the guests they report are the same. So is a removed agent
// and the one installed on its node since.
func (s *Store) pveScopes(ctx context.Context) (pveScopes, error) {
	p := pveScopes{first: map[int64]int64{}, byFolder: map[string]pveHost{}}
	rows, err := s.db.Query(ctx, `SELECT `+agentCols+` FROM agents ORDER BY id`)
	if err != nil {
		return p, err
	}
	agents, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Agent, error) { return scanAgent(r) })
	if err != nil {
		return p, err
	}
	var nodes []pveHost
	for _, a := range agents {
		h := pveHost{id: a.ID, name: a.Name(), removed: a.RemovedAt != nil}
		if inv := a.PVE(); inv != nil && a.Platform() == "proxmox" {
			h.node, h.cluster, h.guests = inv.Node, inv.Cluster, map[string]bool{}
			for _, g := range inv.Guests {
				h.guests[fmt.Sprintf("%d %s", g.VMID, g.Name)] = true
			}
			for _, o := range nodes {
				if samePVE(o, h) {
					p.first[h.id] = p.scope(o.id)
					break
				}
			}
			nodes = append(nodes, h)
		}
		p.byFolder[a.RepoDir] = h
	}
	return p, nil
}

func samePVE(a, b pveHost) bool {
	if strings.EqualFold(a.node, b.node) {
		if !a.removed && !b.removed {
			return false // a cluster has each node name once
		}
	} else if !a.cluster || !b.cluster {
		return false
	}
	same := 0
	for g := range a.guests {
		if b.guests[g] {
			same++
		}
	}
	return same > 0 && 2*same >= max(len(a.guests), len(b.guests))
}
