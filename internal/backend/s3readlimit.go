package backend

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"github.com/minio/minio-go/v7"
)

// A provider that limits the requests of an account answers reads with
// "too many requests" (Backblaze B2: 503 or 429; S3: SlowDown). Retrying
// each read after a pause alone kept the walk of a large backup running
// into the limit for hours (#155). The S3 backend therefore lets fewer
// reads run at once when the storage asks for it, for all users of the
// backend together, and raises the number again slowly after reads that
// went through. Uploads keep their own setting (uploads at once).

// s3ReadsMax is how many reads run at once while the storage does not
// complain: more than any reader asks for, so it limits nothing then.
const s3ReadsMax = 64

// s3ReadsRaiseAfter is how many reads in a row must go through before one
// more is allowed at once again (a variable for tests).
var s3ReadsRaiseAfter = 32

// readLimit bounds the reads of a backend that run at once. The zero
// limit of a nil readLimit means no bound.
type readLimit struct {
	loc   string // the storage, for the log
	mu    sync.Mutex
	limit int
	inUse int
	// gen counts the lowerings: a read that started before the last one
	// and comes back refused does not lower the limit again (all reads
	// running at the moment the storage refuses tend to be refused).
	gen   uint64
	okRun int // reads that went through since the last change
	wake  chan struct{}
}

func newReadLimit(loc string) *readLimit {
	return &readLimit{loc: loc, limit: s3ReadsMax, wake: make(chan struct{})}
}

// acquire waits for a free read slot and returns its generation for
// release.
func (l *readLimit) acquire(ctx context.Context) (uint64, error) {
	if l == nil {
		return 0, nil
	}
	for {
		l.mu.Lock()
		if l.inUse < l.limit {
			l.inUse++
			gen := l.gen
			l.mu.Unlock()
			return gen, nil
		}
		wake := l.wake
		l.mu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
}

// release frees a read slot; err is the read's outcome.
func (l *readLimit) release(gen uint64, err error) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.inUse--
	switch {
	case throttledS3(err):
		if gen != l.gen {
			break
		}
		l.gen++
		l.okRun = 0
		// Half of what was running when the storage refused.
		if n := max(1, min(l.limit, l.inUse+1)/2); n < l.limit {
			slog.Warn("the storage asks for fewer requests: fewer reads at once", "location", l.loc, "reads", n, "was", l.limit)
			l.limit = n
		}
	case err == nil && gen == l.gen && l.limit < s3ReadsMax:
		l.okRun++
		if l.okRun >= s3ReadsRaiseAfter {
			l.okRun = 0
			old := l.limit
			l.limit = min(s3ReadsMax, l.limit+max(1, l.limit/4))
			if l.limit == s3ReadsMax {
				slog.Info("the storage takes reads again: reads at once back to normal", "location", l.loc, "reads", l.limit, "was", old)
			} else {
				slog.Info("the storage takes reads again: more reads at once", "location", l.loc, "reads", l.limit, "was", old)
			}
		}
	}
	close(l.wake)
	l.wake = make(chan struct{})
}

// current is the number of reads allowed at once (for tests).
func (l *readLimit) current() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.limit
}

// limited runs one read attempt within the limit.
func (l *readLimit) limited(ctx context.Context, f func() error) error {
	gen, err := l.acquire(ctx)
	if err != nil {
		return err
	}
	err = f()
	l.release(gen, err)
	return err
}

// throttledS3 reports whether the storage refused a request because the
// account sends too many: SlowDown, 429 or 503, or the message says so.
func throttledS3(err error) bool {
	if err == nil {
		return false
	}
	var resp minio.ErrorResponse
	if errors.As(err, &resp) {
		switch {
		case resp.Code == "SlowDown", resp.Code == "TooManyRequests", resp.Code == "ServiceUnavailable",
			resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode == http.StatusServiceUnavailable:
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "too many requests") || strings.Contains(msg, "reduce your request rate") || strings.Contains(msg, "slow down")
}
