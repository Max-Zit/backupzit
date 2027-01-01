package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

// API tokens of single sign-on users (0.82): the identity provider is only
// asked at a sign-in, so an account that was closed there keeps its tokens
// until they expire. They therefore stop when the owner has not signed in
// for some days (SessionSettings.SSOTokenDays) and work again after the
// next sign-in. Directory (LDAP) users are looked up instead when a token is
// used (ldaptoken.go).

// settingSSOTokenSince is when this rule came to the console: days before it
// do not count, so that no token stops at the moment of the update.
const settingSSOTokenSince = "sso_token_since"

const (
	defaultSSOTokenDays = 90
	minSSOTokenDays     = 7
)

var (
	errSSOTokenDays    = errors.New("API tokens of single sign-on users stop after 7 to 365 days without a sign-in, or never (0)")
	errSSOTokenOff     = errors.New("this token has stopped: single sign-on is turned off")
	errSSOTokenOther   = errors.New("this token has stopped: another identity provider is used now. It works again after the owner's next single sign-on")
	errSSOTokenStopped = errors.New("this token has stopped: its owner has not signed in for too long. It works again after the owner's next single sign-on")
)

// settingSSOProviderSince is when single sign-on was last turned off or given
// another identity provider: until they sign in with the present one, nobody
// vouches for the owners of tokens from before (0.88).
const settingSSOProviderSince = "sso_provider_since"

// noteSSOProvider sets settingSSOProviderSince to now, by the clock of the
// database, which also notes the sign-ins.
func (s *Store) noteSSOProvider(ctx context.Context) error {
	var now time.Time
	if err := s.db.QueryRow(ctx, `SELECT now()`).Scan(&now); err != nil {
		return err
	}
	return s.SetSetting(ctx, settingSSOProviderSince, now)
}

// ssoProviderSince is the zero time when it never changed (also for a console
// where it changed before 0.88).
func (s *Store) ssoProviderSince(ctx context.Context) (t time.Time, err error) {
	err = s.GetSetting(ctx, settingSSOProviderSince, &t)
	return t, err
}

// waitingSSOUsers is how many single sign-on users have API tokens that do not
// work before they sign in again, when the provider changed after since (the
// one known before settings were saved); 0 when it did not.
func (s *Store) waitingSSOUsers(ctx context.Context, since time.Time) (n int, err error) {
	now, err := s.ssoProviderSince(ctx)
	if err != nil || !now.After(since) {
		return 0, err
	}
	err = s.db.QueryRow(ctx, `SELECT count(DISTINCT u.id) FROM users u JOIN api_tokens t ON t.user_id=u.id
		WHERE u.source='sso' AND NOT u.disabled AND (t.expires_at IS NULL OR t.expires_at > now()) AND GREATEST(u.last_login_at, u.created_at) < $1`, now).Scan(&n)
	return n, err
}

// ssoSavedMsg is the message msg after single sign-on was saved, with how many
// users' tokens wait for a sign-in now. A renewed certificate in pasted SAML
// metadata counts as another provider too: who made the metadata is not known.
func (s *Server) ssoSavedMsg(r *http.Request, msg string, since time.Time) string {
	n, err := s.store.waitingSSOUsers(r.Context(), since)
	if err != nil {
		s.log.Error("API tokens of single sign-on users: count the stopped ones", "err", err)
	}
	if n == 0 {
		return msg
	}
	l := requestLanguage(r)
	return l.T(msg) + " " + l.T("The identity provider changed: users whose API tokens do not work until they sign in again: %d.", n)
}

// ssoTokenStop is when the tokens of a single sign-on user stop: days after
// the last sign-in seen. The zero time: they do not.
func ssoTokenStop(source string, seen, since time.Time, days int) time.Time {
	if source != "sso" || days <= 0 {
		return time.Time{}
	}
	if since.After(seen) {
		seen = since
	}
	return seen.AddDate(0, 0, days)
}

// seen is the user's last sign-in, or the creation of the account.
func (u User) seen() time.Time {
	if u.LastLogin != nil && u.LastLogin.After(u.CreatedAt) {
		return *u.LastLogin
	}
	return u.CreatedAt
}

// ssoTokenSince reads settingSSOTokenSince and sets it the first time. Not a
// migration: the restore of a console backup loads the settings into a new
// database and fails on a row that is there already.
func (s *Server) ssoTokenSince(ctx context.Context) time.Time {
	var t time.Time
	if s.store.GetSetting(ctx, settingSSOTokenSince, &t) == nil && !t.IsZero() {
		return t
	}
	now := s.clock()
	b, _ := json.Marshal(now)
	if _, err := s.store.db.Exec(ctx, `INSERT INTO settings(key, value, updated_at) VALUES($1,$2,now()) ON CONFLICT (key) DO NOTHING`, settingSSOTokenSince, b); err != nil {
		s.log.Error("API tokens of single sign-on users: note the start", "err", err)
	}
	return now
}

// ssoTokenStopped tells why the tokens of u have stopped; nil: they work.
func (s *Server) ssoTokenStopped(ctx context.Context, u User) error {
	if u.Source != "sso" {
		return nil
	}
	if s.ssoSettings(ctx).Protocol == "" {
		return errSSOTokenOff // single sign-on was turned off: nobody vouches for the account
	}
	provider, err := s.store.ssoProviderSince(ctx)
	if err != nil {
		s.log.Error("API tokens of single sign-on users: read when the provider changed", "err", err)
		return errSSOTokenStopped
	}
	if u.seen().Before(provider) {
		return errSSOTokenOther
	}
	stop := ssoTokenStop(u.Source, u.seen(), s.ssoTokenSince(ctx), s.sessionSettings(ctx).SSOTokenDays)
	if stop.IsZero() || s.clock().Before(stop) {
		return nil
	}
	return errSSOTokenStopped
}

// tokenStops notes on the tokens of single sign-on users when they stop.
func (s *Server) tokenStops(ctx context.Context, tokens []APIToken) {
	days, since := s.sessionSettings(ctx).SSOTokenDays, s.ssoTokenSince(ctx)
	now, off := s.clock(), s.ssoSettings(ctx).Protocol == ""
	provider, err := s.store.ssoProviderSince(ctx)
	if err != nil {
		s.log.Error("API tokens of single sign-on users: read when the provider changed", "err", err)
	}
	for i := range tokens {
		t := &tokens[i]
		if t.ownerSource == "sso" && off {
			t.StopsAt, t.Stopped = &now, true
			continue
		}
		if t.ownerSource == "sso" && t.OwnerSeen.Before(provider) {
			t.StopsAt, t.Stopped, t.OtherProvider = &provider, true, true
			continue
		}
		if stop := ssoTokenStop(t.ownerSource, t.OwnerSeen, since, days); !stop.IsZero() {
			t.StopsAt, t.Stopped = &stop, !now.Before(stop)
		}
	}
}

// tokenStopAttention lists the tokens in use that stop within two weeks, or
// did in the last month, because their owner does not sign in. A stopped
// token that is still tried counts as in use.
func (s *Server) tokenStopAttention(ctx context.Context, l *language, now time.Time) []Attention {
	tokens, err := s.store.ListAPITokens(ctx, 0)
	if err != nil {
		s.log.Error("dashboard: read the API tokens", "err", err)
		return nil
	}
	s.tokenStops(ctx, tokens)
	var out []Attention
	for _, t := range tokens {
		if t.StopsAt == nil || t.Expired() || t.LastUsed == nil || now.Sub(*t.LastUsed) > 30*24*time.Hour {
			continue
		}
		left := t.StopsAt.Sub(now)
		if left > 14*24*time.Hour || left < -30*24*time.Hour {
			continue
		}
		seen := dayMonthText(l, t.OwnerSeen, false)
		text := l.T("stopped: its owner %s has not signed in since %s", t.Username, seen)
		switch {
		case t.OtherProvider:
			text = l.T("stopped: single sign-on uses another identity provider since %s. It works again after its owner %s signs in there", dayMonthText(l, *t.StopsAt, false), t.Username)
		case left > 0:
			text = l.T("stops in %d days unless its owner %s signs in (last sign-in: %s)", int(left.Hours()/24)+1, t.Username, seen)
		}
		out = append(out, Attention{Severity: "warning", Title: l.T("API token %s", t.Name), Detail: text, Link: "/users", ViewPerm: PermUsers})
	}
	return out
}
