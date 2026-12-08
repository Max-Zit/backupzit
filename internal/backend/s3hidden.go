package backend

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
)

// Hidden versions (#130): on a versioned bucket, deletes made before 0.71
// (or while the versioning setting could not be read) only added a delete
// marker, so the data stayed on the storage as an old version that no
// backup uses and nobody sees. FreeHidden finds them below a repository
// and deletes them: only objects that have no current version, only their
// old versions and delete markers, never a version that an Object Lock
// retention or legal hold still protects.

// HiddenStats is what FreeHidden found or did below a repository.
type HiddenStats struct {
	Objects  int   // objects without a current version
	Versions int   // their old versions and delete markers
	Bytes    int64 // the size of those old versions
	// LockOn: the bucket has Object Lock; locked versions are skipped.
	LockOn bool
	// Removed and Freed: versions and delete markers deleted, and the
	// size of the versions among them.
	Removed int
	Freed   int64
	// Locked: versions skipped because a retention or legal hold protects
	// them (with their objects' delete markers). Skipped: objects left
	// alone because they turned out to have a current version or could not
	// be checked. Failed: deletes the storage refused.
	Locked  int
	Skipped int
	Failed  int
	// Err is the first error of a skipped object, failed delete or delete
	// the storage refused because of a lock.
	Err error
	// LockErr is the storage's answer for the first version it refused to
	// delete because of a retention or legal hold (counted in Locked).
	LockErr error
}

// ErrNoHiddenVersions: the storage is not an S3 bucket that keeps
// versions, so there are no hidden versions to free.
var ErrNoHiddenVersions = errors.New("the storage is not an S3 bucket that keeps old versions")

// FreeHiddenOf runs FreeHidden when b is (or wraps) an S3 bucket.
func FreeHiddenOf(ctx context.Context, b Backend, remove bool) (HiddenStats, error) {
	s := s3Of(b)
	if s == nil {
		return HiddenStats{}, ErrNoHiddenVersions
	}
	return s.FreeHidden(ctx, remove)
}

// hiddenObject is one key below the repository with all its versions.
type hiddenObject struct {
	key      string
	vers     []s3Ver
	current  bool // a version that is not a delete marker is the latest
	latestOK bool // the storage marked one entry as the latest
}

// FreeHidden lists the versions below the repository (the backend's
// prefix) and, with remove, deletes the old versions and delete markers of
// every object that has no current version. A bucket written with
// immutability (Options.S3LockDays) is refused: there the hidden versions
// are the point-in-time view that recovers deleted backups, and the
// bucket's lifecycle rules free them when the locks end.
func (s *S3) FreeHidden(ctx context.Context, remove bool) (HiddenStats, error) {
	var st HiddenStats
	if s.versions != nil {
		return st, ErrReadOnly
	}
	if s.lockDays > 0 {
		return st, errors.New("the storage keeps backups immutable (Object Lock): its lifecycle rules free old versions when the locks end")
	}
	if s.prefix == "" {
		return st, errors.New("the repository has no folder in the bucket; refusing to look at the whole bucket")
	}
	enabled, _, _, _, err := s.client.GetObjectLockConfig(ctx, s.bucket)
	switch {
	case err == nil:
		st.LockOn = enabled == "Enabled"
	case noAnswer(ctx, err):
		return st, fmt.Errorf("read whether the bucket has Object Lock: %w", withClockHint(err))
	}
	objs, err := s.hiddenObjects(ctx)
	if err != nil {
		return st, err
	}
	for _, o := range objs {
		st.Objects++
		for _, v := range o.vers {
			st.Versions++
			if !v.marker {
				st.Bytes += v.size
			}
		}
	}
	if !remove {
		return st, nil
	}
	for _, o := range objs {
		if err := ctx.Err(); err != nil {
			return st, err
		}
		s.freeObject(ctx, o, &st)
	}
	return st, nil
}

// hiddenObjects lists the objects below the prefix that have no current
// version, with their versions. An object whose entries carry no "latest"
// mark is left out: without it the current version cannot be told.
func (s *S3) hiddenObjects(ctx context.Context) ([]hiddenObject, error) {
	listPrefix := s.prefix + "/"
	var byKey map[string]*hiddenObject
	err := retryS3(ctx, "list versions", func() error {
		byKey = map[string]*hiddenObject{}
		for obj := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: listPrefix, Recursive: true, WithVersions: true}) {
			if obj.Err != nil {
				return obj.Err
			}
			if !strings.HasPrefix(obj.Key, listPrefix) || !validName(strings.TrimPrefix(obj.Key, listPrefix)) {
				continue // not below the repository (S6)
			}
			o := byKey[obj.Key]
			if o == nil {
				o = &hiddenObject{key: obj.Key}
				byKey[obj.Key] = o
			}
			o.vers = append(o.vers, s3Ver{id: obj.VersionID, marker: obj.IsDeleteMarker, size: obj.Size})
			if obj.IsLatest {
				o.latestOK = true
				if !obj.IsDeleteMarker {
					o.current = true
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list versions: %w", withClockHint(err))
	}
	out := make([]hiddenObject, 0)
	for _, o := range byKey {
		if o.latestOK && !o.current {
			out = append(out, *o)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].key < out[j].key })
	return out, nil
}

// freeObject deletes the old versions of one object without a current
// version, then its delete markers. It asks the storage first that the
// object really has no current version, and leaves the markers when a
// version stays (locked or refused), so nothing old comes back.
func (s *S3) freeObject(ctx context.Context, o hiddenObject, st *HiddenStats) {
	skip := func(err error) {
		st.Skipped++
		if st.Err == nil {
			st.Err = err
		}
	}
	for _, v := range o.vers {
		if v.id == "" {
			skip(fmt.Errorf("%s: the storage listed a version without an id", o.key))
			return
		}
	}
	// A current version appeared since the listing (or the listing was
	// wrong): the object is in use.
	if _, err := s.client.StatObject(ctx, s.bucket, o.key, minio.StatObjectOptions{}); err == nil {
		skip(fmt.Errorf("%s: it has a current version", o.key))
		return
	} else if !errors.Is(s3NotFound(o.key, err), ErrNotFound) {
		skip(fmt.Errorf("%s: %w", o.key, withClockHint(err)))
		return
	}
	kept := false
	for _, v := range o.vers {
		if v.marker {
			continue
		}
		if st.LockOn {
			locked, err := s.versionLocked(ctx, o.key, v.id)
			if err != nil {
				// The storage did not answer: not checked. The versions
				// deleted so far stay deleted, the markers stay.
				skip(fmt.Errorf("%s: read its Object Lock: %w", o.key, withClockHint(err)))
				return
			}
			if locked {
				st.Locked++
				kept = true
				continue
			}
		}
		if err := s.removeVersion(ctx, o.key, v.id); err != nil {
			kept = true
			err = fmt.Errorf("%s: %w", o.key, err)
			if lockRefusal(err) {
				// The storage enforces a lock the check did not see.
				st.Locked++
				if st.LockErr == nil {
					st.LockErr = err
				}
			} else {
				st.Failed++
			}
			if st.Err == nil {
				st.Err = err
			}
			continue
		}
		st.Removed++
		st.Freed += v.size
	}
	if kept {
		return
	}
	for _, v := range o.vers {
		if !v.marker {
			continue
		}
		if err := s.removeVersion(ctx, o.key, v.id); err != nil {
			st.Failed++
			if st.Err == nil {
				st.Err = fmt.Errorf("%s: %w", o.key, err)
			}
			continue
		}
		st.Removed++
	}
}

func (s *S3) removeVersion(ctx context.Context, key, id string) error {
	return retryS3(ctx, "remove a version of "+key, func() error {
		return withClockHint(s.client.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{VersionID: id}))
	})
}

// versionLocked reports whether an Object Lock retention that has not
// ended or a legal hold protects a version. Storage answers "no retention"
// in many ways (NoSuchObjectLockConfiguration, InvalidRequest,
// ObjectLockConfigurationNotFoundError, a reply without mode or date,
// #130 Backblaze B2): every definite answer that is no active retention or
// legal hold counts as unlocked, and the delete is tried; the storage
// refuses a locked version itself (lockRefusal). err is set only when the
// storage did not answer (the network, a timeout, a server error): the
// version is not checked then.
func (s *S3) versionLocked(ctx context.Context, key, id string) (bool, error) {
	_, until, err := s.client.GetObjectRetention(ctx, s.bucket, key, id)
	switch {
	case err != nil && noAnswer(ctx, err):
		return false, err
	case err == nil && until != nil && until.After(time.Now()):
		return true, nil
	}
	hold, err := s.client.GetObjectLegalHold(ctx, s.bucket, key, minio.GetObjectLegalHoldOptions{VersionID: id})
	switch {
	case err != nil && noAnswer(ctx, err):
		return false, err
	case err == nil && hold != nil && *hold == minio.LegalHoldEnabled:
		return true, nil
	}
	return false, nil
}

// lockRefusal reports a delete the storage refused because an Object Lock
// retention or legal hold protects the version: ObjectLocked, or
// AccessDenied / InvalidRequest / MethodNotAllowed with a message about
// the retention, lock, legal hold or WORM protection.
func lockRefusal(err error) bool {
	var resp minio.ErrorResponse
	if !errors.As(err, &resp) {
		return false
	}
	switch resp.Code {
	case "ObjectLocked":
		return true
	case "AccessDenied", "InvalidRequest", "MethodNotAllowed":
		m := strings.ToLower(resp.Message)
		for _, w := range []string{"retention", "lock", "legal hold", "worm", "protected"} {
			if strings.Contains(m, w) {
				return true
			}
		}
	}
	return false
}
