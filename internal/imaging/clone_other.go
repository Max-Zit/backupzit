//go:build !windows

package imaging

import (
	"context"
	"errors"
)

// ReadCloneSource is Windows only: disks are cloned in the recovery
// environment (Windows PE).
func ReadCloneSource(disk int) (*CloneSource, error) {
	return nil, errors.New("cloning disks is available on Windows only")
}

// Clone is Windows only: disks are cloned in the recovery environment
// (Windows PE).
func Clone(ctx context.Context, opts CloneOptions) (*RestoreStats, error) {
	return nil, errors.New("cloning disks is available on Windows only")
}
