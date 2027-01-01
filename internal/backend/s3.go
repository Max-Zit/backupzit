package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// S3 stores the repository in an S3 compatible object store (AWS S3,
// MinIO, Wasabi, Backblaze B2, Ceph, ...).
//
// Location: s3://endpoint[:port]/bucket[/prefix]. Add "?tls=false" for
// plain HTTP endpoints (e.g. a MinIO in the LAN without a certificate).
//
// Immutability: with Options.S3LockDays > 0 every object except lock files
// is written with an Object Lock retention in COMPLIANCE mode, so nobody
// (including the bucket owner and an attacker holding the keys) can delete
// or overwrite it before the retention ends. Deleting only adds a delete
// marker; the data version stays.
//
// Point-in-time view: with Options.AsOf set, the backend is read-only and
// shows every object as it was at that moment, using object versions. This
// recovers backups after an attacker deleted or overwrote objects.
type S3 struct {
	client   *minio.Client
	bucket   string
	prefix   string
	loc      string
	lockDays int
	uploads  int
	// reads bounds the reads at once, lowered while the storage refuses
	// requests (s3readlimit.go); nil: no bound.
	reads *readLimit

	asOf     time.Time
	versions map[string]s3Version // key -> version current at asOf

	// versioned: the bucket keeps versions without Object Lock (#126);
	// known once the bucket answered (#130), tried at the last probe,
	// warned after the first failed probe.
	versioningMu     sync.Mutex
	versioningKnown  bool
	versioned        bool
	versioningTried  time.Time
	versioningWarned bool
	// lockOn: the versioned bucket has Object Lock enabled, without a
	// default retention (#130, Backblaze B2): versions are deleted, and
	// one the storage keeps (a retention or legal hold of its own) is
	// hidden behind a delete marker instead. keptWarned: that was logged.
	lockOn     bool
	keptWarned bool
	// hidden counts the packs (data/) removed that way, whose versions
	// keep their space (see HiddenKept).
	hidden int
	// versionsRefused: the storage does not let this key list versions, so
	// KeepLocked extends the lock of the current version only.
	versionsRefused atomic.Bool
}

// HiddenKept is how many packs (objects below data/) this backend removed
// so far only by hiding them behind a delete marker because the storage
// kept their versions: their space stays in use until the storage lets
// the versions go. Index files and recover notes hidden the same way are
// not counted: the run messages compare it with the packs a prune deleted
// (0.73 review L4).
func (s *S3) HiddenKept() int {
	s.versioningMu.Lock()
	defer s.versioningMu.Unlock()
	return s.hidden
}

// HiddenKept is S3.HiddenKept of the storage behind be (through wrappers
// such as the speed limit); 0 for storage that frees deleted objects.
func HiddenKept(be Backend) int {
	for b := be; b != nil; {
		if s, is := b.(interface{ HiddenKept() int }); is {
			return s.HiddenKept()
		}
		w, is := b.(interface{ Unwrap() Backend })
		if !is {
			break
		}
		b = w.Unwrap()
	}
	return 0
}

type s3Version struct {
	id   string
	size int64
}

// OpenS3 connects to the bucket named in u.
func OpenS3(ctx context.Context, u *url.URL, opts Options) (*S3, error) {
	// Keys pasted with a space or a line break were refused by the service as
	// malformed (#68); no S3 key or region has white space of its own.
	opts.S3AccessKey = strings.TrimSpace(opts.S3AccessKey)
	opts.S3SecretKey = strings.TrimSpace(opts.S3SecretKey)
	opts.S3Region = strings.TrimSpace(opts.S3Region)
	if opts.S3AccessKey == "" || opts.S3SecretKey == "" {
		return nil, errors.New("s3: access key and secret key are required")
	}
	parts := strings.SplitN(strings.Trim(u.Path, "/"), "/", 2)
	if parts[0] == "" {
		return nil, errors.New("s3: bucket missing in location (s3://endpoint/bucket/prefix)")
	}
	bucket, prefix := parts[0], ""
	if len(parts) == 2 {
		prefix = strings.Trim(parts[1], "/")
	}
	secure := u.Query().Get("tls") != "false"
	tr, err := s3Transport(secure)
	if err != nil {
		return nil, fmt.Errorf("s3: %w", err)
	}
	client, err := minio.New(u.Host, &minio.Options{
		Creds:      credentials.NewStaticV4(opts.S3AccessKey, opts.S3SecretKey, ""),
		Secure:     secure,
		Region:     opts.S3Region,
		Transport:  tr,
		MaxRetries: s3ClientRetries,
	})
	if err != nil {
		return nil, fmt.Errorf("s3: %w", err)
	}
	ok, err := client.BucketExists(ctx, bucket)
	if err != nil {
		return nil, fmt.Errorf("s3: access bucket %q at %s: %w", bucket, u.Host, withKeyHint(withClockHint(err), u.Hostname()))
	}
	if !ok {
		return nil, fmt.Errorf("s3: bucket %q does not exist at %s", bucket, u.Host)
	}
	s := &S3{client: client, bucket: bucket, prefix: prefix, lockDays: opts.S3LockDays, uploads: opts.Uploads,
		loc: fmt.Sprintf("s3://%s/%s/%s", u.Host, bucket, prefix)}
	s.reads = newReadLimit(s.loc)
	if s.lockDays > 0 {
		enabled, _, _, _, err := client.GetObjectLockConfig(ctx, bucket)
		if err != nil || enabled != "Enabled" {
			return nil, fmt.Errorf("s3: immutability requested but bucket %q has no Object Lock enabled (create it with Object Lock): %v", bucket, err)
		}
	}
	if !opts.AsOf.IsZero() {
		s.asOf = opts.AsOf
		if err := s.loadVersions(ctx); err != nil {
			return nil, err
		}
		s.loc += "@" + s.asOf.UTC().Format(time.RFC3339)
	}
	return s, nil
}

// loadVersions picks, for every key, the newest version not newer than asOf.
func (s *S3) loadVersions(ctx context.Context) error {
	type cand struct {
		v       s3Version
		t       time.Time
		deleted bool
	}
	best := map[string]cand{}
	listPrefix := ""
	if s.prefix != "" {
		listPrefix = s.prefix + "/"
	}
	for obj := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: listPrefix, Recursive: true, WithVersions: true}) {
		if obj.Err != nil {
			return fmt.Errorf("s3 list versions: %w (is versioning / Object Lock enabled?)", obj.Err)
		}
		if obj.LastModified.After(s.asOf) {
			continue
		}
		c, ok := best[obj.Key]
		if !ok || obj.LastModified.After(c.t) {
			best[obj.Key] = cand{v: s3Version{id: obj.VersionID, size: obj.Size}, t: obj.LastModified, deleted: obj.IsDeleteMarker}
		}
	}
	s.versions = map[string]s3Version{}
	for k, c := range best {
		if !c.deleted {
			s.versions[k] = c.v
		}
	}
	return nil
}

func (s *S3) key(name string) string {
	if s.prefix == "" {
		return name
	}
	return path.Join(s.prefix, name)
}

func (s *S3) Location() string { return s.loc }

func s3NotFound(name string, err error) error {
	if err == nil {
		return nil
	}
	switch minio.ToErrorResponse(err).Code {
	case "NoSuchKey", "NotFound", "NoSuchVersion":
		return fmt.Errorf("%s: %w", name, ErrNotFound)
	}
	return withClockHint(err)
}

// getOpts returns options selecting the version for name in a
// point-in-time view.
func (s *S3) getOpts(name string) (minio.GetObjectOptions, error) {
	var o minio.GetObjectOptions
	if s.versions != nil {
		v, ok := s.versions[s.key(name)]
		if !ok {
			return o, fmt.Errorf("%s: %w", name, ErrNotFound)
		}
		o.VersionID = v.id
	}
	return o, nil
}

// Save uploads an object; S3 PUTs are atomic, so no temp object is needed.
func (s *S3) Save(ctx context.Context, name string, data []byte) error {
	if s.versions != nil {
		return ErrReadOnly
	}
	// Packs are ~16-24 MiB: a single PUT (up to 5 GiB) keeps uploads atomic
	// and avoids multipart bookkeeping.
	// Content-MD5 on every PUT: the storage checks the whole body before it
	// answers (before 0.54.2 only with Object Lock, where S3 requires it).
	opts := minio.PutObjectOptions{ContentType: "application/octet-stream", DisableMultipart: true, SendContentMd5: true}
	if s.lockDays > 0 && !strings.HasPrefix(name, "locks/") {
		// One extra day keeps the object locked for the full period after
		// a long backup that reuses it (see KeepLocked).
		until := time.Now().Add(time.Duration(s.lockDays+1) * 24 * time.Hour).UTC()
		opts.Mode = minio.Compliance
		opts.RetainUntilDate = until
	}
	if err := retryS3(ctx, "save "+name, func() error {
		if _, err := s.client.PutObject(ctx, s.bucket, s.key(name), bytes.NewReader(data), int64(len(data)), opts); err != nil {
			return err
		}
		if strings.HasPrefix(name, "locks/") {
			return nil // small, short-lived and rewritten often
		}
		// The size the storage kept: a provider answered success and later
		// served a shorter object (#38). Another PUT replaces it (with Object
		// Lock, as a new version).
		st, err := s.client.StatObject(ctx, s.bucket, s.key(name), minio.StatObjectOptions{})
		if err != nil {
			if minio.ToErrorResponse(err).Code == "NoSuchKey" {
				return fmt.Errorf("%w: not visible yet after the upload", errShortStored)
			}
			return fmt.Errorf("check the stored size: %w", err)
		}
		if st.Size != int64(len(data)) {
			return fmt.Errorf("%w: %d bytes kept of %d", errShortStored, st.Size, len(data))
		}
		return nil
	}); err != nil {
		return fmt.Errorf("s3 put %s: %w", name, withClockHint(err))
	}
	if s.lockDays > 0 && !opts.RetainUntilDate.IsZero() {
		retainCache.Store(s.cacheKey(name), opts.RetainUntilDate)
	}
	return nil
}

func (s *S3) Load(ctx context.Context, name string) ([]byte, error) {
	var b []byte
	err := retryS3(ctx, "load "+name, func() error {
		return s.reads.limited(ctx, func() (err error) {
			b, err = s.loadOnce(ctx, name)
			return err
		})
	})
	return b, err
}

func (s *S3) loadOnce(ctx context.Context, name string) ([]byte, error) {
	o, err := s.getOpts(name)
	if err != nil {
		return nil, err
	}
	obj, err := s.client.GetObject(ctx, s.bucket, s.key(name), o)
	if err != nil {
		return nil, s3NotFound(name, err)
	}
	defer obj.Close()
	b, err := io.ReadAll(obj)
	if err != nil {
		return nil, s3NotFound(name, err)
	}
	return b, nil
}

// LoadRange reads length bytes at offset. A short read is retried: it is
// usually a dropped connection, but if it repeats, the pack may really be
// shorter on the storage (damaged), and the message says so.
func (s *S3) LoadRange(ctx context.Context, name string, offset int64, length int) ([]byte, error) {
	var b []byte
	err := retryS3(ctx, "load part of "+name, func() error {
		return s.reads.limited(ctx, func() (err error) {
			b, err = s.loadRangeOnce(ctx, name, offset, length)
			return err
		})
	})
	if errors.Is(err, errShortRead) {
		return nil, fmt.Errorf("%w; it was read again several times: the file may be shorter on the storage, or downloads to this machine are cut short on the way (proxy, firewall, IPS, NAT); a data check tells them apart (Check data on the job page)", err)
	}
	return b, err
}

func (s *S3) loadRangeOnce(ctx context.Context, name string, offset int64, length int) ([]byte, error) {
	o, err := s.getOpts(name)
	if err != nil {
		return nil, err
	}
	obj, err := s.client.GetObject(ctx, s.bucket, s.key(name), o)
	if err != nil {
		return nil, s3NotFound(name, err)
	}
	defer obj.Close()
	if offset < 0 {
		st, err := obj.Stat()
		if err != nil {
			return nil, s3NotFound(name, err)
		}
		offset += st.Size
	}
	// ReadAt issues a ranged GET for exactly the requested bytes.
	buf := make([]byte, length)
	n, err := obj.ReadAt(buf, offset)
	if n == length {
		return buf, nil
	}
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, fmt.Errorf("read %s@%d+%d: got %d bytes: %w", name, offset, length, n, errShortRead)
	}
	return nil, fmt.Errorf("read %s@%d+%d: %w", name, offset, length, s3NotFound(name, err))
}

func (s *S3) Size(ctx context.Context, name string) (int64, error) {
	if s.versions != nil {
		v, ok := s.versions[s.key(name)]
		if !ok {
			return 0, fmt.Errorf("%s: %w", name, ErrNotFound)
		}
		return v.size, nil
	}
	var size int64
	err := retryS3(ctx, "size of "+name, func() error {
		return s.reads.limited(ctx, func() error {
			st, err := s.client.StatObject(ctx, s.bucket, s.key(name), minio.StatObjectOptions{})
			if err != nil {
				return s3NotFound(name, err)
			}
			size = st.Size
			return nil
		})
	})
	return size, err
}

func (s *S3) List(ctx context.Context, dir string) ([]string, error) {
	prefix := s.key(dir) + "/"
	trim := func(k string) string {
		if s.prefix != "" {
			return strings.TrimPrefix(k, s.prefix+"/")
		}
		return k
	}
	var out []string
	if s.versions != nil {
		for k := range s.versions {
			if strings.HasPrefix(k, prefix) {
				out = append(out, trim(k))
			}
		}
		sort.Strings(out)
		return validNames(out), nil
	}
	err := retryS3(ctx, "list "+dir, func() error {
		out = out[:0]
		for obj := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
			if obj.Err != nil {
				return obj.Err
			}
			if strings.HasPrefix(obj.Key, prefix) { // a storage may answer with other keys
				out = append(out, trim(obj.Key))
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("s3 list %s: %w", dir, withClockHint(err))
	}
	return validNames(out), nil
}

// Remove deletes an object. On buckets with Object Lock this only adds a
// delete marker; locked data versions remain until their retention ends
// (a bucket lifecycle rule should expire noncurrent versions afterwards).
// On a versioned bucket without Object Lock every version goes, also of an
// object already hidden behind a delete marker (#130). So it does on a
// bucket with Object Lock enabled but no default retention, when the
// repository is not written immutable (Options.S3LockDays): nothing locks
// those versions, and one the storage does keep is hidden instead.
func (s *S3) Remove(ctx context.Context, name string) error {
	if s.versions != nil {
		return ErrReadOnly
	}
	if s.lockDays == 0 {
		if versioned, lockOn := s.keepsVersions(ctx); versioned {
			return s.removeAllVersions(ctx, name, lockOn)
		}
	}
	// S3 deletes are idempotent; report missing objects like other backends.
	if _, err := s.Size(ctx, name); err != nil {
		return err
	}
	return retryS3(ctx, "remove "+name, func() error {
		return s.client.RemoveObject(ctx, s.bucket, s.key(name), minio.RemoveObjectOptions{})
	})
}

// versioningRetry is how long after a failed versioning probe the next
// delete asks again (a variable for tests).
var versioningRetry = time.Minute

// keepsVersions reports whether deletes in the bucket only add a delete
// marker and keep the data (versioning on, as Backblaze B2 always has it)
// while no Object Lock retention decides what may go (#126), and lockOn
// when the bucket has Object Lock enabled without a default retention. Only
// a definite answer is remembered (#130): when the probe fails (no right to
// read the bucket settings, a network error), this delete only adds a
// delete marker, a warning is logged once per backend, and a later delete
// asks again.
func (s *S3) keepsVersions(ctx context.Context) (versioned, lockOn bool) {
	s.versioningMu.Lock()
	defer s.versioningMu.Unlock()
	if s.versioningKnown {
		return s.versioned, s.lockOn
	}
	if !s.versioningTried.IsZero() && time.Since(s.versioningTried) < versioningRetry {
		return false, false
	}
	s.versioningTried = time.Now()
	v, lock, err := s.probeVersions(ctx)
	if err != nil {
		if !s.versioningWarned {
			s.versioningWarned = true
			slog.Warn("could not read whether the bucket keeps versions; deletes only add delete markers until it can be read (give the key the right to read the bucket settings, s3:GetBucketVersioning)",
				"location", s.loc, "err", err)
		}
		return false, false
	}
	s.versioningKnown, s.versioned, s.lockOn = true, v, lock
	return v, lock
}

// probeVersions asks the bucket whether deletes keep versions without an
// Object Lock retention deciding what may go; lockOn tells that Object
// Lock is enabled on it all the same, without a default retention (#130:
// Backblaze B2 buckets created with Object Lock "Enabled"); err is set when
// the answer is not definite.
func (s *S3) probeVersions(ctx context.Context) (versioned, lockOn bool, err error) {
	cfg, err := s.client.GetBucketVersioning(ctx, s.bucket)
	if err != nil {
		if minio.ToErrorResponse(err).Code == "NotImplemented" {
			return false, false, nil // a storage without versions
		}
		return false, false, withClockHint(err)
	}
	if !cfg.Enabled() && !cfg.Suspended() {
		return false, false, nil
	}
	enabled, mode, validity, _, err := s.client.GetObjectLockConfig(ctx, s.bucket)
	switch {
	case err == nil && enabled == "Enabled" && mode != nil && *mode != "" && validity != nil && *validity > 0:
		// A default retention locks every new version: the lock decides
		// what may go; keep today's delete markers.
		return false, false, nil
	case err == nil && enabled == "Enabled":
		// Object Lock enabled, but nothing locks a version unless it was
		// written with a retention or legal hold of its own, which the
		// storage then refuses to delete (#130).
		return true, true, nil
	case err != nil && noAnswer(ctx, err):
		return false, false, err // no answer from the storage (network)
	case err != nil && !noLockConfig(err):
		// Refused (a key without s3:GetBucketObjectLockConfiguration) or
		// an answer it does not understand: a default retention may be
		// there. Treated as lock enabled: a version the storage refuses to
		// delete is then hidden behind a delete marker instead of failing
		// every prune.
		return true, true, nil
	}
	// No Object Lock (no lock configuration, or not implemented).
	return true, false, nil
}

// noLockConfig reports the storage's definite answer that the bucket has
// no Object Lock (no configuration, or no Object Lock support at all).
func noLockConfig(err error) bool {
	switch minio.ToErrorResponse(err).Code {
	case "ObjectLockConfigurationNotFoundError", "NoSuchObjectLockConfiguration", "NotImplemented":
		return true
	}
	return false
}

// noAnswer reports an error that came without an answer of the storage:
// the network, a timeout, a server error or the caller's cancellation.
func noAnswer(ctx context.Context, err error) bool {
	var op *net.OpError
	return ctx.Err() != nil || transientS3(ctx, err) || errors.As(err, &op)
}

// VersioningCheck reads whether the bucket keeps versions, for a
// connection test: err tells that the key may not read the bucket's
// settings (or the storage did not answer).
func (s *S3) VersioningCheck(ctx context.Context) (bool, error) {
	v, _, err := s.probeVersions(ctx)
	return v, err
}

// s3Ver is one version or delete marker of an object.
type s3Ver struct {
	id     string
	marker bool
	size   int64
	etag   string
}

// listVersions lists every version and delete marker of key.
func (s *S3) listVersions(ctx context.Context, name, key string) ([]s3Ver, error) {
	var vs []s3Ver
	err := retryS3(ctx, "list versions of "+name, func() error {
		vs = vs[:0]
		for obj := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: key, WithVersions: true}) {
			if obj.Err != nil {
				return obj.Err
			}
			if obj.Key == key {
				vs = append(vs, s3Ver{id: obj.VersionID, marker: obj.IsDeleteMarker, size: obj.Size, etag: obj.ETag})
			}
		}
		return nil
	})
	return vs, err
}

// removeAllVersions deletes every version of the object and its delete
// markers, so the space is really freed on a versioned bucket (#126), also
// when the object is already hidden behind a delete marker (#130). Data
// versions go first and delete markers last, so a delete that stops
// halfway never brings an older version back. A name without any version
// is reported missing, like on other storage.
//
// lockOn (Object Lock enabled, no default retention): a version the
// storage refuses to delete (a retention or legal hold of its own, or a key
// that may not delete versions) does not stop the deletes of the others;
// the delete markers then stay, the object is hidden behind one like
// before 0.72, and the storage's answer is logged (once per backend).
func (s *S3) removeAllVersions(ctx context.Context, name string, lockOn bool) error {
	key := s.key(name)
	vs, err := s.listVersions(ctx, name, key)
	if err != nil {
		return fmt.Errorf("s3 remove %s: %w", name, withClockHint(err))
	}
	if len(vs) == 0 {
		return fmt.Errorf("%s: %w", name, ErrNotFound)
	}
	for _, v := range vs {
		if v.id == "" {
			// A delete without a version would only add another marker.
			return fmt.Errorf("s3 remove %s: the storage listed a version without an id; nothing was removed", name)
		}
	}
	sort.SliceStable(vs, func(i, j int) bool { return !vs[i].marker && vs[j].marker })
	kept, firstKept := 0, error(nil)
	for _, v := range vs {
		if v.marker && kept > 0 {
			break // a version stays: its delete markers stay too
		}
		err := retryS3(ctx, "remove "+name, func() error {
			return s.client.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{VersionID: v.id})
		})
		if err != nil && lockOn && !v.marker && versionRefused(err) {
			kept++
			if firstKept == nil {
				firstKept = err
			}
			continue
		}
		if err != nil {
			return fmt.Errorf("s3 remove %s: %w", name, withClockHint(err))
		}
	}
	if kept > 0 {
		return s.hideKept(ctx, name, key, kept, firstKept)
	}
	left, err := s.listVersions(ctx, name, key)
	if err != nil {
		return fmt.Errorf("s3 remove %s: check that no version is left: %w", name, withClockHint(err))
	}
	if len(left) > 0 {
		return fmt.Errorf("s3 remove %s: %d versions are still on the storage after the delete", name, len(left))
	}
	return nil
}

// versionRefused reports a delete of a version that the storage refused
// with a definite answer: an Object Lock retention or legal hold
// (lockRefusal), or a key that may not delete versions (AccessDenied).
func versionRefused(err error) bool {
	if lockRefusal(err) {
		return true
	}
	var resp minio.ErrorResponse
	return errors.As(err, &resp) && resp.Code == "AccessDenied"
}

// hideKept finishes removeAllVersions when the storage kept kept versions
// of name (first: its answer for the first one): the object is hidden
// behind a delete marker, as deletes on such buckets did before 0.72, so
// the repository no longer sees it, and the storage's answer is logged once
// per backend. "Free hidden versions" deletes the versions once the storage
// lets them go.
func (s *S3) hideKept(ctx context.Context, name, key string, kept int, first error) error {
	if _, err := s.client.StatObject(ctx, s.bucket, key, minio.StatObjectOptions{}); err == nil {
		err := retryS3(ctx, "remove "+name, func() error {
			return s.client.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{})
		})
		if err != nil {
			return fmt.Errorf("s3 remove %s: %w", name, withClockHint(err))
		}
	} else if !errors.Is(s3NotFound(key, err), ErrNotFound) {
		return fmt.Errorf("s3 remove %s: %w", name, withClockHint(err))
	}
	s.versioningMu.Lock()
	warn := !s.keptWarned
	s.keptWarned = true
	if strings.HasPrefix(name, "data/") {
		s.hidden++
	}
	s.versioningMu.Unlock()
	if warn {
		slog.Warn("the storage refused to delete old versions (an Object Lock retention or legal hold, or a key without the right to delete versions); they are hidden behind a delete marker and keep their space until the storage lets them go, then Free hidden versions on the storage page deletes them; further ones are not logged",
			"location", s.loc, "object", name, "versions", kept, "storage", first)
	}
	return nil
}

func (s *S3) Close() error { return nil }

// retainCache remembers known retain-until dates (keyed by endpoint, bucket
// and key), so repeated backups do not query every shared pack again. With
// RetainCacheFile set it survives restarts and updates of the agent: a lock
// can only be extended, never shortened, so a remembered date is never
// later than the real one.
var retainCache sync.Map

// RetainCacheFile is where the agent keeps retainCache ("" = memory only).
var RetainCacheFile string

var (
	retainLoadOnce sync.Once
	retainSaveMu   sync.Mutex
)

func loadRetainCache() {
	retainLoadOnce.Do(func() {
		if RetainCacheFile == "" {
			return
		}
		b, err := os.ReadFile(RetainCacheFile) // #nosec G304 -- fixed file in the agent's folder (set by the service)
		if err != nil {
			return
		}
		var m map[string]int64
		if json.Unmarshal(b, &m) != nil {
			return
		}
		now := time.Now()
		for k, u := range m {
			if t := time.Unix(u, 0); t.After(now) {
				retainCache.LoadOrStore(k, t)
			}
		}
	})
}

func saveRetainCache() {
	if RetainCacheFile == "" {
		return
	}
	retainSaveMu.Lock()
	defer retainSaveMu.Unlock()
	m := map[string]int64{}
	now := time.Now()
	retainCache.Range(func(k, v any) bool {
		if t := v.(time.Time); t.After(now) {
			m[k.(string)] = t.Unix()
		}
		return true
	})
	b, err := json.Marshal(m)
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(RetainCacheFile), 0o700); err != nil {
		return
	}
	f, err := os.CreateTemp(filepath.Dir(RetainCacheFile), ".retain-*.tmp")
	if err != nil {
		return
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil && cerr == nil {
		err = os.Rename(f.Name(), RetainCacheFile)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
}

// The endpoint is part of the key: two endpoints may have a bucket and
// prefix of the same name (L-26).
func (s *S3) cacheKey(name string) string { return s.loc + "|" + s.key(name) }

func (s *S3) LockDays() int { return s.lockDays }

// KeepLocked extends the COMPLIANCE retention of the named objects that
// would be unlocked within LockDays, of all their versions (lockVersions). Extended locks get 50% extra time, so
// data shared by daily backups is not touched on every run. Retention can
// only be extended, never shortened.
func (s *S3) KeepLocked(ctx context.Context, names []string) (int, error) {
	if s.lockDays <= 0 {
		return 0, nil
	}
	if s.versions != nil {
		return 0, ErrReadOnly
	}
	period := time.Duration(s.lockDays) * 24 * time.Hour
	var mu sync.Mutex
	held := map[string][]versionLock{} // by name, from get for put
	var hidden, replaced, many []string
	get := func(ctx context.Context, name string) (*time.Time, error) {
		vs, err := s.lockVersions(ctx, name)
		if err != nil {
			return nil, err
		}
		var first *time.Time // when the first version is free
		free := false
		for i := range vs {
			if vs[i].until, err = s.lockedUntil(ctx, name, vs[i].id); err != nil {
				if vs[i].id == "" || noAnswer(ctx, err) {
					return nil, err
				}
				// Not known: extending it shows what is wrong.
			}
			if u := vs[i].until; u == nil {
				free = true
			} else if first == nil || u.Before(*first) {
				first = u
			}
		}
		mu.Lock()
		held[name] = vs
		if vs[0].hidden {
			hidden = append(hidden, name)
		}
		if vs[0].replaced {
			replaced = append(replaced, name)
		}
		if vs[0].left > 0 {
			many = append(many, name)
		}
		mu.Unlock()
		if free {
			return nil, nil
		}
		return first, nil
	}
	put := func(ctx context.Context, name string, until time.Time) error {
		mu.Lock()
		vs := held[name]
		mu.Unlock()
		mode := minio.Compliance
		var first error
		for i := range vs {
			if vs[i].until != nil && !vs[i].until.Before(until) {
				continue
			}
			// One that is refused does not keep the others from their lock.
			err := s.client.PutObjectRetention(ctx, s.bucket, s.key(name), minio.PutObjectRetentionOptions{
				Mode: &mode, RetainUntilDate: &until, VersionID: vs[i].id})
			if err == nil {
				vs[i].until = &until
			} else if errors.Is(s3NotFound(name, err), ErrNotFound) && len(vs) > 1 {
				continue // a version the storage removed meanwhile
			} else if first == nil {
				first = err
			}
		}
		return first
	}
	n, err := extendLocks(ctx, names, period, s.cacheKey, get, put)
	if seen := errors.Join(changedObjects(hidden, "deleted (hidden behind a delete marker)"), changedObjects(replaced, "replaced with other content"), manyVersions(many)); seen != nil {
		err = errors.Join(err, seen)
	}
	return n, err
}

// versionLock is a version of an object and when its lock ends (nil: it has
// none). An empty id means the current version.
type versionLock struct {
	id    string
	at    time.Time // when it was written
	until *time.Time
	// Of the object, in the first entry: it is behind a delete marker; its
	// versions are not the same although BackupZit never writes it with other
	// content; how many more versions it has than are returned.
	hidden, replaced bool
	left             int
}

// keepOldest is how many of the oldest versions of an object have their lock
// extended besides the current one. The backup's own version comes before those
// somebody puts over it, and thousands of these must not take hours to extend
// (0.88).
const keepOldest = 20

// keepListFirst is how many entries KeepLocked lists for one object before it
// leaves the object for later (ErrManyVersions); a variable for tests.
var keepListFirst = 5000

// ErrManyVersions marks objects that KeepLocked left out because they have more
// versions than it lists at once: the caller asks for them again with
// WithManyVersions when all others are done.
type ErrManyVersions struct{ Names []string }

func (e *ErrManyVersions) Error() string {
	return fmt.Sprintf("%d objects have very many versions, e.g. %s", len(e.Names), e.Names[0])
}

type manyVersionsKey struct{}

// WithManyVersions makes KeepLocked list objects with any number of versions.
func WithManyVersions(ctx context.Context) context.Context {
	return context.WithValue(ctx, manyVersionsKey{}, true)
}

var errListLater = errors.New("very many versions")

// lockVersions returns the versions of name whose lock is to be extended: the
// current one and the oldest (keepOldest). Whoever has the keys of the bucket
// can upload another object of the same name; the lock of that one alone would
// leave the backup's own version to end. A key that may not list versions leaves
// the current version only, as before 0.86.
func (s *S3) lockVersions(ctx context.Context, name string) ([]versionLock, error) {
	current := []versionLock{{}}
	if s.versionsRefused.Load() {
		return current, nil
	}
	out, markers, err := s.oldestVersions(ctx, name)
	if err != nil {
		if errors.Is(err, errListLater) {
			return nil, err
		}
		if noAnswer(ctx, err) {
			return nil, fmt.Errorf("list its versions: %w", withClockHint(err))
		}
		if !s.versionsRefused.Swap(true) {
			slog.Warn("the storage does not list the versions of objects, or not for this key: only the lock of the current version of each object is extended, not that of an original somebody replaced (give the key the right s3:ListBucketVersions)",
				"location", s.loc, "err", err)
		}
		return current, nil
	}
	if len(out) == 0 {
		return current, nil // also reports an object that is gone
	}
	if markers > 0 {
		if _, err := s.client.StatObject(ctx, s.bucket, s.key(name), minio.StatObjectOptions{}); err != nil && errors.Is(s3NotFound(name, err), ErrNotFound) {
			out[0].hidden = true
		}
	}
	return out, nil
}

// lockedUntil reads when the lock of a version ends, nil when it has none.
func (s *S3) lockedUntil(ctx context.Context, name, id string) (*time.Time, error) {
	_, until, err := s.client.GetObjectRetention(ctx, s.bucket, s.key(name), id)
	if err != nil && noLockConfig(err) {
		return nil, nil
	}
	if err != nil {
		return nil, s3NotFound(name, err)
	}
	return until, nil
}

// oldestVersions lists the data versions of name and returns the newest and the
// keepOldest oldest ones (the newest first), and how many delete markers there
// are. Only those are kept in memory.
func (s *S3) oldestVersions(ctx context.Context, name string) (out []versionLock, markers int, err error) {
	patient := ctx.Value(manyVersionsKey{}) != nil
	key := s.key(name)
	// BackupZit never writes these with other content.
	fixed := strings.HasPrefix(name, "data/") || name == "config"
	err = retryS3(ctx, "list versions of "+name, func() error {
		lctx, cancel := context.WithCancel(ctx)
		defer cancel() // ends the listing when it is left early
		out, markers = nil, 0
		var newest versionLock
		var oldest []versionLock // the oldest first
		var size int64
		var etag string
		n, seen, other, latest := 0, 0, false, false
		for obj := range s.client.ListObjects(lctx, s.bucket, minio.ListObjectsOptions{Prefix: key, WithVersions: true}) {
			if obj.Err != nil {
				return obj.Err
			}
			// Every entry counts, also those of other keys that begin with this
			// name: somebody can put as many of them there.
			if seen++; seen > keepListFirst && !patient {
				return errListLater
			}
			if obj.Key != key {
				continue
			}
			if obj.IsDeleteMarker {
				markers++
				continue
			}
			if obj.VersionID == "" {
				continue
			}
			v := versionLock{id: obj.VersionID, at: obj.LastModified}
			if n == 0 {
				size, etag = obj.Size, obj.ETag
			} else if obj.Size != size || obj.ETag != etag {
				other = fixed
			}
			// The storage says which one is current. By time only where it does
			// not (a delete marker is current): not every storage lists the newest
			// first, and two of one moment cannot be told apart.
			if obj.IsLatest {
				newest, latest = v, true
			} else if !latest && (n == 0 || v.at.After(newest.at)) {
				newest = v
			}
			n++
			i := sort.Search(len(oldest), func(i int) bool { return !oldest[i].at.Before(v.at) })
			if i < keepOldest {
				oldest = slices.Insert(oldest, i, v)
				oldest = oldest[:min(len(oldest), keepOldest)]
			}
		}
		if n == 0 {
			return nil
		}
		out = []versionLock{newest}
		for _, v := range slices.Backward(oldest) {
			if v.id != newest.id {
				out = append(out, v)
			}
		}
		out[0].replaced, out[0].left = other, n-len(out)
		return nil
	})
	return out, markers, err
}

// manyVersions reports objects somebody uploaded many times; nil for none.
func manyVersions(names []string) error {
	if len(names) == 0 {
		return nil
	}
	sort.Strings(names)
	names = slices.Compact(names)
	return fmt.Errorf("%d of the repository's objects have more than %d versions, e.g. %s: the locks of the %d oldest and of the current one were extended, those of the others end; check who has the keys of the bucket", len(names), keepOldest+1, names[0], keepOldest)
}

// changedObjects tells that somebody changed objects of the repository on the
// storage; nil for none.
func changedObjects(names []string, how string) error {
	if len(names) == 0 {
		return nil
	}
	sort.Strings(names)
	names = slices.Compact(names) // a repeated request notes them again
	return fmt.Errorf("%d of the repository's objects were %s on the storage, e.g. %s: their earlier versions are kept and stay locked; check the data of the repository and who has the keys of the bucket", len(names), how, names[0])
}

// extendLocks extends the lock of each object that would end within period
// to period and a half. Each object gets the retries of other requests; one
// that still fails keeps its current lock (the next run tries again) and
// the others are extended anyway. Only a storage that keeps failing
// (keepGiveUp objects in a row) stops the step.
func extendLocks(ctx context.Context, names []string, period time.Duration, cacheKey func(string) string,
	get func(context.Context, string) (*time.Time, error), put func(context.Context, string, time.Time) error) (int, error) {
	loadRetainCache()
	defer saveRetainCache()
	need := time.Now().Add(period)
	// Several objects at a time: one request after another took hours on a
	// slow provider with ~10,000 packs (#38).
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var mu sync.Mutex
	var extended, failed, inARow int
	var firstErr, stopErr error
	var later []string
	fail := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		failed++
		inARow++
		if firstErr == nil {
			firstErr = err
		}
		if stopErr == nil && inARow >= keepGiveUp && ctx.Err() == nil {
			stopErr = fmt.Errorf("%d objects in a row could not be extended, stopping: %w: %w", inARow, ErrKeepStopped, firstErr)
			cancel()
		}
	}
	done := func(ext bool) {
		mu.Lock()
		defer mu.Unlock()
		if ext {
			extended++
		}
		inARow = 0
	}
	one := func(name string) {
		ck := cacheKey(name)
		var until *time.Time
		err := retryS3(wctx, "read the lock of "+name, func() error {
			var err error
			until, err = get(wctx, name)
			return err
		})
		if errors.Is(err, errListLater) {
			mu.Lock()
			later = append(later, name)
			mu.Unlock()
			return
		}
		if err != nil {
			fail(fmt.Errorf("s3 retention of %s: %w", name, err))
			return
		}
		if until != nil && !until.Before(need) {
			retainCache.Store(ck, *until)
			done(false)
			return
		}
		newUntil := need.Add(period / 2).UTC().Truncate(time.Second)
		if err := retryS3(wctx, "extend the lock of "+name, func() error { return put(wctx, name, newUntil) }); err != nil {
			fail(fmt.Errorf("s3 extend retention of %s: %w", name, err))
			return
		}
		retainCache.Store(ck, newUntil)
		done(true)
	}
	jobs := make(chan string)
	var wg sync.WaitGroup
	for w := 0; w < keepWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for name := range jobs {
				one(name)
			}
		}()
	}
feed:
	for _, name := range names {
		if strings.HasPrefix(name, "locks/") {
			continue
		}
		if v, ok := retainCache.Load(cacheKey(name)); ok && !v.(time.Time).Before(need) {
			continue
		}
		select {
		case jobs <- name:
		case <-wctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	var err error
	if len(later) > 0 {
		err = &ErrManyVersions{Names: later}
	}
	switch {
	case ctx.Err() != nil:
		return extended, ctx.Err()
	case stopErr != nil:
		return extended, stopErr
	case failed > 0:
		return extended, errors.Join(err, fmt.Errorf("the lock of %d of %d objects could not be extended (they keep their current lock; the next run tries again): %w", failed, len(names), firstErr))
	}
	return extended, err
}

// ErrKeepStopped marks extending locks that stopped because the storage
// kept failing (callers stop sending more objects).
var ErrKeepStopped = errors.New("the storage keeps failing")

// keepWorkers is how many objects get their lock extended at a time.
const keepWorkers = 16

// keepGiveUp is how many objects in a row may fail (after their retries)
// before extending locks stops: the storage is then down, not slow.
const keepGiveUp = 5

// DefaultRetention returns the bucket's default Object Lock retention
// (mode "COMPLIANCE" or "GOVERNANCE", and days), "" when the bucket has
// none. With a default retention in compliance mode, objects are locked by
// the bucket itself, even when a client (e.g. a compromised agent) writes
// them without a retention of its own.
func (s *S3) DefaultRetention(ctx context.Context) (mode string, days int, err error) {
	enabled, m, validity, unit, err := s.client.GetObjectLockConfig(ctx, s.bucket)
	if err != nil {
		return "", 0, err
	}
	if enabled != "Enabled" || m == nil || validity == nil || unit == nil {
		return "", 0, nil
	}
	days = int(*validity)
	if *unit == minio.Years {
		days *= 365
	}
	return string(*m), days, nil
}

// DefaultRetentionOf returns the default Object Lock retention of b when it
// is (or wraps) an S3 bucket; ok is false for other storage.
func DefaultRetentionOf(ctx context.Context, b Backend) (mode string, days int, ok bool, err error) {
	for b != nil {
		if s, is := b.(*S3); is {
			mode, days, err = s.DefaultRetention(ctx)
			return mode, days, true, err
		}
		w, is := b.(interface{ Unwrap() Backend })
		if !is {
			break
		}
		b = w.Unwrap()
	}
	return "", 0, false, nil
}
