package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/fsutil"
	"github.com/max-zit/backupzit/internal/imaging"
	"github.com/max-zit/backupzit/internal/repo"
)

// repoCache keeps repositories and image volumes open for a while so that
// browsing an image does not reload the index on every click.
type repoCache struct {
	mu    sync.Mutex
	repos map[string]*cachedRepo
	vols  map[string]*cachedVolume
	vm    map[string]*cachedVMDisk
	// retired are repositories no longer handed out (dropped) that may still
	// be read by a cached volume or a request in progress: closed only once
	// neither can use them (0.71 S11).
	retired []*cachedRepo
	// opening are connections in progress, one per key: the storage is
	// connected outside mu, so one slow storage does not block browsing of
	// all the others (0.71 S12).
	opening map[string]*openingRepo
	// relay opens storage reachable by agents only through an agent (#63);
	// nil: such storage is not browsed.
	relay func(ctx context.Context, t Target, url string) (backend.Backend, error)
}

type cachedRepo struct {
	r    *repo.Repository
	used time.Time
}

// openingRepo is a connection in progress; done is closed when r and err
// are set.
type openingRepo struct {
	done    chan struct{}
	r       *repo.Repository
	err     error
	dropped bool // dropped while connecting: not cached
}

type cachedVolume struct {
	v    *imaging.Volume
	p    *repo.PartitionImage
	r    *repo.Repository // the repository v reads from
	used time.Time
}

const cacheTTL = 10 * time.Minute

func newRepoCache() *repoCache {
	return &repoCache{repos: map[string]*cachedRepo{}, vols: map[string]*cachedVolume{}, opening: map[string]*openingRepo{}}
}

// drop forgets a repository (before it is changed outside the cache). It is
// not closed while cached volumes or requests may still read from it.
func (c *repoCache) drop(url string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, k := range []string{url, relayCacheKey + url} {
		if cr, ok := c.repos[k]; ok {
			cr.used = time.Now()
			c.retired = append(c.retired, cr)
			delete(c.repos, k)
		}
		if o, ok := c.opening[k]; ok {
			o.dropped = true
		}
	}
}

// inUse reports the repositories cached volumes read from.
func (c *repoCache) inUse() map[*repo.Repository]bool {
	used := map[*repo.Repository]bool{}
	for _, v := range c.vols {
		used[v.r] = true
	}
	for _, v := range c.vm {
		used[v.r] = true
	}
	return used
}

// expire forgets volumes and repositories not used for cacheTTL. A
// repository a cached volume still reads from stays open: closing it under
// the volume broke browsing after ten minutes (0.71 S11).
func (c *repoCache) expire() {
	for k, v := range c.vols {
		if time.Since(v.used) > cacheTTL {
			delete(c.vols, k)
		}
	}
	for k, v := range c.vm {
		if time.Since(v.used) > cacheTTL {
			delete(c.vm, k)
		}
	}
	used := c.inUse()
	for k, r := range c.repos {
		if time.Since(r.used) > cacheTTL && !used[r.r] {
			_ = r.r.Close()
			delete(c.repos, k)
		}
	}
	keep := c.retired[:0]
	for _, r := range c.retired {
		// A request that got r before it was dropped is long done after
		// cacheTTL.
		if time.Since(r.used) > cacheTTL && !used[r.r] {
			_ = r.r.Close()
			continue
		}
		keep = append(keep, r)
	}
	c.retired = keep
}

// ErrBrowseLocal means the repository lives on the agent's own disk.
var ErrBrowseLocal = errors.New("this backup is stored on a local path of the agent; the console can only browse backups on network storage (SFTP, S3, SMB, Azure or a hardened repository)")

// ErrBrowseAgentsOnly means the repository is on storage reachable by
// agents only (#63): the console does not connect to it, so it answers at
// once instead of waiting for a connection that times out.
var ErrBrowseAgentsOnly = errors.New("this backup is on storage reachable by agents only; the console does not connect to it — restore with the paths instead")

// browseRefused tells why the console cannot read the backups on t
// itself, nil when it can.
func browseRefused(t Target) error {
	switch {
	case localTarget(t):
		return ErrBrowseLocal
	case t.AgentsOnly:
		return nil // read through an agent (relay.go), which also handles SSH keys
	case t.SFTPKey != "":
		return errors.New("browsing storage that uses SSH key authentication is not supported yet")
	}
	return nil
}

func (c *repoCache) repo(ctx context.Context, t Target, url string) (*repo.Repository, error) {
	if localTarget(t) {
		return nil, ErrBrowseLocal
	}
	key := url
	// The repository is used for many requests; do not tie it to one.
	open := func() (backend.Backend, error) {
		return backend.Open(context.WithoutCancel(ctx), url, backend.Options{
			SFTPPassword: t.SFTPPassword, SFTPKeyFile: "", SFTPHostKey: t.SFTPHostKey,
			S3AccessKey: t.S3AccessKey, S3SecretKey: t.S3SecretKey, S3Region: t.S3Region, S3LockDays: t.S3LockDays,
			SMBPassword: t.SMBPassword, SMBDomain: t.SMBDomain,
			HardenedKey: t.HardenedKey, HardenedFingerprint: t.HardenedFingerprint,
			AzureKey: t.AzureKey, AzureSAS: t.AzureSAS, Uploads: t.Uploads,
		})
	}
	// Storage reachable by agents only is read through an agent (#63), under
	// a key of its own: a repository cached from before the target was
	// marked is not used.
	if t.AgentsOnly {
		if c.relay == nil {
			return nil, ErrBrowseAgentsOnly
		}
		key = relayCacheKey + url
		open = func() (backend.Backend, error) { return c.relay(ctx, t, url) }
	}
	c.mu.Lock()
	c.expire()
	if cr, ok := c.repos[key]; ok {
		cr.used = time.Now()
		c.mu.Unlock()
		return cr.r, nil
	}
	// Connect outside the lock, once per key: other requests for the same
	// repository wait for this connection, all others go on (0.71 S12).
	if o, ok := c.opening[key]; ok {
		c.mu.Unlock()
		select {
		case <-o.done:
			return o.r, o.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	o := &openingRepo{done: make(chan struct{})}
	c.opening[key] = o
	c.mu.Unlock()

	r, err := func() (*repo.Repository, error) {
		be, err := open()
		if err != nil && t.AgentsOnly {
			return nil, err // says which agent is missing or too old
		}
		if err != nil {
			return nil, fmt.Errorf("connect to storage: %w", err)
		}
		r, err := repo.Open(context.WithoutCancel(ctx), be, repo.Password(t.RecoveryKey))
		if err != nil {
			_ = be.Close()
			return nil, fmt.Errorf("open repository: %w", err)
		}
		return r, nil
	}()

	c.mu.Lock()
	delete(c.opening, key)
	if err == nil {
		cr := &cachedRepo{r: r, used: time.Now()}
		if o.dropped {
			c.retired = append(c.retired, cr) // changed while connecting: used once
		} else {
			c.repos[key] = cr
		}
	}
	o.r, o.err = r, err
	c.mu.Unlock()
	close(o.done)
	return r, err
}

// relayCacheKey prefixes the cache key of a repository read through an agent.
const relayCacheKey = "relay "

// volume opens partition part of the image produced by backup run run.
func (s *Server) imageVolume(ctx context.Context, run Run, part int) (*imaging.Volume, *repo.PartitionImage, error) {
	if run.Kind != api.KindImageBackup || run.SnapshotID == "" {
		return nil, nil, errors.New("run has no disk image")
	}
	if run.TargetID == nil {
		return nil, nil, errors.New("storage target was deleted")
	}
	key := fmt.Sprintf("%s/%d", run.SnapshotID, part)
	s.cache.mu.Lock()
	if cv, ok := s.cache.vols[key]; ok {
		cv.used = time.Now()
		s.cache.mu.Unlock()
		return cv.v, cv.p, nil
	}
	s.cache.mu.Unlock()

	t, err := s.store.GetTarget(ctx, *run.TargetID)
	if err != nil {
		return nil, nil, errors.New("storage target was deleted")
	}
	if err := browseRefused(t); err != nil {
		return nil, nil, err
	}
	var p *repo.PartitionImage
	var v *imaging.Volume
	var rp *repo.Repository
	if err := s.openRunSnapshot(ctx, t, run, func(r *repo.Repository, sn *repo.Snapshot) (err error) {
		rp = r
		p, v, err = imaging.OpenSnapshotVolume(context.WithoutCancel(ctx), r, sn, part)
		return err
	}); err != nil {
		return nil, nil, err
	}
	s.cache.mu.Lock()
	s.cache.vols[key] = &cachedVolume{v: v, p: p, r: rp, used: time.Now()}
	s.cache.mu.Unlock()
	return v, p, nil
}

type crumb struct{ Name, Path string }

func crumbs(p string) []crumb {
	out := []crumb{{Name: "root", Path: `\`}}
	cur := ""
	for _, s := range strings.Split(strings.Trim(p, `\`), `\`) {
		if s == "" {
			continue
		}
		cur += `\` + s
		out = append(out, crumb{Name: s, Path: cur})
	}
	return out
}

func (s *Server) handleBrowse(w http.ResponseWriter, r *http.Request, user string) {
	id, err := pathID(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	run, err := s.store.GetRun(r.Context(), id)
	if errors.Is(err, ErrNotFound) {
		http.NotFound(w, r)
		return
	} else if err != nil {
		s.serverError(w, err)
		return
	}
	part, perr := strconv.Atoi(r.URL.Query().Get("part"))
	disks := imageDetails(run)
	if perr != nil {
		// No partition given: the first one with files.
	first:
		for _, d := range disks {
			for _, p := range d.Partitions {
				if p.Included && p.FileSystem == "NTFS" {
					part = imaging.PartRef(d.Index, p.Number)
					break first
				}
			}
		}
	}
	img, num := imaging.SplitPartRef(part)
	label := strconv.Itoa(num)
	if len(disks) > 1 && img >= 0 && img < len(disks) {
		label = fmt.Sprintf("%d (%s %d)", num, requestLanguage(r).T("disk"), disks[img].Number)
	}
	dir := imaging.CleanPath(r.URL.Query().Get("path"))
	data := map[string]any{"Run": run, "Part": part, "PartLabel": label, "Path": dir, "Crumbs": crumbs(dir)}
	v, p, err := s.imageVolume(r.Context(), run, part)
	if err == nil {
		data["Partition"] = p
		var entries []imaging.Entry
		entries, err = v.List(dir)
		data["Entries"] = entries
	}
	agents, aerr := s.store.ListAgents(r.Context())
	if aerr != nil {
		s.serverError(w, aerr)
		return
	}
	data["Agents"] = agents
	pd := pageData{Title: requestLanguage(r).T("Browse image #%d", run.ID), Nav: "runs", User: user, Data: data}
	if err != nil {
		pd.Error = err.Error()
	}
	s.render(w, r, "browse", pd)
}

func (s *Server) handleFilesRestore(w http.ResponseWriter, r *http.Request, _ string) {
	id, _ := pathID(r)
	_ = r.ParseForm()
	part, _ := strconv.Atoi(r.FormValue("part"))
	back := fmt.Sprintf("/runs/%d/browse?", id) + url.Values{"part": {strconv.Itoa(part)}, "path": {r.FormValue("path")}}.Encode()
	paths := r.Form["sel"]
	if len(paths) == 0 {
		redirectErr(w, r, back, errors.New("tick the files and folders to restore"))
		return
	}
	target := strings.TrimSpace(r.FormValue("target"))
	if r.FormValue("mode") == "original" {
		target = ""
	} else if target == "" {
		redirectErr(w, r, back, errors.New("enter a folder to restore into, or choose original location"))
		return
	}
	if err := s.checkRestoreDestination(r, id, formID(r, "agent_id")); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	if err := s.confirmDownload(r); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	// The ticked paths by the names the volume lists, when the console can
	// read it: a short (8.3) name must not get past the agent
	// configuration check (X2; agents 0.71 and newer check again).
	var vol *imaging.Volume
	if run, err := s.store.GetRun(r.Context(), id); err == nil {
		if v, _, err := s.imageVolume(r.Context(), run, part); err == nil {
			vol = v
			for i, p := range paths {
				rp, err := v.RealPath(p)
				if err != nil {
					redirectErr(w, r, back, err)
					return
				}
				paths[i] = rp
			}
		}
	}
	// The console's secrets: administrators only, like the file browser
	// (0.75 review S2). A volume the console cannot read may hold them.
	var st volumeStatter
	if vol != nil {
		st = vol
	}
	if err := imageConsoleConfigRestore(r, paths, st); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	rid, err := s.store.QueueImageFileRestore(r.Context(), id, formID(r, "agent_id"), part, paths, target)
	if err != nil {
		redirectErr(w, r, back, err)
		return
	}
	s.audit(r, "restore.files", "run #%d from backup #%d, %d paths to %q", rid, id, len(paths), target)
	redirectMsg(w, r, fmt.Sprintf("/runs/%d", rid), "File restore queued.")
}

// QueueImageFileRestore creates a run that extracts paths from partition
// part of an image backup on the given agent.
func (s *Store) QueueImageFileRestore(ctx context.Context, backupRunID, agentID int64, part int, paths []string, target string) (int64, error) {
	b, err := s.GetRun(ctx, backupRunID)
	if err != nil {
		return 0, err
	}
	if b.Kind != api.KindImageBackup || b.SnapshotID == "" {
		return 0, errors.New("run has no disk image")
	}
	if b.Expired { // L-7: like the other restores
		return 0, errExpiredBackup
	}
	if _, err := s.GetAgent(ctx, agentID); err != nil {
		return 0, errors.New("unknown agent")
	}
	clean := make([]string, len(paths))
	for i, p := range paths {
		clean[i] = imaging.CleanPath(p)
		if fsutil.IsAgentConfigVolumePath(clean[i]) {
			return 0, errAgentConfig
		}
	}
	var id int64
	err = s.db.QueryRow(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, target_id, snapshot_id, paths, restore_target, image_partitions)
		VALUES($1,$2,'image-file-restore','manual',$3,$4,$5,$6,$7,$8) RETURNING id`,
		agentID, b.JobID, b.RepoURL, b.TargetID, b.SnapshotID, clean, target, []int{part}).Scan(&id)
	return id, err
}

// openRunSnapshot opens the snapshot of a run from the cached repository and
// runs use on it. When that fails, the cached repository may predate the
// backup (new packs, or packs repacked by retention since): it is opened
// again and use runs once more.
func (s *Server) openRunSnapshot(ctx context.Context, t Target, run Run, use func(*repo.Repository, *repo.Snapshot) error) error {
	// Storage reachable by agents only is read through the agent that made
	// the backup, when it is online (#63).
	ctx = withRelayAgent(ctx, run.AgentID)
	try := func() error {
		r, err := s.cache.repo(ctx, t, run.RepoURL)
		if err != nil {
			return err
		}
		sn, err := r.LoadSnapshot(context.WithoutCancel(ctx), run.SnapshotID)
		if err != nil {
			return err
		}
		return use(r, sn)
	}
	if err := try(); err == nil {
		return nil
	}
	s.cache.drop(run.RepoURL)
	return try()
}
