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

// sampleFiles restores and verifies a random sample of the snapshot's files.
func sampleFiles(ctx context.Context, r *repo.Repository, sn *repo.Snapshot, o SampleOptions, rng *rand.Rand) (*SampleStats, error) {
	st := &SampleStats{}

	// Files are kept as their path components, not as a joined path: a name
	// may hold a backslash or a slash (#128), which a joined path would split.
	type file struct {
		comps []string
		size  uint64
	}
	var files []file
	var walk func(id repo.ID, dir []string) error
	walk = func(id repo.ID, dir []string) error {
		t, err := r.LoadTree(ctx, id)
		if err != nil {
			return err
		}
		for _, n := range t.Nodes {
			p := append(dir[:len(dir):len(dir)], n.Name)
			switch {
			case n.Subtree != nil:
				if err := walk(*n.Subtree, p); err != nil {
					return err
				}
			case n.Type == repo.NodeFile && len(files) < 200000:
				files = append(files, file{p, n.Size})
			}
		}
		return nil
	}
	if err := walk(sn.Tree, nil); err != nil {
		return st, fmt.Errorf("read file list: %w", err)
	}
	st.Candidates = len(files)
	rng.Shuffle(len(files), func(i, j int) { files[i], files[j] = files[j], files[i] })
	var include [][]string
	var total uint64
	// Only files that fit in what is left of MaxBytes (#128: a multi-GB file
	// picked first filled the temporary folder). When none fits, the
	// smallest file is taken, so a backup of large files is still tested.
	smallest := -1
	for i, f := range files {
		if len(include) >= o.Files {
			break
		}
		if smallest < 0 || f.size < files[smallest].size {
			smallest = i
		}
		if o.MaxBytes > 0 && total+f.size > o.MaxBytes {
			continue
		}
		include = append(include, f.comps)
		total += f.size
	}
	if len(include) == 0 && smallest >= 0 {
		include = append(include, files[smallest].comps)
	}
	if len(include) == 0 {
		return st, nil
	}
	dir, err := os.MkdirTemp(o.TempDir, "backupzit-restore-test-")
	if err != nil {
		return st, err
	}
	defer os.RemoveAll(dir)
	rs, err := Run(ctx, r, sn, Options{Target: dir, IncludeComps: include, Verify: true})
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
