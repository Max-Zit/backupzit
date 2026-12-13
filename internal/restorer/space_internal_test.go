package restorer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/restic/chunker"
)

const gibi = 1 << 30

// fakeVolumes makes every path below a folder named "vol2" a second file
// system ("V2") and all others the first ("V1"), with the given free space.
func fakeVolumes(t *testing.T, free1, free2 uint64, compressing bool) {
	t.Helper()
	k, n, f, c := volumeKeyOf, volumeNameOf, diskUsageOf, compressingOf
	t.Cleanup(func() { volumeKeyOf, volumeNameOf, diskUsageOf, compressingOf = k, n, f, c })
	key := func(p string) string {
		if strings.Contains(filepath.ToSlash(p), "/vol2") {
			return "V2"
		}
		return "V1"
	}
	volumeKeyOf = func(p string) (string, error) { return key(p), nil }
	volumeNameOf = key
	diskUsageOf = func(p string) (backend.Usage, error) {
		if key(p) == "V2" {
			return backend.Usage{Total: 1 << 40, Free: free2}, nil
		}
		return backend.Usage{Total: 1 << 40, Free: free1}, nil
	}
	compressingOf = func(string) bool { return compressing }
}

// spaceRepo saves a snapshot of the given trees (folder name -> files) and
// top-level files; files without content are only planned, never written.
func spaceRepo(t *testing.T, dirs map[string][]repo.Node, files ...repo.Node) (*repo.Repository, *repo.Snapshot) {
	t.Helper()
	ctx := context.Background()
	be, err := backend.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	top := append([]repo.Node(nil), files...)
	for name, nodes := range dirs {
		id, err := r.SaveTree(ctx, &repo.Tree{Nodes: nodes})
		if err != nil {
			t.Fatal(err)
		}
		top = append(top, repo.Node{Name: name, Type: repo.NodeDir, Mode: 0o755 | uint32(os.ModeDir), Subtree: &id})
	}
	slices.SortFunc(top, func(a, b repo.Node) int { return strings.Compare(a.Name, b.Name) })
	root, err := r.SaveTree(ctx, &repo.Tree{Nodes: top})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	return r, &repo.Snapshot{Tree: root}
}

func file(name string, size uint64) repo.Node {
	return repo.Node{Name: name, Type: repo.NodeFile, Mode: 0o644, Size: size}
}

// #163: a restore that does not fit fails before anything is written, with
// the file system, its free space and what the restore needs.
func TestRestoreFailsWithoutSpace(t *testing.T) {
	fakeVolumes(t, 2*gibi, 0, false)
	r, sn := spaceRepo(t, map[string][]repo.Node{"d": {file("big", 3*gibi), file("small", 100)}})
	target := filepath.Join(t.TempDir(), "restore")
	_, err := Run(context.Background(), r, sn, Options{Target: target, CheckSpace: true})
	if !errors.Is(err, ErrNotEnoughSpace) {
		t.Fatalf("err = %v, want ErrNotEnoughSpace", err)
	}
	for _, want := range []string{"V1 has 2.0 GiB free", "needs about 3.1 GiB", "nothing was restored"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("message %q lacks %q", err, want)
		}
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Errorf("restore folder was created: %v", err)
	}
	// Without the check (as before) the restore starts.
	if _, err := Run(context.Background(), r, sn, Options{Target: target, Include: []string{"d/small"}}); errors.Is(err, ErrNotEnoughSpace) {
		t.Fatal(err)
	}
	// Only the selected entries count.
	if _, err := Run(context.Background(), r, sn, Options{Target: target, Include: []string{"d/small"}, CheckSpace: true}); errors.Is(err, ErrNotEnoughSpace) {
		t.Fatalf("small file alone: %v", err)
	}
}

// Each file system is checked on its own: a folder of the restore that is
// another mount counts for that one.
func TestRestoreSpacePerFileSystem(t *testing.T) {
	r, sn := spaceRepo(t, map[string][]repo.Node{
		"vol2":  {file("a", 3*gibi)},
		"other": {file("b", 3*gibi)},
	})
	target := t.TempDir()
	if err := os.Mkdir(filepath.Join(target, "vol2"), 0o755); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name         string
		free1, free2 uint64
		bad          []string
	}{
		{"both fit", 4 * gibi, 4 * gibi, nil},
		{"second short", 4 * gibi, 1 * gibi, []string{"V2 has 1.0 GiB"}},
		{"first short", 1 * gibi, 4 * gibi, []string{"V1 has 1.0 GiB"}},
		{"both short", 1 * gibi, 1 * gibi, []string{"V1 has", "V2 has"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fakeVolumes(t, c.free1, c.free2, false)
			rs := &restorer{r: r, opts: Options{Target: target}}
			root, err := r.LoadTree(context.Background(), sn.Tree)
			if err != nil {
				t.Fatal(err)
			}
			err = rs.checkSpace(context.Background(), root, target)
			if len(c.bad) == 0 {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if !errors.Is(err, ErrNotEnoughSpace) {
				t.Fatalf("err = %v", err)
			}
			for _, b := range c.bad {
				if !strings.Contains(err.Error(), b) {
					t.Errorf("%q lacks %q", err, b)
				}
			}
			if len(c.bad) == 1 && strings.Count(err.Error(), " has ") != 1 {
				t.Errorf("%q names a file system that has room", err)
			}
		})
	}
}

// Files restored over existing ones count with their growth, plus the
// largest one once (it is written next to the old one before replacing it).
func TestRestoreSpaceInPlace(t *testing.T) {
	target := t.TempDir()
	d := filepath.Join(target, "d")
	if err := os.Mkdir(d, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"x", "y", "z"} {
		f, err := os.Create(filepath.Join(d, n))
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(gibi); err != nil { // sparse: takes no space
			t.Fatal(err)
		}
		f.Close()
	}
	r, sn := spaceRepo(t, map[string][]repo.Node{"d": {file("x", gibi), file("y", gibi), file("z", gibi+100<<20)}})
	root, err := r.LoadTree(context.Background(), sn.Tree)
	if err != nil {
		t.Fatal(err)
	}
	check := func(free uint64) error {
		fakeVolumes(t, free, 0, false)
		rs := &restorer{r: r, opts: Options{Target: target}}
		return rs.checkSpace(context.Background(), root, target)
	}
	// 3.1 GiB of files, but only 100 MiB growth + 1 GiB written next to
	// an old file: 1.5 GiB is enough.
	if err := check(gibi + gibi/2); err != nil {
		t.Fatal(err)
	}
	err = check(gibi)
	if !errors.Is(err, ErrNotEnoughSpace) || !strings.Contains(err.Error(), "replaces") {
		t.Fatalf("err = %v, want a note on replaced files", err)
	}
}

// File systems that compress, or whose free space is unknown, are not
// checked; hard links count once; chunks of zeros (holes) do not count.
func TestRestoreSpaceNotCounted(t *testing.T) {
	ctx := context.Background()
	target := t.TempDir()
	r, sn := spaceRepo(t, nil, file("big", 3*gibi))
	root, _ := r.LoadTree(ctx, sn.Tree)
	fakeVolumes(t, gibi, 0, true)
	if err := (&restorer{r: r, opts: Options{Target: target}}).checkSpace(ctx, root, target); err != nil {
		t.Errorf("compressing file system: %v", err)
	}
	fakeVolumes(t, gibi, 0, false)
	diskUsageOf = func(string) (backend.Usage, error) { return backend.Usage{}, errors.New("unknown") }
	if err := (&restorer{r: r, opts: Options{Target: target}}).checkSpace(ctx, root, target); err != nil {
		t.Errorf("unknown free space: %v", err)
	}

	link := func(name string) repo.Node {
		n := file(name, gibi)
		n.Unix = &repo.UnixMeta{LinkKey: "1:2"}
		return n
	}
	r, sn = spaceRepo(t, nil, link("l1"), link("l2"), link("l3"))
	root, _ = r.LoadTree(ctx, sn.Tree)
	fakeVolumes(t, gibi+gibi/2, 0, false)
	if err := (&restorer{r: r, opts: Options{Target: target}}).checkSpace(ctx, root, target); err != nil {
		t.Errorf("hard links counted more than once: %v", err)
	}

	zeros := make([]byte, chunker.MinSize)
	z, _, err := r.SaveBlob(ctx, repo.DataBlob, zeros)
	if err != nil {
		t.Fatal(err)
	}
	n := file("sparse", 1000*chunker.MinSize)
	for range 1000 {
		n.Content = append(n.Content, z)
	}
	if got := writtenSize(r, &n); got != 0 {
		t.Errorf("file of zeros takes %d bytes, want 0", got)
	}
}

// Runs of zeros are cut into chunks whose IDs writtenSize knows.
func TestZeroChunksKnown(t *testing.T) {
	r, _ := spaceRepo(t, nil)
	c := chunker.New(bytes.NewReader(make([]byte, 20<<20)), r.ChunkerPolynomial())
	buf := make([]byte, chunker.MaxSize)
	n := repo.Node{Name: "z", Type: repo.NodeFile, Size: 20 << 20}
	for {
		ch, err := c.Next(buf)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		n.Content = append(n.Content, repo.Hash(ch.Data))
	}
	// All but a short tail chunk are recognised.
	if got := writtenSize(r, &n); got >= chunker.MinSize {
		t.Errorf("20 MiB of zeros count as %d bytes", got)
	}
}

// The real file system functions: a small restore fits.
func TestRestoreSpaceRealFileSystem(t *testing.T) {
	ctx := context.Background()
	be, err := backend.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	data := []byte("hello")
	id, _, err := r.SaveBlob(ctx, repo.DataBlob, data)
	if err != nil {
		t.Fatal(err)
	}
	root, err := r.SaveTree(ctx, &repo.Tree{Nodes: []repo.Node{{Name: "f", Type: repo.NodeFile, Mode: 0o644, Size: 5, Content: []repo.ID{id}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "new")
	if _, err := Run(ctx, r, &repo.Snapshot{Tree: root}, Options{Target: target, CheckSpace: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := volumeKey(target); err != nil {
		t.Fatal(err)
	}
	if volumeName(target) == "" {
		t.Error("no volume name")
	}
}

// A small file system (a fresh 256 MiB /boot of a system restore) keeps
// 1 % and 2 % of its size, not 64 MiB: 200 MiB of kernels fit in 230 MiB.
func TestRestoreSpaceSmallFileSystem(t *testing.T) {
	ctx := context.Background()
	target := t.TempDir()
	r, sn := spaceRepo(t, map[string][]repo.Node{"boot": {file("vmlinuz", 150<<20), file("initrd", 50<<20)}})
	root, _ := r.LoadTree(ctx, sn.Tree)
	fakeVolumes(t, 0, 0, false)
	usage := backend.Usage{Total: 256 << 20, Free: 230 << 20}
	diskUsageOf = func(string) (backend.Usage, error) { return usage, nil }
	if err := (&restorer{r: r, opts: Options{Target: target}}).checkSpace(ctx, root, target); err != nil {
		t.Errorf("200 MiB on a 256 MiB file system with 230 MiB free: %v", err)
	}
	usage.Free = 200 << 20
	if err := (&restorer{r: r, opts: Options{Target: target}}).checkSpace(ctx, root, target); !errors.Is(err, ErrNotEnoughSpace) {
		t.Errorf("200 MiB free: err = %v, want ErrNotEnoughSpace", err)
	}
	for _, c := range []struct{ total, want uint64 }{{0, 64 << 20}, {256 << 20, (256 << 20) / 50}, {1 << 40, 64 << 20}} {
		if got := spaceMargin(c.total); got != c.want {
			t.Errorf("spaceMargin(%d) = %d, want %d", c.total, got, c.want)
		}
	}
}
