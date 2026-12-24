package tape_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/tape"
)

const pw = "copy-job-key"

// testBuffer is the buffer folder of the copy sessions (spool_test.go).
var testBuffer tape.BufferOptions

// srcRepo is a source repository with one snapshot per call of add.
type srcRepo struct {
	r     *repo.Repository
	files map[repo.ID][]byte
}

func newSrc(t *testing.T) *srcRepo {
	be, err := backend.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(context.Background(), be, repo.Password("src"))
	if err != nil {
		t.Fatal(err)
	}
	return &srcRepo{r: r, files: map[repo.ID][]byte{}}
}

func (s *srcRepo) add(t *testing.T, n, size int, at time.Time) *repo.Snapshot {
	ctx := context.Background()
	var nodes []repo.Node
	for i := range n {
		b := make([]byte, size)
		_, _ = rand.Read(b)
		id, _, err := s.r.SaveBlob(ctx, repo.DataBlob, b)
		if err != nil {
			t.Fatal(err)
		}
		s.files[id] = b
		nodes = append(nodes, repo.Node{Name: fmt.Sprintf("f%03d-%d", i, at.Unix()), Type: repo.NodeFile, Size: uint64(size), Content: []repo.ID{id}, ModTime: at})
	}
	tr := &repo.Tree{Nodes: nodes}
	tr.Sort()
	tid, err := s.r.SaveTree(ctx, tr)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	sn := &repo.Snapshot{Time: at, Hostname: "h", Tree: tid, Tags: []string{"job:1"}}
	if _, err := s.r.SaveSnapshot(ctx, sn); err != nil {
		t.Fatal(err)
	}
	return sn
}

type lab struct {
	root  string
	tapes []*tape.FakeTape
	drive *tape.FakeDrive
	media *tape.MediaState
}

func (l *lab) library() *tape.Library {
	return &tape.Library{Drive: l.drive.Reopen(), Pool: "weekly", Known: l.media.Known, Abandoned: l.media.AbandonedMap(),
		Wait: func(ctx context.Context, w tape.Want) error {
			if w.Reason != tape.WantBlank {
				for _, tp := range l.tapes {
					d := tape.NewFakeDrive(tp)
					if lb, _, err := tape.ReadLabel(d); err == nil && lb.SetID == w.SetID && lb.Seq == w.Seq {
						l.drive.Remove()
						l.drive.Insert(tp)
						return nil
					}
				}
				return errors.New("no such tape")
			}
			tp := tape.NewFakeTape(fmt.Sprintf("BZ%04dL5", len(l.tapes)+1), 3<<20, 256<<10)
			l.tapes = append(l.tapes, tp)
			l.drive.Remove()
			l.drive.Insert(tp)
			return nil
		}}
}

// copySession copies sns into the tape set and commits.
func copySession(t *testing.T, l *lab, src *srcRepo, setID string, sns []*repo.Snapshot) (*tape.Session, *tape.Catalog) {
	ctx := context.Background()
	s, err := tape.StartSession(ctx, tape.SessionOptions{Root: l.root, SetID: setID, Pool: "weekly", BlockSize: tape.MinBlockSize,
		Password: pw, RunID: 7, Library: l.library(), Media: l.media, Buffer: testBuffer})
	if err != nil {
		t.Fatal(err)
	}
	var dst *repo.Repository
	if s.New {
		dst, err = repo.Init(ctx, s.Backend, repo.Password(pw), repo.PackSize(1<<20))
	} else {
		dst, err = repo.Open(ctx, s.Backend, repo.Password(pw))
	}
	if err != nil {
		t.Fatal(err)
	}
	dst.SetSeparateTreePacks(true)
	if _, _, err := repo.Copy(ctx, src.r, dst, sns, []string{"job:2"}, nil); err != nil {
		s.Abort(ctx)
		t.Fatal(err)
	}
	cat, err := s.Commit(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return s, cat
}

func TestTapeSetCopyAndRestore(t *testing.T) {
	ctx := context.Background()
	l := &lab{root: t.TempDir(), media: &tape.MediaState{Known: map[string]tape.KnownTape{}}}
	l.drive = tape.NewFakeDrive(nil)
	src := newSrc(t)
	t0 := time.Now().Add(-time.Hour).UTC()
	sn1 := src.add(t, 20, 200<<10, t0)

	s1, cat1 := copySession(t, l, src, "", []*repo.Snapshot{sn1})
	if !s1.New || s1.Number != 1 {
		t.Fatalf("session 1: %+v", s1)
	}
	if len(l.tapes) < 2 {
		t.Fatalf("4 MiB of data on 3 MiB tapes used %d tapes", len(l.tapes))
	}
	var packs1, meta1 int
	for _, e := range cat1.Entries {
		if strings.HasPrefix(e.Name, "data/") {
			packs1++
		} else {
			meta1++
		}
	}
	if packs1 == 0 || meta1 == 0 {
		t.Fatalf("catalog: %d packs, %d other", packs1, meta1)
	}

	// An incremental session: only the new data goes to tape.
	sn2 := src.add(t, 3, 100<<10, t0.Add(time.Minute))
	s2, cat2 := copySession(t, l, src, s1.State.SetID, []*repo.Snapshot{sn1, sn2})
	if s2.New || s2.Number != 2 {
		t.Fatalf("session 2: new %v number %d note %q", s2.New, s2.Number, s2.Note)
	}
	var bytes2 int64
	for _, e := range cat2.Entries {
		if strings.HasPrefix(e.Name, "data/") {
			bytes2 += e.Length
		}
	}
	if bytes2 == 0 || bytes2 > 1<<20 {
		t.Fatalf("session 2 wrote %d bytes of packs", bytes2)
	}

	// Restore: open the mirror, stage the packs a snapshot needs.
	st, cats, mirrorDir, err := tape.OpenSet(l.root, s1.State.SetID)
	if err != nil || len(cats) != 2 || st.Sessions != 2 {
		t.Fatalf("open set: %v %d %+v", err, len(cats), st)
	}
	mirror, err := backend.OpenLocal(mirrorDir)
	if err != nil {
		t.Fatal(err)
	}
	stagingDir, _ := tape.StagingDir(l.root, st.SetID, 9)
	staging, err := backend.OpenLocal(stagingDir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Open(ctx, &tape.Overlay{Mirror: mirror, Staging: staging}, repo.Password(pw))
	if err != nil {
		t.Fatal(err)
	}
	sns, err := r.ListSnapshots(ctx)
	if err != nil || len(sns) != 2 {
		t.Fatalf("snapshots in the set: %d %v", len(sns), err)
	}
	blobs, err := r.BlobsOf(ctx, sns[1:])
	if err != nil {
		t.Fatal(err) // folder lists are in the mirror
	}
	need := map[string]bool{}
	for h := range blobs {
		loc, ok := r.Index().Lookup(h)
		if !ok {
			t.Fatal("blob not indexed")
		}
		name := "data/" + loc.Pack.String()[:2] + "/" + loc.Pack.String()
		if _, err := mirror.Size(ctx, name); err != nil {
			need[name] = true
		}
	}
	var names []string
	for n := range need {
		names = append(names, n)
	}
	plan, err := tape.PlanRestore(cats, names)
	if err != nil {
		t.Fatal(err)
	}
	// Before staging, data cannot be read.
	for h := range blobs {
		if h.Type == repo.DataBlob {
			if _, err := r.LoadBlob(ctx, h.Type, h.ID); err == nil {
				t.Fatal("data read before it was staged")
			}
			break
		}
	}
	lib := l.library()
	l.drive.Remove()
	if err := tape.Stage(ctx, lib, st, tape.LabelKey(pw, st.SetID), plan, stagingDir); err != nil {
		t.Fatal(err)
	}
	for h := range blobs {
		if h.Type != repo.DataBlob {
			continue
		}
		b, err := r.LoadBlob(ctx, h.Type, h.ID)
		if err != nil {
			t.Fatal(err)
		}
		if want, ok := src.files[h.ID]; ok && !bytes.Equal(b, want) {
			t.Fatal("restored data differs")
		}
	}
	_ = r.Close()
	_ = os.RemoveAll(stagingDir)

	// A damaged tape is found when staging.
	if err := l.tapes[0].CorruptBlock(5, 77); err != nil {
		t.Fatal(err)
	}
	all := map[string]bool{}
	for _, c := range cats {
		for _, e := range c.Entries {
			if strings.HasPrefix(e.Name, "data/") && e.Seq == 1 {
				all[e.Name] = true
			}
		}
	}
	names = names[:0]
	for n := range all {
		names = append(names, n)
	}
	plan, err = tape.PlanRestore(cats, names)
	if err != nil {
		t.Fatal(err)
	}
	err = tape.Stage(ctx, l.library(), st, tape.LabelKey(pw, st.SetID), plan, filepath.Join(t.TempDir(), "s"))
	if err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("damage not found: %v", err)
	}
}

func TestTapeSetAbortAbandonsNewSet(t *testing.T) {
	ctx := context.Background()
	l := &lab{root: t.TempDir(), media: &tape.MediaState{Known: map[string]tape.KnownTape{}}}
	first := tape.NewFakeTape("BZ0001L5", 8<<20, 0)
	l.tapes = []*tape.FakeTape{first}
	l.drive = tape.NewFakeDrive(first)
	s, err := tape.StartSession(ctx, tape.SessionOptions{Root: l.root, Pool: "weekly", BlockSize: tape.MinBlockSize,
		Password: pw, Library: l.library(), Media: l.media})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Init(ctx, s.Backend, repo.Password(pw)); err != nil {
		t.Fatal(err)
	}
	s.Abort(ctx)
	if len(l.media.Abandoned) != 1 {
		t.Fatal("the new set was not abandoned")
	}
	// The tape is used again for the next new set without asking.
	lib := l.library()
	lib.Wait = func(context.Context, tape.Want) error { return errors.New("asked for a tape") }
	s2, err := tape.StartSession(ctx, tape.SessionOptions{Root: l.root, Pool: "weekly", BlockSize: tape.MinBlockSize,
		Password: pw, Library: lib, Media: l.media})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Init(ctx, s2.Backend, repo.Password(pw)); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}
