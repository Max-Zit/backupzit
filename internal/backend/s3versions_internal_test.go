package backend

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/max-zit/backupzit/internal/testutil"
	"github.com/minio/minio-go/v7"
)

// denyVersioning answers GetBucketVersioning with AccessDenied while
// deny is set, like a key without the right to read bucket settings.
type denyVersioning struct {
	next   http.Handler
	deny   atomic.Bool
	probes atomic.Int32
}

func (d *denyVersioning) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Query().Has("versioning") {
		d.probes.Add(1)
		if d.deny.Load() {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `<Error><Code>AccessDenied</Code><Message>not allowed</Message></Error>`)
			return
		}
	}
	d.next.ServeHTTP(w, r)
}

// #130: a failed versioning probe was remembered as "not versioned" for
// the life of the backend, and an object already hidden behind a delete
// marker never had its versions deleted.
func TestS3VersioningProbeFailureNotRemembered(t *testing.T) {
	old := versioningRetry
	versioningRetry = 0
	defer func() { versioningRetry = old }()
	srv, err := testutil.StartS3Server("bkt")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	target, _ := url.Parse("http://" + srv.Host)
	deny := &denyVersioning{next: httputil.NewSingleHostReverseProxy(target)}
	proxy := httptest.NewServer(deny)
	defer proxy.Close()
	ctx := context.Background()
	be, err := Open(ctx, "s3://"+strings.TrimPrefix(proxy.URL, "http://")+"/bkt/p?tls=false", Options{S3AccessKey: "k", S3SecretKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	s := be.(*S3)
	if err := s.client.EnableVersioning(ctx, "bkt"); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"data/aa/one", "data/aa/two"} {
		if err := s.Save(ctx, n, []byte(n)); err != nil {
			t.Fatal(err)
		}
	}
	if n := versionsOf(t, s, s.key("data/aa/one")); n != 1 {
		t.Skipf("the test S3 server keeps %d versions: no versioning to test", n)
	}

	// The key may not read the setting: the delete only hides the object,
	// and the connection test says why.
	deny.deny.Store(true)
	if err := s.Remove(ctx, "data/aa/one"); err != nil {
		t.Fatal(err)
	}
	if s.versioningKnown {
		t.Fatal("a failed probe was remembered")
	}
	if n := versionsOf(t, s, s.key("data/aa/one")); n != 2 {
		t.Fatalf("%d versions after a delete without the setting, want the data and a delete marker", n)
	}
	c, err := CheckConnection(ctx, be, "s3://x/bkt/p", 0)
	if err != nil {
		t.Fatal(err)
	}
	if c.VersioningErr == nil {
		t.Error("the connection test did not report the missing right")
	}

	// Once the setting can be read, the next delete asks again and frees
	// every version, also of the object hidden before.
	deny.deny.Store(false)
	before := deny.probes.Load()
	if err := s.Remove(ctx, "data/aa/two"); err != nil {
		t.Fatal(err)
	}
	if deny.probes.Load() == before || !s.versioningKnown || !s.versioned {
		t.Fatalf("versioning not asked again: known=%v versioned=%v", s.versioningKnown, s.versioned)
	}
	if err := s.Remove(ctx, "data/aa/one"); err != nil {
		t.Fatalf("an object behind a delete marker: %v", err)
	}
	for _, n := range []string{"data/aa/one", "data/aa/two"} {
		if v := versionsOf(t, s, s.key(n)); v != 0 {
			t.Errorf("%s: %d versions or delete markers left", n, v)
		}
	}
	// A name that never had a version is still reported missing.
	if err := s.Remove(ctx, "data/aa/never"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing object: %v", err)
	}
	// The answer is remembered now.
	before = deny.probes.Load()
	if err := s.Save(ctx, "data/aa/three", []byte("3")); err != nil {
		t.Fatal(err)
	}
	if err := s.Remove(ctx, "data/aa/three"); err != nil {
		t.Fatal(err)
	}
	if deny.probes.Load() != before {
		t.Error("a definite answer was asked again")
	}
}

// versionsOf lists every version and delete marker of key in the bucket.
func versionsOf(t *testing.T, s *S3, key string) int {
	t.Helper()
	n := 0
	for obj := range s.client.ListObjects(context.Background(), s.bucket, minio.ListObjectsOptions{Prefix: key, WithVersions: true}) {
		if obj.Err != nil {
			t.Fatal(obj.Err)
		}
		if obj.Key == key {
			n++
		}
	}
	return n
}

// #126: on a versioned bucket (Backblaze B2 always versions) a delete only
// added a delete marker, so pruned data kept its space. Without Object
// Lock every version is removed now; on an unversioned bucket nothing
// changes.
func TestS3RemoveOnVersionedBucket(t *testing.T) {
	srv, err := testutil.StartS3Server("bkt")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ctx := context.Background()
	open := func() *S3 {
		be, err := Open(ctx, "s3://"+srv.Host+"/bkt/p?tls=false", Options{S3AccessKey: "k", S3SecretKey: "s"})
		if err != nil {
			t.Fatal(err)
		}
		return be.(*S3)
	}

	// Unversioned: a plain delete, nothing left.
	s := open()
	if err := s.Save(ctx, "data/aa/one", []byte("first")); err != nil {
		t.Fatal(err)
	}
	if err := s.Remove(ctx, "data/aa/one"); err != nil {
		t.Fatal(err)
	}
	if s.versioned || versionsOf(t, s, s.key("data/aa/one")) != 0 {
		t.Fatalf("unversioned bucket: versioned=%v, %d versions left", s.versioned, versionsOf(t, s, s.key("data/aa/one")))
	}

	// Versioned: two versions of the same key, and a key that shares its
	// prefix and must stay.
	if err := s.client.EnableVersioning(ctx, "bkt"); err != nil {
		t.Fatal(err)
	}
	s = open()
	for _, v := range []string{"v1", "v2"} {
		if err := s.Save(ctx, "data/bb/two", []byte(v)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Save(ctx, "data/bb/two-keep", []byte("other")); err != nil {
		t.Fatal(err)
	}
	if n := versionsOf(t, s, s.key("data/bb/two")); n < 2 {
		t.Skipf("the test S3 server keeps %d versions: no versioning to test", n)
	}
	if err := s.Remove(ctx, "data/bb/two"); err != nil {
		t.Fatal(err)
	}
	if !s.versioned {
		t.Error("versioning not noticed")
	}
	if n := versionsOf(t, s, s.key("data/bb/two")); n != 0 {
		t.Errorf("%d versions or delete markers left after the delete", n)
	}
	if _, err := s.Load(ctx, "data/bb/two-keep"); err != nil {
		t.Errorf("a key with the same prefix was removed: %v", err)
	}
	if err := s.Remove(ctx, "data/bb/two"); err == nil {
		t.Error("removing a missing object did not report it")
	}
}

// blankVersionIDs empties the version ids of version listings.
type blankVersionIDs struct{ next http.Handler }

func (b blankVersionIDs) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || !r.URL.Query().Has("versions") {
		b.next.ServeHTTP(w, r)
		return
	}
	rec := httptest.NewRecorder()
	b.next.ServeHTTP(rec, r)
	body := regexp.MustCompile(`<VersionId>[^<]*</VersionId>`).ReplaceAll(rec.Body.Bytes(), []byte("<VersionId></VersionId>"))
	for k, v := range rec.Header() {
		if k != "Content-Length" {
			w.Header()[k] = v
		}
	}
	w.WriteHeader(rec.Code)
	_, _ = w.Write(body)
}

// A version listed without an id is refused: deleting it would only add
// another delete marker and look like success.
func TestS3RemoveRefusesVersionWithoutID(t *testing.T) {
	srv, err := testutil.StartS3Server("bkt")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	target, _ := url.Parse("http://" + srv.Host)
	proxy := httptest.NewServer(blankVersionIDs{next: httputil.NewSingleHostReverseProxy(target)})
	defer proxy.Close()
	ctx := context.Background()
	be, err := Open(ctx, "s3://"+strings.TrimPrefix(proxy.URL, "http://")+"/bkt/p?tls=false", Options{S3AccessKey: "k", S3SecretKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	s := be.(*S3)
	if err := s.client.EnableVersioning(ctx, "bkt"); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(ctx, "data/aa/one", []byte("1")); err != nil {
		t.Fatal(err)
	}
	err = s.Remove(ctx, "data/aa/one")
	if err == nil || !strings.Contains(err.Error(), "without an id") {
		t.Fatalf("remove with a blank version id: %v", err)
	}
	if _, err := s.Load(ctx, "data/aa/one"); err != nil {
		t.Errorf("the object went anyway: %v", err)
	}
}
