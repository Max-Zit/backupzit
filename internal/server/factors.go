package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/max-zit/backupzit/internal/webauthn"
)

// Second factors of an account (0.83): authenticator apps, each with a secret
// of its own, so that a lost phone can be removed alone, and security keys or
// passkeys (WebAuthn) for the sign-in. At least one app is always there while
// two-factor sign-in is on: confirmations inside the console ask for a code.

const (
	factorApp = "app"
	factorKey = "key"
	// maxFactors bounds each kind: every app is one more code to guess.
	maxFactors = 5
	// totpSeal is the context the secrets are sealed with; it is the one of the
	// column they were in before 0.83, so they could move as they are.
	totpSeal = "users.totp_secret"
)

// Factor is an authenticator app or a security key of a user.
type Factor struct {
	ID        int64
	Kind      string
	Name      string
	CreatedAt time.Time
	LastUsed  *time.Time
	Secret    string // app: decrypted
	LastStep  int64
	RPID      string // key: the host name it works for
	CredID    string
	PublicKey []byte
	Alg       int
	SignCount int64
}

// IsKey tells a security key from an app, for the page.
func (f Factor) IsKey() bool { return f.Kind == factorKey }

var (
	errTooManyFactors = errors.New("an account can have at most 5 authenticator apps and 5 security keys; remove one first")
	errLastApp        = errors.New("the last authenticator app cannot be removed: add another one first, or turn two-factor sign-in off")
	errKeyKnown       = errors.New("this security key is registered already")
	errOnAlready      = errors.New("two-factor sign-in is on already; if you have not saved your recovery codes, create new ones")
	errAppKnown       = errors.New("this authenticator app is added already")
	errNoApp          = errors.New("turn on two-factor sign-in with an authenticator app first")
	errSessionOver    = errors.New("your session has ended; sign in again")
	errSetupAgain     = errors.New("the setup took too long; start again with the new key")
	errNewCode        = errors.New("the code does not match — check the time on your phone and try the current code")
)

func (s *Store) userFactors(ctx context.Context, q runQuerier, userID int64) ([]Factor, error) {
	rows, err := q.Query(ctx, `SELECT id, kind, name, created_at, last_used_at, secret, last_step, rp_id, cred_id, public_key, alg, sign_count
		FROM user_factors WHERE user_id=$1 ORDER BY id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Factor
	for rows.Next() {
		var f Factor
		if err := rows.Scan(&f.ID, &f.Kind, &f.Name, &f.CreatedAt, &f.LastUsed, &f.Secret, &f.LastStep, &f.RPID, &f.CredID, &f.PublicKey, &f.Alg, &f.SignCount); err != nil {
			return nil, err
		}
		if f.Kind == factorApp {
			if f.Secret, err = s.box.open(totpSeal, f.Secret); err != nil {
				return nil, err
			}
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// changeFactors runs f with the user's row locked, so that two changes at the
// same moment cannot pass the limits, and then keeps users.totp_secret on the
// oldest app and ends the download confirmations. session is the token of the
// session that asks ("": an administrator's reset or the command line): one that
// ended meanwhile, by a sign-out, a new password or a reset, changes nothing.
func (s *Store) changeFactors(ctx context.Context, userID int64, session string, f func(tx pgx.Tx, have []Factor) error) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM users WHERE id=$1 FOR UPDATE`, userID); err != nil {
		return err
	}
	if session != "" {
		var one int
		if err := tx.QueryRow(ctx, `SELECT 1 FROM sessions WHERE token_hash=$1 AND user_id=$2 FOR SHARE`, hashToken(session), userID).Scan(&one); errors.Is(err, pgx.ErrNoRows) {
			return errSessionOver
		} else if err != nil {
			return err
		}
	}
	have, err := s.userFactors(ctx, tx, userID)
	if err != nil {
		return err
	}
	if err := f(tx, have); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE users u SET totp_secret=COALESCE(f.secret, ''), totp_last_step=COALESCE(f.last_step, 0)
		FROM (SELECT 1) one LEFT JOIN LATERAL (SELECT secret, last_step FROM user_factors WHERE user_id=$1 AND kind='app' ORDER BY id LIMIT 1) f ON true
		WHERE u.id=$1`, userID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE sessions SET download_ok_until=NULL WHERE user_id=$1 AND download_ok_until IS NOT NULL`, userID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func countKind(fs []Factor, kind string) int {
	n := 0
	for _, f := range fs {
		if f.Kind == kind {
			n++
		}
	}
	return n
}

func hasApp(fs []Factor, secret string) bool {
	return slices.ContainsFunc(fs, func(f Factor) bool { return f.Kind == factorApp && f.Secret == secret })
}

// addApp stores the pending app of the user as one in use. With codes it is
// the first one: two-factor sign-in is turned on with these recovery codes.
func (s *Store) addApp(ctx context.Context, userID int64, session, name, secret string, step int64, codes []string) error {
	return s.changeFactors(ctx, userID, session, func(tx pgx.Tx, have []Factor) error {
		if countKind(have, factorApp) >= maxFactors {
			return errTooManyFactors
		}
		if codes == nil && hasApp(have, secret) {
			return errAppKnown // twice, removing one would not lock the phone out
		}
		if codes != nil {
			// Under the lock: a request that waited must not replace what was set
			// up meanwhile (L1).
			var on bool
			if err := tx.QueryRow(ctx, `SELECT totp_enabled FROM users WHERE id=$1`, userID).Scan(&on); err != nil {
				return err
			}
			if on {
				return errOnAlready
			}
			if _, err := tx.Exec(ctx, `DELETE FROM user_factors WHERE user_id=$1`, userID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE users SET totp_enabled=true, totp_recovery=$2 WHERE id=$1`, userID, codes); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO user_factors(user_id, kind, name, secret, last_step) VALUES($1,'app',$2,$3,$4)`,
			userID, name, s.box.seal(totpSeal, secret), step); err != nil {
			return err
		}
		return nil
	})
}

func (s *Store) addKey(ctx context.Context, userID int64, session, name, rpID string, c *webauthn.Credential) error {
	return s.changeFactors(ctx, userID, session, func(tx pgx.Tx, have []Factor) error {
		if countKind(have, factorKey) >= maxFactors {
			return errTooManyFactors
		}
		if countKind(have, factorApp) == 0 {
			return errNoApp
		}
		ct, err := tx.Exec(ctx, `INSERT INTO user_factors(user_id, kind, name, rp_id, cred_id, public_key, alg, sign_count)
			VALUES($1,'key',$2,$3,$4,$5,$6,$7) ON CONFLICT DO NOTHING`,
			userID, name, rpID, webauthn.B64.EncodeToString(c.ID), c.PublicKey, c.Alg, int64(c.SignCount))
		if err == nil && ct.RowsAffected() == 0 {
			return errKeyKnown
		}
		return err
	})
}

// removeFactor removes an app or a key of the user and returns it.
func (s *Store) removeFactor(ctx context.Context, userID int64, session string, id int64) (gone Factor, err error) {
	err = s.changeFactors(ctx, userID, session, func(tx pgx.Tx, have []Factor) error {
		found := false
		for _, f := range have {
			if f.ID == id {
				gone, found = f, true
			}
		}
		if !found {
			return ErrNotFound
		}
		if gone.Kind == factorApp && countKind(have, factorApp) == 1 {
			return errLastApp
		}
		if _, err := tx.Exec(ctx, `DELETE FROM user_factors WHERE id=$1 AND user_id=$2`, id, userID); err != nil {
			return err
		}
		// Whoever holds the lost phone or key may be signed in with it.
		return endOthers(ctx, tx, userID, session)
	})
	return gone, err
}

func (s *Store) renameFactor(ctx context.Context, userID, id int64, name string) error {
	ct, err := s.db.Exec(ctx, `UPDATE user_factors SET name=$3 WHERE id=$1 AND user_id=$2`, id, userID, name)
	if err == nil && ct.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// checkApps looks for the app that shows code and records its use. The step of
// a code counts once per app.
func (s *Store) checkApps(ctx context.Context, userID int64, code string, now time.Time) (bool, error) {
	fs, err := s.userFactors(ctx, s.db, userID)
	if err != nil {
		return false, err
	}
	for _, f := range fs {
		if f.Kind != factorApp {
			continue
		}
		step, ok := totpVerify(f.Secret, code, now, f.LastStep)
		if !ok {
			continue
		}
		ct, err := s.db.Exec(ctx, `UPDATE user_factors SET last_step=$2, last_used_at=now() WHERE id=$1 AND last_step < $2`, f.ID, step)
		if err != nil {
			return false, err
		}
		if ct.RowsAffected() > 0 {
			return true, nil
		}
	}
	return false, nil
}

// ---- security keys in the browser (WebAuthn)

// keyChallenges are the open questions to security keys: one per sign-in or
// session, for five minutes, each answered once.
type keyChallenges struct {
	mu sync.Mutex
	m  map[string]keyChallenge
}

type keyChallenge struct {
	value   []byte
	expires time.Time
}

func (c *keyChallenges) put(who string, now time.Time) []byte {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]keyChallenge{}
	}
	for k, v := range c.m {
		if now.After(v.expires) {
			delete(c.m, k)
		}
	}
	c.m[who] = keyChallenge{b, now.Add(5 * time.Minute)}
	return b
}

func (c *keyChallenges) take(who string, now time.Time) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.m[who]
	delete(c.m, who)
	if !ok || now.After(v.expires) {
		return nil
	}
	return v.value
}

// relyingParty is the host name security keys of this request are bound to and
// the origin the browser must report; "" when browsers offer none there: an IP
// address, or no HTTPS (localhost is allowed for development). The browser
// checks the name against the address it shows, so a forged Host header gives
// nothing: the signature is over the browser's own origin.
func (s *Server) relyingParty(r *http.Request) (rpID, origin string) {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(host)
	if _, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil || host == "" {
		return "", ""
	}
	scheme := "https"
	if !s.guard.Secure(r) {
		if host != "localhost" {
			return "", ""
		}
		scheme = "http"
	}
	return host, scheme + "://" + strings.ToLower(r.Host)
}

type credDesc struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

func keysFor(fs []Factor, rpID string) []credDesc {
	out := []credDesc{}
	for _, f := range fs {
		if f.Kind == factorKey && rpID != "" && f.RPID == rpID {
			out = append(out, credDesc{"public-key", f.CredID})
		}
	}
	return out
}

// answerJSON is for the page's script; the answers hold challenges.
func answerJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

// loginKeys tells whether the user can use a security key for this sign-in.
func (s *Server) loginKeys(r *http.Request, userID int64) bool {
	fs, err := s.store.userFactors(r.Context(), s.store.db, userID)
	rp, _ := s.relyingParty(r)
	return err == nil && len(keysFor(fs, rp)) > 0
}

// mfaUser is the user of a sign-in that waits for its second factor.
func (s *Server) mfaUser(r *http.Request) (u User, who string, ok bool) {
	c, err := r.Cookie(mfaCookie)
	if err != nil {
		return u, "", false
	}
	id, ok := parseMFAToken(c.Value, s.clock())
	if !ok {
		return u, "", false
	}
	u, err = s.store.userWithPassword(r.Context(), id)
	return u, "login:" + string(hashToken(c.Value)), err == nil && !u.Disabled && u.TwoFactor && mfaMadeWith(c.Value, u.pwHash)
}

// handleLoginKeyStart serves POST /login/2fa/key/start: what the browser needs
// to ask for one of the user's keys.
func (s *Server) handleLoginKeyStart(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		http.Error(w, "cross-site request rejected", http.StatusForbidden)
		return
	}
	u, who, ok := s.mfaUser(r)
	if !ok {
		http.Error(w, "sign in again", http.StatusUnauthorized)
		return
	}
	fs, err := s.store.userFactors(r.Context(), s.store.db, u.ID)
	if err != nil {
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	rp, _ := s.relyingParty(r)
	allow := keysFor(fs, rp)
	if len(allow) == 0 {
		http.Error(w, "no security key for this address", http.StatusNotFound)
		return
	}
	answerJSON(w, map[string]any{"challenge": webauthn.B64.EncodeToString(s.keyQuestions.put(who, s.clock())), "rp_id": rp, "allow": allow})
}

// checkLoginKey checks the answer of a security key at the sign-in and records
// its use; it returns the key's name.
func (s *Server) checkLoginKey(r *http.Request, u User, who string) (string, error) {
	var a webauthn.Assertion
	if err := json.Unmarshal([]byte(r.FormValue("assertion")), &a); err != nil {
		return "", errors.New("unreadable answer")
	}
	challenge := s.keyQuestions.take(who, s.clock())
	rp, origin := s.relyingParty(r)
	if rp == "" || challenge == nil {
		return "", errors.New("no open question for a key")
	}
	fs, err := s.store.userFactors(r.Context(), s.store.db, u.ID)
	if err != nil {
		return "", err
	}
	for _, f := range fs {
		if f.Kind != factorKey || f.RPID != rp || !hmac.Equal([]byte(f.CredID), []byte(a.ID)) {
			continue
		}
		n, err := webauthn.VerifyAssertion(a, webauthn.Credential{PublicKey: f.PublicKey, Alg: f.Alg, SignCount: uint32(f.SignCount)}, challenge, rp, []string{origin}) // #nosec G115 -- stored from a uint32
		if err != nil {
			return "", err
		}
		// Two answers with one counter at the same moment: only one counts.
		ct, err := s.store.db.Exec(r.Context(), `UPDATE user_factors SET sign_count=$2, last_used_at=now() WHERE id=$1 AND sign_count=$3`, f.ID, int64(n), f.SignCount)
		if err != nil {
			return "", err
		}
		if ct.RowsAffected() == 0 {
			return "", errors.New("the key was used at the same moment")
		}
		return f.Name, nil
	}
	return "", errors.New("not a key of this user for this address")
}

// ---- My account

// factorName is the name the user gave an app or a key.
func factorName(r *http.Request, def string) string {
	n := strings.Join(strings.Fields(clip(r.FormValue("name"), 200)), " ")
	if n == "" {
		return def
	}
	return clip(n, 60)
}

// confirmFactorChange asks for the password (single sign-on: a fresh sign-in)
// and a code of an app in use: neither an open browser nor a stolen password
// alone may add or remove a factor. The caller calls release after the change:
// until then no sign-in of this user goes on (L2).
func (s *Server) confirmFactorChange(r *http.Request) (release func(), err error) {
	me := currentUser(r)
	release, wait := s.guard.Begin(r, me.Username)
	if wait > 0 {
		return release, fmt.Errorf("Too many failed sign-ins. Try again in %d minutes.", int(wait.Minutes())+1)
	}
	if me.Source == "sso" {
		if age, ok := s.sessionAge(r); !ok || age > ssoFreshSignIn {
			return release, errors.New("Sign in again through single sign-on, then do this within 10 minutes.")
		}
	} else if err := s.authenticateSelf(r.Context(), me, r.FormValue("password")); err != nil {
		s.guard.Fail(r, me.Username, "confirmations")
		return release, errors.New("The password is wrong. Enter your password to confirm.")
	}
	// The failures are forgotten only after both: a right password must not
	// give another series of guesses at the code.
	if _, err := s.store.checkSecondFactor(r.Context(), me.ID, strings.TrimSpace(r.FormValue("code")), s.clock()); err != nil {
		s.guard.Fail(r, me.Username, "confirmations")
		return release, errors.New("enter a current code of an authenticator app you already use, or a recovery code")
	}
	s.guard.Success(r, me.Username)
	return release, nil
}

// endOthers signs the user out everywhere but in session, in the transaction
// of the change (L3); "" is no session: they all end elsewhere.
func endOthers(ctx context.Context, tx pgx.Tx, userID int64, session string) error {
	if session == "" {
		return nil
	}
	_, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_id=$1 AND token_hash<>$2`, userID, hashToken(session))
	return err
}

// reconcileFactors brings user_factors in line with the users at every start.
// A console set back to an older version and updated again worked on the
// columns of users meanwhile: what was turned off, reset or set up there
// counts, not what the table still holds (M3).
func reconcileFactors(ctx context.Context, db runExecer) error {
	for _, q := range []string{
		`DELETE FROM user_factors f USING users u WHERE u.id=f.user_id AND NOT u.totp_enabled`,
		`DELETE FROM user_factors f USING users u WHERE u.id=f.user_id AND u.totp_enabled AND u.totp_secret<>''
			AND NOT EXISTS (SELECT 1 FROM user_factors a WHERE a.user_id=u.id AND a.kind='app' AND a.secret=u.totp_secret)`,
		`INSERT INTO user_factors(user_id, kind, name, secret, last_step) SELECT id, 'app', '', totp_secret, totp_last_step FROM users u
			WHERE totp_enabled AND totp_secret<>'' AND NOT EXISTS (SELECT 1 FROM user_factors a WHERE a.user_id=u.id AND a.kind='app')`,
	} {
		if _, err := db.Exec(ctx, q); err != nil {
			return fmt.Errorf("second factors: %w", err)
		}
	}
	return nil
}

// runExecer is a pool or a transaction.
type runExecer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// factorErr is what the user sees of an error of a change: the known ones as
// they are, anything else only in the log.
func (s *Server) factorErr(err error) error {
	for _, known := range []error{errTooManyFactors, errLastApp, errKeyKnown, errAppKnown, errOnAlready, errNoApp, errSessionOver, ErrNotFound} {
		if errors.Is(err, known) {
			return known
		}
	}
	s.log.Error("change a second factor", "err", err)
	return errors.New("the change could not be saved; try again")
}

// auditDone records what is done already: also when the browser went away.
func (s *Server) auditDone(r *http.Request, action, format string, args ...any) {
	s.audit(r.WithContext(context.WithoutCancel(r.Context())), action, format, args...)
}

// ---- setting up an app
//
// The new key goes from page to page in the form, signed for this session and
// a quarter of an hour. It is never kept: a stored one was shown to whoever
// opened the page, so a stolen session knew the app its owner set up later
// (M1 of the 0.83 review).

const setupTime = 15 * time.Minute

func setupMAC(r *http.Request, payload string) string {
	m := hmac.New(sha256.New, flashKey)
	m.Write([]byte("2fa-setup:" + payload + ":"))
	m.Write(hashToken(sessionToken(r)))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// setupData adds what the set-up page shows of secret.
func setupData(r *http.Request, user, secret string, now time.Time, data map[string]any) error {
	q, err := qrFor(totpURI(secret, user))
	if err != nil {
		return err
	}
	payload := secret + "." + strconv.FormatInt(now.Add(setupTime).Unix(), 10)
	data["QR"], data["Secret"], data["Setup"] = q, groupSecret(secret), payload+"."+setupMAC(r, payload)
	return nil
}

// setupSecret is the key in the form of the set-up page, when this session got
// it and in time.
func setupSecret(r *http.Request, now time.Time) (string, bool) {
	p := strings.Split(r.FormValue("setup"), ".")
	if len(p) != 3 || !hmac.Equal([]byte(p[2]), []byte(setupMAC(r, p[0]+"."+p[1]))) {
		return "", false
	}
	exp, err := strconv.ParseInt(p[1], 10, 64)
	return p[0], err == nil && now.Unix() <= exp
}

// ---- notices

const (
	noticeAdded = iota
	noticeRemoved
	noticeCodes
	noticeOn  // two-factor sign-in as a whole
	noticeOff // also a reset by an administrator
)

// factorChanged records a change of f and tells the user.
func (s *Server) factorChanged(r *http.Request, action string, f Factor) {
	what, kind := "authenticator app", noticeAdded
	if f.IsKey() {
		what = "security key"
	}
	if action == "account.factor_removed" {
		kind = noticeRemoved
	}
	s.auditDone(r, action, "%s %q", what, f.Name)
	s.mailFactorNotice(r, kind, f.Name)
}

// mailFactorNotice tells the user of a change by email, in case it was not
// them. Nothing is sent when the console sends no mail.
func (s *Server) mailFactorNotice(r *http.Request, kind int, name string) {
	s.mailFactorNoticeTo(currentUser(r), s.guard.ClientIP(r), kind, name)
}

// mailFactorNoticeTo is mailFactorNotice for a change that came from the address
// from, also by somebody else (a reset by an administrator).
func (s *Server) mailFactorNoticeTo(me *User, from string, kind int, name string) {
	if s.Notifier == nil || me == nil || me.Email == "" {
		return
	}
	at := s.clock()
	go func() { // #nosec G118 -- outlives the request on purpose
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		s.Notifier.factorNotice(ctx, me.Email, me.Username, kind, name, from, at)
	}()
}

func (n *Notifier) factorNotice(ctx context.Context, to, user string, kind int, name, from string, at time.Time) {
	var e EmailSettings
	if err := n.store.GetSetting(ctx, settingEmail, &e); err != nil || !e.Enabled || e.Host == "" {
		return
	}
	l, when := notifyLanguage(e), at.Local().Format("2006-01-02 15:04")
	var subject, text string
	switch kind {
	case noticeAdded:
		subject = l.T("An authenticator app or security key was added to your account")
		text = l.T("%s was added to the account %s on %s, from the address %s.", name, user, when, from)
	case noticeRemoved:
		subject = l.T("An authenticator app or security key was removed from your account")
		text = l.T("%s was removed from the account %s on %s, from the address %s.", name, user, when, from)
	case noticeOn:
		subject = l.T("Two-factor sign-in was turned on for your account")
		text = l.T("Two-factor sign-in was turned on for the account %s on %s, from the address %s.", user, when, from)
	case noticeOff:
		subject = l.T("Two-factor sign-in was turned off for your account")
		text = l.T("Two-factor sign-in was turned off for the account %s on %s, from the address %s.", user, when, from)
	default:
		subject = l.T("New recovery codes were made for your account")
		text = l.T("New recovery codes were made for the account %s on %s, from the address %s. The old ones no longer work.", user, when, from)
	}
	text += "\n\n" + l.T("If this was not you, change your password and tell your administrator.") + "\n"
	e.To = []string{to}
	if err := n.send(ctx, e, "[BackupZit] "+subject, text); err != nil {
		n.log.Warn("send the notice of a changed second factor", "user", user, "err", err)
	}
}

func (s *Server) handleFactorAppAdd(w http.ResponseWriter, r *http.Request, user string) {
	const back = "/account/2fa/app"
	me := currentUser(r)
	if !me.TwoFactor {
		http.Redirect(w, r, "/account/2fa", http.StatusSeeOther)
		return
	}
	show := func(secret, msg string) {
		data := map[string]any{"Name": r.FormValue("name")}
		if err := setupData(r, me.Username, secret, s.clock(), data); err != nil {
			s.serverError(w, err)
			return
		}
		s.render(w, r, "factor_app", pageData{Title: "Add an authenticator app", Nav: "account", User: user, Error: msg, Data: data})
	}
	if r.Method == http.MethodGet {
		show(newTOTPSecret(), "")
		return
	}
	secret, ok := setupSecret(r, s.clock())
	if !ok {
		redirectErr(w, r, back, errSetupAgain)
		return
	}
	// Before the confirmation, which uses up a code.
	have, err := s.store.userFactors(r.Context(), s.store.db, me.ID)
	if err != nil {
		s.serverError(w, err)
		return
	}
	if hasApp(have, secret) { // the button clicked twice: it is added
		redirectMsg(w, r, "/account/2fa", "The authenticator app was added.")
		return
	}
	if countKind(have, factorApp) >= maxFactors {
		redirectErr(w, r, "/account/2fa", errTooManyFactors)
		return
	}
	// The new app first: a typing mistake there costs no code of the other.
	step, ok := totpVerify(secret, r.FormValue("new_code"), s.clock(), 0)
	if !ok {
		show(secret, errNewCode.Error())
		return
	}
	release, err := s.confirmFactorChange(r)
	defer release()
	if err != nil {
		show(secret, err.Error())
		return
	}
	f := Factor{Kind: factorApp, Name: factorName(r, "Authenticator app")}
	if err := s.store.addApp(r.Context(), me.ID, sessionToken(r), f.Name, secret, step, nil); err != nil {
		redirectErr(w, r, "/account/2fa", s.factorErr(err))
		return
	}
	s.factorChanged(r, "account.factor_added", f)
	redirectMsg(w, r, "/account/2fa", "The authenticator app was added.")
}

// handleFactorKeyStart serves POST /account/2fa/key/start: what the browser
// needs to make a new key. Nothing is stored; adding asks for the
// confirmation.
func (s *Server) handleFactorKeyStart(w http.ResponseWriter, r *http.Request, _ string) {
	me := currentUser(r)
	rp, _ := s.relyingParty(r)
	if rp == "" || !me.TwoFactor {
		http.Error(w, "security keys need HTTPS and a host name", http.StatusConflict)
		return
	}
	fs, err := s.store.userFactors(r.Context(), s.store.db, me.ID)
	if err != nil {
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		panic(err)
	}
	answerJSON(w, map[string]any{"challenge": webauthn.B64.EncodeToString(s.keyQuestions.put(s.sessionKey(r), s.clock())),
		"rp_id": rp, "rp_name": "BackupZit", "user_id": webauthn.B64.EncodeToString(id), "user_name": me.Username,
		"algs": webauthn.Algorithms, "exclude": keysFor(fs, rp)})
}

// sessionToken is the token of the request's session. Without one it is no
// session at all (never "": changeFactors would not look).
func sessionToken(r *http.Request) string {
	if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" {
		return c.Value
	}
	return "none"
}

// sessionKey names the request's session for keyChallenges.
func (s *Server) sessionKey(r *http.Request) string {
	return "add:" + string(hashToken(sessionToken(r)))
}

func (s *Server) handleFactorKeyAdd(w http.ResponseWriter, r *http.Request, _ string) {
	const back = "/account/2fa"
	me := currentUser(r)
	var reg webauthn.Registration
	challenge := s.keyQuestions.take(s.sessionKey(r), s.clock())
	rp, origin := s.relyingParty(r)
	if rp == "" || challenge == nil || !me.TwoFactor || json.Unmarshal([]byte(r.FormValue("registration")), &reg) != nil {
		redirectErr(w, r, back, errors.New("the security key could not be registered; try again"))
		return
	}
	cred, err := webauthn.VerifyRegistration(reg, challenge, rp, []string{origin})
	if err != nil {
		s.log.Info("security key refused", "user", me.Username, "err", err)
		redirectErr(w, r, back, errors.New("the security key could not be registered; try again"))
		return
	}
	if have, err := s.store.userFactors(r.Context(), s.store.db, me.ID); err != nil {
		s.serverError(w, err)
		return
	} else if countKind(have, factorKey) >= maxFactors {
		redirectErr(w, r, back, errTooManyFactors)
		return
	}
	release, err := s.confirmFactorChange(r)
	defer release()
	if err != nil {
		redirectErr(w, r, back, err)
		return
	}
	f := Factor{Kind: factorKey, Name: factorName(r, "Security key")}
	if err := s.store.addKey(r.Context(), me.ID, sessionToken(r), f.Name, rp, cred); err != nil {
		redirectErr(w, r, back, s.factorErr(err))
		return
	}
	s.factorChanged(r, "account.factor_added", f)
	redirectMsg(w, r, back, "The security key was added.")
}

func (s *Server) handleFactorRename(w http.ResponseWriter, r *http.Request, _ string) {
	id, _ := pathID(r)
	if err := s.store.renameFactor(r.Context(), currentUser(r).ID, id, factorName(r, "Authenticator app")); err != nil {
		redirectErr(w, r, "/account/2fa", s.factorErr(err))
		return
	}
	s.audit(r, "account.factor_renamed", "factor %s", strconv.FormatInt(id, 10))
	redirectMsg(w, r, "/account/2fa", "Saved.")
}

func (s *Server) handleFactorRemove(w http.ResponseWriter, r *http.Request, _ string) {
	const back = "/account/2fa"
	me := currentUser(r)
	id, _ := pathID(r)
	have, err := s.store.userFactors(r.Context(), s.store.db, me.ID)
	if err != nil {
		s.serverError(w, err)
		return
	}
	if countKind(have, factorApp) == 1 && slices.ContainsFunc(have, func(f Factor) bool { return f.ID == id && f.Kind == factorApp }) {
		redirectErr(w, r, back, errLastApp)
		return
	}
	release, err := s.confirmFactorChange(r)
	defer release()
	if err != nil {
		redirectErr(w, r, back, err)
		return
	}
	f, err := s.store.removeFactor(r.Context(), me.ID, sessionToken(r), id)
	if err != nil {
		redirectErr(w, r, back, s.factorErr(err))
		return
	}
	s.factorChanged(r, "account.factor_removed", f)
	redirectMsg(w, r, back, "Removed. Your other sessions were signed out.")
}

// factorData adds the user's apps and keys to the data of the account page.
func (s *Server) factorData(r *http.Request, data map[string]any) error {
	fs, err := s.store.userFactors(r.Context(), s.store.db, currentUser(r).ID)
	if err != nil {
		return err
	}
	for i := range fs {
		fs[i].Secret = "" // the page never needs it
	}
	rp, _ := s.relyingParty(r)
	data["Factors"], data["KeysHere"], data["Host"] = fs, rp != "", rp
	data["MoreApps"], data["MoreKeys"] = countKind(fs, factorApp) < maxFactors, countKind(fs, factorKey) < maxFactors
	data["OneApp"] = countKind(fs, factorApp) == 1
	return nil
}
