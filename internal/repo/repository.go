package repo

import (
	"context"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/restic/chunker"
)

// FormatVersion is the repository format this code writes.
const FormatVersion = 1

// DefaultPackSize is the target size of a pack file.
const DefaultPackSize = 16 << 20

// maxPackSize bounds the pack size a repository configuration may ask for.
const maxPackSize = 256 << 20

// indexFlushPacks writes an intermediate index after this many packs so an
// interrupted backup does not leave too much unindexed data behind.
const indexFlushPacks = 32

// Config is stored unencrypted at "config". For encrypted repositories the
// chunker polynomial is kept in the key file instead.
type Config struct {
	Version           int       `json:"version"`
	ID                string    `json:"id"`
	Created           time.Time `json:"created"`
	ChunkerPolynomial string    `json:"chunker_polynomial,omitempty"`
	PackSize          int       `json:"pack_size"`
	Encryption        string    `json:"encryption,omitempty"`
	// KeyFile is the key file of the creator (0.81, see initrace.go): it is
	// tried first. ReplaceKey may have replaced it since; versions before
	// ignore it.
	KeyFile string `json:"key_file,omitempty"`
}

// ErrNotInitialized means no config exists at the location.
var ErrNotInitialized = errors.New("repository not initialized")

// ErrUnreadable marks a repository whose config or key files were read but
// cannot be used: damaged, or not a BackupZit repository of a known
// version. Unlike a storage error, trying again does not help. The
// message of the error stays that of the cause.
var ErrUnreadable = errors.New("repository config or key files cannot be used")

// unreadable marks err as ErrUnreadable.
type unreadable struct{ error }

func (e unreadable) Unwrap() []error { return []error{e.error, ErrUnreadable} }

// Repository stores deduplicated, compressed blobs in pack files.
type Repository struct {
	snapMu    sync.Mutex
	snapCache map[string]cachedSnapshotFile
	snapBytes int
	be        backend.Backend
	cfg       Config
	pol       chunker.Pol
	idx       *Index
	// indexFiles are the index files in idx (refreshIndex loads only those
	// written since, or everything again when one is gone: a prune).
	indexMu    sync.Mutex
	indexFiles map[string]bool
	// wrote are the packs and index files (by storage name) a running
	// prune stored; nil outside a prune, so a long backup keeps no list.
	// Packs and index files are named by their content, so storing what is
	// already there is possible, and prune must never delete an object its
	// own new index relies on, even if it also looked like garbage before
	// (guarded by indexMu).
	wrote map[string]struct{}
	// damagedIndex are index files that could not be read; their packs
	// were recovered from the pack headers (see recoverIndex).
	damagedIndex []string
	// unreadablePacks are packs that no readable index file lists and whose
	// header could not be used (see recoverIndex).
	unreadablePacks map[ID]string
	// locks are the repository locks held through this value (lockErr).
	locksMu sync.Mutex
	locks   map[*Lock]bool

	enc *zstd.Encoder
	// encLevel is the level of enc (zero means zstd.SpeedDefault); a
	// BlobWriter builds its own encoder with the same level so that its
	// output is byte-identical.
	encLevel zstd.EncoderLevel
	dec      *zstd.Decoder
	// aead encrypts all stored data; nil for unencrypted repositories.
	aead cipher.AEAD

	mu             sync.Mutex
	pack           *packBuilder
	treePack       *packBuilder // tree blobs, with SetSeparateTreePacks; nil: they go into pack
	pending        map[BlobHandle]struct{}
	unindexed      []indexPack // packs uploaded since the last index write
	unindexedBlobs int         // blob entries in unindexed
	stats          WriteStats
	noCompress     bool // store new blobs uncompressed (SetCompression("off"))
	dataRaw        bool // store file data uncompressed, the rest as usual (SetDataUncompressed)
	vmBlockSizeKiB int  // session option; zero keeps the historical 1 MiB

	// Packs are uploaded in the background, uploads at once
	// (backend.UploadConcurrency: 4 on object stores, 2 on shares and
	// disks), so the next pack fills while one is on its way. They are
	// indexed in the order they were filled, whichever upload ends first,
	// and the blobs of a pack stay in pending until it is indexed: the
	// index only ever names packs that exist, and after a failed upload
	// nothing more is indexed. uploading counts the Save calls running (the
	// slots), inflight the packs not indexed yet; upDone (on mu) is
	// signalled when either changes; upErr keeps the first failure.
	//
	// An upload runs on the caller's context without its cancellation (a
	// caller may end its context as soon as its blobs are saved, while the
	// pack holding them is still on its way); Close ends upStop, which
	// cancels the uploads still running. maxUploads is
	// backend.Concurrency, for other work (prune, loading the index).
	maxUploads int
	uploads    int
	maxReads   int // blocks a restore reads at once (ReadAhead)
	uploading  int
	inflight   int
	upSeq      uint64                  // number of the next pack handed to an upload
	upNext     uint64                  // number of the next pack to index
	upReady    map[uint64]uploadedPack // uploaded, waiting for earlier packs
	upDone     *sync.Cond
	upErr      error
	idxWriting bool // an index file is being written (writeIndexInBackgroundLocked)
	upStop     context.Context
	upCancel   context.CancelFunc
	busySince  time.Time // when uploading last went from 0 to 1

	// trees caches folder lists read along with others (treecache.go).
	trees treeCache

	// movesMu guards moves; held while a changed index is loaded again.
	movesMu sync.Mutex
	moves   moves
}

// uploadedPack is a pack whose upload ended, waiting to be indexed.
type uploadedPack struct {
	id    ID
	blobs []PackedBlob
	ok    bool // false: the upload failed
}

// maxWaitingPacks bounds the packs per upload slot that are uploaded but
// wait for an earlier, slower one before they are indexed. A waiting pack
// holds only its blob list (its data is freed once uploaded), so the bound
// is generous: with 4 per slot one slow upload (an S3 PUT retried after a
// 503: 5 s, then 20 s) stopped the whole backup once 16 packs waited behind
// it, the stall of about 30 s after large files on B2 (#88, F11). 256 per
// slot lets the other slots keep uploading through even a minute-long
// retry; the order of indexing stays (see flushPackLocked).
const maxWaitingPacks = 256

// WriteStats counts what this session wrote to the backend.
type WriteStats struct {
	NewBlobs      int
	DupBlobs      int
	RawBytes      uint64 // uncompressed size of new blobs
	StoredBytes   uint64 // bytes uploaded in packs (excluding headers)
	PacksUploaded int
	// UploadBusy is the time with at least one pack upload in flight
	// (0.62): with the bytes stored, how fast the storage takes data.
	UploadBusy time.Duration
}

// Init creates a new repository at the backend location. With Password
// the repository is encrypted.
func Init(ctx context.Context, be backend.Backend, opts ...Option) (*Repository, error) {
	var o options
	for _, f := range opts {
		f(&o)
	}
	if _, err := be.Size(ctx, "config"); err == nil {
		if o.settle > 0 { // another computer was a moment faster
			return Open(ctx, be, opts...)
		}
		return nil, errors.New("repository already initialized at " + be.Location())
	} else if !errors.Is(err, backend.ErrNotFound) {
		return nil, err
	}
	// A repository whose config is lost or unreadable still holds data: a new
	// config would add a new master key and chunker polynomial next to it, and
	// later opens could not read half of it (keys/ is left out: a failed Init
	// leaves only that, and may be repeated).
	for _, dir := range []string{"data", "index", "snapshots"} {
		names, err := be.List(ctx, dir)
		if err != nil && !errors.Is(err, backend.ErrNotFound) {
			return nil, fmt.Errorf("check %s before creating a repository: %w", dir, err)
		}
		if len(names) > 0 {
			return nil, fmt.Errorf("%s has no config file but holds %s/ data of an existing repository: not creating a new one over it (restore the config file, or use an empty location)", be.Location(), dir)
		}
	}
	pol, err := chunker.RandomPolynomial()
	if err != nil {
		return nil, err
	}
	var rid [16]byte
	if _, err := rand.Read(rid[:]); err != nil {
		return nil, err
	}
	polStr := fmt.Sprintf("%x", uint64(pol))
	cfg := Config{
		Version:           FormatVersion,
		ID:                hex.EncodeToString(rid[:]),
		Created:           time.Now().UTC(),
		ChunkerPolynomial: polStr,
		PackSize:          DefaultPackSize,
	}
	if o.packSize >= 1<<20 && o.packSize <= maxPackSize {
		cfg.PackSize = o.packSize
	}
	var key []byte
	var listed time.Time
	// lost: another computer creates the repository; nothing was written
	// with this one's key yet.
	lost := func() (*Repository, error) {
		if cfg.KeyFile != "" {
			// Append-only storage keeps it; the configuration names the other
			// one, which is tried first.
			_ = be.Remove(ctx, cfg.KeyFile)
		}
		return Open(ctx, be, opts...)
	}
	if o.password != "" {
		mk, name, err := createKey(ctx, be, o.password, polStr)
		if err != nil {
			return nil, fmt.Errorf("create key: %w", err)
		}
		key = mk.Key
		cfg.Encryption = EncryptionAES256GCM
		cfg.ChunkerPolynomial = ""
		cfg.KeyFile = name
		if o.settle > 0 {
			var won bool
			if won, listed, err = winClaim(ctx, be, name, o.settle); err != nil {
				return nil, fmt.Errorf("create key: %w", err)
			}
			if !won {
				return lost()
			}
		}
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := be.Save(ctx, "config", b); err != nil {
		if o.settle > 0 {
			// Storage that never overwrites a file refuses a second one.
			if have, cerr := loadConfig(ctx, be); cerr == nil && have.ID != cfg.ID {
				return lost()
			}
		}
		return nil, fmt.Errorf("save config: %w", err)
	}
	if o.settle > 0 {
		// Without a key there was no claim: listed is zero and this waits.
		won, err := settled(ctx, be, cfg.ID, o.settle, time.Since(listed))
		if err != nil {
			return nil, fmt.Errorf("read the config back: %w", err)
		}
		if !won {
			return lost()
		}
	}
	return newRepository(be, cfg, polStr, key)
}

// loadConfig reads the configuration of the repository at be.
func loadConfig(ctx context.Context, be backend.Backend) (Config, error) {
	var cfg Config
	b, err := backend.LoadMax(ctx, be, "config", maxConfigSize)
	if errors.Is(err, backend.ErrNotFound) {
		return cfg, fmt.Errorf("%s: %w", be.Location(), ErrNotInitialized)
	}
	if err != nil {
		return cfg, fmt.Errorf("load config: %w", err)
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return cfg, unreadable{fmt.Errorf("parse config: %w", err)}
	}
	return cfg, nil
}

// Open loads the config and index of an existing repository. Encrypted
// repositories need the Password option.
func Open(ctx context.Context, be backend.Backend, opts ...Option) (*Repository, error) {
	var o options
	for _, f := range opts {
		f(&o)
	}
	cfg, err := loadConfig(ctx, be)
	if err != nil {
		return nil, err
	}
	if cfg.Version != FormatVersion {
		return nil, unreadable{fmt.Errorf("unsupported repository version %d", cfg.Version)}
	}
	polStr, key := cfg.ChunkerPolynomial, []byte(nil)
	switch cfg.Encryption {
	case "":
		// Someone who can write to the storage could replace config with an
		// unencrypted one (and remove index/ and snapshots/): the next backup
		// would then upload everything in plaintext. A caller that has a
		// recovery key expects an encrypted repository.
		if o.password != "" {
			return nil, fmt.Errorf("%s: %w", be.Location(), ErrNotEncrypted)
		}
	case EncryptionAES256GCM:
		mk, err := unlock(ctx, be, o.password, cfg.KeyFile)
		if err != nil {
			return nil, err
		}
		polStr, key = mk.ChunkerPolynomial, mk.Key
	default:
		return nil, unreadable{fmt.Errorf("unsupported encryption %q", cfg.Encryption)}
	}
	r, err := newRepository(be, cfg, polStr, key)
	if err != nil {
		return nil, unreadable{err} // a bad chunker polynomial
	}
	if err := r.loadIndex(ctx, o.indexProgress); err != nil {
		return nil, err
	}
	return r, nil
}

func newRepository(be backend.Backend, cfg Config, polStr string, key []byte) (*Repository, error) {
	var p uint64
	if _, err := fmt.Sscanf(polStr, "%x", &p); err != nil {
		return nil, fmt.Errorf("config: bad chunker polynomial: %w", err)
	}
	pol := chunker.Pol(p)
	if !pol.Irreducible() {
		return nil, errors.New("config: chunker polynomial is not irreducible")
	}
	if cfg.PackSize <= 0 {
		cfg.PackSize = DefaultPackSize
	}
	// The plaintext config of an unencrypted repository can be changed by
	// anyone with write access to the storage: packs are built in memory and
	// blob offsets are 32-bit (L-N10).
	if cfg.PackSize > maxPackSize {
		cfg.PackSize = maxPackSize
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(1))
	if err != nil {
		return nil, err
	}
	// The decoder's memory is bounded: a damaged or tampered pack (in an
	// unencrypted repository nothing authenticates it) must not make a blob
	// expand into all the memory of the machine.
	dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(0), zstd.WithDecoderMaxMemory(maxBlobRaw), zstd.WithDecoderMaxWindow(32<<20))
	if err != nil {
		return nil, err
	}
	var aead cipher.AEAD
	if key != nil {
		var err error
		if aead, err = newAEAD(key); err != nil {
			return nil, err
		}
	}
	r := &Repository{
		aead:       aead,
		be:         be,
		cfg:        cfg,
		pol:        pol,
		idx:        newIndex(),
		enc:        enc,
		dec:        dec,
		pack:       &packBuilder{size: cfg.PackSize},
		pending:    map[BlobHandle]struct{}{},
		maxUploads: backend.Concurrency(be),
		uploads:    backend.UploadConcurrency(be),
		maxReads:   backend.ReadConcurrency(be),
		upReady:    map[uint64]uploadedPack{},
	}
	r.upDone = sync.NewCond(&r.mu)
	r.upStop, r.upCancel = context.WithCancel(context.Background())
	return r, nil
}

func (r *Repository) Config() Config                 { return r.cfg }
func (r *Repository) Backend() backend.Backend       { return r.be }
func (r *Repository) Index() *Index                  { return r.idx }
func (r *Repository) ChunkerPolynomial() chunker.Pol { return r.pol }

// Concurrency is how many blobs may be read at once from the backend
// (restores read ahead on object stores; 1 elsewhere).
func (r *Repository) Concurrency() int { return max(r.maxUploads, 1) }

// ReadConcurrency is how many blocks a restore reads ahead at once
// (ReadAhead): more than Concurrency on storage that takes uploads one after
// another but answers several reads at once (SMB, SFTP, local disks).
func (r *Repository) ReadConcurrency() int { return max(r.maxReads, 1) }

// Stats returns write statistics for this session.
func (r *Repository) Stats() WriteStats {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.stats
	if r.uploading > 0 {
		st.UploadBusy += time.Since(r.busySince)
	}
	return st
}

// indexReaders is how many index files are read at once from an object
// store (they are small, so latency dominates: a large repository at a
// distant provider has thousands of them).
const indexReaders = 8

// indexPrefetch is how many names the listing hands to the readers ahead of
// them: enough that a reader finishing never waits for the producer, small
// enough that a failing load does not work through a long queue first.
const indexPrefetch = 64

func (r *Repository) loadIndex(ctx context.Context, progress func(done, total int)) error {
	names, err := r.be.List(ctx, "index")
	if err != nil {
		return fmt.Errorf("list index: %w", err)
	}
	workers := 1
	if r.Concurrency() > 1 {
		workers = indexReaders
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan string, indexPrefetch)
	var (
		mu       sync.Mutex
		firstErr error
		done     int
		wg       sync.WaitGroup
		damaged  []string
	)
	fail := func(err error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = err
			cancel()
		}
		mu.Unlock()
	}
	for i := 0; i < min(workers, max(len(names), 1)); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := range jobs {
				if err := r.loadIndexFile(ctx, n); err != nil {
					if !errors.Is(err, errIndexDamaged) {
						fail(err)
						continue
					}
					mu.Lock()
					damaged = append(damaged, n)
					mu.Unlock()
					// counted below like the others, so the progress reaches the total
				}
				if progress != nil {
					mu.Lock()
					done++
					d := done
					mu.Unlock()
					progress(d, len(names))
				}
			}
		}()
	}
	for _, n := range names {
		if ctx.Err() != nil {
			break
		}
		jobs <- n
	}
	close(jobs)
	wg.Wait()
	if firstErr == nil {
		all := r.stillDamaged(damaged, names)
		r.setDamagedIndex(all)
		if len(all) > 0 {
			firstErr = r.recoverIndex(ctx)
		}
	}
	return firstErr
}

func (r *Repository) loadIndexFile(ctx context.Context, n string) error {
	sealed, err := backend.LoadMax(ctx, r.be, n, maxIndexSize)
	if errors.Is(err, backend.ErrTooLarge) {
		// Larger than any version ever wrote one (planted or damaged on the
		// storage): damaged, its packs are recovered from their headers
		// instead of the repository failing to open (0.71 S3).
		return fmt.Errorf("load %s: %w: %w", n, errIndexDamaged, err)
	}
	if err != nil {
		return fmt.Errorf("load %s: %w", n, err)
	}
	f, err := r.parseIndexFile(n, sealed)
	if err != nil {
		// Index files are named by the hash of their content. One that does
		// not match its name may only have been corrupted on its way here
		// (plain HTTP): read once more before it counts as damaged, which
		// makes a backup store its packs' data again and skip retention
		// (0.59 review).
		if base := n[strings.LastIndex(n, "/")+1:]; Hash(sealed).String() != base {
			if again, lerr := backend.LoadMax(ctx, r.be, n, maxIndexSize); lerr == nil && Hash(again).String() == base {
				sealed = again
				f, err = r.parseIndexFile(n, sealed)
			}
		}
		if err != nil {
			return r.indexFileBad(ctx, n, sealed, err)
		}
	}
	for _, p := range f.Packs {
		r.idx.addPack(p.ID, p.Blobs)
	}
	r.noteIndexFile(n)
	return nil
}

// parseIndexFile opens and decodes the index file n; an error wraps
// errIndexDamaged.
func (r *Repository) parseIndexFile(n string, sealed []byte) (indexFile, error) {
	b, err := r.open(sealed)
	if err != nil {
		return indexFile{}, fmt.Errorf("%s: %w: %w", n, errIndexDamaged, err)
	}
	f, err := decodeIndexFile(b)
	if err != nil {
		return indexFile{}, fmt.Errorf("parse %s: %w: %w", n, errIndexDamaged, err)
	}
	return f, nil
}

// indexFileBad decides whether an index file that cannot be opened or
// parsed is damaged on the storage (damaged, which wraps errIndexDamaged)
// or was only cut short on its way here. Index files are named by the hash
// of their content: when the hash does not match and the storage holds more
// bytes than arrived, the download was cut (as for packs since #38, see
// VerifyPack), and the open fails as it does for any storage error instead
// of taking a healthy file for damaged (new backups would store their data
// again, prune would be blocked and repair would remove the file).
func (r *Repository) indexFileBad(ctx context.Context, n string, sealed []byte, damaged error) error {
	if base := n[strings.LastIndex(n, "/")+1:]; Hash(sealed).String() == base {
		return damaged // exactly what was written: reading it again does not help
	}
	size, err := r.be.Size(ctx, n)
	switch {
	case errors.Is(err, backend.ErrNotFound):
		return fmt.Errorf("load %s: %w", n, err) // gone since it was listed
	case err != nil:
		// Without the stored size nothing tells a cut download from damage.
		return fmt.Errorf("load %s: content hash mismatch, and its size on the storage could not be read: %w", n, err)
	case size > int64(len(sealed)):
		return fmt.Errorf("load %s: only %d of its %d bytes arrived (the storage has it whole; check the network path: proxy, firewall, IPS, NAT)", n, len(sealed), size)
	}
	return damaged
}

// SaveBlob stores data unless an identical blob already exists. It returns
// the blob ID and whether new data was written.
func (r *Repository) SaveBlob(ctx context.Context, t BlobType, data []byte) (ID, bool, error) {
	if err := blobSizeOK(t, len(data)); err != nil {
		return ID{}, false, err
	}
	id := Hash(data)
	h := BlobHandle{Type: t, ID: id}

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.pending[h]; ok || r.idx.Reusable(h) {
		r.stats.DupBlobs++
		return id, false, nil
	}

	var stored []byte
	skip := r.noCompress || r.dataRaw && t == DataBlob || looksIncompressible(data)
	if !skip {
		stored = r.enc.EncodeAll(data, make([]byte, 0, len(data)))
	}
	rawLen := len(data)
	if skip || len(stored) >= len(data) {
		stored, rawLen = data, 0
	}
	stored = r.seal(stored)
	pb := r.builderFor(t)
	(*pb).add(t, id, stored, rawLen)
	r.pending[h] = struct{}{}
	r.stats.NewBlobs++
	r.stats.RawBytes += uint64(len(data))
	r.stats.StoredBytes += uint64(len(stored))

	if (*pb).len() >= r.cfg.PackSize {
		if err := r.flushBuilderLocked(ctx, pb); err != nil {
			return id, true, err
		}
	}
	return id, true, nil
}

// SetDataUncompressed stores new file data as they are, for a storage that
// compresses itself (a tape drive); folder lists and block maps, which stay
// on disk there, are compressed as usual. Reading never depends on it.
func (r *Repository) SetDataUncompressed(on bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dataRaw = on
}

// SetSeparateTreePacks puts tree and block map blobs (all but file data)
// into packs of their own (on), so
// that a storage can keep the packs a restore needs to browse apart from
// the file data (tape copies keep them on disk). Call it before anything
// is saved; reading never depends on it.
func (r *Repository) SetSeparateTreePacks(on bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if on && r.treePack == nil {
		r.treePack = &packBuilder{size: r.cfg.PackSize}
	}
	if !on && r.treePack != nil && len(r.treePack.blobs) == 0 {
		r.treePack = nil
	}
}

// builderFor returns the pack a blob of type t goes into.
func (r *Repository) builderFor(t BlobType) **packBuilder {
	if r.treePack != nil && t != DataBlob {
		return &r.treePack
	}
	return &r.pack
}

// flushPackLocked uploads the packs being filled.
func (r *Repository) flushPackLocked(ctx context.Context) error {
	if err := r.flushBuilderLocked(ctx, &r.pack); err != nil {
		return err
	}
	if r.treePack != nil {
		return r.flushBuilderLocked(ctx, &r.treePack)
	}
	return nil
}

// savePack stores a finished pack; a storage that implements
// backend.PackSaver learns whether it holds tree (or other non-data) blobs.
func (r *Repository) savePack(ctx context.Context, id ID, data []byte, blobs []PackedBlob) error {
	if ps, ok := backend.AsPackSaver(r.be); ok {
		hasTrees := false
		for _, b := range blobs {
			if b.Type != DataBlob {
				hasTrees = true
				break
			}
		}
		return ps.SavePack(ctx, packName(id), data, hasTrees)
	}
	return r.be.Save(ctx, packName(id), data)
}

// flushBuilderLocked uploads the pack *pb and starts a new one there.
func (r *Repository) flushBuilderLocked(ctx context.Context, pb **packBuilder) error {
	if r.upErr != nil {
		return r.upErr
	}
	if len((*pb).blobs) == 0 {
		return nil
	}
	data, blobs, err := (*pb).finish(r.seal)
	if err != nil {
		return err
	}
	*pb = &packBuilder{size: r.cfg.PackSize}
	// Wait for a free upload slot (Wait releases mu meanwhile, so other
	// writers keep filling the next pack).
	slots := max(r.uploads, 1)
	for (r.uploading >= slots || r.inflight >= maxWaitingPacks*slots) && r.upErr == nil {
		r.upDone.Wait()
	}
	if r.upErr != nil {
		// Sticky: the blobs of the failed pack stay pending, so a later save
		// of the same data would count as stored (a later VM of the run
		// saved without it). Nothing more can be saved.
		return r.upErr
	}
	if r.uploading == 0 {
		r.busySince = time.Now()
	}
	r.uploading++
	r.inflight++
	seq := r.upSeq
	r.upSeq++
	uctx, stop := context.WithCancel(context.WithoutCancel(ctx))
	unhook := context.AfterFunc(r.upStop, stop)
	go func() {
		defer stop()
		defer unhook()
		// The pack's ID is the hash of all its bytes, computed here while
		// the next pack fills.
		packID := Hash(data)
		err := r.savePack(uctx, packID, data, blobs)
		if err == nil {
			r.noteWrote(packName(packID))
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		defer r.upDone.Broadcast()
		r.uploading--
		if r.uploading == 0 {
			r.stats.UploadBusy += time.Since(r.busySince)
		}
		if err != nil && r.upErr == nil {
			r.upErr = fmt.Errorf("upload pack %s: %w", packID.Short(), err)
		}
		r.upReady[seq] = uploadedPack{id: packID, blobs: blobs, ok: err == nil}
		for {
			p, ok := r.upReady[r.upNext]
			if !ok {
				break
			}
			delete(r.upReady, r.upNext)
			r.upNext++
			r.inflight--
			if !p.ok || r.upErr != nil {
				continue // after a failed upload nothing more is indexed
			}
			r.packUploadedLocked(p.id, p.blobs)
		}
		r.writeIndexInBackgroundLocked(uctx)
	}()
	return nil
}

// packUploadedLocked indexes a pack that reached the backend (in memory;
// writeIndexInBackgroundLocked writes the index files).
func (r *Repository) packUploadedLocked(packID ID, blobs []PackedBlob) {
	r.idx.addPack(packID, blobs)
	for _, b := range blobs {
		delete(r.pending, BlobHandle{Type: b.Type, ID: b.ID})
	}
	r.unindexed = append(r.unindexed, indexPack{ID: packID, Blobs: blobs})
	r.unindexedBlobs += len(blobs)
	r.stats.PacksUploaded++
}

// writeIndexInBackgroundLocked writes an index file for the packs indexed
// since the last one once there are indexFlushPacks of them (many small
// blobs, such as mail or source trees, fill an index file long before 32
// packs: maxIndexFileBlobs entries count too). The upload runs without mu,
// so the backup goes on filling packs meanwhile (an index write retried on
// object storage held every writer, F11). One index write at a time, in
// the order the packs were indexed, and none after a failure: an index file
// never names a pack whose earlier packs are not in an index file, as a
// tree saved later may need their data. inflight counts the write, so Flush
// and Unlock wait for it.
func (r *Repository) writeIndexInBackgroundLocked(ctx context.Context) {
	for !r.idxWriting && r.upErr == nil && (len(r.unindexed) >= indexFlushPacks || r.unindexedBlobs >= maxIndexFileBlobs) {
		batch := r.unindexed
		r.unindexed, r.unindexedBlobs = nil, 0
		r.idxWriting = true
		r.inflight++
		r.upDone.Broadcast()
		r.mu.Unlock()
		names, err := r.saveIndexFiles(ctx, batch)
		r.mu.Lock()
		r.idxWriting = false
		r.inflight--
		for _, n := range names {
			r.noteIndexFile(n)
		}
		if err != nil && r.upErr == nil {
			r.upErr = err
		}
		r.upDone.Broadcast()
	}
}

// waitUploadsLocked waits until no pack upload is in flight and returns the
// first upload error.
func (r *Repository) waitUploadsLocked() error {
	for r.inflight > 0 {
		r.upDone.Wait()
	}
	return r.upErr
}

// ErrNotStarted is the error of the VMs and guests a run does not start
// once UploadErr is set.
var ErrNotStarted = errors.New("not started: an earlier upload failed")

// UploadErr returns the first failed pack upload (or index write) of this
// Repository, or nil. It stays set for the rest of the run (a run opens its
// own Repository), and the final Flush fails with it, so nothing a run
// reads after it can be saved: a run over several VMs starts no further VM
// (ErrNotStarted) instead of reading it and failing it with the error of a
// VM before. Uploads still in flight are not waited for, so an upload that
// fails while the next VM is read still fails that VM.
func (r *Repository) UploadErr() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.upErr
}

// waitUploads waits until no pack upload is in flight (Lock.Unlock, Close).
func (r *Repository) waitUploads() {
	if r.upDone == nil {
		return
	}
	r.mu.Lock()
	_ = r.waitUploadsLocked()
	r.mu.Unlock()
}

func (r *Repository) writeIndexLocked(ctx context.Context) error {
	if len(r.unindexed) == 0 {
		return nil
	}
	names, err := r.saveIndexFiles(ctx, r.unindexed)
	for _, n := range names {
		r.noteIndexFile(n)
	}
	if err != nil {
		return err
	}
	r.unindexed, r.unindexedBlobs = nil, 0
	return nil
}

// Flush uploads the current pack and writes an index for all new packs.
// It must be called before a snapshot referencing new blobs is saved.
func (r *Repository) Flush(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	err := r.flushPackLocked(ctx)
	// Packs still uploading must be in the index before it is written.
	if werr := r.waitUploadsLocked(); err == nil {
		err = werr
	}
	if err != nil {
		return err
	}
	return r.writeIndexLocked(ctx)
}

// LoadBlob reads, decompresses and verifies a blob.
func (r *Repository) LoadBlob(ctx context.Context, t BlobType, id ID) ([]byte, error) {
	h := BlobHandle{Type: t, ID: id}
	return r.followMoved(ctx, h, func() ([]byte, error) {
		loc, err := r.locate(h)
		if err != nil {
			return nil, err
		}
		return r.readBlobAt(ctx, h, loc)
	})
}

// locate returns where a blob is stored.
func (r *Repository) locate(h BlobHandle) (Location, error) {
	loc, ok := r.idx.Lookup(h)
	if !ok {
		// The blob may be in a pack that is still uploading.
		r.mu.Lock()
		_ = r.waitUploadsLocked()
		r.mu.Unlock()
		loc, ok = r.idx.Lookup(h)
	}
	if !ok {
		return Location{}, fmt.Errorf("%s blob %s not found in index", h.Type, h.ID.Short())
	}
	return loc, nil
}

// readBlobAt reads, decompresses and verifies the blob at loc.
func (r *Repository) readBlobAt(ctx context.Context, h BlobHandle, loc Location) ([]byte, error) {
	if loc.Length > maxStoredBlob {
		// A forged or damaged index entry must not make the agent reserve
		// gigabytes for one read (0.71 S9).
		return nil, fmt.Errorf("%s blob %s: invalid stored size %d", h.Type, h.ID.Short(), loc.Length)
	}
	stored, err := r.be.LoadRange(ctx, packName(loc.Pack), int64(loc.Offset), int(loc.Length))
	if err != nil {
		return nil, blobStorageError{err}
	}
	return r.decodeBlob(h.ID, h.Type, stored, loc.Raw)
}

// blobStorageError is an error of the storage while reading a blob, as
// opposed to one of what was read (its text stays that of the storage).
type blobStorageError struct{ error }

func (e blobStorageError) Unwrap() error { return e.error }

func (r *Repository) decodeBlob(id ID, t BlobType, stored []byte, raw uint32) ([]byte, error) {
	data, err := r.open(stored)
	if err != nil {
		return nil, fmt.Errorf("%s blob %s: %w", t, id.Short(), err)
	}
	if raw > 0 {
		if raw > maxBlobRaw {
			return nil, fmt.Errorf("%s blob %s: invalid size %d", t, id.Short(), raw)
		}
		// A frame that announces another size than the index is not decoded:
		// the decoder would reserve memory for the announced size.
		var h zstd.Header
		if h.Decode(data) == nil && h.HasFCS && h.FrameContentSize != uint64(raw) {
			return nil, fmt.Errorf("%s blob %s: size does not match the index", t, id.Short())
		}
		// The size comes from the index; reserve at most 16 MiB up front.
		data, err = r.dec.DecodeAll(data, make([]byte, 0, min(raw, 16<<20)))
		if err != nil {
			return nil, fmt.Errorf("%s blob %s: decompress: %w", t, id.Short(), err)
		}
		if len(data) != int(raw) {
			return nil, fmt.Errorf("%s blob %s: size does not match the index", t, id.Short())
		}
	}
	if Hash(data) != id {
		return nil, fmt.Errorf("%s blob %s: hash mismatch (data corrupted)", t, id.Short())
	}
	return data, nil
}

// errPackHeader marks a pack whose header was read but cannot be used (wrong
// length, cannot be decrypted, cannot be parsed), as opposed to a storage
// error while reading it.
var errPackHeader = errors.New("its header cannot be read (the file is cut short or overwritten)")

// ReadPackHeader returns the blob list stored inside a pack. An error that
// wraps errPackHeader says the header content is bad (the pack is damaged);
// any other error comes from the storage. Every error names the pack.
func (r *Repository) ReadPackHeader(ctx context.Context, pack ID) ([]PackedBlob, error) {
	name := packName(pack)
	tr, err := r.be.LoadRange(ctx, name, -packTrailerLen, packTrailerLen)
	if err != nil {
		return nil, fmt.Errorf("pack %s: read header: %w", pack.Short(), err)
	}
	hl := binary.LittleEndian.Uint32(tr)
	if hl == 0 || hl > maxPackHeader {
		return nil, fmt.Errorf("pack %s is damaged: %w", pack.Short(), errPackHeader)
	}
	hdr, err := r.be.LoadRange(ctx, name, -int64(packTrailerLen+hl), int(hl))
	if err != nil {
		// A length beyond the pack itself (a cut-short pack, or a crafted
		// file) is bad header content, not a storage error: reading it
		// again does not help, and the storage did answer.
		if size, serr := r.be.Size(ctx, name); serr == nil && int64(hl)+packTrailerLen > size {
			return nil, fmt.Errorf("pack %s is damaged: %w", pack.Short(), errPackHeader)
		}
		return nil, fmt.Errorf("pack %s: read header: %w", pack.Short(), err)
	}
	if hdr, err = r.open(hdr); err != nil {
		return nil, fmt.Errorf("pack %s is damaged: %w", pack.Short(), errPackHeader)
	}
	blobs, err := parsePackHeader(hdr)
	if err != nil {
		return nil, fmt.Errorf("pack %s is damaged: %w", pack.Short(), errPackHeader)
	}
	return blobs, nil
}

// ListPacks returns the IDs of all pack files present in the backend.
func (r *Repository) ListPacks(ctx context.Context) ([]ID, error) {
	names, err := r.be.List(ctx, "data")
	if err != nil {
		return nil, err
	}
	var out []ID
	for _, n := range names {
		id, err := ParseID(n[strings.LastIndex(n, "/")+1:])
		if err != nil {
			continue
		}
		out = append(out, id)
	}
	return out, nil
}

// PackStored asks the storage directly whether a pack file exists (not
// through a listing, which some storages return incomplete without an
// error): false only when the storage answers that it is not there.
func (r *Repository) PackStored(ctx context.Context, id ID) (bool, error) {
	_, err := r.be.Size(ctx, packName(id))
	if errors.Is(err, backend.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// VerifyPack downloads a whole pack, checks its name hash, and verifies every
// blob listed in its header.
func (r *Repository) VerifyPack(ctx context.Context, pack ID) (int, error) {
	blobs, err := r.verifyPack(ctx, pack)
	return len(blobs), err
}

// ErrPackTooLarge marks a pack file larger than maxPackFile. It is not read
// whole, so it is not verified; it is no verdict either (never wrapped with
// ErrPackDamaged): repair never takes a pack out, nor prune deletes one,
// for its size alone.
var ErrPackTooLarge = errors.New("larger than BackupZit ever writes a pack")

// maxPackFile bounds a whole-pack read (data check, prune and the index
// rebuild verify packs that way, MED 5, 0.63): a file planted under data/
// must not exhaust the memory of the agent or the console. A pack is at
// most maxPackSize plus its last blob; 512 MiB leaves room for a large
// folder list as that last blob. A pack's own header is bounded separately
// (maxPackHeader). A variable so that tests can lower it.
var maxPackFile int64 = 2 * maxPackSize

// verifyPack is VerifyPack that returns the blobs of the pack's own header.
func (r *Repository) verifyPack(ctx context.Context, pack ID) ([]PackedBlob, error) {
	data, err := backend.LoadMax(ctx, r.be, packName(pack), maxPackFile)
	if errors.Is(err, backend.ErrNotFound) {
		return nil, fmt.Errorf("pack %s: %w: %w", pack.Short(), ErrPackGone, ErrPackDamaged)
	}
	if errors.Is(err, backend.ErrTooLarge) {
		return nil, fmt.Errorf("pack %s is %w (more than %d MiB): it was not read, so its data is not verified, and it does not count as damaged", pack.Short(), ErrPackTooLarge, maxPackFile>>20)
	}
	if err != nil {
		return nil, err // a read problem (network, timeout), no verdict on the pack
	}
	if Hash(data) != pack {
		// Fewer bytes arrived than the storage holds: the way lost them,
		// not the storage (#38: a host whose downloads were cut short).
		size, serr := r.be.Size(ctx, packName(pack))
		switch {
		case serr != nil:
			// Without the stored size nothing tells a cut download from a
			// damaged pack: no verdict (A8).
			return nil, fmt.Errorf("pack %s: content hash mismatch, and its size on the storage could not be read: %v", pack.Short(), serr)
		case size > int64(len(data)):
			return nil, fmt.Errorf("pack %s: only %d of its %d bytes arrived (the storage has it whole; check the network path: proxy, firewall, IPS, NAT)", pack.Short(), len(data), size)
		}
		return nil, fmt.Errorf("pack %s: content hash mismatch: %w", pack.Short(), ErrPackDamaged)
	}
	// From here the content is exactly what was written (its hash is its
	// name): what follows cannot be read differently on another try.
	if len(data) < packTrailerLen {
		return nil, fmt.Errorf("pack %s: too short: %w", pack.Short(), ErrPackDamaged)
	}
	hl := int(binary.LittleEndian.Uint32(data[len(data)-packTrailerLen:]))
	if hl <= 0 || hl > len(data)-packTrailerLen {
		return nil, fmt.Errorf("pack %s is %w: its header cannot be read", pack.Short(), ErrPackDamaged)
	}
	hdrStart := len(data) - packTrailerLen - hl
	hdr, err := r.open(data[hdrStart : len(data)-packTrailerLen])
	if err != nil {
		return nil, fmt.Errorf("pack %s is %w: its header cannot be read", pack.Short(), ErrPackDamaged)
	}
	blobs, err := parsePackHeader(hdr)
	if err != nil {
		return nil, fmt.Errorf("pack %s is %w: its header cannot be read", pack.Short(), ErrPackDamaged)
	}
	// The blobs are decoded and hashed on a few goroutines: over fast
	// storage a data check is CPU-bound at one core per pack otherwise.
	// The results are independent, and each worker holds at most one
	// decoded blob. The first failing blob in pack order is reported, as
	// the serial check did.
	workers := min(4, max(runtime.GOMAXPROCS(0), 1), len(blobs))
	type result struct {
		out bool  // out of bounds
		err error // from decodeBlob
	}
	res := make([]result, len(blobs))
	jobs := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				b := blobs[i]
				end := int(b.Offset) + int(b.Length)
				if end > hdrStart {
					res[i].out = true
					continue
				}
				if _, err := r.decodeBlob(b.ID, b.Type, data[b.Offset:end], b.Raw); err != nil {
					res[i].err = err
				}
			}
		}()
	}
	for i := range blobs {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	for i := range res {
		b := blobs[i]
		if res[i].out {
			return nil, fmt.Errorf("pack %s: blob %s out of bounds: %w", pack.Short(), b.ID.Short(), ErrPackDamaged)
		}
		if res[i].err != nil {
			return nil, fmt.Errorf("pack %s: %v: %w", pack.Short(), res[i].err, ErrPackDamaged)
		}
	}
	return blobs, nil
}

// SaveJSON stores v as JSON at dir/<sha256> and returns the ID.
func (r *Repository) saveJSONFile(ctx context.Context, dir string, v any) (ID, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return ID{}, err
	}
	sealed := r.seal(b)
	id := Hash(sealed)
	return id, r.be.Save(ctx, dir+"/"+id.String(), sealed)
}

// SaveSnapshot stores a snapshot. Call Flush first.
func (r *Repository) SaveSnapshot(ctx context.Context, sn *Snapshot) (ID, error) {
	// A snapshot saved after the lock was lost may reference data that a
	// concurrent prune has removed meanwhile.
	if err := r.lockErr(); err != nil {
		return ID{}, err
	}
	id, err := r.saveJSONFile(ctx, "snapshots", sn)
	if err == nil {
		sn.ID = id
	}
	return id, err
}

// LoadSnapshot loads a snapshot by full ID or unique prefix, or "latest".
func (r *Repository) LoadSnapshot(ctx context.Context, ref string) (*Snapshot, error) {
	if ref == "latest" {
		sns, err := r.ListSnapshots(ctx)
		if err != nil {
			return nil, err
		}
		if len(sns) == 0 {
			return nil, errors.New("repository has no snapshots")
		}
		return sns[len(sns)-1], nil
	}
	names, err := r.be.List(ctx, "snapshots")
	if err != nil {
		return nil, err
	}
	// A full ID names exactly one file: a planted "<id>x" next to it must
	// not make the restore of a real backup "ambiguous" (0.71 S4).
	_, perr := ParseID(ref)
	full := perr == nil
	var match string
	for _, n := range names {
		base := n[strings.LastIndex(n, "/")+1:]
		if full && base != ref {
			continue
		}
		if strings.HasPrefix(base, ref) {
			if match != "" {
				return nil, fmt.Errorf("snapshot prefix %q is ambiguous", ref)
			}
			match = n
		}
	}
	if match == "" {
		return nil, fmt.Errorf("snapshot %q not found", ref)
	}
	return r.loadSnapshotFile(ctx, match)
}

func (r *Repository) loadSnapshotFile(ctx context.Context, name string) (*Snapshot, error) {
	id, b, ok := r.cachedSnapshot(name)
	if !ok {
		sealed, err := backend.LoadMax(ctx, r.be, name, maxSnapshotSize)
		if err != nil {
			return nil, err
		}
		id = Hash(sealed)
		if base := name[strings.LastIndex(name, "/")+1:]; base != id.String() {
			return nil, fmt.Errorf("snapshot %s: content hash mismatch", base)
		}
		if b, err = r.open(sealed); err != nil {
			return nil, fmt.Errorf("snapshot %s: %w", id.Short(), err)
		}
		r.cacheSnapshot(name, id, b)
	}
	var sn Snapshot
	if err := json.Unmarshal(b, &sn); err != nil {
		return nil, fmt.Errorf("parse %s: %w", name, err)
	}
	// Every writer sets both. A file without them is no snapshot, e.g. an
	// index file (sealed with the same key, named by its hash as well)
	// moved into snapshots/ by someone with write access to the storage
	// (0.71 S5).
	if sn.Tree.IsNull() || sn.Time.IsZero() {
		return nil, fmt.Errorf("snapshot %s: not a snapshot (no file tree or time)", id.Short())
	}
	sn.ID = id
	return &sn, nil
}

// ListReadableSnapshots is ListSnapshots without the snapshot files that
// cannot be read (garbage planted in snapshots/, a damaged file), for
// backups that only look for an earlier backup to read less: one bad file
// must not stop them (0.71 S2, like A11 for file backups). It still fails
// when the folder cannot be listed or ctx ends. Prune, check and repair use
// ListSnapshots and stay strict.
func (r *Repository) ListReadableSnapshots(ctx context.Context) (sns []*Snapshot, skipped []string, err error) {
	names, err := r.be.List(ctx, "snapshots")
	if err != nil {
		return nil, nil, err
	}
	for _, n := range names {
		sn, err := r.loadSnapshotFile(ctx, n)
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			skipped = append(skipped, fmt.Sprintf("%s: %v", n, err))
			continue
		}
		sns = append(sns, sn)
	}
	sort.Slice(sns, func(i, j int) bool { return sns[i].Time.Before(sns[j].Time) })
	return sns, skipped, nil
}

// snapshotCacheLimit bounds the decrypted snapshot files kept per repository.
const snapshotCacheLimit = 32 << 20

type cachedSnapshotFile struct {
	id   ID
	data []byte
}

// A snapshot file is named by the hash of its content, so a name never
// holds anything else: a job that lists the snapshots several times (the
// backup's parent search, retention, a copy) reads each file from the
// storage once. Callers get a new Snapshot each time, parsed from the kept
// plain text, so nobody shares or changes another's.
func (r *Repository) cachedSnapshot(name string) (ID, []byte, bool) {
	r.snapMu.Lock()
	defer r.snapMu.Unlock()
	c, ok := r.snapCache[name]
	return c.id, c.data, ok
}

func (r *Repository) cacheSnapshot(name string, id ID, data []byte) {
	r.snapMu.Lock()
	defer r.snapMu.Unlock()
	if r.snapCache == nil {
		r.snapCache = map[string]cachedSnapshotFile{}
	}
	if _, ok := r.snapCache[name]; ok || r.snapBytes+len(data) > snapshotCacheLimit {
		return
	}
	r.snapCache[name] = cachedSnapshotFile{id: id, data: data}
	r.snapBytes += len(data)
}

// keepCachedSnapshots drops the kept files that are no longer in the
// storage listing names (forgotten or pruned, here or by another agent or
// the console): only listed names are ever loaded, so a gone snapshot is
// never served anyway, but its memory goes back to the snapshots still
// there.
func (r *Repository) keepCachedSnapshots(names []string) {
	r.snapMu.Lock()
	defer r.snapMu.Unlock()
	if len(r.snapCache) == 0 {
		return
	}
	listed := make(map[string]struct{}, len(names))
	for _, n := range names {
		listed[n] = struct{}{}
	}
	for n, c := range r.snapCache {
		if _, ok := listed[n]; !ok {
			r.snapBytes -= len(c.data)
			delete(r.snapCache, n)
		}
	}
}

// snapshotLoaders is how many snapshot files ListSnapshots reads at once:
// each is one request, and on a storage with some latency (B2, SFTP, SMB
// over a VPN) the requests one after another are what a long snapshot list
// waits for.
const snapshotLoaders = 8

// ListSnapshots returns all snapshots sorted by time (oldest first).
func (r *Repository) ListSnapshots(ctx context.Context) ([]*Snapshot, error) {
	names, err := r.be.List(ctx, "snapshots")
	if err != nil {
		return nil, err
	}
	r.keepCachedSnapshots(names)
	out := make([]*Snapshot, len(names))
	errs := make([]error, len(names))
	var wg sync.WaitGroup
	next := make(chan int)
	lctx, cancel := context.WithCancel(ctx)
	defer cancel()
	for range min(snapshotLoaders, len(names)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				if out[i], errs[i] = r.loadSnapshotFile(lctx, names[i]); errs[i] != nil {
					cancel() // the first error ends the listing, as it did before
				}
			}
		}()
	}
	for i := range names {
		next <- i
	}
	close(next)
	wg.Wait()
	// The error of the first name that failed, as when they were read in order.
	for _, err := range errs {
		if err != nil && !errors.Is(err, context.Canceled) {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	return out, nil
}

// SaveTree stores a directory tree blob.
func (r *Repository) SaveTree(ctx context.Context, t *Tree) (ID, error) {
	b, err := json.Marshal(t)
	if err != nil {
		return ID{}, err
	}
	id, _, err := r.SaveBlob(ctx, TreeBlob, b)
	return id, err
}

// LoadTree loads a directory tree blob.
func (r *Repository) LoadTree(ctx context.Context, id ID) (*Tree, error) {
	b, err := r.loadTreeBlob(ctx, id)
	if err != nil {
		return nil, err
	}
	var t Tree
	if err := json.Unmarshal(b, &t); err != nil {
		return nil, fmt.Errorf("tree %s: %w", id.Short(), err)
	}
	return &t, nil
}

// Close releases resources. It does not flush.
func (r *Repository) Close() error {
	// Uploads still in flight (a run that failed before Flush) are cancelled
	// and must end before the backend closes.
	r.upCancel()
	r.waitUploads()
	_ = r.enc.Close()
	r.dec.Close()
	return r.be.Close()
}

// saveIndexFile writes an index file for packs and returns its name.
func (r *Repository) saveIndexFile(ctx context.Context, packs []indexPack) (string, error) {
	b, err := encodeIndexFile(packs)
	if err != nil {
		return "", err
	}
	sealed := r.seal(b)
	name := "index/" + Hash(sealed).String()
	if err := r.be.Save(ctx, name, sealed); err != nil {
		return "", fmt.Errorf("save index: %w", err)
	}
	r.noteWrote(name)
	return name, nil
}

// noteWrote records an object a running prune stored (see
// Repository.wrote); outside a prune it does nothing.
func (r *Repository) noteWrote(name string) {
	r.indexMu.Lock()
	defer r.indexMu.Unlock()
	if r.wrote != nil {
		r.wrote[name] = struct{}{}
	}
}

// recordWrites starts (on) or ends the list of what a prune stores.
func (r *Repository) recordWrites(on bool) {
	r.indexMu.Lock()
	defer r.indexMu.Unlock()
	if on {
		r.wrote = map[string]struct{}{}
	} else {
		r.wrote = nil
	}
}

// wroteObject reports whether the running prune stored the object.
func (r *Repository) wroteObject(name string) bool {
	r.indexMu.Lock()
	defer r.indexMu.Unlock()
	_, ok := r.wrote[name]
	return ok
}

// BlobLength returns the plaintext length of an indexed data blob.
func (r *Repository) BlobLength(id ID) (int, bool) {
	l, ok := r.idx.Lookup(BlobHandle{Type: DataBlob, ID: id})
	if !ok {
		return 0, false
	}
	if l.Raw > 0 {
		return int(l.Raw), true
	}
	n := int(l.Length)
	if r.aead != nil {
		n -= r.aead.NonceSize() + r.aead.Overhead()
	}
	return n, true
}

// Compression levels of new data (Job options): "" is the default.
const (
	CompressionDefault = ""
	CompressionOff     = "off"
	CompressionFast    = "fast"
	CompressionMax     = "max"
)

// SetCompression chooses how new blobs are compressed. Reading never
// depends on it: every blob records whether it is compressed.
func (r *Repository) SetCompression(level string) error {
	var lvl zstd.EncoderLevel
	switch level {
	case CompressionDefault:
		lvl = zstd.SpeedDefault
	case CompressionFast:
		lvl = zstd.SpeedFastest
	case CompressionMax:
		lvl = zstd.SpeedBestCompression
	case CompressionOff:
		r.mu.Lock()
		r.noCompress = true
		r.mu.Unlock()
		return nil
	default:
		return fmt.Errorf("unknown compression level %q", level)
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(lvl), zstd.WithEncoderConcurrency(1))
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.enc, r.encLevel, r.noCompress = enc, lvl, false
	r.mu.Unlock()
	return nil
}

func (r *Repository) noteIndexFile(name string) {
	r.indexMu.Lock()
	defer r.indexMu.Unlock()
	if r.indexFiles == nil {
		r.indexFiles = map[string]bool{}
	}
	r.indexFiles[name] = true
}

// refreshIndex brings the in-memory index up to date with the repository,
// after a lock is taken. The index is loaded when the repository is opened,
// which may be long before the lock (a run waits up to 30 minutes for
// another one's prune): without this, a backup could take blobs for stored
// that the prune deleted meanwhile, and a prune could delete packs another
// run wrote since. New index files are loaded; if one known is gone, a
// prune rewrote the index and all of it is loaded again.
func (r *Repository) refreshIndex(ctx context.Context) error {
	names, err := r.be.List(ctx, "index")
	if err != nil {
		return fmt.Errorf("list index: %w", err)
	}
	on := make(map[string]bool, len(names))
	for _, n := range names {
		on[n] = true
	}
	r.indexMu.Lock()
	gone := false
	var add []string
	for n := range r.indexFiles {
		if !on[n] {
			gone = true
			break
		}
	}
	if !gone {
		for _, n := range names {
			if !r.indexFiles[n] {
				add = append(add, n)
			}
		}
	}
	r.indexMu.Unlock()
	if gone {
		r.mu.Lock()
		r.idx = newIndex()
		r.mu.Unlock()
		r.indexMu.Lock()
		r.indexFiles = map[string]bool{}
		r.indexMu.Unlock()
		return r.loadIndex(ctx, nil)
	}
	var damaged []string
	for _, n := range add {
		if err := r.loadIndexFile(ctx, n); err != nil {
			if errors.Is(err, errIndexDamaged) {
				damaged = append(damaged, n)
				continue
			}
			return err
		}
	}
	// A damaged file is tried again here (it is not in indexFiles). One that
	// reads fine since leaves the list, and the packs recovered for it then
	// come from the index again. One that is gone does not: the packs only
	// it listed would fall out of the index, and prune would delete them;
	// they are recovered until RebuildIndex has written the new index.
	for _, n := range r.DamagedIndexFiles() {
		if on[n] && !slices.Contains(damaged, n) {
			r.mu.Lock()
			r.idx = newIndex()
			r.mu.Unlock()
			r.indexMu.Lock()
			r.indexFiles = map[string]bool{}
			r.indexMu.Unlock()
			return r.loadIndex(ctx, nil)
		}
	}
	all := r.stillDamaged(damaged, names)
	r.setDamagedIndex(all)
	if len(all) > 0 {
		return r.recoverIndex(ctx)
	}
	return nil
}

// Size limits of the repository's own small files when they are read
// (B7, 0.62): a planted huge file must not exhaust memory. BackupZit writes
// far less: a config of a few hundred bytes, locks of about 100 bytes,
// snapshots of up to a few megabytes (VM jobs with many guests and their
// configurations), index files of at most maxIndexFileBlobs entries (about
// 55 MiB, see splitIndexPacks).
const (
	maxConfigSize   = 64 << 10
	maxLockSize     = 64 << 10
	maxSnapshotSize = 128 << 20
)

// maxIndexSize is the read limit of one index file. Up to 0.62.2 prune,
// repair and the index recovery wrote 256 packs per file with no bound on
// the entries (about 111 bytes each): with many small blobs such a file
// passes 128 MiB, the limit 0.62.0 brought in, and the repository could no
// longer be opened (U1, 0.63). 1 GiB still opens files written by those
// versions down to an average stored blob of about 450 bytes, and needs no
// more memory than versions before 0.62 did. A variable so that tests can
// lower it.
var maxIndexSize int64 = 1 << 30

// Every writer splits index files at maxIndexFilePacks packs or
// maxIndexFileBlobs blob entries, whichever comes first: about 55 MiB at
// most, far below maxIndexSize. Agents of every version read any number of
// index files. maxIndexFileBlobs is a variable so that tests can lower it.
const maxIndexFilePacks = indexFlushPacks * 8

var maxIndexFileBlobs = 500_000

// splitIndexPacks cuts packs into the groups of one index file each. A pack
// is never split: a single pack with more entries than maxIndexFileBlobs
// gets a file of its own (its header is bounded by maxPackHeader).
func splitIndexPacks(packs []indexPack) [][]indexPack {
	var out [][]indexPack
	start, blobs := 0, 0
	for i, p := range packs {
		if i > start && (i-start >= maxIndexFilePacks || blobs+len(p.Blobs) > maxIndexFileBlobs) {
			out = append(out, packs[start:i])
			start, blobs = i, 0
		}
		blobs += len(p.Blobs)
	}
	if start < len(packs) {
		out = append(out, packs[start:])
	}
	return out
}

// saveIndexFiles writes packs as index files of bounded size
// (splitIndexPacks) and returns the names written, also those written
// before an error.
func (r *Repository) saveIndexFiles(ctx context.Context, packs []indexPack) ([]string, error) {
	var names []string
	for _, part := range splitIndexPacks(packs) {
		name, err := r.saveIndexFile(ctx, part)
		if err != nil {
			return names, err
		}
		names = append(names, name)
	}
	return names, nil
}

// ErrBlobTooLarge: a blob larger than the repository can read back
// (maxBlobRaw). Saving it would make a backup that cannot be restored, so
// the backup fails instead (security review E2: one folder with about 16 TiB of
// files gives a tree blob over 1 GiB).
var ErrBlobTooLarge = errors.New("too large to store: the repository could not read it back")

// maxStoredBlob bounds the stored (compressed, sealed) length of one blob
// in the index: a blob is stored uncompressed when compression does not
// make it smaller, so it is at most maxBlobRaw plus the encryption's nonce
// and tag (4 KiB is ample room for those).
const maxStoredBlob = maxBlobRaw + 4<<10

// maxBlobSave is maxBlobRaw (a variable so tests need not allocate 1 GiB).
var maxBlobSave = maxBlobRaw

func blobSizeOK(t BlobType, n int) error {
	if n > maxBlobSave {
		what := "data block"
		if t == TreeBlob {
			what = "folder listing (too many files in one folder)"
		}
		return fmt.Errorf("%s of %d MiB: %w", what, n>>20, ErrBlobTooLarge)
	}
	return nil
}
