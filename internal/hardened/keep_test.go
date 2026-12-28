package hardened

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// L-24 (0.63): a file that is not on the repository no longer ends Keep.
// The files after it in the same request are extended too, and the answer
// names the missing one.
func TestKeepGoesOnPastMissingFiles(t *testing.T) {
	ts := newTestServer(t)
	s := ts.srv.Store
	now := time.Now()
	s.setClock(func() time.Time { return now })
	names := []string{"pc1/data/aa", "pc1/data/bb", "pc1/data/cc"}
	for _, n := range names {
		if err := s.Save(n, strings.NewReader("pack "+n)); err != nil {
			t.Fatal(err)
		}
	}
	// Three days later every file's lock ends within the period.
	now = now.Add(3 * 24 * time.Hour)
	ask := []string{"pc1/data/aa", "pc1/data/gone1", "pc1/data/bb", "pc1/data/gone2", "pc1/data/cc"}
	n, missing, err := s.Keep(ask)
	if err != nil || n != 3 {
		t.Fatalf("keep: %d extended, %v", n, err)
	}
	if strings.Join(missing, ",") != "pc1/data/gone1,pc1/data/gone2" {
		t.Errorf("missing: %v", missing)
	}
	want := now.Add(7 * 24 * time.Hour)
	for _, name := range names {
		fi, err := os.Stat(s.path(name))
		if err != nil {
			t.Fatal(err)
		}
		if fi.ModTime().Before(want) {
			t.Errorf("%s retained until %v, want after %v", name, fi.ModTime(), want)
		}
	}

	// Through the service: 200 with the count and the names, not 404.
	now = now.Add(5 * 24 * time.Hour)
	tok := ts.key("pc1", Limits{Path: "pc1"})
	body, _ := json.Marshal(KeepRequest{Names: ask})
	w := ts.do("POST", "/v1/keep", tok, body)
	if w.Code != http.StatusOK {
		t.Fatalf("keep request: %d %s", w.Code, w.Body)
	}
	var kr KeepResponse
	if err := json.Unmarshal(w.Body.Bytes(), &kr); err != nil {
		t.Fatal(err)
	}
	if kr.Extended != 3 || kr.Missing != 2 || len(kr.MissingNames) != 2 || kr.MissingNames[0] != "pc1/data/gone1" {
		t.Errorf("answer: %+v", kr)
	}
}

// The answer lists at most maxMissingNames names, but counts all of them.
func TestKeepAnswerClipsMissingNames(t *testing.T) {
	ts := newTestServer(t)
	tok := ts.key("pc1", Limits{Path: "pc1"})
	var ask []string
	for i := range 3 * maxMissingNames {
		ask = append(ask, "pc1/data/missing"+strings.Repeat("x", i+1))
	}
	body, _ := json.Marshal(KeepRequest{Names: ask})
	w := ts.do("POST", "/v1/keep", tok, body)
	var kr KeepResponse
	if err := json.Unmarshal(w.Body.Bytes(), &kr); err != nil || w.Code != http.StatusOK {
		t.Fatalf("keep request: %d %s", w.Code, w.Body)
	}
	if kr.Missing != len(ask) || len(kr.MissingNames) != maxMissingNames {
		t.Errorf("answer: %d missing, %d names", kr.Missing, len(kr.MissingNames))
	}
}

// Folders are not files of the store: Keep, Remove and Save never act on
// one (Keep used to set the immutable flag on data/ab or locks/, which
// broke uploads into them and, through Sweep, the whole server).
func TestFoldersAreNotFiles(t *testing.T) {
	ts := newTestServer(t)
	s := ts.srv.Store
	if err := s.Save("pc1/data/ab/abcd", strings.NewReader("pack")); err != nil {
		t.Fatal(err)
	}
	if err := s.Save("pc1/locks/0123456789abcdef", strings.NewReader("lock")); err != nil {
		t.Fatal(err)
	}
	dirs := []string{"pc1/data/ab", "pc1/data", "pc1", "pc1/locks"}
	n, missing, err := s.Keep(dirs)
	if err != nil || n != 0 || len(missing) != len(dirs) {
		t.Fatalf("keep folders: %d extended, missing %v, %v", n, missing, err)
	}
	for _, d := range dirs {
		if fi, err := os.Stat(s.path(d)); err != nil || fi.ModTime().After(time.Now().Add(time.Hour)) {
			t.Errorf("%s: retention set on a folder (%v)", d, err)
		}
		if err := s.Remove(d); !errors.Is(err, ErrNotFound) {
			t.Errorf("remove folder %s: %v", d, err)
		}
	}
	if err := s.Save("pc1/data/ab", strings.NewReader("x")); !errors.Is(err, ErrExists) {
		t.Errorf("save over a folder: %v", err)
	}
}

// One hidden file that cannot be removed does not stop the sweep: the
// others are removed, and the error names the file.
func TestSweepGoesOnPastErrors(t *testing.T) {
	ts := newTestServer(t)
	s := ts.srv.Store
	now := time.Now()
	s.setClock(func() time.Time { return now })
	for _, n := range []string{"pc1/data/aa", "pc1/data/bad", "pc1/data/cc"} {
		if err := s.Save(n, strings.NewReader(n)); err != nil {
			t.Fatal(err)
		}
		if err := s.Remove(n); err != nil {
			t.Fatal(err)
		}
	}
	prev := setImmutableAttr
	setImmutableAttr = func(p string, on bool) error {
		if !on && strings.HasSuffix(filepath.ToSlash(p), "/bad") {
			return errors.New("operation not permitted")
		}
		return nil
	}
	t.Cleanup(func() { setImmutableAttr = prev })
	now = now.Add(9 * 24 * time.Hour)
	removed, err := s.Sweep()
	if removed != 2 || err == nil || !strings.Contains(err.Error(), "pc1/data/bad") {
		t.Fatalf("sweep: %d removed, %v", removed, err)
	}
	for _, n := range []string{"pc1/data/aa", "pc1/data/cc"} {
		if _, err := os.Stat(s.path(n)); !os.IsNotExist(err) {
			t.Errorf("%s not removed: %v", n, err)
		}
	}
	// The delete log still holds the file that stayed.
	s2, err := OpenStore(s.root, 7)
	if err != nil {
		t.Fatal(err)
	}
	if s2.HiddenCount([]string{"pc1/data/aa", "pc1/data/bad", "pc1/data/cc"}) != 1 {
		t.Errorf("delete log after the sweep: %v", s2.deleted)
	}
}

// A retried upload of a file whose retention failed the first time is
// protected now instead of being confirmed as it is (a client could then
// delete it for good).
func TestRetriedUploadGetsRetention(t *testing.T) {
	ts := newTestServer(t)
	s := ts.srv.Store
	now := time.Now()
	s.setClock(func() time.Time { return now })
	prev := setImmutableAttr
	fail := true
	setImmutableAttr = func(p string, on bool) error {
		if on && fail {
			fail = false
			return errors.New("transient")
		}
		return nil
	}
	t.Cleanup(func() { setImmutableAttr = prev })
	if err := s.Save("pc1/data/aa", strings.NewReader("pack")); err == nil {
		t.Fatal("first save: retention error not reported")
	}
	if err := os.Chtimes(s.path("pc1/data/aa"), now, now); err != nil { // as after the failure before Chtimes
		t.Fatal(err)
	}
	if err := s.Save("pc1/data/aa", strings.NewReader("pack")); err != nil {
		t.Fatalf("retry: %v", err)
	}
	fi, err := os.Stat(s.path("pc1/data/aa"))
	if err != nil {
		t.Fatal(err)
	}
	if want := now.Add(7 * 24 * time.Hour); fi.ModTime().Before(want) {
		t.Fatalf("retained until %v, want after %v", fi.ModTime(), want)
	}
	if err := s.Remove("pc1/data/aa"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.path("pc1/data/aa")); err != nil {
		t.Fatalf("a retained file was really deleted: %v", err)
	}
}

// Keep names a deleted (hidden) file that a backup still needs as missing,
// so the agent warns before Sweep removes it.
func TestKeepReportsHiddenFiles(t *testing.T) {
	ts := newTestServer(t)
	s := ts.srv.Store
	for _, n := range []string{"pc1/data/aa", "pc1/data/bb"} {
		if err := s.Save(n, strings.NewReader(n)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Remove("pc1/data/aa"); err != nil {
		t.Fatal(err)
	}
	_, missing, err := s.Keep([]string{"pc1/data/aa", "pc1/data/bb", "pc1/locks/0123456789abcdef"})
	if err != nil || strings.Join(missing, ",") != "pc1/data/aa" {
		t.Fatalf("missing %v, %v", missing, err)
	}
	if s.HiddenCount(missing) != 1 {
		t.Error("hidden file not counted")
	}
}
