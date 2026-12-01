package server

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/max-zit/backupzit/internal/backend"
)

// objectStore tells whether a target kind takes several uploads at once
// whose count the user may set (Target.Uploads).
func objectStore(kind string) bool { return kind == "s3" || kind == "azure" }

// errUploadsRange names backend.MaxUploads (checked by a test).
var errUploadsRange = errors.New("uploads at once must be 2 to 16")

// errUploadsKind: SFTP, SMB, local and USB disks take uploads one after
// another; a hardened repository has its own count.
var errUploadsKind = errors.New("the upload count is set on S3 and Azure storage only")

// checkUploads validates the upload count of a target of that kind: 0 or
// the default count mean "default".
func checkUploads(kind string, n int) (int, error) {
	if !objectStore(kind) {
		return 0, nil
	}
	if n == 1 || n < 0 || n > backend.MaxUploads {
		return 0, errUploadsRange
	}
	if n == defaultUploads {
		return 0, nil
	}
	return n, nil
}

// defaultUploads is what an object store target uses when it sets nothing.
const defaultUploads = 4

// UploadCount is the upload count the target uses (storage list, API):
// its own on S3 and Azure, 4 on a hardened repository and 2 on SFTP, SMB,
// local and USB disks (backend.UploadConcurrency).
func (t Target) UploadCount() int {
	switch {
	case objectStore(t.Kind) && t.Uploads > 0:
		return t.Uploads
	case objectStore(t.Kind) || t.Kind == "hardened":
		return defaultUploads
	}
	return 2
}

// parseUploads reads an upload count field; empty means the default.
func parseUploads(v string) (int, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 2 {
		return 0, errUploadsRange
	}
	return n, nil
}

// SetTargetUploads changes the upload count of an S3 or Azure target. The
// next backup, copy or restore uses it; running ones keep theirs.
func (s *Store) SetTargetUploads(ctx context.Context, id int64, n int) error {
	t, err := s.GetTarget(ctx, id)
	if err != nil {
		return err
	}
	if !objectStore(t.Kind) {
		return errUploadsKind
	}
	if n, err = checkUploads(t.Kind, n); err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `UPDATE storage_targets SET uploads=$2 WHERE id=$1`, id, n)
	return err
}

func (s *Server) handleTargetUploads(w http.ResponseWriter, r *http.Request, _ string) {
	id, _ := pathID(r)
	n, err := parseUploads(r.FormValue("uploads"))
	if err == nil {
		err = s.store.SetTargetUploads(r.Context(), id, n)
	}
	if err != nil {
		redirectErr(w, r, "/targets", err)
		return
	}
	t, err := s.store.GetTarget(r.Context(), id)
	if err != nil {
		redirectErr(w, r, "/targets", err)
		return
	}
	s.audit(r, "storage.uploads", "%s: %d uploads at once", t.Name, t.UploadCount())
	redirectMsg(w, r, "/targets", "Saved. The next backups, copies and restores on this storage use the new upload count.")
}
