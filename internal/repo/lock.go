package repo

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
)

// Repository locks prevent prune from deleting data that a concurrent
// backup or restore relies on. Backups and restores take shared locks;
// prune takes an exclusive lock. A lock that has not been refreshed for
// staleLockAge is ignored (its holder crashed).
const (
	lockRefreshInterval = 5 * time.Minute
	staleLockAge        = 30 * time.Minute
	// lockLostAge: a lock whose refreshes have failed for this long is
	// treated as lost (Lock.Err) before others may ignore it as stale, so
	// a holder stops before a concurrent prune can start.
	lockLostAge = 20 * time.Minute
	// lockRetries and lockRetryWait: a failed refresh is tried again a few
	// times within the refresh interval.
	lockRetries = 3
)

// lockRetryWait is the pause between refresh attempts (a variable for tests).
var lockRetryWait = 20 * time.Second

// lockLog reports failed lock refreshes; SetLockLog connects it to the
// agent's or the console's log.
var (
	lockLogMu sync.Mutex
	lockLog   = func(string, ...any) {}
)

// SetLockLog sets where failed repository lock refreshes are logged.
func SetLockLog(f func(msg string, kv ...any)) {
	lockLogMu.Lock()
	lockLog = f
	lockLogMu.Unlock()
}

func logLock(msg string, kv ...any) {
	lockLogMu.Lock()
	f := lockLog
	lockLogMu.Unlock()
	f(msg, kv...)
}

// ErrLockLost: the repository lock could not be refreshed for too long;
// another client may already ignore it.
var ErrLockLost = errors.New("the repository lock could not be refreshed")

type lockFile struct {
	Time      time.Time `json:"time"`
	Exclusive bool      `json:"exclusive"`
	Hostname  string    `json:"hostname"`
	PID       int       `json:"pid"`
}

// Lock is a held repository lock.
type Lock struct {
	r    *Repository
	name string
	info lockFile
	stop chan struct{}
	done sync.WaitGroup
	once sync.Once

	// lastOK is when the lock file was last written (wall clock: a
	// machine that slept must count the sleep, as other hosts judging the
	// lock do); lastErr the error of the last failed refresh. lost stays
	// set once the lock was lost: a later successful write does not make
	// relying on data a concurrent prune may have removed safe again.
	mu      sync.Mutex
	lastOK  time.Time
	lastErr error
	lost    error
	now     func() time.Time

	// passed are the stale locks this one removed when it was taken
	// (removeStale); set before the lock is used, never changed.
	passed []string
}

// Err tells whether the lock still holds: an error once its refreshes have
// failed for lockLostAge (the storage was unreachable), so a backup does
// not save a snapshot and a prune deletes nothing that a concurrent run
// may rely on.
func (l *Lock) Err() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.checkLost()
}

// checkLost (l.mu held) marks the lock lost for good once lockLostAge
// passed without a write, by the wall clock.
func (l *Lock) checkLost() error {
	if l.lost != nil {
		return l.lost
	}
	now := time.Now
	if l.now != nil {
		now = l.now
	}
	if since := now().Round(0).Sub(l.lastOK); since > lockLostAge {
		l.lost = fmt.Errorf("%w for %s (%v); stopped so that data a concurrent prune may have removed is not relied on", ErrLockLost, since.Round(time.Minute), l.lastErr)
		return l.lost
	}
	return nil
}

// ErrLocked is returned when the repository is locked by someone else.
var ErrLocked = errors.New("repository is locked")

// ErrLockNotWritten: no conflicting lock was found, but this client could
// not write its own (read-only storage or credentials). Read-only work
// such as a restore may go on without one; writes must not.
var ErrLockNotWritten = errors.New("the repository lock could not be written")

// Lock acquires a shared or exclusive lock, waiting up to wait for
// conflicting locks to go away.
func (r *Repository) Lock(ctx context.Context, exclusive bool, wait time.Duration) (*Lock, error) {
	host, _ := os.Hostname()
	deadline := time.Now().Add(wait)
	for {
		l, err := r.tryLock(ctx, exclusive, host)
		if err == nil {
			if err := r.refreshIndex(ctx); err != nil {
				_ = l.Unlock()
				return nil, err
			}
			return l, nil
		}
		if !errors.Is(err, ErrLocked) || wait <= 0 || time.Now().After(deadline) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(10 * time.Second):
		}
	}
}

// conflicting returns a description of a live lock that conflicts with
// the requested kind, ignoring ignore.
func (r *Repository) conflicting(ctx context.Context, exclusive bool, ignore string) (string, error) {
	c, _, err := r.conflicts(ctx, exclusive, ignore)
	return c, err
}

// conflicts is conflicting, and the names of the locks that would conflict but
// are stale.
func (r *Repository) conflicts(ctx context.Context, exclusive bool, ignore string) (conflict string, stale []string, err error) {
	names, err := r.be.List(ctx, "locks")
	if err != nil {
		return "", nil, err
	}
	for _, n := range names {
		if n == ignore {
			continue
		}
		b, err := backend.LoadMax(ctx, r.be, n, maxLockSize)
		if err != nil {
			if errors.Is(err, backend.ErrNotFound) {
				continue // removed meanwhile
			}
			return "", nil, fmt.Errorf("read repository lock %s: %w", n, err)
		}
		var lf lockFile
		if json.Unmarshal(b, &lf) != nil {
			continue
		}
		// A lock dated more than staleLockAge back is stale, one dated that
		// far ahead must not block the repository until that date (B7). But
		// the date is the holder's clock, and ours may be the wrong one:
		// either way a lock the storage saw written lately is alive (S6).
		// Its holder refreshes it every few minutes; a planted one counts
		// for staleLockAge at most.
		if age := time.Since(lf.Time); (age > staleLockAge || age < -staleLockAge) && !r.lockSeenRecently(ctx, n, ignore) {
			if exclusive || lf.Exclusive {
				stale = append(stale, n)
			}
			continue
		}
		if exclusive || lf.Exclusive {
			kind := "shared"
			if lf.Exclusive {
				kind = "exclusive"
			}
			return fmt.Sprintf("%s lock held by %s (pid %d) since %s", kind, lf.Hostname, lf.PID, lf.Time.Local().Format(time.DateTime)), nil, nil
		}
	}
	return "", stale, nil
}

// lockSeenRecently asks the storage whether the lock file was written within
// staleLockAge by the storage's own clock. The time inside the lock is the
// holder's clock; one that runs 30 minutes behind made a live lock look dead
// and let a prune run over a backup. Only storage that can tell (see
// backend.ModTimer) is asked, and only for a lock that looks stale. A file
// dated further ahead than staleLockAge does not count (like B7).
//
// own is our own lock when it is written already: its time on the storage is
// the storage's "now", so that our clock does not matter either (S6: with
// ours 40 minutes behind, every live lock looked planted).
func (r *Repository) lockSeenRecently(ctx context.Context, name, own string) bool {
	mt, ok := backend.ModTime(ctx, r.be, name)
	if !ok {
		return false
	}
	now := time.Now()
	if own != "" {
		if t, ok := backend.ModTime(ctx, r.be, own); ok {
			now = t
		}
	}
	return now.Sub(mt).Abs() <= staleLockAge
}

func (r *Repository) tryLock(ctx context.Context, exclusive bool, host string) (*Lock, error) {
	if c, err := r.conflicting(ctx, exclusive, ""); err != nil {
		return nil, err
	} else if c != "" {
		return nil, fmt.Errorf("%w: %s", ErrLocked, c)
	}
	l := &Lock{r: r, info: lockFile{Time: time.Now().UTC(), Exclusive: exclusive, Hostname: host, PID: os.Getpid()}, stop: make(chan struct{})}
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, err
	}
	l.name = fmt.Sprintf("locks/%x", rnd)
	if err := l.write(ctx); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrLockNotWritten, err)
	}
	l.lastOK = time.Now().Round(0)
	// Two clients may have checked at the same time; re-check now that our
	// lock is visible and back off if there is a conflict.
	c, stale, err := r.conflicts(ctx, exclusive, l.name)
	if err == nil && c == "" && len(stale) > 0 {
		c, err = r.removeStale(ctx, l, stale)
	}
	if err != nil || c != "" {
		_ = r.be.Remove(ctx, l.name)
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %s", ErrLocked, c)
	}
	l.done.Add(1)
	go l.refresh() // #nosec G118 -- background work that outlives the request on purpose
	r.addLock(l)
	return l, nil
}

// removeStale removes the stale locks that l would conflict with, before
// anything is read, written or deleted under it. Their holder may only have
// stood still (a paused VM, a suspended host) with a clock that did not notice:
// when it goes on, the missing file tells it (lockMissing). Left there, a backup
// that stood still saved a snapshot without its data, which a prune had deleted
// meanwhile, and a prune that stood still deleted data a backup had relied on
// meanwhile (0.88 S1). A holder that woke up just now may have written its lock
// again, so the conflicts are looked at once more; later Lock.missing looks for
// the files again, also where the storage cannot tell when one was written.
//
// A storage that refuses the deletion stops an exclusive lock: a prune or repair
// could do nothing there. A shared one goes on, as before: a prune that was cut
// off must not end all backups there.
func (r *Repository) removeStale(ctx context.Context, l *Lock, stale []string) (string, error) {
	for _, n := range stale {
		if err := r.be.Remove(ctx, n); err != nil && !errors.Is(err, backend.ErrNotFound) {
			if l.info.Exclusive || ctx.Err() != nil {
				return "", fmt.Errorf("remove the stale repository lock %s (if the storage does not allow it, delete that file there): %w", n, err)
			}
			logLock("stale repository lock could not be removed", "lock", n, "location", r.be.Location(), "err", err)
			continue
		}
		l.passed = append(l.passed, n)
		logLock("stale repository lock removed", "lock", n, "location", r.be.Location())
	}
	return r.conflicting(ctx, l.info.Exclusive, l.name)
}

// lostMeanwhile tells, after files were written that rely on the lock, whether
// it was lost while they were written (a computer that slept in the middle of
// an upload that then went through). A storage that cannot be asked says
// nothing about the lock. The files are removed again: they may name data that
// a prune deleted.
func (r *Repository) lostMeanwhile(ctx context.Context, written ...string) error {
	err := r.lockHeld(ctx)
	if !errors.Is(err, ErrLockLost) {
		return nil
	}
	return r.takeBack(ctx, err, written)
}

// takeBack removes files written under a lock that was lost (err).
func (r *Repository) takeBack(ctx context.Context, err error, written []string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
	defer cancel()
	for _, n := range written {
		if rerr := r.be.Remove(ctx, n); rerr != nil && !errors.Is(rerr, backend.ErrNotFound) {
			err = fmt.Errorf("%w; %s could not be removed again: %v", err, n, rerr)
		}
	}
	return err
}

// newIndexHeld is lockHeld after index files were written for packs:
// when the lock was lost meanwhile they must not stay, as they may name packs
// another client deleted. Files of old have the same content and are not new.
// Without encryption the other client may have written the very same file, and
// it may be the only index by now: it stays when it does no harm (packsStay).
func (r *Repository) newIndexHeld(ctx context.Context, packs []indexPack, written, old []string) error {
	err := r.lockHeld(ctx)
	if !errors.Is(err, ErrLockLost) {
		return err
	}
	if r.aead == nil && r.packsStay(ctx, packs) {
		return err
	}
	return r.takeBack(ctx, err, slices.DeleteFunc(slices.Clone(written), func(n string) bool { return slices.Contains(old, n) }))
}

// packsStay tells whether all packs are on the storage and no prune is running
// that may delete them: it has read the index files before ours was written and
// would leave that one behind. A prune that starts later finds it.
func (r *Repository) packsStay(ctx context.Context, packs []indexPack) bool {
	own, _ := r.heldLockName()
	// One bad answer of the storage is no answer: asked a few times.
	for try := range 3 {
		if try > 0 {
			time.Sleep(lockLook)
		}
		c, err := r.conflicting(ctx, false, own)
		if err != nil {
			continue
		}
		if c != "" {
			return false
		}
		gone := slices.ContainsFunc(packs, func(p indexPack) bool {
			var stored bool
			if err == nil {
				stored, err = r.PackStored(ctx, p.ID)
			}
			return err == nil && !stored
		})
		if gone || err == nil {
			return !gone
		}
	}
	return false
}

// passedBack names a stale lock this one removed that is there again ("": none).
// One listing for all of them, with a time limit of its own: the caller may have
// to write the lock within the same minute.
func (l *Lock) passedBack(ctx context.Context) string {
	if len(l.passed) == 0 {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, passedLook)
	defer cancel()
	names, err := l.r.be.List(ctx, "locks")
	if err != nil {
		return ""
	}
	for _, n := range names {
		if slices.Contains(l.passed, n) {
			return n
		}
	}
	return ""
}

// passedLook bounds passedBack (a variable for tests).
var passedLook = 20 * time.Second

// addLock and dropLock track the locks this repository holds (lockErr).
func (r *Repository) addLock(l *Lock) {
	r.locksMu.Lock()
	defer r.locksMu.Unlock()
	if r.locks == nil {
		r.locks = map[*Lock]bool{}
	}
	r.locks[l] = true
}

func (r *Repository) dropLock(l *Lock) {
	r.locksMu.Lock()
	defer r.locksMu.Unlock()
	delete(r.locks, l)
}

// lockErr is the first error of the locks this repository holds (Err).
func (r *Repository) lockErr() error {
	r.locksMu.Lock()
	defer r.locksMu.Unlock()
	for l := range r.locks {
		if err := l.Err(); err != nil {
			return err
		}
	}
	return nil
}

// lockMissing asks the storage whether the locks this repository holds are
// still there. An SFTP server that cannot replace a file (no posix-rename) has
// the lock deleted for a moment at each refresh; when the connection breaks
// just then, another host may have locked the repository and pruned it.
func (r *Repository) lockMissing(ctx context.Context) error {
	r.locksMu.Lock()
	var held []*Lock
	for l := range r.locks {
		held = append(held, l)
	}
	r.locksMu.Unlock()
	for _, l := range held {
		if err := l.missing(ctx); err != nil {
			return err
		}
	}
	return nil
}

// lockHeld is lockErr and lockMissing: before the first deletion of a prune
// or repair, whose reading and writing may have taken hours.
func (r *Repository) lockHeld(ctx context.Context) error {
	if err := r.lockErr(); err != nil {
		return err
	}
	return r.lockMissing(ctx)
}

// errNoRepository: the storage does not show the repository (a share or disk
// that went away); that says nothing about the lock.
var errNoRepository = errors.New("the repository cannot be reached")

// missing marks the lock lost for good (ErrLockLost) when its file is no
// longer on the storage, or when a stale lock it removed is there again: its
// holder goes on, and both would rely on having the repository.
// Other errors of the storage are not looked at.
func (l *Lock) missing(ctx context.Context) error {
	if n := l.passedBack(ctx); n != "" {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.lost == nil {
			l.lost = fmt.Errorf("%w: another client whose lock had run out is active again (%s)", ErrLockLost, n)
		}
		return l.lost
	}
	// Twice: the refresh may be replacing the file right now.
	var err error
	for try := range 2 {
		if try > 0 {
			time.Sleep(lockLook)
		}
		if _, err = l.r.be.Size(ctx, l.name); !errors.Is(err, backend.ErrNotFound) {
			return nil
		}
	}
	if _, err := l.r.be.Size(ctx, "config"); err != nil {
		return fmt.Errorf("%w: %w", errNoRepository, err)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.lost == nil {
		l.lost = fmt.Errorf("%w: its lock file is no longer on the storage", ErrLockLost)
	}
	return l.lost
}

// lockLook is the pause before a missing lock file is looked for again.
var lockLook = 2 * time.Second

func (l *Lock) write(ctx context.Context) error {
	b, _ := json.Marshal(l.info)
	return l.r.be.Save(ctx, l.name, b)
}

func (l *Lock) refresh() {
	defer l.done.Done()
	t := time.NewTicker(lockRefreshInterval)
	defer t.Stop()
	for {
		select {
		case <-l.stop:
			return
		case <-t.C:
			l.refreshOnce()
		}
	}
}

// refreshOnce writes the lock file again, with a few retries; a failure is
// logged and kept for Err.
func (l *Lock) refreshOnce() {
	// After too long without a write (storage gone, the machine asleep)
	// another host may have taken the lock as stale and pruned: writing it
	// again would only hide that. Err reports the loss from now on.
	l.mu.Lock()
	lost := l.checkLost()
	l.mu.Unlock()
	if lost != nil {
		logLock("repository lock lost", "lock", l.name, "location", l.r.be.Location(), "err", lost)
		return
	}
	var err error
	for try := 0; try < lockRetries; try++ {
		if try > 0 {
			select {
			case <-l.stop:
				return
			case <-time.After(lockRetryWait):
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		// Gone from the storage: another host may hold the repository by now,
		// and writing the file again would only hide it.
		if err = l.missing(ctx); errors.Is(err, ErrLockLost) {
			cancel()
			logLock("repository lock lost", "lock", l.name, "location", l.r.be.Location(), "err", err)
			return
		}
		if err == nil {
			l.info.Time = time.Now().UTC()
			err = l.write(ctx)
		}
		cancel()
		if err == nil {
			l.mu.Lock()
			if l.lost == nil {
				l.lastOK, l.lastErr = time.Now().Round(0), nil
			}
			l.mu.Unlock()
			return
		}
	}
	l.mu.Lock()
	l.lastErr = err
	since := time.Now().Round(0).Sub(l.lastOK).Round(time.Second)
	l.mu.Unlock()
	logLock("repository lock refresh failed", "lock", l.name, "location", l.r.be.Location(), "last_written", since.String()+" ago", "err", err)
}

// Unlock releases the lock. It is safe to call more than once.
func (l *Lock) Unlock() error {
	if l == nil {
		return nil
	}
	first := false
	l.once.Do(func() { first = true })
	if !first {
		return nil
	}
	// Packs still uploading (a run that failed before Flush) must land
	// while the lock is held: a prune right after it would take them for
	// leftovers and delete them, while an index written later names them.
	// The lock is kept fresh meanwhile.
	l.r.waitUploads()
	close(l.stop)
	l.done.Wait()
	l.r.dropLock(l)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	err := l.r.be.Remove(ctx, l.name)
	if errors.Is(err, backend.ErrNotFound) {
		return nil
	}
	return err
}
