package repo

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

// writeNote stores a recover note of run naming folders (written at
// written; zero: now).
func writeNote(t *testing.T, r *Repository, run int64, written time.Time, folders ...NotedFolder) *RecoverNote {
	t.Helper()
	n := &RecoverNote{Run: run, Job: 3, Hostname: "laptop", Paths: []string{`C:\Data`}, Started: time.Now().Add(-time.Hour), Written: written, Folders: folders}
	if _, err := r.saveRecoverNote(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	return n
}

func notes(t *testing.T, r *Repository) []*RecoverNote {
	t.Helper()
	ns, bad, err := r.RecoverNotes(context.Background())
	if err != nil || len(bad) > 0 {
		t.Fatalf("notes: %v %v", bad, err)
	}
	return ns
}

// A noted folder names its root directly; a noted subfolder names its root
// through the folder listings above it (they finished after the note).
func TestRecoverNotesNameRoots(t *testing.T) {
	ctx := context.Background()
	ir := buildInterrupted(t)
	r := openTest(t, ir.be)
	// S lies in T1: T1 is C:\Data\Projects.
	writeNote(t, r, 42, time.Time{}, NotedFolder{Comps: []string{"C", "Data", "Projects", "S"}, Tree: ir.ts})
	res, err := r.RecoverPartial(ctx, RecoverOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r1, r2 := rootOf(res, ir.t1), rootOf(res, ir.t2)
	if r1 == nil || r2 == nil {
		t.Fatalf("roots %+v", res.Roots)
	}
	if r1.Path != `C:\Data\Projects` || strings.Join(r1.Comps, "/") != "C/Data/Projects" || r1.Run != 42 {
		t.Errorf("T1 path %q comps %v run %d", r1.Path, r1.Comps, r1.Run)
	}
	if r2.Path != "" || r2.Comps != nil || r2.Run != 0 || r2.Name != "recovered-"+ir.t2.Short() {
		t.Errorf("T2 (no note) %+v", *r2)
	}

	// A note that names T2 itself; the listings disagreeing with a note
	// (a wrong name on the way up) leave the path unknown.
	r = openTest(t, ir.be)
	writeNote(t, r, 43, time.Time{}, NotedFolder{Comps: []string{"home", "c", "mail"}, Tree: ir.t2})
	res, err = r.RecoverPartial(ctx, RecoverOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if r2 := rootOf(res, ir.t2); r2 == nil || r2.Path != "/home/c/mail" || r2.Run != 43 {
		t.Errorf("T2 %+v", r2)
	}

	ir2 := buildInterrupted(t)
	r = openTest(t, ir2.be)
	writeNote(t, r, 44, time.Time{}, NotedFolder{Comps: []string{"C", "Data", "Projects", "NotS"}, Tree: ir2.ts})
	res, err = r.RecoverPartial(ctx, RecoverOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Nor the run (0.73 second review R73-1): a walk whose names disagree
	// with the note proves nothing.
	if r1 := rootOf(res, ir2.t1); r1 == nil || r1.Path != "" || r1.Run != 0 {
		t.Errorf("T1 with a disagreeing note %+v", r1)
	}
}

// A run's recovery takes only the folders its notes attribute to it; a run
// without any takes nothing, never the folders no note names (they may be
// another job's, 0.73 review L2). Only without a run (the command line)
// are those taken too.
func TestRecoverPartialRunFilter(t *testing.T) {
	ctx := context.Background()
	ir := buildInterrupted(t)
	r := openTest(t, ir.be)
	writeNote(t, r, 42, time.Time{}, NotedFolder{Comps: []string{"C", "Data", "Projects"}, Tree: ir.t1})
	for _, c := range []struct {
		run  int64
		want []ID
	}{{42, []ID{ir.t1}}, {7, nil}, {0, []ID{ir.t1, ir.t2}}} {
		res, err := r.RecoverPartial(ctx, RecoverOptions{Run: c.run})
		if err != nil {
			t.Fatal(err)
		}
		var got, want []string
		for _, root := range res.Roots {
			got = append(got, root.Tree.String())
		}
		for _, id := range c.want {
			want = append(want, id.String())
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("run %d: roots %+v, want %v", c.run, res.Roots, c.want)
		}
	}
}

// The saved snapshot holds the folders under their real paths (where a
// backup puts them), the others as recovered-<id>; it records the roots, so
// that they are not offered again, and the notes of the run go.
func TestSaveRecoveredRealPaths(t *testing.T) {
	ctx := context.Background()
	ir := buildInterrupted(t)
	r := openTest(t, ir.be)
	writeNote(t, r, 42, time.Time{}, NotedFolder{Comps: []string{"C", "Data", "Projects", "S"}, Tree: ir.ts})
	writeNote(t, r, 9, time.Time{}, NotedFolder{Comps: []string{"C", "Other"}, Tree: ID{1}})
	lock, err := r.Lock(ctx, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.RecoverPartial(ctx, RecoverOptions{Verify: true})
	if err != nil {
		t.Fatal(err)
	}
	when := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	sn, err := r.SaveRecovered(ctx, res, SaveRecoveredOptions{Hostname: "laptop", Paths: []string{`C:\Data`}, Version: "test", Tags: []string{"run:42", "job:3"}, Time: when, Run: 42})
	if err != nil {
		t.Fatal(err)
	}
	_ = lock.Unlock()
	if strings.Join(sn.Tags, ",") != "run:42,job:3,recovered,incomplete" || !sn.Time.Equal(when) || len(sn.RecoveredTrees) != 2 {
		t.Errorf("snapshot tags %v time %v trees %v", sn.Tags, sn.Time, sn.RecoveredTrees)
	}
	r2 := openTest(t, ir.be)
	top, err := r2.LoadTree(ctx, sn.Tree)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, n := range top.Nodes {
		names = append(names, n.Name)
	}
	if strings.Join(names, ",") != "C,recovered-"+ir.t2.Short() {
		t.Fatalf("top folder %v", names)
	}
	cur := top
	for _, name := range []string{"C", "Data", "Projects"} {
		n := cur.Find(name)
		if n == nil || n.Subtree == nil {
			t.Fatalf("%s missing", name)
		}
		if cur, err = r2.LoadTree(ctx, *n.Subtree); err != nil {
			t.Fatal(err)
		}
	}
	if cur.Find("f1") == nil || cur.Find("S") == nil || cur.Find("inc") != nil {
		t.Errorf("C/Data/Projects holds %+v", cur.Nodes)
	}
	left := notes(t, r2)
	if len(left) != 1 || left[0].Run != 9 {
		t.Errorf("notes left %+v, want only run 9's", left)
	}
	if res2, err := r2.RecoverPartial(ctx, RecoverOptions{}); err != nil || len(res2.Roots) != 0 {
		t.Errorf("second recovery: %+v %v", res2, err)
	}
}

func TestPlaceRecoveredConflicts(t *testing.T) {
	d := &recoveredDir{}
	for _, c := range []struct {
		comps []string
		ok    bool
	}{
		{[]string{"C", "Data"}, true},
		{[]string{"C", "Data"}, false},        // taken
		{[]string{"C", "Data", "Sub"}, false}, // inside a root
		{[]string{"C"}, false},                // above a root
		{[]string{"C", "..", "x"}, false},     // not a plain name
		{[]string{"C", `a\b`}, false},         // separator
		{nil, false},                          // unknown
		{[]string{"home", "c"}, true},         //
		{[]string{"C", "Other", "x"}, true},   //
		{[]string{"C", "Other", "x:"}, false}, // a drive
		{[]string{"recovered-abc"}, true},     //
		{[]string{"recovered-abc"}, false},    //
		{[]string{"C", "Other", "y", ""}, false},
	} {
		if got := d.place(c.comps, ID{2}, time.Now()); got != c.ok {
			t.Errorf("place %q = %v, want %v", c.comps, got, c.ok)
		}
	}
	if d.kids["C"].kids["Other"].kids["y"] != nil {
		t.Error("a refused path left a folder behind")
	}
}

// The noter lists the finished folders whose parent is not finished: a
// parent replaces its children. A failed backup leaves its note, a saved
// one removes it.
func TestRecoverNoter(t *testing.T) {
	ctx := context.Background()
	be := newMemBackend()
	r := newTestRepo(t, be, 4<<20, Password("pw"))
	n := NewRecoverNoter(r, RecoverNote{Run: 5, Hostname: "pc"}, time.Hour, func(err error) { t.Error(err) })
	n.FolderDone([]string{"C", "Data", "a", "x"}, ID{1})
	n.FolderDone([]string{"C", "Data", "a", "y"}, ID{2})
	n.FolderDone([]string{"C", "Data", "a"}, ID{3})
	n.FolderDone([]string{"C", "Data", "b"}, ID{4})
	n.FolderDone(nil, ID{9})
	if got := n.Finish(ctx, false); got != 2 {
		t.Fatalf("noted %d folders, want 2 (a and b)", got)
	}
	ns := notes(t, r)
	if len(ns) != 1 || ns[0].Run != 5 || len(ns[0].Folders) != 2 || ns[0].Folders[0].Tree != (ID{3}) || ns[0].Folders[1].Tree != (ID{4}) {
		t.Fatalf("notes %+v", ns)
	}
	if strings.Join(ns[0].Folders[0].Comps, "/") != "C/Data/a" {
		t.Errorf("comps %v", ns[0].Folders[0].Comps)
	}
	// Each write replaces the note before it.
	n2 := NewRecoverNoter(r, RecoverNote{Run: 6}, time.Hour, nil)
	n2.FolderDone([]string{"x"}, ID{5})
	n2.write(ctx)
	n2.FolderDone([]string{"y"}, ID{6})
	n2.write(ctx)
	if c := len(notes(t, r)); c != 2 {
		t.Errorf("%d notes, want run 5's and the newest of run 6", c)
	}
	n2.Finish(ctx, true)
	if ns := notes(t, r); len(ns) != 1 || ns[0].Run != 5 {
		t.Errorf("after a saved backup: %+v", ns)
	}
	if removed, err := r.RemoveRecoverNotes(ctx, 5); err != nil || removed != 1 || len(notes(t, r)) != 0 {
		t.Errorf("dismiss: %d %v", removed, err)
	}
}

// Prune keeps the data of an interrupted backup that a live note names
// (also in a pack no index names: verified and indexed again), not what
// no note names; expired notes (too old, or written far ahead) go, and
// with them what they kept.
func TestPruneKeepsRecoverable(t *testing.T) {
	ctx := context.Background()
	ir := buildInterrupted(t)
	r := openTest(t, ir.be)
	writeNote(t, r, 42, time.Time{}, NotedFolder{Comps: []string{"C", "Data", "Projects"}, Tree: ir.t1}, NotedFolder{Comps: []string{"C", "Mail"}, Tree: ir.t2})
	old := writeNote(t, r, 41, time.Now().Add(-RecoverGrace-time.Hour), NotedFolder{Comps: []string{"C", "Old"}, Tree: ID{7}})
	ahead := writeNote(t, r, 40, time.Now().Add(3*24*time.Hour), NotedFolder{Comps: []string{"C", "Ahead"}, Tree: ID{8}})
	st, err := r.Prune(ctx, PruneOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if st.RecoverHeld != 1 || st.HeldUntil.IsZero() || st.RecoverNotesRemoved != 2 {
		t.Errorf("held %d until %v, notes removed %d", st.RecoverHeld, st.HeldUntil, st.RecoverNotesRemoved)
	}
	if _, ok := ir.be.objs[old.Name]; ok {
		t.Error("the expired note is still there")
	}
	if _, ok := ir.be.objs[ahead.Name]; ok {
		t.Error("the note written ahead is still there")
	}
	if _, ok := ir.be.objs[ir.pb]; !ok {
		t.Error("prune deleted the pack of T2 that a note names")
	}
	if _, ok := ir.be.objs[ir.pc]; ok {
		t.Error("the damaged pack no note can use is still there")
	}
	r = openTest(t, ir.be)
	res, err := r.RecoverPartial(ctx, RecoverOptions{Verify: true})
	if err != nil {
		t.Fatal(err)
	}
	r1, r2 := rootOf(res, ir.t1), rootOf(res, ir.t2)
	if r1 == nil || r1.Files != 3 || r1.Path != `C:\Data\Projects` || r2 == nil || r2.Files != 1 {
		t.Fatalf("after prune: %+v", res.Roots)
	}
	if res.UnindexedPacks != 0 {
		t.Errorf("PB should be indexed by the prune, %d unindexed", res.UnindexedPacks)
	}

	// The note expires: the next prune frees the data and removes it.
	for _, n := range notes(t, r) {
		delete(ir.be.objs, n.Name)
	}
	writeNote(t, r, 42, time.Now().Add(-RecoverGrace-time.Minute), NotedFolder{Comps: []string{"C", "Data", "Projects"}, Tree: ir.t1})
	st, err = r.Prune(ctx, PruneOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if st.RecoverHeld != 0 || st.RecoverNotesRemoved != 1 || st.PacksDeleted == 0 {
		t.Errorf("after expiry: %+v", st)
	}
	r = openTest(t, ir.be)
	if res, err := r.RecoverPartial(ctx, RecoverOptions{}); err != nil || len(res.Roots) != 0 {
		t.Errorf("after expiry the data should be gone: %+v %v", res, err)
	}
	if len(notes(t, r)) != 0 {
		t.Error("notes left")
	}
}

// A dry run keeps what notes name too, and removes no note.
func TestPruneDryRunKeepsNotes(t *testing.T) {
	ctx := context.Background()
	ir := buildInterrupted(t)
	r := openTest(t, ir.be)
	before, err := r.Prune(ctx, PruneOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	writeNote(t, r, 42, time.Time{}, NotedFolder{Comps: []string{"C", "Data", "Projects"}, Tree: ir.t1})
	writeNote(t, r, 41, time.Now().Add(-RecoverGrace-time.Hour), NotedFolder{Tree: ID{7}})
	after, err := r.Prune(ctx, PruneOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if after.BytesFreed >= before.BytesFreed || after.RecoverHeld != 1 {
		t.Errorf("dry run frees %d with the note, %d without; held %d", after.BytesFreed, before.BytesFreed, after.RecoverHeld)
	}
	if len(notes(t, r)) != 2 {
		t.Error("a dry run removed a note")
	}
}

// sharedRoots is a repository without snapshots holding the remains of
// interrupted runs whose folders share trees (the same content).
type sharedRoots struct {
	be                *memBackend
	empty, shared     ID // an empty folder, a folder with one file
	ya, zb            ID // folders only in A, only in B
	ra, rb, rd, rboth ID
}

func buildSharedRoots(t *testing.T) *sharedRoots {
	t.Helper()
	ctx := context.Background()
	s := &sharedRoots{be: newMemBackend()}
	r := newTestRepo(t, s.be, 4<<20, Password("pw"))
	defer r.Close()
	tree := func(nodes ...Node) ID {
		tr := &Tree{Nodes: nodes}
		tr.Sort()
		id, err := r.SaveTree(ctx, tr)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	file := func(name string, seed uint64) Node {
		b := randData(seed, 500)
		id, _, err := r.SaveBlob(ctx, DataBlob, b)
		if err != nil {
			t.Fatal(err)
		}
		return Node{Name: name, Type: NodeFile, Mode: 0o644, Size: uint64(len(b)), Content: []ID{id}}
	}
	dir := func(name string, sub ID) Node {
		return Node{Name: name, Type: NodeDir, Mode: 0o20000000755, Subtree: &sub}
	}
	s.empty = tree()
	s.shared = tree(file("same.txt", 1))
	s.ya = tree(file("a.txt", 2))
	s.zb = tree(file("b.txt", 3))
	// Run A's root and run B's root both hold an empty "x" and the same
	// "q"; a dismissed run's root holds the empty "x" and the same content
	// as "w"; another root holds it as "p".
	s.ra = tree(dir("x", s.empty), dir("q", s.shared), dir("y", s.ya), file("ra", 4))
	s.rb = tree(dir("x", s.empty), dir("q", s.shared), dir("z", s.zb), file("rb", 5))
	s.rd = tree(dir("x", s.empty), dir("w", s.shared), file("rd", 6))
	s.rboth = tree(dir("p", s.shared), file("rp", 7))
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	return s
}

// Folders with the same content share a tree (all empty folders do): a
// noted folder whose tree lies in several roots by its path attributes
// none of them, an empty one says nothing, and a root a note names itself
// stays with that note's run (0.73 second review R73-1).
func TestRecoverNotesSharedTrees(t *testing.T) {
	ctx := context.Background()
	s := buildSharedRoots(t)
	attributed := func(r *Repository) map[ID]int64 {
		t.Helper()
		res, err := r.RecoverPartial(ctx, RecoverOptions{})
		if err != nil {
			t.Fatal(err)
		}
		m := map[ID]int64{}
		for _, root := range res.Roots {
			m[root.Tree] = root.Run
		}
		return m
	}

	// Only shared folders noted: the empty "x" and the "q" that lies in
	// both A's and B's root by the same name.
	r := openTest(t, s.be)
	writeNote(t, r, 1, time.Time{}, NotedFolder{Comps: []string{"C", "A", "x"}, Tree: s.empty}, NotedFolder{Comps: []string{"C", "A", "q"}, Tree: s.shared})
	writeNote(t, r, 2, time.Time{}, NotedFolder{Comps: []string{"C", "B", "x"}, Tree: s.empty}, NotedFolder{Comps: []string{"C", "B", "q"}, Tree: s.shared})
	got := attributed(r)
	for _, id := range []ID{s.ra, s.rb, s.rd, s.rboth} {
		if run, ok := got[id]; !ok || run != 0 {
			t.Errorf("root %s: run %d (found %v), want none", id.Short(), run, ok)
		}
	}
	for _, run := range []int64{1, 2} {
		if res, err := r.RecoverPartial(ctx, RecoverOptions{Run: run}); err != nil || len(res.Roots) != 0 {
			t.Errorf("run %d takes %+v (%v), want nothing", run, res.Roots, err)
		}
	}

	// A folder only in one root attributes it; the dismissed run's root
	// (no note of its own) is not taken through the empty "x".
	s = buildSharedRoots(t)
	r = openTest(t, s.be)
	writeNote(t, r, 1, time.Time{}, NotedFolder{Comps: []string{"C", "A", "x"}, Tree: s.empty}, NotedFolder{Comps: []string{"C", "A", "y"}, Tree: s.ya})
	writeNote(t, r, 2, time.Time{}, NotedFolder{Comps: []string{"C", "B", "x"}, Tree: s.empty}, NotedFolder{Comps: []string{"C", "B", "z"}, Tree: s.zb})
	res, err := r.RecoverPartial(ctx, RecoverOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if a := rootOf(res, s.ra); a == nil || a.Run != 1 || a.Path != `C:\A` {
		t.Errorf("A's root %+v", a)
	}
	if b := rootOf(res, s.rb); b == nil || b.Run != 2 || b.Path != `C:\B` {
		t.Errorf("B's root %+v", b)
	}
	if d := rootOf(res, s.rd); d == nil || d.Run != 0 {
		t.Errorf("the dismissed run's root %+v", d)
	}

	// A shared folder that leads to one root only by its path ("w" lies
	// only in rd) attributes it; a root another run's note names itself is
	// not taken by a walk ("p" leads to rboth, which run 5 names).
	s = buildSharedRoots(t)
	r = openTest(t, s.be)
	writeNote(t, r, 5, time.Time{}, NotedFolder{Comps: []string{"D"}, Tree: s.rboth})
	writeNote(t, r, 6, time.Time{}, NotedFolder{Comps: []string{"E", "p"}, Tree: s.shared}, NotedFolder{Comps: []string{"F", "w"}, Tree: s.shared})
	got = attributed(r)
	if got[s.rboth] != 5 {
		t.Errorf("root named by run 5's note went to run %d", got[s.rboth])
	}
	if got[s.rd] != 6 {
		t.Errorf("root reached only by \"w\": run %d, want 6", got[s.rd])
	}
	if got[s.ra] != 0 || got[s.rb] != 0 {
		t.Errorf("A's and B's roots attributed: %d %d", got[s.ra], got[s.rb])
	}
}
