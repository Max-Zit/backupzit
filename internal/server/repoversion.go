package server

import (
	"context"
	"sync"
	"time"

	"github.com/max-zit/backupzit/internal/update"
)

// repoVersions remembers which version the hardened repositories run. Only
// who has an access key is told it; the console asks with the target's.
type repoVersions struct {
	mu sync.Mutex
	m  map[int64]string // by storage target
}

func (v *repoVersions) set(id int64, version string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.m == nil {
		v.m = map[int64]string{}
	}
	v.m[id] = version
}

func (v *repoVersions) get(id int64) string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.m[id]
}

// repoUpdateCommand is the first version with "backupzit-repo update";
// older ones are updated with the install script.
const repoUpdateCommand = "0.85.0"

// outdatedRepo is a hardened repository that runs an older version than
// this console.
type outdatedRepo struct {
	Version string
	Command bool // it has "backupzit-repo update"
}

// outdated tells what the page says about target t (nil: nothing).
func (s *Server) outdatedRepo(t Target) *outdatedRepo {
	v := s.repoVersions.get(t.ID)
	// A build without a release number ("dev") says nothing.
	if t.Kind != "hardened" || v == "" || v[0] < '0' || v[0] > '9' || !update.Newer(s.Version, v) {
		return nil
	}
	return &outdatedRepo{Version: v, Command: !update.Newer(repoUpdateCommand, v)}
}

// checkRepoVersions asks every hardened repository the console reaches for
// its version. One that does not answer keeps what was known.
func (s *Server) checkRepoVersions(ctx context.Context) {
	targets, err := s.store.ListTargets(ctx)
	if err != nil {
		return
	}
	for _, t := range targets {
		s.checkRepoVersion(ctx, t)
	}
}

// checkRepoVersion asks one of them.
func (s *Server) checkRepoVersion(ctx context.Context, t Target) {
	if t.Kind != "hardened" || t.AgentsOnly {
		return
	}
	tctx, cancel := context.WithTimeout(ctx, targetTestTimeout)
	defer cancel()
	be, done, err := openTargetBackend(tctx, t, t.URL)
	if err != nil {
		return
	}
	defer done()
	if h, ok := be.(interface{ ServerVersion() string }); ok {
		s.repoVersions.set(t.ID, h.ServerVersion())
	}
}

// RunRepoVersions checks the versions of the hardened repositories twice a
// day until ctx ends.
func (s *Server) RunRepoVersions(ctx context.Context) {
	t := time.NewTicker(12 * time.Hour)
	defer t.Stop()
	for {
		s.checkRepoVersions(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
