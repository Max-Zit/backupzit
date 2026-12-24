package agent

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/fsutil"
	"github.com/max-zit/backupzit/internal/tape"
)

// #124: a tape target without encryption takes copies of a repository with
// or without encryption, goes on with its set and restores from it. The
// drive compresses; without that, or with a compression named in the job,
// the agent does.
func TestCopyToPlainTape(t *testing.T) {
	for _, c := range []struct {
		name, compression string
		noDriveCompr      bool
		byDrive           bool
	}{
		{"drive compresses", "", false, true},
		{"drive without compression", "", true, false},
		{"compression of the job", "fast", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			base := t.TempDir()
			src := filepath.Join(base, "src")
			if err := os.MkdirAll(src, 0o700); err != nil {
				t.Fatal(err)
			}
			text := bytes.Repeat([]byte("the same line again and again\n"), 40000)
			file := filepath.Join(src, "text.txt")
			if err := os.WriteFile(file, text, 0o600); err != nil {
				t.Fatal(err)
			}
			srcRepo := filepath.Join(base, "srcrepo")
			backupInto(t, srcRepo, src)

			d := tape.NewFakeDrive(nil)
			d.NoCompression = c.noDriveCompr
			useFakeTape(t, d)
			a := &Agent{log: slog.New(slog.DiscardHandler), client: &Client{cfg: &Config{}}, tapeWait: &fakeTapeWaiter{drive: d}}
			target := api.Repository{URL: "tape:", TapeDrive: "/dev/nst0", TapePool: "plain", TapeBlockSize: tape.MinBlockSize,
				TapeMirrorDir: filepath.Join(base, "tape"), Compression: c.compression}
			run := api.Run{ID: 11, Kind: api.KindCopy, JobID: 2, Source: &api.Repository{URL: srcRepo, Password: "src"}, SourceTag: jobTag(1), Repository: target}
			res := a.copyRun(ctx, run)
			if res.Status != api.StatusSuccess {
				t.Fatalf("copy: %s %s", res.Status, res.Message)
			}
			if got := strings.Contains(res.Message, "compressed by the drive"); got != c.byDrive {
				t.Fatalf("compressed by the drive = %v: %s", got, res.Message)
			}
			var ts api.TapeSession
			tapeDetails(t, res, "tape", &ts)
			// What goes to the drive: the file as it is, or compressed.
			if full := ts.Bytes > 200<<10; full != c.byDrive {
				t.Fatalf("%d bytes written to the drive (by drive %v)", ts.Bytes, c.byDrive)
			}

			// The next run goes on with the same set.
			more := append(bytes.Repeat([]byte("a second file\n"), 3000), "end"...)
			if err := os.WriteFile(filepath.Join(src, "more.txt"), more, 0o600); err != nil {
				t.Fatal(err)
			}
			backupInto(t, srcRepo, src)
			run.ID, run.TapeSetID = 12, ts.SetID
			res = a.copyRun(ctx, run)
			var ts2 api.TapeSession
			if res.Status != api.StatusSuccess {
				t.Fatalf("copy 2: %s %s", res.Status, res.Message)
			}
			tapeDetails(t, res, "tape", &ts2)
			if ts2.Full || ts2.SetID != ts.SetID || ts2.Session != 2 {
				t.Fatalf("session 2: %+v", ts2)
			}

			dir := filepath.Join(base, "out")
			rr := a.restore(ctx, api.Run{ID: 21, Kind: api.KindRestore, Repository: target, TapeSetID: ts.SetID, SnapshotID: res.SnapshotID, RestoreTarget: dir})
			if rr.Status != api.StatusSuccess {
				t.Fatalf("restore: %s %s", rr.Status, rr.Message)
			}
			for name, want := range map[string][]byte{"text.txt": text, "more.txt": more} {
				comps, err := fsutil.ParseSnapshotPath(filepath.Join(src, name))
				if err != nil {
					t.Fatal(err)
				}
				if got, err := os.ReadFile(filepath.Join(append([]string{dir}, comps...)...)); err != nil || !bytes.Equal(got, want) {
					t.Fatalf("restored %s: %d bytes, %v", name, len(got), err)
				}
			}
			// A set without encryption is not continued with a key.
			run.ID, run.Repository.Password = 13, "key"
			if res = a.copyRun(ctx, run); res.Status == api.StatusSuccess {
				t.Fatalf("a plain set continued with a key: %s", res.Message)
			}
		})
	}
}
