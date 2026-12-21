package backend

// Concurrent is a backend that handles several requests at once well: an
// HTTP object store, where each upload or ranged read mostly waits on the
// network. Uploading packs and reading blocks a few at a time then
// multiplies the throughput on slow or distant providers (issue #38:
// 7 MB/s up and 2 MB/s for a restore from Hetzner Object Storage).
type Concurrent interface{ Concurrency() int }

// objectStoreConcurrency is how many packs go to an object store at once
// (16 MiB each, so it also bounds the memory held by uploads) and how many
// blocks a restore reads ahead at once, unless the storage target sets
// another count (Options.Uploads).
const objectStoreConcurrency = 4

// MaxUploads is the highest upload count a storage target may set: 16
// uploads hold about 320 MiB of packs on the agent.
const MaxUploads = 16

// objectStoreUploads is the upload count of an object store: n from the
// storage target (1 to MaxUploads), objectStoreConcurrency when it is not
// set. Providers that limit each connection (Backblaze B2 gave about 11 MB/s
// per upload, #88) need more uploads at once to fill a fast link.
func objectStoreUploads(n int) int {
	if n <= 0 {
		return objectStoreConcurrency
	}
	return min(n, MaxUploads)
}

// Concurrency tells how many uploads or reads may run at once; 1 means one
// after another (local disks, SMB and SFTP keep that).
func Concurrency(be Backend) int {
	if c, ok := be.(Concurrent); ok {
		if n := c.Concurrency(); n > 1 {
			return n
		}
	}
	return 1
}

// shareReadConcurrency is how many blocks a restore reads at once from storage
// that takes uploads one after another (SMB, SFTP, local and USB disks). Those
// answer several reads at once well; with one read at a time, a disk image
// restore from an SMB share used about 40 % of a 1 Gbit/s link while the
// network and the target disk waited for each other (#65). 6 since 0.79
// (#191): from a fast share (local virtual network, ~250 MB/s) 6 and 8
// reads were up to 10 % faster than 3, from a slow one (11 MB/s) all the
// same, so slower storage loses nothing.
const shareReadConcurrency = 6

// shareUploadConcurrency is how many packs a backup uploads at once to
// storage that takes other work one after another (SMB, SFTP, local and USB
// disks). With one upload at a time, each pack waited for its flush and
// rename while the link stood still: two uploads raised a VM backup to an
// SMB share over 1 Gbit/s from 101 to 120 MB/s, and to a local disk from
// 153 to 193 MB/s (measured by gtawelt, #71).
const shareUploadConcurrency = 2

// UploadConcurrency tells how many packs a backup uploads at once: as many
// as Concurrency on object stores, shareUploadConcurrency elsewhere.
func UploadConcurrency(be Backend) int {
	return max(Concurrency(be), shareUploadConcurrency)
}

// objectStoreMinReads is the fewest reads at once on object stores (their
// upload setting, #155, decides above it).
const objectStoreMinReads = 3

// ReadConcurrency tells how many blocks a restore may read at once: as many
// as uploads on object stores (at least objectStoreMinReads),
// shareReadConcurrency elsewhere.
func ReadConcurrency(be Backend) int {
	if isObjectStore(be) {
		return max(Concurrency(be), objectStoreMinReads)
	}
	return max(Concurrency(be), shareReadConcurrency)
}

// isObjectStore tells whether be (perhaps throttled: agents wrap S3 and the
// hardened repository as throttledRetainer) is an object store.
func isObjectStore(be Backend) bool {
	for {
		u, ok := be.(interface{ Unwrap() Backend })
		if !ok {
			break
		}
		be = u.Unwrap()
	}
	switch be.(type) {
	case *S3, *Azure, *Hardened:
		return true
	}
	return false
}

func (s *S3) Concurrency() int       { return objectStoreUploads(s.uploads) }
func (a *Azure) Concurrency() int    { return objectStoreUploads(a.uploads) }
func (h *Hardened) Concurrency() int { return objectStoreConcurrency }

// The throttle keeps the average upload rate with parallel uploads too (its
// limiter hands out start times one after another).
func (t *throttled) Concurrency() int { return Concurrency(t.Backend) }
