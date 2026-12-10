package backend

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/testutil"
	"github.com/minio/minio-go/v7"
)

func TestThrottledS3(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{minio.ErrorResponse{Code: "SlowDown", StatusCode: 503}, true},
		{fmt.Errorf("read data/x: %w", minio.ErrorResponse{Code: "ServiceUnavailable", StatusCode: 503}), true},
		{minio.ErrorResponse{StatusCode: 429}, true},
		{errors.New("Your account has made too many requests"), true},
		{minio.ErrorResponse{Code: "InternalError", StatusCode: 500}, false},
		{minio.ErrorResponse{Code: "AccessDenied", StatusCode: 403}, false},
		{errors.New("read tcp: connection reset by peer"), false},
		{fmt.Errorf("x: %w", ErrNotFound), false},
	} {
		if got := throttledS3(c.err); got != c.want {
			t.Errorf("throttledS3(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

// A refusal halves the reads at once (of those running), once for all the
// reads refused together; reads that go through raise it again step by
// step up to the normal number; each change is logged once.
func TestReadLimitLowersAndRecovers(t *testing.T) {
	old := s3ReadsRaiseAfter
	s3ReadsRaiseAfter = 2
	t.Cleanup(func() { s3ReadsRaiseAfter = old })
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	ctx := context.Background()
	l := newReadLimit("s3://h/bkt/p")
	slow := minio.ErrorResponse{Code: "SlowDown", StatusCode: 503}
	var gens []uint64
	for i := 0; i < 16; i++ {
		g, err := l.acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		gens = append(gens, g)
	}
	// All 16 are refused: one lowering, to half of 16.
	for _, g := range gens {
		l.release(g, slow)
	}
	if n := l.current(); n != 8 {
		t.Fatalf("limit %d after 16 refused reads, want 8", n)
	}
	if c := strings.Count(buf.String(), "fewer reads at once"); c != 1 {
		t.Fatalf("lowering logged %d times: %s", c, buf.String())
	}

	// Now only 8 run at once: a ninth waits.
	gens = gens[:0]
	for i := 0; i < 8; i++ {
		g, err := l.acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		gens = append(gens, g)
	}
	full, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if _, err := l.acquire(full); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a ninth read got a slot: %v", err)
	}
	// Errors that are not refusals change nothing.
	l.release(gens[0], fmt.Errorf("x: %w", ErrNotFound))
	if n := l.current(); n != 8 {
		t.Fatalf("limit %d after a missing object", n)
	}
	// Reads that go through: +1/4 every 2 reads.
	for _, g := range gens[1:] {
		l.release(g, nil)
	}
	if n := l.current(); n != 8+2+2+3 {
		t.Fatalf("limit %d after 7 reads that went through, want 15", n)
	}
	for i := 0; i < 200 && l.current() < s3ReadsMax; i++ {
		g, _ := l.acquire(ctx)
		l.release(g, nil)
	}
	if n := l.current(); n != s3ReadsMax {
		t.Fatalf("limit %d, not back to %d", n, s3ReadsMax)
	}
	if c := strings.Count(buf.String(), "back to normal"); c != 1 {
		t.Errorf("recovery logged %d times: %s", c, buf.String())
	}
	// A read that started before a lowering and comes back refused later
	// does not lower it again.
	g1, _ := l.acquire(ctx)
	g2, _ := l.acquire(ctx)
	l.release(g1, slow)
	n := l.current()
	l.release(g2, slow)
	if l.current() != n || n != 1 {
		t.Errorf("limit %d then %d, want 1 once", n, l.current())
	}
}

// throttlingS3 answers the first ranged GETs with 503 SlowDown, as
// Backblaze B2 does when an account sends too many requests (#155).
type throttlingS3 struct {
	next    http.Handler
	refuse  atomic.Int32
	refused atomic.Int32
}

func (f *throttlingS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.Header.Get("Range") != "" && f.refuse.Add(-1) >= 0 {
		f.refused.Add(1)
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `<Error><Code>ServiceUnavailable</Code><Message>Your account has made too many requests</Message></Error>`)
		return
	}
	f.next.ServeHTTP(w, r)
}

// The S3 backend lowers its reads at once when the storage refuses reads,
// the reads still succeed (retried), and the number recovers after reads
// that go through; uploads are not limited by it.
func TestS3ReadsAtOnceFollowRefusals(t *testing.T) {
	oldB, oldR := s3Backoff, s3ReadsRaiseAfter
	s3Backoff = []time.Duration{10 * time.Millisecond, 10 * time.Millisecond, 10 * time.Millisecond}
	s3ReadsRaiseAfter = 1
	t.Cleanup(func() { s3Backoff, s3ReadsRaiseAfter = oldB, oldR })

	srv, err := testutil.StartS3Server("bkt")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	target, _ := url.Parse("http://" + srv.Host)
	fake := &throttlingS3{next: httputil.NewSingleHostReverseProxy(target)}
	proxy := httptest.NewServer(fake)
	defer proxy.Close()
	ctx := context.Background()
	be, err := Open(ctx, "s3://"+strings.TrimPrefix(proxy.URL, "http://")+"/bkt/p?tls=false", Options{S3AccessKey: "k", S3SecretKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	s := be.(*S3)
	data := bytes.Repeat([]byte("backupzit"), 1000)
	if err := be.Save(ctx, "data/aa/pack", data); err != nil {
		t.Fatal(err)
	}

	// More refusals than minio-go retries by itself for all eight reads:
	// at least one attempt of ours is refused.
	fake.refuse.Store(8 * s3ClientRetries)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			got, err := be.LoadRange(ctx, "data/aa/pack", int64(i*100), 100)
			if err == nil && !bytes.Equal(got, data[i*100:i*100+100]) {
				err = errors.New("wrong bytes")
			}
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("read with refusals: %v", err)
		}
	}
	if fake.refused.Load() == 0 {
		t.Fatal("test set-up: nothing refused")
	}
	if n := s.reads.current(); n >= s3ReadsMax {
		t.Fatalf("reads at once still %d after refusals", n)
	}
	// Uploads are not held back by the read limit.
	if err := be.Save(ctx, "data/bb/pack", data); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100 && s.reads.current() < s3ReadsMax; i++ {
		if _, err := be.LoadRange(ctx, "data/aa/pack", 0, 10); err != nil {
			t.Fatal(err)
		}
	}
	if n := s.reads.current(); n != s3ReadsMax {
		t.Errorf("reads at once %d, not back to %d", n, s3ReadsMax)
	}
}
