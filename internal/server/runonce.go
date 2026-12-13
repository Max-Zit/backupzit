package server

import "context"

// runOnceLock is the first key of the advisory locks that serialise the
// "no such run queued or running yet" check and the insert of a new run
// (T1 pentest, 0.76). An INSERT … WHERE NOT EXISTS alone does not do it:
// under READ COMMITTED two starts at the same moment (a double click, a
// script, the schedule and a button) each see no run and both insert one.
const runOnceLock int32 = 7316543

// insertRunOnce runs query, an INSERT … SELECT … WHERE NOT EXISTS (…)
// RETURNING id, holding the advisory lock of key until it commits; key
// names what the NOT EXISTS looks for (e.g. "verify:<job>"). Like the plain
// query it returns pgx.ErrNoRows when such a run already exists.
func (s *Store) insertRunOnce(ctx context.Context, key, query string, args ...any) (int64, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1, hashtext($2))`, runOnceLock, key); err != nil {
		return 0, err
	}
	var id int64
	if err := tx.QueryRow(ctx, query, args...).Scan(&id); err != nil {
		return 0, err
	}
	return id, tx.Commit(ctx)
}
