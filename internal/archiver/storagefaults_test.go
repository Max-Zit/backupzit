package archiver_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

var errNet = errors.New("connection reset (sim)")

// simStore is the storage; simClient one connection to it with a fault.
type simStore struct {
	mu   sync.Mutex
	objs map[string][]byte
}
type simClient struct {
	s    *simStore
	n    int    // operations so far
	at   int    // operation the fault hits (0: none)
	mode string // err, after, crash, crashafter, short, flip, notfound, emptylist, partlist
	hit  string
	dead bool
	mu   sync.Mutex
}

func (c *simClient) step(op, name string) (fault string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dead {
		return "dead"
	}
	c.n++
	if c.at != 0 && c.n == c.at {
		c.hit = op + " " + strings.SplitN(name, "/", 2)[0]
		if strings.HasPrefix(c.mode, "crash") {
			c.dead = true
		}
		return c.mode
	}
	return ""
}
func (c *simClient) Save(_ context.Context, name string, data []byte) error {
	f := c.step("save", name)
	switch f {
	case "dead", "err", "crash":
		return errNet
	}
	c.s.mu.Lock()
	c.s.objs[name] = bytes.Clone(data)
	c.s.mu.Unlock()
	if f == "after" || f == "crashafter" {
		return errNet
	}
	return nil
}
func (c *simClient) get(op, name string) ([]byte, string, error) {
	f := c.step(op, name)
	switch f {
	case "dead", "err", "crash", "after", "crashafter":
		return nil, f, errNet
	case "notfound":
		return nil, f, backend.ErrNotFound
	}
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	b, ok := c.s.objs[name]
	if !ok {
		return nil, f, backend.ErrNotFound
	}
	b = bytes.Clone(b)
	if f == "short" && len(b) > 0 {
		b = b[:len(b)/2]
	}
	if f == "flip" && len(b) > 0 {
		b[len(b)/2] ^= 1
	}
	return b, f, nil
}
func (c *simClient) Load(_ context.Context, name string) ([]byte, error) {
	b, _, err := c.get("load", name)
	return b, err
}
func (c *simClient) LoadRange(_ context.Context, name string, off int64, n int) ([]byte, error) {
	b, f, err := c.get("range", name)
	if err != nil {
		return nil, err
	}
	if off < 0 {
		off += int64(len(b))
	}
	if off < 0 || off+int64(n) > int64(len(b)) {
		if f == "short" {
			return nil, errNet
		}
		return nil, errors.New("range out of bounds")
	}
	return b[off : off+int64(n)], nil
}
func (c *simClient) Size(_ context.Context, name string) (int64, error) {
	b, _, err := c.get("size", name)
	return int64(len(b)), err
}
func (c *simClient) List(_ context.Context, dir string) ([]string, error) {
	f := c.step("list", dir)
	switch f {
	case "dead", "err", "crash", "after", "crashafter":
		return nil, errNet
	case "emptylist":
		return nil, nil
	}
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	var out []string
	for n := range c.s.objs {
		if strings.HasPrefix(n, dir+"/") {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	if f == "partlist" {
		out = out[:len(out)/2]
	}
	return out, nil
}
func (c *simClient) Remove(_ context.Context, name string) error {
	f := c.step("remove", name)
	switch f {
	case "dead", "err", "crash":
		return errNet
	}
	c.s.mu.Lock()
	delete(c.s.objs, name)
	c.s.mu.Unlock()
	if f == "after" || f == "crashafter" {
		return errNet
	}
	return nil
}
func (c *simClient) Location() string { return "sim" }
func (c *simClient) Close() error     { return nil }

type tree map[string][]byte

func writeSrc(t *testing.T, dir string, x tree) {
	_ = os.RemoveAll(dir)
	for n, b := range x {
		p := filepath.Join(dir, n)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// content reads a snapshot back completely.
func content(ctx context.Context, r *repo.Repository, sn *repo.Snapshot, base string) (tree, error) {
	out := tree{}
	var walk func(id repo.ID, p string) error
	walk = func(id repo.ID, p string) error {
		tr, err := r.LoadTree(ctx, id)
		if err != nil {
			return fmt.Errorf("tree %s: %w", p, err)
		}
		for _, n := range tr.Nodes {
			q := p + "/" + n.Name
			switch n.Type {
			case repo.NodeFile:
				var b []byte
				for _, c := range n.Content {
					d, err := r.LoadBlob(ctx, repo.DataBlob, c)
					if err != nil {
						return fmt.Errorf("file %s: %w", q, err)
					}
					b = append(b, d...)
				}
				out[q] = b
			case repo.NodeDir:
				if err := walk(*n.Subtree, q); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(sn.Tree, ""); err != nil {
		return nil, err
	}
	res := tree{}
	for k, v := range out {
		if i := strings.Index(k, "/src/"); i >= 0 {
			res[k[i+5:]] = v
		}
	}
	return res, nil
}
func same(a, b tree) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if !bytes.Equal(v, b[k]) {
			return false
		}
	}
	return true
}

// Every storage operation of a retention run fails once, in every way a
// storage can fail: a backup that was reported good must stay restorable.
// (0.82: one silently incomplete listing of the backups made prune delete
// the data of those it did not see.)
func TestStorageFaultsDuringRetention(t *testing.T) {
	rnd := rand.New(rand.NewPCG(1, 2))
	blob := func(n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte(rnd.Uint32())
		}
		return b
	}
	v1 := tree{"a": blob(70_000), "b": blob(300_000), "d/c": blob(3000), "d/e": []byte("x"), "z": blob(90_000)}
	v2 := tree{"a": v1["a"], "b": blob(250_000), "d/c": v1["d/c"], "d/f": blob(60_000)}
	v3 := tree{"a": v1["a"], "b": v2["b"], "g": blob(50_000)}
	versions := map[string]tree{"v1": v1, "v2": v2, "v3": v3}
	dir := filepath.Join(t.TempDir(), "src")
	pw := repo.Password("")

	// phase runs f with a fresh connection and process.
	type outcome struct{ err error }
	backup := func(ctx context.Context, c *simClient, v string) (*repo.Snapshot, error) {
		writeSrc(t, dir, versions[v])
		r, err := repo.Open(ctx, c, pw)
		if errors.Is(err, repo.ErrNotInitialized) {
			r, err = repo.Init(ctx, c, pw)
		}
		if err != nil {
			return nil, err
		}
		defer r.Close()
		l, err := r.Lock(ctx, false, 0)
		if err != nil {
			return nil, err
		}
		defer l.Unlock()
		return archiver.Run(ctx, r, archiver.Options{Paths: []string{dir}, Hostname: "h", Tags: []string{v}})
	}
	retain := func(ctx context.Context, c *simClient, keep int) error {
		r, err := repo.Open(ctx, c, pw)
		if err != nil {
			return err
		}
		defer r.Close()
		l, err := r.Lock(ctx, true, 0)
		if err != nil {
			return err
		}
		defer l.Unlock()
		sns, err := r.ListSnapshots(ctx)
		if err != nil {
			return err
		}
		sort.Slice(sns, func(i, j int) bool { return sns[i].Time.After(sns[j].Time) })
		for i, sn := range sns {
			if i >= keep {
				if err := r.RemoveSnapshot(ctx, sn.ID); err != nil {
					return err
				}
			}
		}
		_, err = r.Prune(ctx, repo.PruneOptions{RepackUnusedRatio: 0.05})
		return err
	}
	verify := func(ctx context.Context, s *simStore, label string, must map[string]bool) {
		r, err := repo.Open(ctx, &simClient{s: s}, pw)
		if err != nil {
			if len(must) > 0 {
				t.Errorf("%s: repository does not open: %v", label, err)
			}
			return
		}
		defer r.Close()
		sns, err := r.ListSnapshots(ctx)
		if err != nil {
			t.Errorf("%s: list: %v", label, err)
			return
		}
		have := map[string]bool{}
		for _, sn := range sns {
			v := sn.Tags[0]
			got, err := content(ctx, r, sn, dir)
			if err != nil {
				t.Errorf("%s: a listed backup of %s cannot be read: %v", label, v, err)
				continue
			}
			if !same(got, versions[v]) {
				if len(sn.Stats.Errors) == 0 {
					t.Errorf("%s: backup of %s says complete but differs", label, v)
				}
				continue
			}
			have[v] = true
		}
		for v := range must {
			if !have[v] {
				t.Errorf("%s: the successful backup of %s is gone or damaged", label, v)
			}
		}
	}
	// The steps; the fault hits one of them.
	run := func(ctx context.Context, step, at int, mode string) (ops int, hit string) {
		s := &simStore{objs: map[string][]byte{}}
		must := map[string]bool{}
		label := func() string { return fmt.Sprintf("step %d op %d %s (%s)", step, at, mode, hit) }
		do := func(i int, f func(c *simClient) error) error {
			c := &simClient{s: s}
			if i == step {
				c.at, c.mode = at, mode
			}
			time.Sleep(24 * time.Hour) // virtual
			err := f(c)
			if i == step {
				ops, hit = c.n, c.hit
				verify(ctx, s, label(), nil)
			}
			// The next step is another process some hours later: locks of a
			// killed one are stale.
			for n := range s.objs {
				if strings.HasPrefix(n, "locks/") {
					delete(s.objs, n)
				}
			}
			return err
		}
		b := func(i int, v string) {
			if err := do(i, func(c *simClient) error {
				sn, err := backup(ctx, c, v)
				if err == nil && len(sn.Stats.Errors) > 0 {
					return errors.New("with warnings")
				}
				return err
			}); err == nil {
				must[v] = true
			}
		}
		b(1, "v1")
		b(2, "v2")
		if err := do(3, func(c *simClient) error { return retain(ctx, c, 1) }); err == nil || true {
			delete(must, "v1")
		}
		b(4, "v3")
		_ = do(5, func(c *simClient) error { return retain(ctx, c, 2) })
		verify(ctx, s, label()+" at the end", must)
		return ops, hit
	}
	modes := []string{"err", "crash", "crashafter", "emptylist", "partlist"}
	total := 0
	for _, step := range []int{3, 5} {
		n := 0
		synctest.Test(t, func(t *testing.T) { n, _ = run(t.Context(), step, 0, "") })
		t.Logf("step %d: %d operations", step, n)
		for _, m := range modes {
			for at := 1; at <= n+3; at++ {
				synctest.Test(t, func(t *testing.T) { run(t.Context(), step, at, m) })
				total++
			}
		}
	}
	t.Logf("%d faults", total)
}
