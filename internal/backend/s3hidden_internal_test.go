package backend

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/testutil"
	"github.com/minio/minio-go/v7"
)

// #130: hidden versions (objects deleted with only a delete marker) below
// a repository are counted and freed; current objects, their old
// versions and other repositories stay.
func TestS3FreeHidden(t *testing.T) {
	srv, err := testutil.StartS3Server("bkt")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ctx := context.Background()
	open := func(loc string) *S3 {
		be, err := Open(ctx, loc, Options{S3AccessKey: "k", S3SecretKey: "s"})
		if err != nil {
			t.Fatal(err)
		}
		return be.(*S3)
	}
	base := "s3://" + srv.Host + "/bkt/p/"
	s := open(base + "agentA?tls=false")
	other := open(base + "agentAB?tls=false")
	if err := s.client.EnableVersioning(ctx, "bkt"); err != nil {
		t.Fatal(err)
	}
	put := func(b *S3, name, data string) {
		t.Helper()
		if _, err := b.client.PutObject(ctx, "bkt", b.key(name), strings.NewReader(data), int64(len(data)), minio.PutObjectOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	hide := func(b *S3, name string) { // a delete before 0.71: only a marker
		t.Helper()
		if err := b.client.RemoveObject(ctx, "bkt", b.key(name), minio.RemoveObjectOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	put(s, "config", "cfg1")
	put(s, "config", "cfg2") // current, with an old version: stays
	put(s, "data/aa/gone", "0123456789")
	put(s, "data/aa/gone", "01234")
	hide(s, "data/aa/gone") // two old versions and a marker
	put(s, "index/old", "abc")
	hide(s, "index/old")
	put(other, "data/bb/gone", "zz") // another repository: stays
	hide(other, "data/bb/gone")
	if n := versionsOf(t, s, s.key("data/aa/gone")); n != 3 {
		t.Skipf("the test S3 server keeps %d versions: no versioning to test", n)
	}

	st, err := s.FreeHidden(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if st.Objects != 2 || st.Versions != 5 || st.Bytes != 18 || st.Removed != 0 {
		t.Fatalf("preview %+v, want 2 objects, 5 versions, 18 bytes, nothing removed", st)
	}
	if n := versionsOf(t, s, s.key("data/aa/gone")); n != 3 {
		t.Fatalf("the preview removed something: %d versions left", n)
	}

	st, err = s.FreeHidden(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if st.Removed != 5 || st.Freed != 18 || st.Skipped != 0 || st.Failed != 0 || st.Locked != 0 {
		t.Fatalf("free %+v, want 5 removed, 18 bytes", st)
	}
	for _, n := range []string{"data/aa/gone", "index/old"} {
		if v := versionsOf(t, s, s.key(n)); v != 0 {
			t.Errorf("%s: %d versions left", n, v)
		}
	}
	if v := versionsOf(t, s, s.key("config")); v != 2 {
		t.Errorf("a current object lost versions: %d left, want 2", v)
	}
	if b, err := s.Load(ctx, "config"); err != nil || string(b) != "cfg2" {
		t.Errorf("current object: %q %v", b, err)
	}
	if v := versionsOf(t, other, other.key("data/bb/gone")); v != 2 {
		t.Errorf("another repository with the same name start was touched: %d versions left", v)
	}
	if st, err := s.FreeHidden(ctx, false); err != nil || st.Objects != 0 {
		t.Errorf("after freeing: %+v %v", st, err)
	}

	// Immutable storage: the hidden versions are the point-in-time view.
	if _, err := (&S3{client: s.client, bucket: "bkt", prefix: "p/agentA", lockDays: 30}).FreeHidden(ctx, false); err == nil {
		t.Error("immutable storage was not refused")
	}
	// Other storage has no hidden versions.
	if _, err := FreeHiddenOf(ctx, &Local{}, false); !errors.Is(err, ErrNoHiddenVersions) {
		t.Errorf("local storage: %v", err)
	}
}

// fakeObjectLock adds Object Lock answers to the test S3 server: the
// bucket has Object Lock, keys with "locked" have a retention far in the
// future, keys with "held" a legal hold.
type fakeObjectLock struct{ next http.Handler }

func (f fakeObjectLock) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	xml := func(code int, body string) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	}
	noLock := `<Error><Code>NoSuchObjectLockConfiguration</Code><Message>none</Message></Error>`
	switch {
	case r.Method == http.MethodGet && q.Has("object-lock"):
		xml(http.StatusOK, `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>`)
	case r.Method == http.MethodGet && q.Has("retention"):
		if strings.Contains(r.URL.Path, "locked") {
			xml(http.StatusOK, `<Retention><Mode>COMPLIANCE</Mode><RetainUntilDate>2099-01-01T00:00:00Z</RetainUntilDate></Retention>`)
			return
		}
		xml(http.StatusNotFound, noLock)
	case r.Method == http.MethodGet && q.Has("legal-hold"):
		if strings.Contains(r.URL.Path, "held") {
			xml(http.StatusOK, `<LegalHold><Status>ON</Status></LegalHold>`)
			return
		}
		xml(http.StatusNotFound, noLock)
	default:
		f.next.ServeHTTP(w, r)
	}
}

// Versions an Object Lock retention or legal hold protects are skipped and
// counted; their objects keep their delete markers too, so nothing old
// comes back.
func TestS3FreeHiddenSkipsLocked(t *testing.T) {
	srv, err := testutil.StartS3Server("bkt")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	target, _ := url.Parse("http://" + srv.Host)
	proxy := httptest.NewServer(fakeObjectLock{next: httputil.NewSingleHostReverseProxy(target)})
	defer proxy.Close()
	ctx := context.Background()
	be, err := Open(ctx, "s3://"+strings.TrimPrefix(proxy.URL, "http://")+"/bkt/p/agentA?tls=false", Options{S3AccessKey: "k", S3SecretKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	s := be.(*S3)
	if err := s.client.EnableVersioning(ctx, "bkt"); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"data/aa/locked", "data/aa/held", "data/aa/free"} {
		if _, err := s.client.PutObject(ctx, "bkt", s.key(n), strings.NewReader("x"), 1, minio.PutObjectOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := s.client.RemoveObject(ctx, "bkt", s.key(n), minio.RemoveObjectOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if n := versionsOf(t, s, s.key("data/aa/free")); n != 2 {
		t.Skipf("the test S3 server keeps %d versions: no versioning to test", n)
	}
	st, err := s.FreeHidden(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if !st.LockOn || st.Locked != 2 || st.Removed != 2 {
		t.Fatalf("%+v, want Object Lock seen, 2 locked, 2 removed (the free object's version and marker)", st)
	}
	for n, want := range map[string]int{"data/aa/locked": 2, "data/aa/held": 2, "data/aa/free": 0} {
		if v := versionsOf(t, s, s.key(n)); v != want {
			t.Errorf("%s: %d versions left, want %d", n, v, want)
		}
	}
}
