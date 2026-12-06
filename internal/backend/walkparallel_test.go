package backend

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"path"
	"reflect"
	"sort"
	"sync/atomic"
	"testing"
	"time"
)

// fakeTree is a folder tree whose listings are sorted by name, like the ones
// of the backends.
type fakeTree map[string][]walkEntry

func randomTree(seed int64) fakeTree {
	rng := rand.New(rand.NewSource(seed))
	t := fakeTree{}
	var fill func(rel string, depth int)
	fill = func(rel string, depth int) {
		var ents []walkEntry
		for i := 0; i < 1+rng.Intn(6); i++ {
			// "b", "b.txt" and "b-c" sort around the folder "b"
			name := []string{"a", "b", "b.txt", "b-c", "c", "d.dat", "e"}[rng.Intn(7)] + fmt.Sprint(rng.Intn(3))
			dup := false
			for _, e := range ents {
				dup = dup || e.name == name
			}
			if dup {
				continue
			}
			ents = append(ents, walkEntry{name: name, dir: depth < 3 && rng.Intn(3) == 0})
		}
		sort.Slice(ents, func(i, j int) bool { return ents[i].name < ents[j].name })
		t[rel] = ents
		for _, e := range ents {
			if e.dir {
				fill(path.Join(rel, e.name), depth+1)
			}
		}
	}
	fill("data", 0)
	return t
}

// walkSequential is the walk the backends did before: depth first, in the
// order of the entries.
func walkSequential(t fakeTree, rel string) []string {
	var out []string
	for _, e := range t[rel] {
		child := path.Join(rel, e.name)
		if e.dir {
			out = append(out, walkSequential(t, child)...)
			continue
		}
		out = append(out, child)
	}
	return out
}

func TestWalkListingKeepsTheOrderOfASequentialWalk(t *testing.T) {
	for seed := int64(1); seed <= 40; seed++ {
		tree := randomTree(seed)
		want := walkSequential(tree, "data")
		for _, workers := range []int{1, 3, 8} {
			got, err := walkListing(context.Background(), "data", workers, func(rel string) ([]walkEntry, bool, error) {
				time.Sleep(time.Duration(rand.Intn(300)) * time.Microsecond) // folders finish in any order
				e, ok := tree[rel]
				return e, ok, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("seed %d, %d workers:\n got %v\nwant %v", seed, workers, got, want)
			}
		}
	}
}

func TestWalkListingMissingFolderIsEmpty(t *testing.T) {
	got, err := walkListing(context.Background(), "nope", 4, func(string) ([]walkEntry, bool, error) { return nil, false, nil })
	if err != nil || len(got) != 0 {
		t.Fatalf("%v %v", got, err)
	}
}

func TestWalkListingReadsFoldersAtOnce(t *testing.T) {
	var running, peak atomic.Int32
	_, err := walkListing(context.Background(), "d", 8, func(rel string) ([]walkEntry, bool, error) {
		n := running.Add(1)
		defer running.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
		if rel == "d" {
			var ents []walkEntry
			for i := 0; i < 40; i++ {
				ents = append(ents, walkEntry{name: fmt.Sprintf("f%02d", i), dir: true})
			}
			return ents, true, nil
		}
		return nil, true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if p := peak.Load(); p < 4 || p > 8 {
		t.Errorf("peak %d folders at once, want 4 to 8", p)
	}
}

func TestWalkListingStopsOnError(t *testing.T) {
	boom := errors.New("listing failed")
	var calls atomic.Int32
	_, err := walkListing(context.Background(), "d", 2, func(rel string) ([]walkEntry, bool, error) {
		calls.Add(1)
		if rel == "d" {
			var ents []walkEntry
			for i := 0; i < 200; i++ {
				ents = append(ents, walkEntry{name: fmt.Sprintf("f%03d", i), dir: true})
			}
			return ents, true, nil
		}
		time.Sleep(time.Millisecond)
		return nil, false, boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("error %v", err)
	}
	if calls.Load() > 100 {
		t.Errorf("%d folders read after the first failure", calls.Load())
	}
}

func TestWalkListingCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := walkListing(ctx, "d", 4, func(string) ([]walkEntry, bool, error) { return nil, true, nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("error %v", err)
	}
}
