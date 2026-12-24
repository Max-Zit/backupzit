package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/gws"
)

// Restores into Google Workspace. The service account of the backup only
// reads, so a restore uses a second one whose scopes only add. Somebody
// pastes its key for every restore: it is encrypted on the run's row in a
// column of its own (runs.gws_restore_key), which nothing but gwsRestoreKey
// reads, goes to the agent with the run, and a database trigger deletes it
// when the run ends (migration 920). It is in no page, API answer, log, audit
// entry or backup of the console.

const ctxGWSRestoreKey = "runs.gws_restore_key"

// maxGWSRestorePaths bounds the ticked folders and files of one restore.
const maxGWSRestorePaths = 1000

// gwsRestoreKeyLife is how long a key is kept at most: a restore whose agent
// does not start it within this time fails.
const gwsRestoreKeyLife = 24 * time.Hour

// gwsRestoreOptions are the options kept with the run (runs.vm_restore):
// what a restore puts where, without the key.
type gwsRestoreOptions struct {
	// Client is the client ID of the restore's service account (public).
	Client      string   `json:"client"`
	Paths       []string `json:"paths"`
	Destination string   `json:"destination,omitempty"`
}

// gwsAgents are the agents that can restore into Google Workspace.
func gwsAgents(agents []Agent) []Agent {
	var out []Agent
	for _, a := range agents {
		if !a.Recovery && gwsCapable(a) {
			out = append(out, a)
		}
	}
	return out
}

// checkGWSRestore checks the options of a restore of backup b into Google
// Workspace, cleans them and fills in the client ID of key.
func (s *Store) checkGWSRestore(ctx context.Context, b Run, agentID int64, key string, o *gwsRestoreOptions) error {
	j, ok := s.cloudJob(ctx, b)
	if !ok || j.Kind != JobGWS || b.SnapshotID == "" || (b.Kind != api.KindBackup && b.Kind != api.KindCopy) {
		return errors.New("run has no Google Workspace backup")
	}
	if b.Expired {
		return errExpiredBackup
	}
	a, err := s.GetAgent(ctx, agentID)
	if err != nil || a.Recovery {
		return errors.New("unknown agent")
	}
	if !gwsCapable(a) {
		return errGWSAgent(a, "restore into Google Workspace")
	}
	if len(o.Paths) == 0 {
		return errors.New("tick the files and folders to restore")
	}
	if len(o.Paths) > maxGWSRestorePaths {
		return fmt.Errorf("tick at most %d files and folders, or their folder", maxGWSRestorePaths)
	}
	var owners []string
	shared := false
	paths := make([]string, len(o.Paths))
	for i, p := range o.Paths {
		c := snapshotComps(p)
		if len(c) == 0 {
			return errors.New("tick the files and folders to restore")
		}
		owner := c[0]
		if c[0] == gws.SharedDrivesDir {
			shared = true
			if len(c) > 1 {
				owner += "/" + c[1]
			}
		} else if len(c) > 1 && c[1] == gws.ContactsDir {
			return errors.New("contacts cannot be put back into Google Workspace: Google has no right that only adds them. Download them and import the .vcf files in Google Contacts")
		}
		if !slices.Contains(owners, owner) {
			owners = append(owners, owner)
		}
		paths[i] = strings.Join(c, "/")
	}
	o.Paths = paths
	if strings.TrimSpace(o.Destination) == "" {
		if shared {
			return errors.New("files of shared drives are put into the Drive of an account: choose another account and enter it")
		}
		o.Destination = ""
	} else {
		if len(owners) != 1 || owners[0] == gws.SharedDrivesDir {
			return errors.New("to restore to another account, tick items of one account or one shared drive only")
		}
		l, err := gwsUserList([]string{o.Destination})
		if err != nil {
			return err
		}
		o.Destination = l[0]
	}
	if strings.TrimSpace(key) == "" {
		return errors.New("paste the key of the restore service account (the whole JSON file)")
	}
	k, err := gws.ParseKey([]byte(strings.TrimSpace(key)))
	if err != nil {
		return err
	}
	if k.ClientID == j.Options.GWSClient {
		return errors.New("this is the service account of the backup, which only reads; paste the key of the separate restore service account")
	}
	o.Client = k.ClientID
	return nil
}

// QueueGWSRestore creates a run that adds parts of a Google Workspace backup
// to the domain, signed in with key.
func (s *Store) QueueGWSRestore(ctx context.Context, backupRunID, agentID int64, key string, paths []string, destination string) (int64, error) {
	b, err := s.GetRun(ctx, backupRunID)
	if err != nil {
		return 0, err
	}
	o := gwsRestoreOptions{Paths: paths, Destination: destination}
	if err := s.checkGWSRestore(ctx, b, agentID, key, &o); err != nil {
		return 0, err
	}
	opts, err := json.Marshal(o)
	if err != nil {
		return 0, err
	}
	var id int64
	err = s.db.QueryRow(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, target_id, snapshot_id, paths, restore_target, vm_restore, gws_restore_key)
		VALUES($1,$2,'gws-restore','manual',$3,$4,$5,$6,$7,$8,$9) RETURNING id`,
		agentID, b.JobID, b.RepoURL, b.TargetID, b.SnapshotID, o.Paths, o.Destination, opts, s.seal(ctxGWSRestoreKey, strings.TrimSpace(key))).Scan(&id)
	return id, err
}

// gwsRestoreKey is the key of a restore that has not ended.
func (s *Store) gwsRestoreKey(ctx context.Context, runID int64) (string, error) {
	var key *string
	if err := s.db.QueryRow(ctx, `SELECT gws_restore_key FROM runs WHERE id=$1`, runID).Scan(&key); err != nil {
		return "", err
	}
	if key == nil {
		return "", errors.New("the key of this restore is no longer stored; start the restore again")
	}
	if s.box == nil {
		return *key, nil
	}
	return s.box.open(ctxGWSRestoreKey, *key)
}

// dropGWSRestoreKeys fails restores no agent started within a day (the
// trigger deletes their keys) and deletes keys that are older, also of runs
// still going: their agent has the key.
func (s *Store) dropGWSRestoreKeys(ctx context.Context) error {
	life := gwsRestoreKeyLife.Seconds()
	if _, err := s.db.Exec(ctx, `UPDATE runs SET status='failed', finished_at=now(),
		message='no agent started this restore within a day, so the key given for it was deleted; start the restore again'
		WHERE kind='gws-restore' AND status='queued' AND queued_at < now() - make_interval(secs => $1)`, life); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx, `UPDATE runs SET gws_restore_key=NULL WHERE gws_restore_key IS NOT NULL
		AND (status NOT IN ('queued','running') OR queued_at < now() - make_interval(secs => $1))`, life)
	return err
}

// gwsRestoreOptionsOf are the options of a restore into Google Workspace,
// nil for other runs.
func gwsRestoreOptionsOf(run Run) *gwsRestoreOptions {
	if run.Kind != api.KindGWSRestore || len(run.VMRestore) == 0 {
		return nil
	}
	var o gwsRestoreOptions
	if json.Unmarshal(run.VMRestore, &o) != nil {
		return nil
	}
	return &o
}

// addGWSRestore attaches the options and the key for the agent.
func (s *Server) addGWSRestore(ctx context.Context, run *Run, ar *api.Run) error {
	if a, err := s.store.GetAgent(ctx, run.AgentID); err != nil {
		return err
	} else if !gwsCapable(a) {
		return errGWSAgent(a, "restore into Google Workspace")
	}
	o := gwsRestoreOptionsOf(*run)
	if o == nil {
		return errors.New("the options of the restore are missing")
	}
	key, err := s.store.gwsRestoreKey(ctx, run.ID)
	if err != nil {
		return err
	}
	ar.SnapshotID = run.SnapshotID
	ar.GWSRestore = &api.GWSRestore{Key: key, Paths: o.Paths, Destination: o.Destination}
	return nil
}

// handleGWSRestore serves POST /runs/{id}/files-gws-restore: the ticked
// entries go back into Google Workspace. It writes to other people's
// accounts, so a session alone is not enough: the user confirms.
func (s *Server) handleGWSRestore(w http.ResponseWriter, r *http.Request, _ string) {
	run, err := s.fileRunFromPath(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	_ = r.ParseForm()
	back := fileBack(run, strings.Join(snapshotComps(r.FormValue("path")), "/"))
	o := gwsRestoreOptions{Paths: r.Form["sel"]}
	if r.FormValue("gws_to") == "other" {
		if o.Destination = strings.TrimSpace(r.FormValue("gws_destination")); o.Destination == "" {
			redirectErr(w, r, back, errors.New("enter the account to restore to, or choose the original one"))
			return
		}
	}
	// Mistakes show before a code for the confirmation is used up.
	agent, key := formID(r, "gws_agent_id"), r.FormValue("gws_restore_key")
	if err := s.store.checkGWSRestore(r.Context(), run, agent, key, &o); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	if err := s.confirmAdmin(r); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	rid, err := s.store.QueueGWSRestore(r.Context(), run.ID, agent, key, o.Paths, o.Destination)
	if err != nil {
		redirectErr(w, r, back, err)
		return
	}
	to := o.Destination
	if to == "" {
		to = "the original accounts"
	}
	s.audit(r, "restore.gws", "run #%d from backup #%d into Google Workspace, to %s, service account %s: %d paths: %s", rid, run.ID, to, o.Client, len(o.Paths), auditPaths(o.Paths))
	redirectMsg(w, r, fmt.Sprintf("/runs/%d", rid), "Restore queued. The console deletes the key when the restore ends.")
}

// gwsRestoreDetails are the places a finished restore made.
func gwsRestoreDetails(run Run) *api.GWSRestoreDetails {
	if run.Kind != api.KindGWSRestore || len(run.Details) == 0 {
		return nil
	}
	var d api.GWSRestoreDetails
	if json.Unmarshal(run.Details, &d) != nil || (d.Total == 0 && len(d.Places) == 0) {
		return nil
	}
	return &d
}
