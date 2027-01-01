package backend

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/testutil"
	"github.com/minio/minio-go/v7"
)

// retainingBucket keeps a retention per version in front of the test S3
// server, which knows versions but no Object Lock.
type retainingBucket struct {
	next http.Handler

	mu       sync.Mutex
	until    map[string]time.Time // by version ID
	current  map[string]string    // the current version by path
	noList   bool                 // the key may not list versions
	refusal  int                  // status of another refusal to list them
	listings int
}

func (b *retainingBucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	answer := func(code int, body string) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	id := q.Get("versionId")
	if id == "" {
		id = b.current[r.URL.Path]
	}
	switch {
	case q.Has("retention") && id == "":
		answer(http.StatusNotFound, `<Error><Code>NoSuchKey</Code><Message>none</Message></Error>`)
	case q.Has("object-lock"):
		answer(http.StatusOK, lockEnabled)
	case q.Has("versions"):
		b.listings++
		if b.refusal != 0 {
			answer(b.refusal, "") // some answer without a code
			return
		}
		if b.noList {
			answer(http.StatusForbidden, `<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`)
			return
		}
		b.next.ServeHTTP(w, r)
	case q.Has("retention") && r.Method == http.MethodGet:
		until, ok := b.until[id]
		if !ok {
			answer(http.StatusNotFound, noLockConfigAnswer)
			return
		}
		answer(http.StatusOK, `<Retention><Mode>COMPLIANCE</Mode><RetainUntilDate>`+until.UTC().Format(time.RFC3339)+`</RetainUntilDate></Retention>`)
	case q.Has("retention"):
		var v struct {
			Until time.Time `xml:"RetainUntilDate"`
		}
		if err := xml.NewDecoder(r.Body).Decode(&v); err != nil || v.Until.Before(b.until[id]) {
			answer(http.StatusForbidden, `<Error><Code>AccessDenied</Code><Message>shorter retention</Message></Error>`)
			return
		}
		b.until[id] = v.Until
		w.WriteHeader(http.StatusOK)
	default:
		b.next.ServeHTTP(w, r)
	}
}

func openRetaining(t *testing.T) (*retainingBucket, *S3) {
	t.Helper()
	srv, err := testutil.StartS3Server("bkt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	target, _ := url.Parse("http://" + srv.Host)
	b := &retainingBucket{next: httputil.NewSingleHostReverseProxy(target), until: map[string]time.Time{}, current: map[string]string{}}
	proxy := httptest.NewServer(b)
	t.Cleanup(proxy.Close)
	loc := fmt.Sprintf("s3://%s/bkt/p%d/agentA?tls=false", strings.TrimPrefix(proxy.URL, "http://"), time.Now().UnixNano())
	be, err := Open(context.Background(), loc, Options{S3AccessKey: "k", S3SecretKey: "s", S3LockDays: 30})
	if err != nil {
		t.Fatal(err)
	}
	s := be.(*S3)
	if err := s.client.EnableVersioning(context.Background(), "bkt"); err != nil {
		t.Fatal(err)
	}
	return b, s
}

func (b *retainingBucket) put(t *testing.T, s *S3, name, data string, days int) string {
	t.Helper()
	id := putVersion(t, s, name, data)
	if id == "" {
		t.Fatal("the test S3 server gave no version ID")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.current["/bkt/"+s.key(name)] = id
	b.until[id] = time.Now().Add(time.Duration(days) * 24 * time.Hour)
	return id
}

func (b *retainingBucket) days(id string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return int(time.Until(b.until[id]).Hours()/24 + 0.5)
}

// An upload of the same name, also one that is locked for years, and a delete
// marker do not let the lock of the backup's own version end.
func TestS3KeepLockedAllVersions(t *testing.T) {
	ctx := context.Background()
	b, s := openRetaining(t)
	own := b.put(t, s, "data/aa/own", "pack", 10)
	other := b.put(t, s, "data/aa/own", "junk!", 3000)
	gone := b.put(t, s, "data/aa/gone", "pack", 10)
	if err := s.client.RemoveObject(ctx, "bkt", s.key("data/aa/gone"), minio.RemoveObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	same := b.put(t, s, "data/aa/same", "pack", 10)
	b.put(t, s, "data/aa/same", "pack", 10) // an upload that was repeated
	names := []string{"data/aa/own", "data/aa/gone", "data/aa/same"}
	n, err := s.KeepLocked(ctx, names)
	if n != 3 {
		t.Errorf("%d objects extended, want 3 (%v)", n, err)
	}
	for what, id := range map[string]string{"replaced": own, "deleted": gone, "stored twice": same} {
		if d := b.days(id); d != 45 {
			t.Errorf("%s: the backup's version is locked for %d days, want 45", what, d)
		}
	}
	if d := b.days(other); d != 3000 {
		t.Errorf("the longer lock became %d days", d)
	}
	if err == nil || !strings.Contains(err.Error(), "1 of the repository's objects were deleted") || !strings.Contains(err.Error(), "1 of the repository's objects were replaced") {
		t.Errorf("not told: %v", err)
	}
	listings := func() int { b.mu.Lock(); defer b.mu.Unlock(); return b.listings }
	before := listings()
	if n, err := s.KeepLocked(ctx, names); n != 0 || err != nil || listings() != before {
		t.Errorf("locked long enough, asked again: %d %v", n, err)
	}
}

// A storage that does not know the request: the same, at once and without
// asking again for every object.
func TestS3KeepLockedVersionListUnknown(t *testing.T) {
	fastRetries(t)
	for _, status := range []int{http.StatusNotImplemented, http.StatusMethodNotAllowed} {
		b, s := openRetaining(t)
		b.refusal = status
		var names, ids []string
		for i := range 40 {
			names = append(names, fmt.Sprintf("data/aa/%02d", i))
			ids = append(ids, b.put(t, s, names[i], "x", 10))
		}
		if n, err := s.KeepLocked(context.Background(), names); n != len(names) || err != nil {
			t.Errorf("%d: %d extended, %v", status, n, err)
		}
		for _, id := range ids {
			if d := b.days(id); d != 45 {
				t.Fatalf("%d: locked for %d days, want 45", status, d)
			}
		}
		b.mu.Lock()
		if b.listings > keepWorkers {
			t.Errorf("%d: asked %d times", status, b.listings)
		}
		b.mu.Unlock()
	}
}

// A key that may not list versions: the current version as before.
func TestS3KeepLockedWithoutVersionList(t *testing.T) {
	b, s := openRetaining(t)
	b.noList = true
	one, two := b.put(t, s, "data/aa/one", "1", 10), b.put(t, s, "data/aa/two", "2", 10)
	if n, err := s.KeepLocked(context.Background(), []string{"data/aa/one", "data/aa/two"}); n != 2 || err != nil {
		t.Fatalf("%d %v", n, err)
	}
	if b.days(one) != 45 || b.days(two) != 45 {
		t.Errorf("locked for %d and %d days", b.days(one), b.days(two))
	}
	if n, err := s.KeepLocked(context.Background(), []string{"data/aa/missing"}); n != 0 || err == nil {
		t.Errorf("a missing object: %d %v", n, err)
	}
}

// Hundreds of versions somebody put over an object: the lock of the oldest
// ones and of the current one is extended, the others are only told.
func TestS3KeepLockedManyVersions(t *testing.T) {
	b, s := openRetaining(t)
	own := b.put(t, s, "data/aa/own", "pack", 10)
	var planted []string
	for range 60 {
		planted = append(planted, b.put(t, s, "data/aa/own", "junk!", 10))
	}
	last := planted[len(planted)-1]
	n, err := s.KeepLocked(context.Background(), []string{"data/aa/own"})
	if n != 1 || err == nil || !strings.Contains(err.Error(), "more than 21 versions") || !strings.Contains(err.Error(), "were replaced") {
		t.Errorf("%d %v", n, err)
	}
	if b.days(own) != 45 || b.days(last) != 45 {
		t.Errorf("the backup's version is locked for %d days, the current one for %d", b.days(own), b.days(last))
	}
	extended := 0
	for _, id := range planted {
		if b.days(id) == 45 {
			extended++
		}
	}
	if extended != keepOldest { // 19 of the oldest besides the own one, and the current
		t.Errorf("%d planted versions extended", extended)
	}
}

// So do other objects whose names begin with this one.
func TestS3KeepLockedCountsOtherKeys(t *testing.T) {
	old := keepListFirst
	keepListFirst = 10
	defer func() { keepListFirst = old }()
	ctx := context.Background()
	b, s := openRetaining(t)
	own := b.put(t, s, "config", "config", 10)
	for i := range 15 {
		b.put(t, s, fmt.Sprintf("config%02d", i), "junk!", 10)
	}
	var mv *ErrManyVersions
	if n, err := s.KeepLocked(ctx, []string{"config"}); n != 0 || !errors.As(err, &mv) {
		t.Errorf("%d %v", n, err)
	}
	if n, err := s.KeepLocked(WithManyVersions(ctx), []string{"config"}); n != 1 || err != nil || b.days(own) != 45 {
		t.Errorf("asked again: %d %v, %d days", n, err, b.days(own))
	}
}

// An object with more versions than are listed at once waits, the others of the
// call are extended; asked for again it is listed to the end.
func TestS3KeepLockedListsManyVersionsLater(t *testing.T) {
	old := keepListFirst
	keepListFirst = 10
	defer func() { keepListFirst = old }()
	ctx := context.Background()
	b, s := openRetaining(t)
	own := b.put(t, s, "config", "config", 10)
	for range 15 {
		b.put(t, s, "config", "junk!", 10)
	}
	pack := b.put(t, s, "data/aa/pack", "pack", 10)
	n, err := s.KeepLocked(ctx, []string{"config", "data/aa/pack"})
	mv, ok := err.(*ErrManyVersions)
	if n != 1 || !ok || len(mv.Names) != 1 || mv.Names[0] != "config" || b.days(pack) != 45 || b.days(own) != 10 {
		t.Fatalf("%d %v, pack %d days, config %d", n, err, b.days(pack), b.days(own))
	}
	if n, err := s.KeepLocked(WithManyVersions(ctx), mv.Names); n != 1 || b.days(own) != 45 || err == nil || !strings.Contains(err.Error(), "were replaced") {
		t.Errorf("asked again: %d %v, config %d days", n, err, b.days(own))
	}
}
