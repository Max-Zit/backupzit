package server

import (
	"context"
	"errors"
	"sync"
	"time"
)

// Directory (LDAP) accounts are checked against the directory between
// sign-ins too. API tokens since 0.62 (B8): a token is not a sign-in, so
// before, a user removed from the directory or from every BackupZit group
// kept the token's rights until it expired. Open sessions and confirmations
// since 0.84. The answer is cached; while the directory cannot be reached,
// the last answer counts for a day.

const (
	ldapTokenCheckTTL = 15 * time.Minute
	ldapTokenGrace    = 24 * time.Hour
	// ldapRetry is the wait before a directory that did not answer is asked
	// again for a page: each try can take seconds.
	ldapRetry = time.Minute
)

type ldapTokenState struct {
	role    string    // role from the directory; "" = no account or no group
	checked time.Time // zero: no answer yet
	failed  time.Time // last time the directory did not answer
	asking  bool      // a check runs in the background
}

func (st ldapTokenState) bridges(now time.Time) bool {
	return st.role != "" && now.Sub(st.checked) < ldapTokenGrace
}

// ldapTokenCache holds the answers by user ID.
type ldapTokenCache struct {
	mu sync.Mutex
	m  map[int64]ldapTokenState
}

func (c *ldapTokenCache) get(id int64) ldapTokenState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.m[id]
}

func (c *ldapTokenCache) change(id int64, f func(*ldapTokenState)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[int64]ldapTokenState{}
	}
	st := c.m[id]
	f(&st)
	c.m[id] = st
}

// note records the directory's answer.
func (c *ldapTokenCache) note(id int64, role string) {
	c.change(id, func(st *ldapTokenState) { st.role, st.checked, st.failed = role, time.Now(), time.Time{} })
}

var (
	// errTokenDirectory: the account is gone or has no role.
	errTokenDirectory = errors.New("the directory account of this token no longer exists or is in no BackupZit group")
	// errDirectoryOff: LDAP sign-in was turned off.
	errDirectoryOff = errors.New("sign-in with the directory is turned off")
	// errDirectoryDown: the directory did not answer.
	errDirectoryDown = errors.New("the directory cannot be reached")
)

// ldapLookup checks a directory account without its password, by its
// identifier or, for an account that is not linked yet, by its name (tests
// replace it).
var ldapLookup = func(ctx context.Context, l LDAPSettings, username, id string) (role string, err error) {
	conn, err := l.connect(ctx)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	var res *LDAPResult
	if id != "" {
		res, err = l.lookupID(conn, id)
	} else {
		res, err = l.lookup(conn, username)
	}
	if err != nil {
		return "", err
	}
	if err := l.resolveRole(conn, res); err != nil {
		return "", err
	}
	return res.Role, nil
}

// askDirectory asks the directory for the role of u now and notes the answer:
// errTokenDirectory, errDirectoryOff or errDirectoryDown when it gives none.
func (s *Server) askDirectory(ctx context.Context, u User) (string, error) {
	var l LDAPSettings
	if err := s.store.GetSetting(ctx, settingLDAP, &l); err != nil || !l.Enabled {
		return "", errDirectoryOff
	}
	var id string
	if err := s.store.db.QueryRow(ctx, `SELECT directory_id FROM users WHERE id=$1`, u.ID).Scan(&id); err != nil {
		return "", err
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	role, err := ldapLookup(cctx, l, u.Username, id)
	switch {
	case err == nil:
	case errors.Is(err, errBadLogin), errors.Is(err, errNoRole):
		role = ""
	default:
		s.log.Warn("directory check failed", "user", u.Username, "err", err)
		s.ldapTokens.change(u.ID, func(st *ldapTokenState) { st.failed = time.Now() })
		return "", errDirectoryDown
	}
	s.ldapTokens.note(u.ID, role)
	if role == "" {
		return "", errTokenDirectory
	}
	return role, nil
}

// checkLDAPToken returns the role the directory gives the owner of an API
// token now, or errTokenDirectory.
func (s *Server) checkLDAPToken(ctx context.Context, u User) (string, error) {
	st, now := s.ldapTokens.get(u.ID), time.Now()
	if !st.checked.IsZero() && now.Sub(st.checked) < ldapTokenCheckTTL {
		if st.role == "" {
			return "", errTokenDirectory
		}
		return st.role, nil
	}
	role, err := s.askDirectory(ctx, u)
	if errors.Is(err, errDirectoryDown) && st.bridges(now) {
		return st.role, nil
	}
	if err != nil {
		return "", errTokenDirectory
	}
	return role, nil
}

// sessionRole returns the role an open session of a directory user has now.
// It keeps the page waiting only for the first answer; a known one is renewed
// in the background. errTokenDirectory: the session must end. A directory
// that does not answer signs nobody out.
func (s *Server) sessionRole(ctx context.Context, u User) (string, error) {
	st, now := s.ldapTokens.get(u.ID), time.Now()
	switch {
	case !st.checked.IsZero() && now.Sub(st.checked) < ldapTokenCheckTTL:
	case now.Sub(st.failed) < ldapRetry:
	case st.bridges(now):
		first := false
		s.ldapTokens.change(u.ID, func(st *ldapTokenState) { first, st.asking = !st.asking, true })
		if first {
			go func() {
				defer s.ldapTokens.change(u.ID, func(st *ldapTokenState) { st.asking = false })
				_, _ = s.askDirectory(context.WithoutCancel(ctx), u)
			}()
		}
	default:
		role, err := s.askDirectory(ctx, u)
		if err != nil && !errors.Is(err, errTokenDirectory) {
			return u.Role, nil
		}
		return role, err
	}
	if st.checked.IsZero() {
		return u.Role, nil
	}
	if st.role == "" {
		return "", errTokenDirectory
	}
	return st.role, nil
}

// confirmDirectoryRole asks the directory before something sensitive is
// confirmed with a second factor alone (a password is checked there anyway):
// the account must still exist and still have the role of the session.
func (s *Server) confirmDirectoryRole(ctx context.Context, u *User) error {
	if u.Source != "ldap" {
		return nil
	}
	st := s.ldapTokens.get(u.ID)
	role, err := s.askDirectory(ctx, *u)
	if errors.Is(err, errDirectoryDown) && st.bridges(time.Now()) {
		role, err = st.role, nil
	}
	if err != nil || roleRank[role] < roleRank[u.Role] {
		return errors.New("The directory no longer confirms your role. Sign in again.")
	}
	return nil
}
