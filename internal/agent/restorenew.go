package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/fsutil"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/restorer"
)

// Restores another program asked for over the API (0.84, FullZit): single
// files into a folder made for them, beside the original or, on another
// computer, below a folder that only administrators can open. The agent makes
// the folder: it exists nowhere before, so nothing can be overwritten, and no
// user of the computer can have put a link in its place.

// restoredRoot is where files of another computer are restored (tests change
// it).
var restoredRoot = func() string {
	if runtime.GOOS == "windows" {
		d := os.Getenv("SystemDrive")
		if d == "" {
			d = "C:"
		}
		return d + `\Restored`
	}
	return "/var/restored"
}

// newFolder is the folder of a restore.
type newFolder struct {
	into   *fsutil.Dir
	parent *fsutil.Dir // beside: the folder it gets its permissions from
	from   []string    // the folder of the snapshot whose entries go into it
	closed bool        // open to administrators only
}

func (f *newFolder) close() {
	_ = f.into.Close()
	if f.parent != nil {
		_ = f.parent.Close()
	}
}

// newRestoreFolder makes the folder of the restore.
func newRestoreFolder(run api.Run) (*newFolder, error) {
	n := run.RestoreNew
	var from []string
	if n.Name == "" || n.Name != filepath.Base(n.Name) || strings.ContainsAny(n.Name, `/\:`) || n.Name == "." || n.Name == ".." {
		return nil, errors.New("invalid name of the restore folder")
	}
	if len(run.Includes) == 0 {
		return nil, errors.New("no files named")
	}
	switch n.Where {
	case api.RestoreBeside:
		for i, inc := range run.Includes {
			c, err := fsutil.ParseSnapshotPath(inc)
			if err != nil {
				return nil, err
			}
			if len(c) < 2 {
				return nil, fmt.Errorf("%s is no file or folder below another one", inc)
			}
			if i > 0 && !slices.Equal(from, c[:len(c)-1]) {
				return nil, errors.New("the files are not in one folder")
			}
			from = c[:len(c)-1]
		}
		parent, err := fsutil.OpenExisting(fsutil.OriginalPath(from))
		if err != nil {
			return nil, fmt.Errorf("the original folder: %w", err)
		}
		own := false
		for _, inc := range run.Includes {
			c, _ := fsutil.ParseSnapshotPath(inc)
			own = own || parent.OwnAccess(c[len(c)-1])
		}
		into, err := parent.NewSub(n.Name)
		if err != nil {
			_ = parent.Close()
			return nil, err
		}
		f := &newFolder{into: into, parent: parent, from: from}
		if own { // before anything is in it
			if err := into.SetOnlyAdmins(); err != nil {
				f.close()
				return nil, fmt.Errorf("permissions of %s: %w", into.Path(), err)
			}
			f.closed = true
		}
		return f, nil
	case api.RestoreElsewhere:
		// From the first look on the folder is held open: a user who may write
		// above it cannot put another one in its place.
		root := restoredRoot()
		above, err := fsutil.OpenExisting(filepath.Dir(root))
		if err != nil {
			return nil, err
		}
		defer above.Close()
		var d *fsutil.Dir
		if _, serr := os.Lstat(root); errors.Is(serr, os.ErrNotExist) {
			if d, err = above.NewSub(filepath.Base(root)); err == nil {
				if err = d.SetOnlyAdmins(); err != nil {
					_ = d.Close()
				}
			}
		} else {
			d, err = above.Sub(filepath.Base(root), false)
		}
		if err != nil {
			return nil, err
		}
		defer d.Close()
		if ok, err := d.OnlyAdmins(); err != nil {
			return nil, err
		} else if !ok {
			return nil, fmt.Errorf("%s exists and others than administrators can open it: remove it or its permissions for them", root)
		}
		into, err := d.NewSub(n.Name)
		if err != nil {
			return nil, err
		}
		return &newFolder{into: into, closed: true}, nil
	}
	return nil, fmt.Errorf("unknown place %q for the restore", n.Where)
}

// restoreNew restores the files of the run into their new folder.
func (a *Agent) restoreNew(ctx context.Context, r *repo.Repository, sn *repo.Snapshot, run api.Run) api.RunResult {
	if len(sn.Images) > 0 || len(sn.Guests) > 0 || sn.System != nil || sn.SQL != nil {
		return failed(errors.New("this backup holds no plain files"))
	}
	f, err := newRestoreFolder(run)
	if err != nil {
		return failed(err)
	}
	into := f.into
	st, err := restorer.Run(ctx, r, sn, restorer.Options{
		Into: into, From: f.from, Include: run.Includes, SkipAgentConfig: true, Elsewhere: true, CheckSpace: true,
		MaxBytes: run.RestoreNew.MaxBytes,
		Progress: func(_ string, s *restorer.Stats) { a.progress(ctx, s.Bytes, s.Bytes, s.Files) },
	})
	// Only now others may look into it: before, somebody who may write there
	// could have exchanged a folder in the middle of the restore.
	if f.parent != nil && !f.closed {
		if perr := into.AsParent(f.parent); perr != nil && err == nil {
			err = fmt.Errorf("permissions of %s (only administrators can open it now): %w", into.Path(), perr)
		}
	}
	f.close()
	details, _ := json.Marshal(api.RestoreNewDetails{RestoredTo: into.Path()})
	if err != nil && os.Remove(into.Path()) == nil { // refused before anything was written
		return failed(err)
	}
	if err != nil {
		res := failed(err)
		res.Details = details
		return res
	}
	stats, _ := json.Marshal(st)
	res := api.RunResult{Status: api.StatusSuccess, Stats: stats, Errors: st.Errors, Details: details, Message: "Restored into " + into.Path() + "."}
	if f.parent != nil && f.closed {
		res.Message += " The original has access rules of its own, which file backups do not hold: only administrators can open the folder."
	}
	if len(st.Errors) > 0 {
		res.Status = api.StatusWarning
		res.Message += fmt.Sprintf(" %d items could not be restored.", len(st.Errors))
	}
	res.Message = strings.TrimSpace(res.Message + " " + elsewhereMessage(st))
	return res
}
