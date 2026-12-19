package server

import "context"

// MarkHiddenForTest records restore points deleted on immutable storage as
// hidden there (B2), as a delete there does; the test S3 server has no
// Object Lock, so the delete itself cannot run there.
func (s *Store) MarkHiddenForTest(ctx context.Context, targetID int64, url string, ids []string, lockDays int) string {
	return s.markHidden(ctx, targetID, url, ids, lockDays)
}
