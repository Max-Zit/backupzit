package server

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// closeFlag notes when the repository's storage is closed.
type closeFlag struct {
	backend.Backend
	closed atomic.Bool
}

func (c *closeFlag) Close() error { c.closed.Store(true); return c.Backend.Close() }

// testRelayCache returns a cache whose storage reachable by agents only is
// a fresh local repository per URL; open, if set, runs before connecting.
func testRelayCache(t *testing.T, open func(url string)) (*repoCache, func(url string) *closeFlag) {
	t.Helper()
	var mu sync.Mutex
	flags := map[string]*closeFlag{}
	c := newRepoCache()
	c.relay = func(ctx context.Context, _ Target, url string) (backend.Backend, error) {
		if open != nil {
			open(url)
		}
		dir := t.TempDir()
		be, err := backend.OpenLocal(dir)
		if err != nil {
			return nil, err
		}
		r, err := repo.Init(ctx, be, repo.Password(""))
		if err != nil {
			return nil, err
		}
		_ = r.Close()
		be, err = backend.OpenLocal(dir)
		if err != nil {
			return nil, err
		}
		f := &closeFlag{Backend: be}
		mu.Lock()
		flags[url] = f
		mu.Unlock()
		return f, nil
	}
	return c, func(url string) *closeFlag { mu.Lock(); defer mu.Unlock(); return flags[url] }
}

// TestBrowseCacheKeepsReposOfCachedVolumes: a repository a cached volume
// reads from is not closed when it expires or is dropped; it is closed once
// nothing can use it any more (0.71 S11).
func TestBrowseCacheKeepsReposOfCachedVolumes(t *testing.T) {
	c, flag := testRelayCache(t, nil)
	ctx := context.Background()
	tgt := Target{AgentsOnly: true}
	r, err := c.repo(ctx, tgt, "sftp://a/x")
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * cacheTTL)
	c.mu.Lock()
	c.vols["snap/1"] = &cachedVolume{r: r, used: time.Now()}
	c.repos[relayCacheKey+"sftp://a/x"].used = old
	c.expire()
	c.mu.Unlock()
	if flag("sftp://a/x").closed.Load() {
		t.Fatal("expired repository closed under a cached volume")
	}

	// One snapshot error drops the repository: it is retired, not closed.
	c.drop("sftp://a/x")
	c.mu.Lock()
	c.expire()
	c.mu.Unlock()
	if flag("sftp://a/x").closed.Load() {
		t.Fatal("dropped repository closed under a cached volume")
	}
	// The volume goes, and the request that might hold the repository is
	// long done: now it is closed.
	c.mu.Lock()
	delete(c.vols, "snap/1")
	for _, cr := range c.retired {
		cr.used = old
	}
	c.expire()
	n := len(c.retired)
	c.mu.Unlock()
	if !flag("sftp://a/x").closed.Load() || n != 0 {
		t.Fatalf("retired repository not closed (closed %v, %d retired)", flag("sftp://a/x").closed.Load(), n)
	}

	// The next request opens the repository again.
	r2, err := c.repo(ctx, tgt, "sftp://a/x")
	if err != nil || r2 == r {
		t.Fatalf("reopen: %v (same %v)", err, r2 == r)
	}
}

// TestBrowseCacheConnectsOutsideTheLock: a storage that does not answer
// blocks only the requests for that repository; others are served, and
// requests for the same repository share one connection (0.71 S12).
func TestBrowseCacheConnectsOutsideTheLock(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var slowOpens atomic.Int32
	c, _ := testRelayCache(t, func(url string) {
		if url == "sftp://slow/x" {
			slowOpens.Add(1)
			close(entered)
			<-release
		}
	})
	ctx := context.Background()
	slow := Target{AgentsOnly: true}
	results := make(chan error, 2)
	go func() { _, err := c.repo(ctx, slow, "sftp://slow/x"); results <- err }()
	<-entered

	done := make(chan error, 1)
	go func() { _, err := c.repo(ctx, Target{AgentsOnly: true}, "sftp://fast/x"); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("a stalled storage blocks browsing of another one")
	}

	// A second request for the slow repository waits for the same
	// connection; a cancelled one gives up.
	go func() { _, err := c.repo(ctx, slow, "sftp://slow/x"); results <- err }()
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := c.repo(cctx, slow, "sftp://slow/x"); err == nil {
		t.Fatal("a cancelled request waiting for the connection did not give up")
	}
	close(release)
	for i := 0; i < 2; i++ {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if n := slowOpens.Load(); n != 1 {
		t.Fatalf("slow storage connected %d times, want 1", n)
	}
}
