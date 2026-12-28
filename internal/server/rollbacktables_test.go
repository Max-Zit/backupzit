package server_test

import (
	"testing"

	"github.com/max-zit/backupzit/internal/update"
)

// The rollback of a failed update empties the database of everything the
// console owns, also of tables that refer to each other, and leaves what
// somebody else owns.
func TestRollbackDropsOwnTables(t *testing.T) {
	e := setup(t)
	exec := func(q string) {
		t.Helper()
		if _, err := e.pool.Exec(e.ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`CREATE TABLE "Newer version" (id BIGSERIAL PRIMARY KEY, user_id BIGINT REFERENCES users(id))`)
	exec(`CREATE VIEW newer_view AS SELECT id FROM users`)
	exec(`CREATE SEQUENCE newer_seq`)
	exec(`CREATE ROLE other`)
	exec(`CREATE TABLE theirs (id INT)`)
	exec(`ALTER TABLE theirs OWNER TO other`)
	exec(update.DropOwnTables)
	left := e.val(t, `SELECT string_agg(relname, ',') FROM pg_class WHERE relnamespace='public'::regnamespace AND relkind IN ('r','p','v','S')`)
	if left != "theirs" {
		t.Errorf("left: %s", left)
	}
	exec(update.DropOwnTables) // nothing left: no error
}
