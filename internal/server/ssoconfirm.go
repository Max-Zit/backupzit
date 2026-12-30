package server

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/crewjam/saml"
	"golang.org/x/oauth2"
)

// Single sign-on users have no password in the console. They confirm
// sensitive changes by signing in at the identity provider once more: started
// from the console, bound to the running session, and with the request that
// the provider asks for the password again instead of answering from a
// sign-in it remembers (0.86). An ordinary sign-in confirms nothing.

// ssoFreshSignIn is how long such a confirmation counts.
const ssoFreshSignIn = 10 * time.Minute

// ssoClockAllowance is how far the clock of the identity provider may be
// behind the console's.
const ssoClockAllowance = 2 * time.Minute

var (
	errSSOConfirm       = errors.New("Confirm with your single sign-on first: choose “Confirm now” on this page or under My account, then do this within 10 minutes.")
	errSSOConfirmOff    = errors.New("Single sign-on is turned off, so it cannot confirm anything. Use a local account.")
	errSSOConfirmOld    = errors.New("The identity provider did not ask you to sign in again. Sign out there, then choose “Confirm now” once more. With two-factor sign-in turned on under My account, its codes confirm instead.")
	errSSOConfirmNoTime = errors.New("The identity provider did not say when you signed in, although it did before, so this is no confirmation. Try once more. If it stays like this, let the provider send the time of the sign-in again (auth_time; in Entra ID an optional claim of the ID token), or confirm with the codes of two-factor sign-in under My account.")
	errSSOConfirmOther  = errors.New("You signed in at the identity provider with another account than the one signed in here. Confirm with the same account, or sign out here and sign in again.")
	errSSOConfirmEnded  = errors.New("Your session in the console has ended. Sign in again.")
)

// ssoConfirmed tells whether the request's session was confirmed at the
// identity provider within the given time.
func (s *Server) ssoConfirmed(r *http.Request, within time.Duration) bool {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	var ok bool
	err = s.store.db.QueryRow(r.Context(), `SELECT COALESCE(confirmed_at > now() - make_interval(secs => $2), false) FROM sessions WHERE token_hash=$1`,
		hashToken(c.Value), within.Seconds()).Scan(&ok)
	return err == nil && ok
}

// ssoConfirmURL starts a confirming sign-in that comes back to next.
func ssoConfirmURL(next string) string {
	if next = safeNext(next); next == "" {
		return "/account/confirm"
	}
	return "/account/confirm?" + url.Values{"next": {next}}.Encode()
}

// ssoConfirmation is what a confirming sign-in keeps in the signed state
// cookie: the session it is for and when it was started.
type ssoConfirmation struct {
	session []byte // token hash
	started time.Time
}

const ssoConfirmMark = "confirm"

func (c *ssoConfirmation) state() []string {
	if c == nil {
		return nil
	}
	return []string{ssoConfirmMark, hex.EncodeToString(c.session), strconv.FormatInt(c.started.Unix(), 10)}
}

// splitSSOState separates the n values of the sign-in itself from those of a
// confirmation (nil for an ordinary sign-in).
func splitSSOState(st []string, n int) ([]string, *ssoConfirmation, bool) {
	if len(st) == n {
		return st, nil, true
	}
	if len(st) != n+3 || st[n] != ssoConfirmMark {
		return nil, nil, false
	}
	h, err1 := hex.DecodeString(st[n+1])
	at, err2 := strconv.ParseInt(st[n+2], 10, 64)
	if err1 != nil || err2 != nil || len(h) == 0 {
		return nil, nil, false
	}
	return st[:n], &ssoConfirmation{session: h, started: time.Unix(at, 0)}, true
}

// handleSSOConfirm serves GET /account/confirm. The session cookie is
// SameSite=Strict, so another site cannot start it.
func (s *Server) handleSSOConfirm(w http.ResponseWriter, r *http.Request, _ string) {
	next := safeNext(r.FormValue("next"))
	ck, err := r.Cookie(sessionCookie)
	if err != nil || currentUser(r).Source != "sso" {
		http.Redirect(w, r, orDefault(next, "/account"), http.StatusSeeOther) // #nosec G710 -- safeNext allows only paths on this console
		return
	}
	c := s.ssoSettings(r.Context())
	switch {
	case c.Protocol == "":
		s.ssoConfirmFailed(w, r, next, errSSOConfirmOff)
		return
	case c.Protocol == "saml" && c.SPBaseURL != "" && !sameHost(c.SPBaseURL, s.baseURL(r)):
		// The answer arrives there, where this session is not known. Handing it
		// over by a link would let somebody else confirm it.
		s.ssoConfirmFailed(w, r, next, fmt.Errorf("The identity provider knows this console as %s. Open it there, sign in and confirm there.", c.SPBaseURL))
		return
	}
	to, err := s.ssoBegin(w, r, c, next, &ssoConfirmation{session: hashToken(ck.Value), started: time.Now()})
	if err != nil {
		s.log.Warn("single sign-on: confirmation not started", "err", err)
		s.ssoConfirmFailed(w, r, next, err)
		return
	}
	http.Redirect(w, r, to, http.StatusSeeOther) // #nosec G710 -- the identity provider an administrator set up
}

func (s *Server) ssoConfirmFailed(w http.ResponseWriter, r *http.Request, next string, err error) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusForbidden)
	s.render(w, r, "sso_confirm", pageData{Title: "Not confirmed", Error: err.Error(),
		Data: map[string]any{"Again": ssoConfirmURL(next), "Back": orDefault(next, "/")}})
}

// ssoConfirmationOf is the confirmation whose answer the request carries (nil
// for an ordinary sign-in).
func ssoConfirmationOf(r *http.Request) *ssoConfirmation {
	if r.URL.Path == "/login/sso" { // starts a sign-in; the cookie is of an earlier one
		return nil
	}
	ck, err := r.Cookie(ssoCookie)
	if err != nil {
		return nil
	}
	st, ok := parseSSOState(ck.Value)
	if !ok {
		return nil
	}
	for _, n := range []int{3, 2} { // OpenID Connect, SAML
		if _, c, ok := splitSSOState(st, n); ok && c != nil {
			return c
		}
	}
	return nil
}

// isGoogle tells whether the provider is Google. It answers prompt=login with
// an error page of its own and never says when somebody signed in, so there
// the user only chooses the account again.
func (c SSOSettings) isGoogle() bool {
	return c.Protocol == "oidc" && strings.TrimRight(c.Issuer, "/") == "https://accounts.google.com"
}

// confirmOptions ask an OpenID Connect provider for a new sign-in and for its
// time. The person at the browser can take all of it out of the address: only
// a time in the signed answer proves that the sign-in is new.
func (c SSOSettings) confirmOptions(claimsParameter bool) []oauth2.AuthCodeOption {
	if c.isGoogle() {
		return []oauth2.AuthCodeOption{oauth2.SetAuthURLParam("prompt", "select_account")}
	}
	opts := []oauth2.AuthCodeOption{oauth2.SetAuthURLParam("prompt", "login"), oauth2.SetAuthURLParam("max_age", "0")}
	if claimsParameter {
		opts = append(opts, oauth2.SetAuthURLParam("claims", `{"id_token":{"auth_time":{"essential":true}}}`))
	}
	return opts
}

const settingSSOAuthTime = "sso_auth_time"

// ssoAuthTime remembers whether an OpenID Connect provider says in a
// confirmation when somebody signed in. It counts for one issuer and client.
type ssoAuthTime struct {
	Provider string `json:"provider"`
	Sends    bool   `json:"sends"`
}

func (c SSOSettings) authTimeKey() string {
	return settingsPrint([]string{strings.TrimRight(c.Issuer, "/"), c.ClientID})
}

// expectAuthTime notes whether the provider sent the time, and tells whether it
// has to, as it did before.
func (s *Server) expectAuthTime(ctx context.Context, c SSOSettings, sent bool) (bool, error) {
	var a ssoAuthTime
	if err := s.store.GetSetting(ctx, settingSSOAuthTime, &a); err != nil {
		return false, err
	}
	known := a.Provider == c.authTimeKey()
	if known && (a.Sends || !sent) {
		return a.Sends, nil
	}
	return sent, s.store.SetSetting(ctx, settingSSOAuthTime, ssoAuthTime{Provider: c.authTimeKey(), Sends: sent})
}

// ssoNamesNoTime tells whether the provider is one that does not say when
// somebody signed in, for the notice in the settings.
func (s *Server) ssoNamesNoTime(ctx context.Context, c SSOSettings) bool {
	if c.Protocol != "oidc" {
		return false
	}
	var a ssoAuthTime
	return c.isGoogle() || s.store.GetSetting(ctx, settingSSOAuthTime, &a) == nil && a.Provider == c.authTimeKey() && !a.Sends
}

// checkConfirmation makes sure that the person p, who signed in at the
// provider at the time at (zero: not told), is the user of the session to
// confirm and signed in after it was asked for.
func (s *Server) checkConfirmation(r *http.Request, cfg SSOSettings, c *ssoConfirmation, p ssoPerson) (userID int64, err error) {
	var name, source, dirID string
	idle := int64(s.sessionSettings(r.Context()).Idle().Seconds())
	if err := s.store.db.QueryRow(r.Context(), `SELECT u.id, u.username, u.source, u.directory_id FROM sessions s JOIN users u ON u.id=s.user_id
		WHERE s.token_hash=$1 AND s.expires_at > now() AND NOT u.disabled AND ($2::bigint = 0 OR s.last_seen_at > now() - make_interval(secs => $2::bigint))`,
		c.session, idle).Scan(&userID, &name, &source, &dirID); err != nil {
		return 0, errSSOConfirmEnded
	}
	if source == "sso" && dirID == "" { // the provider was changed meanwhile (saveSSO)
		return 0, errSSOConfirmEnded
	}
	if source != "sso" || dirID != p.ID && dirID != p.OldID {
		s.auditAs(r, name, "login.confirm_failed", "single sign-on: signed in as another person ("+clip(p.Name, 64)+")")
		return 0, errSSOConfirmOther
	}
	// Without a time nothing proves that the sign-in is new: the request for it
	// went through the browser. That is accepted only of a provider that has
	// never named one (the settings page warns about it); from one that has, it
	// means that the request was changed.
	if cfg.Protocol == "oidc" && !cfg.isGoogle() {
		expected, err := s.expectAuthTime(r.Context(), cfg, !p.At.IsZero())
		if err != nil {
			return 0, err
		}
		if expected && p.At.IsZero() {
			s.auditAs(r, name, "login.confirm_failed", "single sign-on: the provider did not say when the user signed in")
			return 0, errSSOConfirmNoTime
		}
	}
	if !p.At.IsZero() && p.At.Before(c.started.Add(-ssoClockAllowance)) {
		s.auditAs(r, name, "login.confirm_failed", "single sign-on: the provider answered from its sign-in of "+p.At.UTC().Format(time.RFC3339))
		return 0, errSSOConfirmOld
	}
	return userID, nil
}

// finishConfirmation notes the confirmation in the session and says so; the
// page offers the one it was started from.
func (s *Server) finishConfirmation(w http.ResponseWriter, r *http.Request, c *ssoConfirmation, u User, userID int64) {
	if u.ID != userID {
		s.ssoFailed(w, r, errSSOConfirmOther)
		return
	}
	n, err := s.store.confirmSession(r.Context(), c.session, userID)
	if err != nil {
		s.serverError(w, err)
		return
	}
	if n == 0 {
		s.ssoFailed(w, r, errSSOConfirmEnded)
		return
	}
	s.auditAs(r, u.Username, "login.confirmed", "single sign-on")
	// Usually this is a tab of its own beside the form to be sent. Like after a
	// sign-in it must be a page, not a redirect (continuePage).
	next := orDefault(s.takeNextCookie(w, r), "/")
	w.Header().Set("Cache-Control", "no-store")
	s.render(w, r, "sso_confirmed", pageData{Title: "Confirmed", Data: map[string]any{"To": next}})
}

func (s *Store) confirmSession(ctx context.Context, session []byte, userID int64) (int64, error) {
	ct, err := s.db.Exec(ctx, `UPDATE sessions SET confirmed_at=now() WHERE token_hash=$1 AND user_id=$2 AND expires_at > now()`, session, userID)
	return ct.RowsAffected(), err
}

// oidcAuthTime reads the auth_time claim: seconds since 1970, from some
// providers as text. The zero time means that there is none.
func oidcAuthTime(claims map[string]any) (time.Time, error) {
	switch v := claims["auth_time"].(type) {
	case nil:
		return time.Time{}, nil
	case float64:
		return time.Unix(int64(v), 0), nil
	case string:
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return time.Unix(n, 0), nil
		}
	}
	return time.Time{}, errors.New("ID token: auth_time is not a time")
}

// samlAuthTime is the time of the sign-in an assertion is about (zero: not
// told).
func samlAuthTime(a *saml.Assertion) time.Time {
	var at time.Time
	for _, st := range a.AuthnStatements {
		if st.AuthnInstant.After(at) {
			at = st.AuthnInstant
		}
	}
	return at
}
