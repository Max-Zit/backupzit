package repo

import (
	"bytes"
	"context"
	"math/rand/v2"
	"sort"
	"strings"
	"testing"
	"time"
)

// interruptedRepo is a repository with one finished snapshot and the
// remains of a file backup cut off before its snapshot (#151):
//   - folder T1 (indexed pack): f1 (two chunks), f2, inc (a chunk that never
//     arrived) and subfolder S with s1;
//   - folder T2 (pack PB, whose index file was never written): g1, and g2
//     whose chunk is in pack PC, damaged; PB also holds a block map;
//   - the index files of PB and PC are gone, PC's header is overwritten.
type interruptedRepo struct {
	be            *memBackend
	old           ID // the finished snapshot
	t1, t2, ts    ID
	pb, pc        string // pack names
	data          map[string][]byte
	sizesT1       uint64
	sizesT2       uint64
	beforeRecover map[string][]byte
}

func randData(seed uint64, n int) []byte {
	rng := rand.New(rand.NewPCG(seed, seed*7+1))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(rng.UintN(256))
	}
	return b
}

func buildInterrupted(t *testing.T) *interruptedRepo {
	t.Helper()
	ctx := context.Background()
	ir := &interruptedRepo{be: newMemBackend(), data: map[string][]byte{}}
	r := newTestRepo(t, ir.be, 4<<20, Password("pw"))
	defer r.Close()
	save := func(name string, seed uint64, n int) ID {
		b := randData(seed, n)
		ir.data[name] = append(ir.data[name], b...)
		id, _, err := r.SaveBlob(ctx, DataBlob, b)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	tree := func(nodes ...Node) ID {
		tr := &Tree{Nodes: nodes}
		tr.Sort()
		id, err := r.SaveTree(ctx, tr)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	mt := time.Date(2026, 11, 3, 10, 20, 30, 0, time.UTC)
	file := func(name string, ids ...ID) Node {
		return Node{Name: name, Type: NodeFile, Mode: 0o644, ModTime: mt, Size: uint64(len(ir.data[name])), Content: ids}
	}
	dir := func(name string, sub ID) Node {
		return Node{Name: name, Type: NodeDir, Mode: 0o20000000755, ModTime: mt, Subtree: &sub}
	}
	flush := func() {
		if err := r.Flush(ctx); err != nil {
			t.Fatal(err)
		}
	}

	// The finished snapshot.
	o := save("o.txt", 1, 3000)
	oldTree := tree(file("o.txt", o))
	flush()
	sn := &Snapshot{Time: mt, Hostname: "pc", Paths: []string{"/old"}, Tree: oldTree}
	if _, err := r.SaveSnapshot(ctx, sn); err != nil {
		t.Fatal(err)
	}
	ir.old = sn.ID

	// The interrupted run, part one: indexed.
	f1a, f1b := save("f1", 2, 5000), save("f1", 3, 4000)
	f2 := save("f2", 4, 1234)
	s1 := save("s1", 5, 777)
	ir.ts = tree(file("s1", s1))
	missing := Hash([]byte("never stored"))
	inc := file("inc", missing)
	inc.Size = 100
	ir.t1 = tree(file("f1", f1a, f1b), file("f2", f2), inc, dir("S", ir.ts))
	ir.sizesT1 = uint64(9000 + 1234 + 777)
	flush()
	indexed := map[string]bool{}
	for n := range ir.be.objects("index/") {
		indexed[n] = true
	}
	packsBefore := ir.be.objects("data/")

	// Part two: PC (damaged later), then PB; their index files are lost.
	g2 := save("g2", 6, 2000)
	flush()
	for n := range ir.be.objects("data/") {
		if _, ok := packsBefore[n]; !ok {
			ir.pc = n
		}
	}
	packsBefore = ir.be.objects("data/")
	g1 := save("g1", 7, 3333)
	if _, _, err := r.SaveBlob(ctx, MapBlob, randData(8, 64)); err != nil {
		t.Fatal(err)
	}
	ir.t2 = tree(file("g1", g1), file("g2", g2))
	ir.sizesT2 = 3333
	flush()
	for n := range ir.be.objects("data/") {
		if _, ok := packsBefore[n]; !ok {
			ir.pb = n
		}
	}
	if ir.pb == "" || ir.pc == "" {
		t.Fatal("packs of part two not found")
	}
	for n := range ir.be.objects("index/") {
		if !indexed[n] {
			_ = ir.be.Remove(ctx, n)
		}
	}
	pc := ir.be.objs[ir.pc]
	copy(pc[len(pc)-4:], []byte{0xff, 0xff, 0xff, 0xff})
	ir.beforeRecover = ir.be.objects("")
	return ir
}

func openTest(t *testing.T, be *memBackend) *Repository {
	t.Helper()
	r, err := Open(context.Background(), be, Password("pw"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func rootOf(res *RecoverResult, id ID) *RecoveredRoot {
	for i := range res.Roots {
		if res.Roots[i].Tree == id {
			return &res.Roots[i]
		}
	}
	return nil
}

// sameObjects fails when an object that was there changed or went away,
// and returns the names of the new ones (locks left out).
func sameObjects(t *testing.T, before, after map[string][]byte) []string {
	t.Helper()
	for n, b := range before {
		if a, ok := after[n]; !ok || !bytes.Equal(a, b) {
			t.Errorf("%s was changed or removed", n)
		}
	}
	var added []string
	for n := range after {
		if _, ok := before[n]; !ok && !strings.HasPrefix(n, "locks/") {
			added = append(added, n)
		}
	}
	sort.Strings(added)
	return added
}

func TestRecoverPartialDryRun(t *testing.T) {
	ctx := context.Background()
	ir := buildInterrupted(t)
	r := openTest(t, ir.be)
	res, err := r.RecoverPartial(ctx, RecoverOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.UnindexedPacks != 1 || len(res.DamagedPacks) != 1 || res.MapBlobs != 1 {
		t.Fatalf("unindexed %d, damaged %v, map blobs %d; want 1, 1, 1", res.UnindexedPacks, res.DamagedPacks, res.MapBlobs)
	}
	if len(res.Roots) != 2 {
		t.Fatalf("roots %+v, want T1 and T2", res.Roots)
	}
	r1, r2 := rootOf(res, ir.t1), rootOf(res, ir.t2)
	if r1 == nil || r2 == nil {
		t.Fatalf("roots %+v, want T1 %s and T2 %s (not S, not the snapshot's tree)", res.Roots, ir.t1.Short(), ir.t2.Short())
	}
	if r1.Folders != 1 || r1.Files != 3 || r1.Bytes != ir.sizesT1 || r1.IncompleteFiles != 1 || len(r1.Incomplete) != 1 || r1.Incomplete[0] != "inc" {
		t.Errorf("T1: %+v", *r1)
	}
	if r1.Name != "recovered-"+ir.t1.Short() || strings.Join(r1.FirstNames, ",") != "S/,f1,f2,inc" {
		t.Errorf("T1 name %q, first names %v", r1.Name, r1.FirstNames)
	}
	if r2.Folders != 0 || r2.Files != 1 || r2.Bytes != ir.sizesT2 || r2.IncompleteFiles != 1 || r2.Incomplete[0] != "g2" {
		t.Errorf("T2: %+v", *r2)
	}
	if s := res.IncompleteSummary(); !strings.Contains(s, "2 files") {
		t.Errorf("summary %q", s)
	}
	if added := sameObjects(t, ir.beforeRecover, ir.be.objects("")); len(added) != 0 {
		t.Errorf("the dry run wrote %v", added)
	}
}

// With Verify, a pack whose header is intact but whose data is not counts
// as damaged: the folders only it holds are not offered.
func TestRecoverPartialVerifyFindsDamagedData(t *testing.T) {
	ctx := context.Background()
	ir := buildInterrupted(t)
	pb := ir.be.objs[ir.pb]
	pb[10] ^= 0xff
	r := openTest(t, ir.be)
	res, err := r.RecoverPartial(ctx, RecoverOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rootOf(res, ir.t2) == nil {
		t.Fatal("the header-only dry run should still offer T2")
	}
	r = openTest(t, ir.be)
	res, err = r.RecoverPartial(ctx, RecoverOptions{Verify: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.DamagedPacks) != 2 || res.UnindexedPacks != 0 {
		t.Fatalf("damaged %v, unindexed %d", res.DamagedPacks, res.UnindexedPacks)
	}
	if len(res.Roots) != 1 || res.Roots[0].Tree != ir.t1 {
		t.Fatalf("roots %+v, want only T1", res.Roots)
	}
}

func TestSaveRecovered(t *testing.T) {
	ctx := context.Background()
	ir := buildInterrupted(t)
	r := openTest(t, ir.be)
	lock, err := r.Lock(ctx, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.RecoverPartial(ctx, RecoverOptions{Verify: true})
	if err != nil {
		t.Fatal(err)
	}
	sn, err := r.SaveRecovered(ctx, res, SaveRecoveredOptions{Hostname: "laptop", Paths: []string{"/home/c"}, Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	if strings.Join(sn.Tags, ",") != "recovered,incomplete" || sn.Hostname != "laptop" || sn.Stats.Files != 4 || sn.Stats.Bytes != ir.sizesT1+ir.sizesT2 {
		t.Errorf("snapshot %+v", sn)
	}
	added := sameObjects(t, ir.beforeRecover, ir.be.objects(""))
	var snaps, idx int
	for _, n := range added {
		switch {
		case strings.HasPrefix(n, "snapshots/"):
			snaps++
		case strings.HasPrefix(n, "index/"):
			idx++
		case strings.HasPrefix(n, "data/"):
		default:
			t.Errorf("unexpected new object %s", n)
		}
	}
	if snaps != 1 || idx < 2 {
		t.Errorf("new objects %v: want one snapshot, the index of PB and of the new trees", added)
	}

	// A fresh client sees both snapshots and restores the recovered one
	// through the ordinary index, without the incomplete files.
	r2 := openTest(t, ir.be)
	sns, err := r2.ListSnapshots(ctx)
	if err != nil || len(sns) != 2 {
		t.Fatalf("snapshots %v %v", sns, err)
	}
	if sns[0].ID != ir.old && sns[1].ID != ir.old {
		t.Error("the finished snapshot is gone")
	}
	got, err := r2.LoadSnapshot(ctx, sn.ID.String())
	if err != nil {
		t.Fatal(err)
	}
	top, err := r2.LoadTree(ctx, got.Tree)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"recovered-" + ir.t1.Short(): {"S", "f1", "f2"},
		"recovered-" + ir.t2.Short(): {"g1"},
	}
	if len(top.Nodes) != 2 {
		t.Fatalf("top folder %+v", top.Nodes)
	}
	for _, n := range top.Nodes {
		sub, err := r2.LoadTree(ctx, *n.Subtree)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, c := range sub.Nodes {
			names = append(names, c.Name)
			for _, id := range c.Content {
				b, err := r2.LoadBlob(ctx, DataBlob, id)
				if err != nil {
					t.Fatalf("%s/%s: %v", n.Name, c.Name, err)
				}
				if !bytes.Contains(ir.data[c.Name], b) {
					t.Errorf("%s/%s: wrong data", n.Name, c.Name)
				}
			}
		}
		if strings.Join(names, ",") != strings.Join(want[n.Name], ",") {
			t.Errorf("%s holds %v, want %v", n.Name, names, want[n.Name])
		}
	}
	if !r2.idx.Reusable(BlobHandle{Type: TreeBlob, ID: ir.t2}) {
		t.Error("PB is not in the index after the save")
	}
	// A second recovery finds nothing more: the roots are reachable now.
	res2, err := r2.RecoverPartial(ctx, RecoverOptions{})
	if err != nil || len(res2.Roots) != 0 {
		t.Errorf("second recovery: %+v %v", res2, err)
	}
}

// The save is refused while another client holds a lock (a running backup
// writes packs no index names yet), without a lock and without verified
// packs; nothing is written then.
func TestSaveRecoveredRefusals(t *testing.T) {
	ctx := context.Background()
	ir := buildInterrupted(t)

	r := openTest(t, ir.be)
	res, err := r.RecoverPartial(ctx, RecoverOptions{Verify: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.SaveRecovered(ctx, res, SaveRecoveredOptions{}); err == nil || !strings.Contains(err.Error(), "lock") {
		t.Errorf("save without a lock: %v", err)
	}

	r = openTest(t, ir.be)
	lock, err := r.Lock(ctx, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	res, err = r.RecoverPartial(ctx, RecoverOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.SaveRecovered(ctx, res, SaveRecoveredOptions{}); err == nil || !strings.Contains(err.Error(), "verified") {
		t.Errorf("save without verified packs: %v", err)
	}

	other := openTest(t, ir.be)
	olock, err := other.Lock(ctx, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	res, err = r.RecoverPartial(ctx, RecoverOptions{Verify: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.OtherLock == "" {
		t.Error("the other client's lock is not reported")
	}
	if _, err := r.SaveRecovered(ctx, res, SaveRecoveredOptions{}); err == nil || !strings.Contains(err.Error(), "another client") {
		t.Errorf("save while another client holds a lock: %v", err)
	}
	if err := olock.Unlock(); err != nil {
		t.Fatal(err)
	}
	for _, n := range sameObjects(t, ir.beforeRecover, ir.be.objects("")) {
		t.Errorf("a refused save wrote %s", n)
	}
}
