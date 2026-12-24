package repo

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
)

// Several computers can create the same repository at the same time (the
// first runs of a job on new storage). Each has a master key of its own;
// data written with one that later opens do not use cannot be read again.
// No storage call that all kinds of storage have creates a file only when it
// is not there, so they agree with what every storage can do (write, read,
// list):
//
//   - The key file is the claim. Whoever wrote one waits a moment (settle,
//     longer than a small write takes) and then lists the claims: of those
//     that overlap each sees all, and the smallest name wins.
//   - Only the winner writes the configuration, which names its key file.
//     A claim that comes later finds the configuration and loses.
//   - The losers remove their own key file, never another one, before they
//     have written any data, and open the winner's repository.
//   - A winner that never writes a configuration (it was stopped) is
//     followed by the next claim after a while. Its key file stays: it may
//     only be slow, and finds the configuration when it goes on.

// Settle makes Init agree with other computers that may create the same
// repository now; d is the time their small writes may take. Without it
// Init expects to be alone.
func Settle(d time.Duration) Option { return func(o *options) { o.settle = d } }

// claimTurns is how many settle times a claim waits for the configuration
// of each one before it.
const claimTurns = 10

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// configThere tells whether the location has a configuration.
func configThere(ctx context.Context, be backend.Backend) (bool, error) {
	_, err := be.Size(ctx, "config")
	if errors.Is(err, backend.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// winClaim tells whether the creator with the key file claim is the one to
// write the configuration; listed is when it last looked.
func winClaim(ctx context.Context, be backend.Backend, claim string, settle time.Duration) (won bool, listed time.Time, err error) {
	if there, err := configThere(ctx, be); err != nil || there {
		return false, listed, err
	}
	if err := sleep(ctx, settle); err != nil {
		return false, listed, err
	}
	names, err := be.List(ctx, "keys")
	if err != nil {
		return false, listed, fmt.Errorf("list key files: %w", err)
	}
	before := 0
	for _, n := range names {
		if n < claim {
			before++
		}
	}
	for i := 0; ; i++ {
		listed = time.Now()
		if there, err := configThere(ctx, be); err != nil || there {
			return false, listed, err
		}
		if i >= before*claimTurns {
			return true, listed, nil
		}
		if err := sleep(ctx, settle); err != nil {
			return false, listed, err
		}
	}
}

// settled tells, after this creator wrote the configuration, whether it is
// the one on the storage; took is how long writing took since it last
// looked: a slow write may have met another one.
func settled(ctx context.Context, be backend.Backend, id string, settle, took time.Duration) (bool, error) {
	if took > settle/2 {
		if err := sleep(ctx, settle); err != nil {
			return false, err
		}
	}
	cfg, err := loadConfig(ctx, be)
	if err != nil {
		return false, err
	}
	return cfg.ID == id, nil
}

// preferKey puts the key file named by the configuration first.
func preferKey(names []string, name string) []string {
	i := slices.Index(names, name)
	if name == "" || path.Dir(name) != "keys" || i < 0 {
		return names
	}
	return append([]string{name}, slices.Delete(slices.Clone(names), i, i+1)...)
}
