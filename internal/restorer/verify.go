package restorer

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

// SampleOptions configure a restore test.
type SampleOptions struct {
	Files    int    // number of random files to restore (file backups)
	MaxBytes uint64 // upper limit for their total size
	Blocks   int    // number of random blocks to read (disk images)
	TempDir  string // where files are restored; removed afterwards
}

// SampleStats is the result of a restore test.
type SampleStats struct {
	Files      int    `json:"files"`
	Bytes      uint64 `json:"bytes"`
	Blocks     int    `json:"blocks"`
	Candidates int    `json:"candidates"`
	// FileCandidates and FileBytes are set for disk image backups that
	// also hold files (Proxmox containers on ZFS next to VMs); Files is
	// then the number of those verified.
	FileCandidates int           `json:"file_candidates,omitempty"`
	FileBytes      uint64        `json:"file_bytes,omitempty"`
	Duration       time.Duration `json:"duration_ns"`
	Errors         []string      `json:"errors,omitempty"`
}

// SampleVerify proves that a snapshot can really be restored: it restores
// a random sample of its files into a temporary folder and verifies every
// byte against the stored hashes, or for disk images reads a random sample
// of blocks (and of files too if it holds both). All metadata (trees, block
// maps) on the way is read and verified too.
func SampleVerify(ctx context.Context, r *repo.Repository, sn *repo.Snapshot, o SampleOptions) (*SampleStats, error) {
	start := time.Now()
	st := &SampleStats{}
	rng := rand.New(rand.NewSource(time.Now().UnixNano())) // #nosec G404 -- random sample of files to verify, not security relevant
	if len(sn.Images) > 0 {
		var blocks []repo.ID
		for _, img := range sn.Images {
			for i := range img.Partitions {
				p := &img.Partitions[i]
				if !p.Included {
					continue
				}
				ids, err := r.LoadBlockMap(ctx, p)
				if err != nil {
					return st, fmt.Errorf("partition %d block map: %w", p.Number, err)
				}
				for _, id := range ids {
					if !id.IsNull() {
						blocks = append(blocks, id)
					}
				}
			}
		}
		st.Candidates = len(blocks)
		rng.Shuffle(len(blocks), func(i, j int) { blocks[i], blocks[j] = blocks[j], blocks[i] })
		// The sample is read a few blocks at a time, as a restore reads (#71).
		sample := blocks[:min(o.Blocks, len(blocks))]
		ra := r.ReadAhead(ctx, sample, func(int) bool { return true })
		for i, id := range sample {
			data, err := ra.Get(i)
			if err != nil {
				st.Errors = append(st.Errors, fmt.Sprintf("block %s: %v", id.Short(), err))
				continue
			}
			st.Blocks++
			st.Bytes += uint64(len(data))
		}
		ra.Close()
		fs, err := sampleFiles(ctx, r, sn, o, rng)
		if err != nil {
			return st, err
		}
		st.Files, st.FileBytes, st.FileCandidates = fs.Files, fs.Bytes, fs.Candidates
		st.Errors = append(st.Errors, fs.Errors...)
		st.Duration = time.Since(start)
		return st, nil
	}
	fs, err := sampleFiles(ctx, r, sn, o, rng)
	if err != nil {
		return st, err
	}
	st.Files, st.Bytes, st.Candidates, st.Errors = fs.Files, fs.Bytes, fs.Candidates, fs.Errors
	st.Duration = time.Since(start)
	return st, nil
}

// sampleKeep bounds the files a restore test picks from: a uniform random
// sample of all files of the snapshot (a variable for tests).
var sampleKeep = 200000

// sampleFiles restores and verifies a random sample of the snapshot's files.
func sampleFiles(ctx context.Context, r *repo.Repository, sn *repo.Snapshot, o SampleOptions, rng *rand.Rand) (*SampleStats, error) {
	st := &SampleStats{}
	include, candidates, err := pickFiles(ctx, r, sn, o, rng)
	if err != nil {
		return st, err
	}
	st.Candidates = candidates
	if len(include) == 0 {
		return st, nil
	}
	dir, err := os.MkdirTemp(o.TempDir, "backupzit-restore-test-")
	if err != nil {
		return st, err
	}
	defer os.RemoveAll(dir)
	// Names the system cannot hold (a Linux name with ':' tested on Windows,
	// #180) are written under a safe name: the content is what is tested.
	rs, err := Run(ctx, r, sn, Options{Target: dir, IncludeComps: include, Verify: true, SafeNames: true, CheckSpace: true})
	if err != nil {
		return st, err
	}
	st.Files = int(rs.FilesVerified) // #nosec G115 -- file sizes and counts are not negative
	st.Bytes = rs.Bytes
	st.Errors = rs.Errors
	if int(rs.FilesVerified) < len(include) && len(rs.Errors) == 0 { // #nosec G115 -- file sizes and counts are not negative
		st.Errors = append(st.Errors, fmt.Sprintf("only %d of %d files could be verified", rs.FilesVerified, len(include)))
	}
	return st, nil
}

// pickFiles chooses the files of a restore test, as path components, and
// returns how many files the snapshot has. Every file has the same chance
// (#155: only the first 200,000 files were candidates): the folders are
// read several at a time and a reservoir keeps a uniform sample of at most
// sampleKeep files.
func pickFiles(ctx context.Context, r *repo.Repository, sn *repo.Snapshot, o SampleOptions, rng *rand.Rand) ([][]string, int, error) {
	// Files are kept as their path components, not as a joined path: a name
	// may hold a backslash or a slash (#128), which a joined path would split.
	type file struct {
		comps []string
		size  uint64
	}
	var files []file
	seen := 0
	var smallest *file
	err := r.WalkTree(ctx, sn.Tree, func(dir []string, n *repo.Node) error {
		if n.Subtree != nil || n.Type != repo.NodeFile {
			return nil
		}
		seen++
		slot := len(files)
		if slot >= sampleKeep {
			slot = int(rng.Int63n(int64(seen)))
		}
		newSmallest := smallest == nil || n.Size < smallest.size
		if slot >= sampleKeep && !newSmallest {
			return nil
		}
		f := file{append(dir[:len(dir):len(dir)], n.Name), n.Size}
		if newSmallest {
			smallest = &file{f.comps, f.size}
		}
		switch {
		case slot == len(files):
			files = append(files, f)
		case slot < sampleKeep:
			files[slot] = f
		}
		return nil
	})
	if err != nil {
		return nil, 0, fmt.Errorf("read file list: %w", err)
	}
	rng.Shuffle(len(files), func(i, j int) { files[i], files[j] = files[j], files[i] })
	var include [][]string
	var total uint64
	// Only files that fit in what is left of MaxBytes (#128: a multi-GB file
	// picked first filled the temporary folder). When none fits, the
	// smallest file is taken, so a backup of large files is still tested.
	for _, f := range files {
		if len(include) >= o.Files {
			break
		}
		if o.MaxBytes > 0 && total+f.size > o.MaxBytes {
			continue
		}
		include = append(include, f.comps)
		total += f.size
	}
	if len(include) == 0 && smallest != nil && o.Files > 0 {
		include = append(include, smallest.comps)
	}
	return include, seen, nil
}
