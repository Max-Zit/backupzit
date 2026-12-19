package backend

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/max-zit/backupzit/internal/testutil"
	"github.com/minio/minio-go/v7"
)

// lockBucket puts Object Lock answers in front of the test S3 server, the
// way Backblaze B2 gives them (#130): the bucket's lock configuration,
// per-object retention and legal hold answers, and version deletes the
// storage refuses.
type lockBucket struct {
	next    http.Handler
	lockCfg string // body of GET ?object-lock
	// lockCode: the status of GET ?object-lock (0 = 200)
	lockCode int
	// answer returns the status and body of GET ?retention or ?legal-hold
	// for an object path; 0 = "no retention" (NoSuchObjectLockConfiguration).
	answer func(path, what string) (int, string)
	mu     sync.Mutex
	refuse map[string]string // version id -> refusal message (403 AccessDenied)
}

const (
	lockEnabled        = `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>`
	lockWithRetention  = `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled><Rule><DefaultRetention><Mode>GOVERNANCE</Mode><Days>1</Days></DefaultRetention></Rule></ObjectLockConfiguration>`
	noLockConfigAnswer = `<Error><Code>NoSuchObjectLockConfiguration</Code><Message>none</Message></Error>`
)

func (l *lockBucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	xml := func(code int, body string) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	}
	switch {
	case r.Method == http.MethodGet && q.Has("object-lock"):
		xml(max(l.lockCode, http.StatusOK), l.lockCfg)
		return
	case r.Method == http.MethodGet && (q.Has("retention") || q.Has("legal-hold")):
		what := "retention"
		if q.Has("legal-hold") {
			what = "legal-hold"
		}
		code, body := 0, ""
		if l.answer != nil {
			code, body = l.answer(r.URL.Path, what)
		}
		if code == 0 {
			code, body = http.StatusNotFound, noLockConfigAnswer
		}
		xml(code, body)
		return
	case r.Method == http.MethodDelete && q.Get("versionId") != "":
		l.mu.Lock()
		msg, refused := l.refuse[q.Get("versionId")]
		l.mu.Unlock()
		if refused {
			xml(http.StatusForbidden, `<Error><Code>AccessDenied</Code><Message>`+msg+`</Message></Error>`)
			return
		}
	}
	l.next.ServeHTTP(w, r)
}

func openLockBucket(t *testing.T, lb *lockBucket) (*S3, func()) {
	t.Helper()
	srv, err := testutil.StartS3Server("bkt")
	if err != nil {
		t.Fatal(err)
	}
	target, _ := url.Parse("http://" + srv.Host)
	lb.next = httputil.NewSingleHostReverseProxy(target)
	proxy := httptest.NewServer(lb)
	be, err := Open(context.Background(), "s3://"+strings.TrimPrefix(proxy.URL, "http://")+"/bkt/p/agentA?tls=false", Options{S3AccessKey: "k", S3SecretKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	s := be.(*S3)
	if err := s.client.EnableVersioning(context.Background(), "bkt"); err != nil {
		t.Fatal(err)
	}
	return s, func() { proxy.Close(); srv.Close() }
}

func putVersion(t *testing.T, s *S3, name, data string) string {
	t.Helper()
	info, err := s.client.PutObject(context.Background(), "bkt", s.key(name), strings.NewReader(data), int64(len(data)), minio.PutObjectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return info.VersionID
}

// #130: a B2 bucket with Object Lock "Enabled" but no default retention:
// nothing locks the versions, so a delete removes every one of them; with
// a default retention the lock decides and deletes only add a marker.
func TestS3RemoveObjectLockWithoutDefaultRetention(t *testing.T) {
	ctx := context.Background()
	s, done := openLockBucket(t, &lockBucket{lockCfg: lockEnabled})
	defer done()
	putVersion(t, s, "data/aa/one", "v1")
	putVersion(t, s, "data/aa/one", "v2")
	if n := versionsOf(t, s, s.key("data/aa/one")); n != 2 {
		t.Skipf("the test S3 server keeps %d versions: no versioning to test", n)
	}
	if err := s.Remove(ctx, "data/aa/one"); err != nil {
		t.Fatal(err)
	}
	if n := versionsOf(t, s, s.key("data/aa/one")); n != 0 || !s.versioned || !s.lockOn {
		t.Errorf("Object Lock without default retention: %d versions left (versioned=%v lockOn=%v), want all gone", n, s.versioned, s.lockOn)
	}

	r, done2 := openLockBucket(t, &lockBucket{lockCfg: lockWithRetention})
	defer done2()
	putVersion(t, r, "data/aa/two", "v1")
	putVersion(t, r, "data/aa/two", "v2")
	if err := r.Remove(ctx, "data/aa/two"); err != nil {
		t.Fatal(err)
	}
	if n := versionsOf(t, r, r.key("data/aa/two")); n != 3 || r.versioned {
		t.Errorf("default retention: %d versions or markers (versioned=%v), want the two versions and a delete marker", n, r.versioned)
	}
	if _, err := r.Load(ctx, "data/aa/two"); err == nil {
		t.Error("the object is still visible after the delete")
	}
}

// A version the storage keeps (a retention of its own) does not stop the
// other deletes: the free versions go, the kept one stays hidden behind a
// delete marker, and the delete reports success, like before 0.72.
func TestS3RemoveKeepsRefusedVersionHidden(t *testing.T) {
	ctx := context.Background()
	lb := &lockBucket{lockCfg: lockEnabled, refuse: map[string]string{}}
	s, done := openLockBucket(t, lb)
	defer done()
	putVersion(t, s, "data/aa/one", "v1")
	// The newest version is kept: refusing an older one leaves it current
	// again after the newer ones go, which hideKept covers too, but the
	// test server cannot answer for an object in that state.
	keptID := putVersion(t, s, "data/aa/one", "v2")
	putVersion(t, s, "data/aa/free", "x")
	if n := versionsOf(t, s, s.key("data/aa/one")); n != 2 || keptID == "" {
		t.Skipf("the test S3 server keeps %d versions: no versioning to test", n)
	}
	lb.mu.Lock()
	lb.refuse[keptID] = "Access Denied: the file is protected by an Object Lock retention"
	lb.mu.Unlock()
	if err := s.Remove(ctx, "data/aa/one"); err != nil {
		t.Fatalf("a kept version failed the delete: %v", err)
	}
	if n := versionsOf(t, s, s.key("data/aa/one")); n != 2 {
		t.Errorf("%d versions or markers left, want the kept version and a delete marker", n)
	}
	if _, err := s.Load(ctx, "data/aa/one"); err == nil {
		t.Error("the object with a kept version is still visible")
	}
	if err := s.Remove(ctx, "data/aa/free"); err != nil {
		t.Fatal(err)
	}
	if n := versionsOf(t, s, s.key("data/aa/free")); n != 0 || HiddenKept(s) != 1 {
		t.Errorf("free object: %d versions left; %d objects counted as hidden, want 1 (X2)", n, HiddenKept(s))
	}
}

// FreeHidden on such a bucket: storage answers "no retention" in many ways
// (B2); every definite answer that is no active lock lets the delete be
// tried. A delete the storage refuses because of a lock counts as locked
// with its message; a storage that does not answer leaves the object
// unchecked.
func TestS3FreeHiddenRetentionAnswers(t *testing.T) {
	ctx := context.Background()
	lb := &lockBucket{lockCfg: lockEnabled, refuse: map[string]string{}}
	lb.answer = func(p, what string) (int, string) {
		switch {
		case strings.Contains(p, "invalid"):
			return http.StatusBadRequest, `<Error><Code>InvalidRequest</Code><Message>Bucket is missing Object Lock Configuration</Message></Error>`
		case strings.Contains(p, "notfound"):
			return http.StatusNotFound, `<Error><Code>ObjectLockConfigurationNotFoundError</Code><Message>none</Message></Error>`
		case strings.Contains(p, "empty") && what == "retention":
			return http.StatusOK, `<Retention></Retention>`
		case strings.Contains(p, "denied"):
			return http.StatusForbidden, `<Error><Code>AccessDenied</Code><Message>not allowed to read retention</Message></Error>`
		case strings.Contains(p, "down"):
			return http.StatusServiceUnavailable, `<Error><Code>ServiceUnavailable</Code><Message>try later</Message></Error>`
		}
		return 0, ""
	}
	s, done := openLockBucket(t, lb)
	defer done()
	ids := map[string]string{}
	for _, n := range []string{"data/aa/invalid", "data/aa/notfound", "data/aa/empty", "data/aa/denied", "data/aa/refused", "data/aa/down"} {
		ids[n] = putVersion(t, s, n, "x")
		if err := s.client.RemoveObject(ctx, "bkt", s.key(n), minio.RemoveObjectOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if n := versionsOf(t, s, s.key("data/aa/invalid")); n != 2 {
		t.Skipf("the test S3 server keeps %d versions: no versioning to test", n)
	}
	lb.mu.Lock()
	lb.refuse[ids["data/aa/refused"]] = "object is locked by retention until 2099-01-01"
	lb.mu.Unlock()

	st, err := s.FreeHidden(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if !st.LockOn || st.Removed != 8 || st.Locked != 1 || st.Skipped != 1 || st.Failed != 0 {
		t.Fatalf("%+v, want 4 objects freed (8 versions and markers), 1 locked, 1 not checked", st)
	}
	if st.LockErr == nil || !strings.Contains(st.LockErr.Error(), "locked by retention") {
		t.Errorf("the storage's answer for the locked version: %v", st.LockErr)
	}
	if st.Err == nil {
		t.Error("no error for the unchecked object")
	}
	for n, want := range map[string]int{"data/aa/invalid": 0, "data/aa/notfound": 0, "data/aa/empty": 0, "data/aa/denied": 0, "data/aa/refused": 2, "data/aa/down": 2} {
		if v := versionsOf(t, s, s.key(n)); v != want {
			t.Errorf("%s: %d versions or markers left, want %d", n, v, want)
		}
	}
}

// A key that may not read the bucket's Object Lock configuration: the
// bucket counts as "lock possibly on", so a version the storage refuses to
// delete (a default retention) is hidden behind a delete marker instead of
// failing every prune.
func TestS3RemoveLockConfigRefused(t *testing.T) {
	ctx := context.Background()
	lb := &lockBucket{lockCode: http.StatusForbidden, lockCfg: `<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`, refuse: map[string]string{}}
	s, done := openLockBucket(t, lb)
	defer done()
	id := putVersion(t, s, "data/aa/one", "v1")
	if n := versionsOf(t, s, s.key("data/aa/one")); n != 1 || id == "" {
		t.Skipf("the test S3 server keeps %d versions: no versioning to test", n)
	}
	lb.mu.Lock()
	lb.refuse[id] = "object is WORM protected and cannot be overwritten"
	lb.mu.Unlock()
	if err := s.Remove(ctx, "data/aa/one"); err != nil {
		t.Fatalf("remove on a bucket whose lock configuration cannot be read: %v", err)
	}
	if !s.versioned || !s.lockOn {
		t.Errorf("versioned=%v lockOn=%v, want both (lock possibly on)", s.versioned, s.lockOn)
	}
	if _, err := s.Size(ctx, "data/aa/one"); err == nil {
		t.Error("the refused object is still visible")
	}
}
