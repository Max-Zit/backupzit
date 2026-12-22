package m365

import (
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// testClient is a signed-in client of a server answering with h.
func testClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	old := GraphURL
	GraphURL = srv.URL + "/v1.0"
	t.Cleanup(func() { GraphURL = old })
	c := NewClient(Credentials{Tenant: "t", Client: "c", Secret: "s"})
	c.token, c.expires = "tok", time.Now().Add(time.Hour)
	return c
}

// #190: item contents are asked for uncompressed, also after the redirect to
// the storage; lists may still be compressed.
func TestDownloadAsksForPlainBytes(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		enc := r.Header.Get("Accept-Encoding")
		switch {
		case strings.HasSuffix(r.URL.Path, "/content"):
			http.Redirect(w, r, "/file", http.StatusFound)
		case strings.HasSuffix(r.URL.Path, "/drive"):
			if enc != "gzip" {
				t.Errorf("list: Accept-Encoding %q", enc)
			}
			_, _ = w.Write([]byte(`{"id":"d1"}`))
		default:
			if enc != "identity" {
				t.Errorf("%s: Accept-Encoding %q, want identity", r.URL.Path, enc)
			}
			_, _ = w.Write([]byte("plain"))
		}
	})
	ctx := context.Background()
	for name, open := range map[string]func() (io.ReadCloser, error){
		"file": func() (io.ReadCloser, error) { return c.Content(ctx, "d", "i") },
		"mail": func() (io.ReadCloser, error) { return c.MIME(ctx, "u", "m") },
	} {
		rc, err := open()
		if err != nil {
			t.Fatal(name, err)
		}
		b, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil || string(b) != "plain" {
			t.Errorf("%s: %q, %v", name, b, err)
		}
	}
	if id, err := c.Drive(ctx, "u"); err != nil || id != "d1" {
		t.Errorf("Drive = %q, %v", id, err)
	}
}

// A server that compresses all the same: the item is stored unpacked, never
// as gzip data; an encoding we do not know is an error.
func TestDownloadCompressedAnyway(t *testing.T) {
	enc := "gzip"
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", enc)
		zw := gzip.NewWriter(w)
		_, _ = zw.Write([]byte("unpacked"))
		_ = zw.Close()
	})
	rc, err := c.Content(context.Background(), "d", "i")
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || string(b) != "unpacked" {
		t.Errorf("content %q, %v", b, err)
	}
	enc = "br"
	if _, err := c.Content(context.Background(), "d", "i"); err == nil || !strings.Contains(err.Error(), "encoding") {
		t.Errorf("unknown encoding: %v", err)
	}
}

// A list that stops in the middle is asked for once more, then it fails.
func TestListStalls(t *testing.T) {
	old := itemIdle
	itemIdle = 100 * time.Millisecond
	defer func() { itemIdle = old }()
	var calls, hang atomic.Int32
	hang.Store(1)
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= hang.Load() {
			_, _ = w.Write([]byte(`{"id":`))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		_, _ = w.Write([]byte(`{"id":"d1"}`))
	})
	if id, err := c.Drive(context.Background(), "u"); err != nil || id != "d1" || calls.Load() != 2 {
		t.Fatalf("Drive = %q, %v after %d calls", id, err, calls.Load())
	}
	calls.Store(0)
	hang.Store(100)
	if _, err := c.Drive(context.Background(), "u"); !errors.Is(err, errNoProgress) || calls.Load() != 2 {
		t.Fatalf("Drive = %v after %d calls, want errNoProgress after 2", err, calls.Load())
	}
}

// An item whose download stalls once is stored by the second try; one that
// always stalls is an item error, and the run goes on (#190).
func TestBackupRetriesStalledItem(t *testing.T) {
	old := itemIdle
	itemIdle = 200 * time.Millisecond
	defer func() { itemIdle = old }()
	srv := newFakeGraph(t)
	inner := srv.Config.Handler
	var once, always atomic.Int32
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stall := strings.HasSuffix(r.URL.Path, "/messages/m1/$value") && once.Add(1) == 1
		if strings.HasSuffix(r.URL.Path, "/messages/m3/$value") {
			always.Add(1)
			stall = true
		}
		if stall {
			_, _ = w.Write([]byte("Subject: "))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		inner.ServeHTTP(w, r)
	})
	c := NewClient(Credentials{Tenant: "contoso.test", Client: "app", Secret: "s3cret"})
	res, err := Backup(context.Background(), newRepo(t), c, Options{Mail: true, Hostname: "proxy"})
	if err != nil {
		t.Fatal(err)
	}
	if once.Load() != 2 || always.Load() != 2 {
		t.Errorf("tries: %d and %d, want 2 and 2", once.Load(), always.Load())
	}
	if len(res.ItemErrors) != 1 || !strings.Contains(res.ItemErrors[0], "Plan") {
		t.Errorf("item errors %q, want only Plan", res.ItemErrors)
	}
}
