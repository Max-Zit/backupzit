package backend

import (
	"context"
	"errors"
)

// QuietRemover is implemented by storage that can delete an object without
// first asking whether it is there. Remove reports a missing object as
// ErrNotFound, which on an object store (where a delete never fails for a
// missing key) takes a request of its own.
type QuietRemover interface {
	RemoveQuiet(ctx context.Context, name string) error
}

// RemoveQuiet deletes the object name; one that is not there is not an
// error. Callers that treat ErrNotFound as done (prune, repair) use it: on an
// object store it saves a request per object, about half the time of
// deleting thousands of packs from a distant provider.
func RemoveQuiet(ctx context.Context, be Backend, name string) error {
	for b := be; b != nil; {
		if q, ok := b.(QuietRemover); ok {
			return q.RemoveQuiet(ctx, name)
		}
		w, ok := b.(interface{ Unwrap() Backend })
		if !ok {
			break
		}
		b = w.Unwrap()
	}
	if err := be.Remove(ctx, name); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	return nil
}
