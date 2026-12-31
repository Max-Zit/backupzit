package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// The database side of the FullZit connection (connect.go).

const (
	// connectCodeTTL is how long FullZit has to exchange a code.
	connectCodeTTL = 2 * time.Minute
	// How long the tokens of a connection last. LDAP and single sign-on
	// accounts get less: their directory is not asked at every use (LDAP
	// every 15 minutes, single sign-on only at a sign-in).
	connectDays          = 365
	connectDirectoryDays = 90
)

// connectTokenDays is the lifetime of the tokens user u allows.
func connectTokenDays(u User) int {
	if u.Source == "local" {
		return connectDays
	}
	return connectDirectoryDays
}

// FullZitConnection is a connected FullZit (Settings → FullZit connections).
type FullZitConnection struct {
	ID        int64
	Origin    string // https://fullzit.example.com, without the port 443
	Approver  string
	Since     time.Time
	ExpiresAt *time.Time
	LastUsed  *time.Time
	// Actions and CreateJobs are its rights besides reading.
	Actions    bool
	CreateJobs bool
	restoreRights
}

// restoreRights are the rights to restore files (filerestoreapi.go): beside the
// original, on another computer, and whether an administrator approves each.
type restoreRights struct {
	RestoreFiles, RestoreOther, RestoreAsk bool
}

func (c FullZitConnection) Expired() bool {
	return c.ExpiresAt != nil && time.Now().After(*c.ExpiresAt)
}

const connectionQuery = `SELECT c.id, c.origin, u.username, c.created_at, r.expires_at, GREATEST(r.last_used_at, a.last_used_at),
	a.id IS NOT NULL, COALESCE(a.may_create_jobs, false), COALESCE(a.restore_files, false), COALESCE(a.restore_other, false), COALESCE(a.restore_ask, true)
	FROM fullzit_connections c JOIN api_tokens r ON r.id=c.read_token_id JOIN users u ON u.id=r.user_id
	LEFT JOIN api_tokens a ON a.connection_id=c.id AND a.id<>c.read_token_id`

func scanConnection(r pgx.CollectableRow) (FullZitConnection, error) {
	var c FullZitConnection
	err := r.Scan(&c.ID, &c.Origin, &c.Approver, &c.Since, &c.ExpiresAt, &c.LastUsed, &c.Actions, &c.CreateJobs, &c.RestoreFiles, &c.RestoreOther, &c.RestoreAsk)
	return c, err
}

// ListConnections returns the connected FullZits.
func (s *Store) ListConnections(ctx context.Context) ([]FullZitConnection, error) {
	rows, err := s.db.Query(ctx, connectionQuery+` ORDER BY c.origin`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanConnection)
}

// connectionByOrigin is the connection of an address, nil when it is not
// known here.
func (s *Store) connectionByOrigin(ctx context.Context, origin string) (*FullZitConnection, error) {
	rows, err := s.db.Query(ctx, connectionQuery+` WHERE c.origin=$1`, origin)
	if err != nil {
		return nil, err
	}
	c, err := pgx.CollectExactlyOneRow(rows, scanConnection)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &c, err
}

// connectAllow is what an administrator allowed.
type connectAllow struct {
	UserID              int64
	Origin, RedirectURI string
	Challenge           string
	Actions, CreateJobs bool
	restoreRights
}

// newConnectCode stores what was allowed and returns the code for FullZit.
// Nothing else changes before the exchange.
func (s *Store) newConnectCode(ctx context.Context, a connectAllow) (string, error) {
	// Used and expired codes are forgotten once they mean nothing any more.
	if _, err := s.db.Exec(ctx, `DELETE FROM fullzit_connect_codes WHERE expires_at < now() - interval '1 hour'`); err != nil {
		return "", err
	}
	code := randomToken(32)
	_, err := s.db.Exec(ctx, `INSERT INTO fullzit_connect_codes(code_hash, user_id, origin, redirect_uri, challenge, actions, create_jobs, expires_at, restore_files, restore_other, restore_ask)
		VALUES($1,$2,$3,$4,$5,$6,$7,now()+make_interval(secs => $8),$9,$10,$11)`,
		hashToken(code), a.UserID, a.Origin, a.RedirectURI, a.Challenge, a.Actions, a.CreateJobs, connectCodeTTL.Seconds(), a.RestoreFiles, a.RestoreOther, a.RestoreAsk)
	return code, err
}

// connectCodeUser is who allowed a code, whatever state the code is in.
func (s *Store) connectCodeUser(ctx context.Context, code string) (User, error) {
	return scanUser(s.db.QueryRow(ctx, `SELECT `+prefixed("u.", userCols)+` FROM fullzit_connect_codes c JOIN users u ON u.id=c.user_id WHERE c.code_hash=$1`, hashToken(code)))
}

// errConnectCode is a code that gives nothing: the caller always hears the
// same, only the audit log says why.
type errConnectCode string

func (e errConnectCode) Error() string { return string(e) }

// connectGrant is the result of an exchange.
type connectGrant struct {
	Origin, Approver    string
	ReadToken           string
	ActionToken         string // "" = none
	ExpiresAt           time.Time
	Actions, CreateJobs bool
	restoreRights
	// New: the address was not connected before.
	New bool
	// Wider: a connection that existed got a right it did not have.
	Wider bool
}

// lockConnections lets one change of the connections run at a time: of two
// exchanges of one code the second waits and then finds it used, and two
// codes for one new address do not both add it. Whatever deletes tokens of
// connections takes this lock first too, so that it cannot deadlock with an
// exchange (and then leave the tokens alive).
func lockConnections(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `LOCK TABLE fullzit_connections IN SHARE ROW EXCLUSIVE MODE`)
	return err
}

// exchangeConnectCode turns a code of user userID (connectCodeUser) into
// tokens, once. approverOK is the caller's check of the approver that needs
// more than the database (directory, 2FA rule).
func (s *Store) exchangeConnectCode(ctx context.Context, userID int64, code, verifier, redirectURI string, approverOK bool) (g connectGrant, err error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return g, err
	}
	defer tx.Rollback(ctx)
	var (
		id                int64
		connID            *int64
		redirect, chal    string
		used, alive       bool
		actions, creating bool
		rights            restoreRights
	)
	// In the order of a password reset: the connections, then the user.
	if err := lockConnections(ctx, tx); err != nil {
		return g, err
	}
	// The approver first, and locked: disabling the account at this moment
	// either comes before and is seen here, or comes after and ends the new
	// tokens.
	u, err := scanUser(tx.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE id=$1 FOR SHARE`, userID))
	if errors.Is(err, ErrNotFound) {
		return g, errConnectCode("the approver was deleted")
	} else if err != nil {
		return g, err
	}
	err = tx.QueryRow(ctx, `SELECT id, origin, redirect_uri, challenge, actions, create_jobs, connection_id, used_at IS NOT NULL, expires_at > now(),
		restore_files, restore_other, restore_ask
		FROM fullzit_connect_codes WHERE code_hash=$1 AND user_id=$2 FOR UPDATE`, hashToken(code), userID).
		Scan(&id, &g.Origin, &redirect, &chal, &actions, &creating, &connID, &used, &alive,
			&rights.RestoreFiles, &rights.RestoreOther, &rights.RestoreAsk)
	if errors.Is(err, pgx.ErrNoRows) {
		return g, errConnectCode("unknown code")
	} else if err != nil {
		return g, err
	}
	if !alive {
		return g, errConnectCode("the code had expired")
	}
	// refuse ends the exchange but keeps what was done so far: the code is
	// used up by a wrong attempt too.
	refuse := func(why string) (connectGrant, error) {
		if err := tx.Commit(ctx); err != nil {
			return g, err
		}
		return g, errConnectCode(why)
	}
	if used {
		// Two parties hold this code: what it made ends, unless a later
		// connection has replaced it.
		if connID == nil {
			return refuse("the code was used before")
		}
		var last int64
		err := tx.QueryRow(ctx, `SELECT last_code_id FROM fullzit_connections WHERE id=$1`, *connID).Scan(&last)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && last != id {
			return refuse("the code was used before")
		} else if err != nil {
			return g, err
		}
		if err := endConnection(ctx, tx, *connID, g.Origin); err != nil {
			return g, err
		}
		return refuse("the code was used before; the connection it made was ended")
	}
	if _, err := tx.Exec(ctx, `UPDATE fullzit_connect_codes SET used_at=now() WHERE id=$1`, id); err != nil {
		return g, err
	}
	sum := sha256.Sum256([]byte(verifier))
	if subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(chal)) != 1 {
		return refuse("wrong code_verifier")
	}
	if redirectURI != redirect {
		return refuse("another redirect_uri")
	}
	if !approverOK || !u.Can(string(PermUsers)) {
		return refuse("the approver is no longer an active administrator")
	}
	g.Approver, g.Actions, g.CreateJobs = u.Username, actions, actions && creating
	g.RestoreFiles, g.RestoreAsk = actions && rights.RestoreFiles, rights.RestoreAsk
	g.RestoreOther = g.RestoreFiles && rights.RestoreOther
	g.ExpiresAt = time.Now().AddDate(0, 0, connectTokenDays(u)).UTC().Truncate(time.Second)
	name := "FullZit " + strings.TrimPrefix(g.Origin, "https://")
	g.ReadToken = "bzt_" + randomToken(30)
	// renew gives a token of the connection a new secret and approver; the
	// record stays, and with it its job requests and open approvals.
	renew := func(tokenID int64, secret string, jobs bool) error {
		_, err := tx.Exec(ctx, `UPDATE api_tokens SET token_hash=$2, user_id=$3, name=$4, expires_at=$5, may_create_jobs=$6, created_at=now() WHERE id=$1`,
			tokenID, hashToken(secret), userID, name, g.ExpiresAt, jobs)
		return err
	}
	var conn, readID int64
	err = tx.QueryRow(ctx, `SELECT id, read_token_id FROM fullzit_connections WHERE origin=$1`, g.Origin).Scan(&conn, &readID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		g.New = true
		if err := tx.QueryRow(ctx, `INSERT INTO api_tokens(user_id, name, token_hash, role, expires_at) VALUES($1,$2,$3,'viewer',$4) RETURNING id`,
			userID, name, hashToken(g.ReadToken), g.ExpiresAt).Scan(&readID); err != nil {
			return g, err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO fullzit_connections(origin, read_token_id, last_code_id) VALUES($1,$2,$3) RETURNING id`,
			g.Origin, readID, id).Scan(&conn); err != nil {
			return g, err
		}
		if _, err := tx.Exec(ctx, `UPDATE api_tokens SET connection_id=$2 WHERE id=$1`, readID, conn); err != nil {
			return g, err
		}
	case err != nil:
		return g, err
	default:
		if err := renew(readID, g.ReadToken, false); err != nil {
			return g, err
		}
		if _, err := tx.Exec(ctx, `UPDATE fullzit_connections SET last_code_id=$2 WHERE id=$1`, conn, id); err != nil {
			return g, err
		}
	}
	var actionID int64
	var jobsBefore bool
	var before restoreRights
	err = tx.QueryRow(ctx, `SELECT id, COALESCE(may_create_jobs, false), COALESCE(restore_files, false), COALESCE(restore_other, false), COALESCE(restore_ask, true)
		FROM api_tokens WHERE connection_id=$1 AND id<>$2`, conn, readID).Scan(&actionID, &jobsBefore, &before.RestoreFiles, &before.RestoreOther, &before.RestoreAsk)
	had := err == nil
	g.Wider = !g.New && (g.Actions && !had || g.CreateJobs && !jobsBefore || g.RestoreFiles && !before.RestoreFiles ||
		g.RestoreOther && !before.RestoreOther || g.RestoreFiles && !g.RestoreAsk && before.RestoreAsk)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return g, err
	}
	if had && !g.RestoreFiles {
		if err := cancelFileRequests(ctx, tx, conn); err != nil {
			return g, err
		}
	}
	if !g.RestoreOther {
		if _, err := tx.Exec(ctx, `DELETE FROM restore_pairs WHERE connection_id=$1`, conn); err != nil {
			return g, err
		}
	}
	if had && !g.CreateJobs {
		if err := cancelConnectionRequests(ctx, tx, conn); err != nil {
			return g, err
		}
	}
	switch {
	case g.Actions && had:
		g.ActionToken = "bzt_" + randomToken(30)
		err = renew(actionID, g.ActionToken, g.CreateJobs)
	case g.Actions:
		g.ActionToken = "bzt_" + randomToken(30)
		_, err = tx.Exec(ctx, `INSERT INTO api_tokens(user_id, name, token_hash, role, scope, expires_at, may_create_jobs, connection_id) VALUES($1,$2,$3,'operator',$4,$5,$6,$7)`,
			userID, name, hashToken(g.ActionToken), scopeActions, g.ExpiresAt, g.CreateJobs, conn)
	case had:
		_, err = tx.Exec(ctx, `DELETE FROM api_tokens WHERE id=$1`, actionID)
	default:
		err = nil
	}
	if err != nil {
		return g, err
	}
	if g.Actions {
		if _, err := tx.Exec(ctx, `UPDATE api_tokens SET restore_files=$3, restore_other=$4, restore_ask=$5 WHERE connection_id=$1 AND id<>$2`,
			conn, readID, g.RestoreFiles, g.RestoreOther, g.RestoreAsk); err != nil {
			return g, err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE fullzit_connect_codes SET connection_id=$2 WHERE id=$1`, id, conn); err != nil {
		return g, err
	}
	return g, tx.Commit(ctx)
}

// noteConnectionEnded is the note of requests cancelled with the connection.
const noteConnectionEnded = "The FullZit connection was ended or may no longer create jobs."

// cancelConnectionRequests cancels the jobs a connection asked for that
// still wait for approval.
func cancelConnectionRequests(ctx context.Context, tx pgx.Tx, conn int64) error {
	_, err := tx.Exec(ctx, `UPDATE approvals SET status='cancelled', decided_at=now(), note=$2
		WHERE status='pending' AND action='job.from_template'
		AND payload->>'token_id' IN (SELECT id::text FROM api_tokens WHERE connection_id=$1)`, conn, noteConnectionEnded)
	return err
}

// noteNoFileRight is the note of file restores cancelled with the right.
const noteNoFileRight = "The FullZit connection was ended or may no longer restore files."

// cancelFileRequests cancels the file restores of a connection that wait.
func cancelFileRequests(ctx context.Context, tx pgx.Tx, conn int64) error {
	_, err := tx.Exec(ctx, `UPDATE approvals SET status='cancelled', decided_at=now(), note=$2
		WHERE status='pending' AND action='files.restore' AND id IN (SELECT approval_id FROM file_restores WHERE connection_id=$1)`, conn, noteNoFileRight)
	return err
}

// endConnection ends a connection: its tokens, the jobs that wait for
// approval and codes not exchanged yet.
func endConnection(ctx context.Context, tx pgx.Tx, id int64, origin string) error {
	if err := cancelConnectionRequests(ctx, tx, id); err != nil {
		return err
	}
	if err := cancelFileRequests(ctx, tx, id); err != nil {
		return err
	}
	for _, t := range []string{"restore_pairs", "file_restores"} {
		if _, err := tx.Exec(ctx, `DELETE FROM `+t+` WHERE connection_id=$1`, id); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM fullzit_connect_codes WHERE origin=$1 AND used_at IS NULL`, origin); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM fullzit_connections WHERE id=$1`, id); err != nil {
		return err
	}
	return deleteOrphanTokens(ctx, tx)
}

// deleteOrphanTokens deletes the tokens whose connection is gone: it goes
// with its token for reading (migration 096).
func deleteOrphanTokens(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `DELETE FROM api_tokens t WHERE t.connection_id IS NOT NULL
		AND NOT EXISTS (SELECT 1 FROM fullzit_connections c WHERE c.id=t.connection_id)`)
	return err
}

// EndConnection ends a connection and returns its address.
func (s *Store) EndConnection(ctx context.Context, id int64) (string, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	if err := lockConnections(ctx, tx); err != nil {
		return "", err
	}
	var origin string
	if err := tx.QueryRow(ctx, `SELECT origin FROM fullzit_connections WHERE id=$1`, id).Scan(&origin); err != nil {
		return "", notFound(err)
	}
	if err := endConnection(ctx, tx, id, origin); err != nil {
		return "", err
	}
	return origin, tx.Commit(ctx)
}

// endConnectionsOf ends the connections a user allowed, and what they
// allowed but FullZit has not exchanged yet: the user is no longer an
// administrator.
func (s *Store) endConnectionsOf(ctx context.Context, userID int64) error {
	_, err := s.deleteTokens(ctx, `user_id=$1 AND connection_id IS NOT NULL`, userID)
	return err
}

// deleteTokens deletes the API tokens of a user that match where ($1 is the
// user), and what the user allowed a FullZit that it has not exchanged yet.
func (s *Store) deleteTokens(ctx context.Context, where string, userID int64) (int64, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	if err := lockConnections(ctx, tx); err != nil {
		return 0, err
	}
	n, err := deleteTokensTx(ctx, tx, where, userID)
	if err != nil {
		return 0, err
	}
	return n, tx.Commit(ctx)
}

// deleteTokensTx is deleteTokens inside a transaction that holds
// lockConnections.
func deleteTokensTx(ctx context.Context, tx pgx.Tx, where string, userID int64) (int64, error) {
	if _, err := tx.Exec(ctx, `DELETE FROM fullzit_connect_codes WHERE user_id=$1`, userID); err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx, `DELETE FROM api_tokens WHERE `+where, userID)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), deleteOrphanTokens(ctx, tx)
}
