package repo

import "math"

// Blobs that do not shrink are stored as they are anyway, but finding that
// out by compressing the whole blob costs as much CPU as for data that
// does. Video, archives, images and encrypted files are most of the data of
// a typical file server and never shrink; a quick look at a few small
// samples recognises them.
const (
	probeMinSize    = 64 << 10 // smaller blobs compress quickly: always try
	probeWindow     = 2 << 10
	probeWindows    = 4
	probeMinEntropy = 7.9 // bits per byte; random or compressed data is about 7.98
)

// looksIncompressible says whether data is so random (compressed, encrypted
// or noise) that compressing it would not make it smaller. The decision
// depends only on the data, so every writer of a repository takes the same
// one and packs stay identical.
func looksIncompressible(data []byte) bool {
	if len(data) < probeMinSize {
		return false
	}
	var hist [256]int
	step := (len(data) - probeWindow) / (probeWindows - 1)
	for i := range probeWindows {
		for _, b := range data[i*step : i*step+probeWindow] {
			hist[b]++
		}
	}
	const n = probeWindow * probeWindows
	var entropy float64
	for _, c := range hist {
		if c > 0 {
			p := float64(c) / n
			entropy -= p * math.Log2(p)
		}
	}
	return entropy >= probeMinEntropy
}
