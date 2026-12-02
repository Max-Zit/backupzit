package imaging

import (
	"fmt"
	"io"
	"strings"

	"github.com/max-zit/backupzit/internal/repo"
)

// DeltaMode says whether an image restore reads the target disk first and
// leaves blocks that already hold the content of the image unwritten. The
// result is the same as writing everything: only the writes are saved.
type DeltaMode string

const (
	// DeltaAuto probes the target disk: when enough of a sample already
	// matches, the restore scans the target and writes only what differs;
	// otherwise it writes everything as before. The default of a restore
	// without a mode is DeltaOff.
	DeltaAuto DeltaMode = "auto"
	// DeltaOn scans the target and writes only what differs, without
	// probing first.
	DeltaOn DeltaMode = "on"
	// DeltaOff writes every stored block.
	DeltaOff DeltaMode = "off"
)

// ParseDeltaMode parses a DeltaMode for command line flags: "auto", "on",
// "off" or "" for DeltaOff.
func ParseDeltaMode(s string) (DeltaMode, error) {
	switch DeltaMode(strings.ToLower(strings.TrimSpace(s))) {
	case "", DeltaOff:
		return DeltaOff, nil
	case DeltaOn:
		return DeltaOn, nil
	case DeltaAuto:
		return DeltaAuto, nil
	default:
		return "", fmt.Errorf("invalid delta mode %q (auto, on or off)", s)
	}
}

const (
	// deltaProbeBlocks is how many blocks the auto mode samples before it
	// scans a whole partition: enough to tell a restored disk (many match)
	// from an unrelated one (none match), little enough to be quick.
	deltaProbeBlocks = 64
	// deltaProbeMinShare is the share of matching probe blocks above which
	// the scan pays off: it reads the whole target to save writes of at
	// least this share, and reads from the repository only for what is
	// written, so less than this is not worth reading the target for.
	deltaProbeMinShare = 0.3
)

// deltaProbeSmallBound is the size from which the auto mode probes before
// it scans: partitions whose blocks sum up to less than this are scanned
// right away (the probe itself would read a large part of the partition).
// A variable for tests, which shrink it.
var deltaProbeSmallBound uint64 = 256 << 20

// deltaRun is the delta mode of one writePartition, with its progress
// callback. nil mode means off.
type deltaRun struct {
	mode DeltaMode
	// scanned reports bytes read from the target disk, with the bytes the
	// partition holds to scan in total.
	scanned func(done, total uint64)
}

// deltaCandidate is one block writePartition would write: its index in the
// block map, its place in the target partition and its bytes. full is false
// when a shrink cuts the block at the end of the partition; the block ID
// hashes the whole block, so a cut block cannot be compared.
type deltaCandidate struct {
	b    int
	rel  uint64
	n    uint64
	full bool
}

// deltaCandidates lists the blocks one partition writes, in the order the
// write loop sees them: null IDs are not written, blocks past the target
// partition are not written, and the last block may be cut by a shrink.
func deltaCandidates(w partitionWrite, ids []repo.ID) []deltaCandidate {
	if len(ids) == 0 {
		return nil
	}
	bs := uint64(w.Src.BlockSize)
	if bs == 0 {
		return nil
	}
	var out []deltaCandidate
	for b, id := range ids {
		if id.IsNull() {
			continue
		}
		rel, ok := w.blockRel(b)
		if !ok {
			continue
		}
		// The stored blob is a full block unless the partition ended
		// inside this one; Src.Length says so. 0 (a hand-made image)
		// assumes a full block: the compare then simply misses and the
		// block is written as before.
		n := bs
		if end := uint64(b) * bs; w.Src.Length > end {
			n = min(bs, w.Src.Length-end)
		}
		full := rel+n <= w.Length
		if !full {
			n = w.Length - rel
		}
		out = append(out, deltaCandidate{b: b, rel: rel, n: n, full: full})
	}
	return out
}

// deltaSkip is the result of the scan of one partition: which blocks the
// target already holds, and how many bytes the scan read.
type deltaSkip struct {
	equal []bool
	// size is the bytes of each equal block, so that the write progress
	// counts a skipped block as done.
	size       []uint64
	scanned    uint64
	equalBytes uint64
}

// deltaStart resolves the mode for one partition and scans the target when
// delta is on: probing in auto mode, then reading every candidate block.
// st counts the scanned and the identical bytes; f is the target disk.
// It returns nil when everything is written as before.
func deltaStart(f io.ReaderAt, w partitionWrite, ids []repo.ID, d *deltaRun, st *RestoreStats) *deltaSkip {
	if d == nil || d.mode == "" || d.mode == DeltaOff {
		return nil
	}
	cand := deltaCandidates(w, ids)
	if len(cand) == 0 {
		return nil
	}
	if d.mode == DeltaAuto {
		var total uint64
		for _, c := range cand {
			total += c.n
		}
		if total > deltaProbeSmallBound {
			share, err := deltaProbe(f, w, ids, cand)
			if err != nil || share < deltaProbeMinShare {
				return nil
			}
		}
	}
	var plan uint64 // the bytes the scan reads
	for _, c := range cand {
		if c.full {
			plan += c.n
		}
	}
	s := &deltaSkip{equal: make([]bool, len(ids)), size: make([]uint64, len(ids))}
	buf := make([]byte, BlockSize)
	var done uint64
	for _, c := range cand {
		if !c.full {
			continue // cut by a shrink: always written, and not counted
		}
		if _, err := f.ReadAt(buf[:c.n], int64(w.Offset+c.rel)); err != nil { // #nosec G115 -- disk offsets are within range
			done += c.n // unreadable target block: it is written
			if d.scanned != nil {
				d.scanned(done, plan)
			}
			continue
		}
		s.scanned += c.n
		done += c.n
		if repo.Hash(buf[:c.n]) == ids[c.b] {
			s.equal[c.b] = true
			s.size[c.b] = c.n
			s.equalBytes += c.n
		}
		if d.scanned != nil {
			d.scanned(done, plan)
		}
	}
	st.Delta = true
	st.BytesScanned += s.scanned
	st.BytesEqual += s.equalBytes
	return s
}

// deltaProbe samples up to deltaProbeBlocks candidate blocks, evenly
// spread, and returns the share whose content the target already holds.
func deltaProbe(f io.ReaderAt, w partitionWrite, ids []repo.ID, cand []deltaCandidate) (float64, error) {
	var full []deltaCandidate
	for _, c := range cand {
		if c.full {
			full = append(full, c)
		}
	}
	if len(full) == 0 {
		return 0, nil
	}
	step := max(1, len(full)/deltaProbeBlocks)
	buf := make([]byte, BlockSize)
	matches, samples := 0, 0
	for i := 0; i < len(full); i += step {
		c := full[i]
		if _, err := f.ReadAt(buf[:c.n], int64(w.Offset+c.rel)); err != nil { // #nosec G115 -- disk offsets are within range
			continue
		}
		samples++
		if repo.Hash(buf[:c.n]) == ids[c.b] {
			matches++
		}
	}
	if samples == 0 {
		return 0, fmt.Errorf("the target disk cannot be read")
	}
	return float64(matches) / float64(samples), nil
}
