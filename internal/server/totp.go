package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" // #nosec G505 -- TOTP (RFC 6238) uses HMAC-SHA1
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"rsc.io/qr"
)

// ---- TOTP (RFC 6238): 30-second steps, 6 digits, HMAC-SHA1, as used by
// Google/Microsoft Authenticator, Authy, 1Password, Bitwarden …

const totpStep = 30

func newTOTPSecret() string {
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b)
}

func totpCode(secret string, counter int64) (string, error) {
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(secret))
	if err != nil {
		return "", err
	}
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(counter)) // #nosec G115 -- the TOTP time step is positive
	m := hmac.New(sha1.New, key)
	m.Write(msg[:])
	sum := m.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	v := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	return fmt.Sprintf("%06d", v%1000000), nil
}

// totpVerify accepts the code of the current step or one step around it,
// but never a step at or before lastUsed (no replay). It returns the step.
func totpVerify(secret, code string, now time.Time, lastUsed int64) (int64, bool) {
	code = strings.ReplaceAll(strings.TrimSpace(code), " ", "")
	if len(code) != 6 {
		return 0, false
	}
	cur := now.Unix() / totpStep
	for _, c := range []int64{cur, cur - 1, cur + 1} {
		if c <= lastUsed {
			continue
		}
		want, err := totpCode(secret, c)
		if err == nil && hmac.Equal([]byte(want), []byte(code)) {
			return c, true
		}
	}
	return 0, false
}

func totpURI(secret, account string) string {
	v := url.Values{"secret": {secret}, "issuer": {"BackupZit"}, "algorithm": {"SHA1"}, "digits": {"6"}, "period": {"30"}}
	return "otpauth://totp/" + url.PathEscape("BackupZit:"+account) + "?" + v.Encode()
}

// QR is a QR code as squares for an inline SVG (no images, CSP friendly).
type QR struct {
	Size  int
	Cells []struct{ X, Y int }
}

func qrFor(text string) (*QR, error) {
	c, err := qr.Encode(text, qr.M)
	if err != nil {
		return nil, err
	}
	q := &QR{Size: c.Size + 8}
	for y := 0; y < c.Size; y++ {
		for x := 0; x < c.Size; x++ {
			if c.Black(x, y) {
				q.Cells = append(q.Cells, struct{ X, Y int }{x + 4, y + 4})
			}
		}
	}
	return q, nil
}

// ---- storage

// TwoFactor is a user's second factor state.
type TwoFactor struct {
	Enabled bool
	Codes   []string // hashes of unused recovery codes
}

func (s *Store) getTwoFactor(ctx context.Context, userID int64) (TwoFactor, error) {
	var t TwoFactor
	err := s.db.QueryRow(ctx, `SELECT totp_enabled, totp_recovery FROM users WHERE id=$1`, userID).Scan(&t.Enabled, &t.Codes)
	return t, notFound(err)
}

func hashCode(c string) string {
	// Dashes and spaces are only for reading: "K7QM-2XRD-5P3F-AB9W",
	// "k7qm 2xrd 5p3f ab9w" and the 8-character codes of versions before
	// 0.72 are compared without them.
	c = strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(strings.TrimSpace(c)))
	h := sha256.Sum256([]byte("backupzit-recovery-code:" + c))
	return hex.EncodeToString(h[:])
}

// newRecoveryCodes returns ten codes with 80 bits of entropy each
// (10 bytes, 16 base32 characters). A database dump must not make unused
// codes guessable offline: the login guard throttles online attempts, but
// it does not reach into a stolen copy of the database.
func newRecoveryCodes() (plain, hashed []string) {
	for i := 0; i < 10; i++ {
		b := make([]byte, 10)
		rand.Read(b)
		c := strings.ToUpper(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b)) // 16 chars
		plain = append(plain, c[:4]+"-"+c[4:8]+"-"+c[8:12]+"-"+c[12:])
		hashed = append(hashed, hashCode(c))
	}
	return
}

// DisableTwoFactor turns two-factor sign-in off and removes every app, key and
// recovery code of the user.
func (s *Store) DisableTwoFactor(ctx context.Context, userID int64) error {
	return s.disableTwoFactor(ctx, userID, "")
}

// disableTwoFactor is DisableTwoFactor for a request of session (changeFactors),
// whose other sessions end.
func (s *Store) disableTwoFactor(ctx context.Context, userID int64, session string) error {
	return s.changeFactors(ctx, userID, session, func(tx pgx.Tx, _ []Factor) error {
		if _, err := tx.Exec(ctx, `DELETE FROM user_factors WHERE user_id=$1`, userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE users SET totp_enabled=false, totp_recovery='{}' WHERE id=$1`, userID); err != nil {
			return err
		}
		return endOthers(ctx, tx, userID, session)
	})
}

// checkSecondFactor verifies a TOTP or recovery code and records its use.
func (s *Store) checkSecondFactor(ctx context.Context, userID int64, code string, now time.Time) (usedRecovery bool, err error) {
	t, err := s.getTwoFactor(ctx, userID)
	if err != nil {
		return false, err
	}
	if !t.Enabled {
		return false, errors.New("two-factor authentication is not enabled")
	}
	if ok, err := s.checkApps(ctx, userID, code, now); err != nil || ok {
		return false, err
	}
	h := hashCode(code)
	for _, c := range t.Codes {
		if hmac.Equal([]byte(c), []byte(h)) {
			ct, err := s.db.Exec(ctx, `UPDATE users SET totp_recovery=array_remove(totp_recovery, $2) WHERE id=$1 AND $2 = ANY(totp_recovery)`, userID, h)
			if err != nil {
				return false, err
			}
			if ct.RowsAffected() == 0 {
				return false, errBadCode
			}
			return true, nil
		}
	}
	return false, errBadCode
}

var errBadCode = errors.New("invalid code")

// ---- pending sign-in (password accepted, second factor missing)

const mfaCookie = "bz_mfa"

// mfaToken binds a user and an expiry, signed with the per-process key. The
// random part keeps two sign-ins of one second apart (keyChallenges).
// token holds a digest of the password hash too: a new password ends the
// sign-ins that wait for their second factor.
func mfaToken(userID int64, pwHash string, exp time.Time) string {
	nonce := make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		panic(err)
	}
	payload := strconv.FormatInt(userID, 10) + "." + strconv.FormatInt(exp.Unix(), 10) + "." + base64.RawURLEncoding.EncodeToString(nonce) + mfaPassword(pwHash)
	m := hmac.New(sha256.New, flashKey)
	m.Write([]byte("mfa:" + payload))
	return payload + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// mfaPassword is the part of the token that depends on the password.
func mfaPassword(pwHash string) string {
	m := hmac.New(sha256.New, flashKey)
	m.Write([]byte("mfa-password:" + pwHash))
	return "-" + hex.EncodeToString(m.Sum(nil)[:16])
}

// mfaMadeWith tells whether a token parseMFAToken accepted was made with this
// password hash.
func mfaMadeWith(tok, pwHash string) bool {
	parts := strings.Split(tok, ".")
	return len(parts) == 4 && strings.HasSuffix(parts[2], mfaPassword(pwHash))
}

func parseMFAToken(tok string, now time.Time) (int64, bool) {
	parts := strings.Split(tok, ".")
	if len(parts) != 4 {
		return 0, false
	}
	m := hmac.New(sha256.New, flashKey)
	m.Write([]byte("mfa:" + parts[0] + "." + parts[1] + "." + parts[2]))
	if !hmac.Equal([]byte(parts[3]), []byte(base64.RawURLEncoding.EncodeToString(m.Sum(nil)))) {
		return 0, false
	}
	id, err1 := strconv.ParseInt(parts[0], 10, 64)
	exp, err2 := strconv.ParseInt(parts[1], 10, 64)
	if err1 != nil || err2 != nil || now.Unix() > exp {
		return 0, false
	}
	return id, true
}

// ---- policy

// TwoFactorRequired says who must use a second factor: "", "admins", "all".
func (x SessionSettings) mustUse2FA(u *User) bool {
	if u.Source == "sso" {
		return false // the identity provider asks for the second factor
	}
	switch x.Require2FA {
	case "all":
		return true
	case "admins":
		return u.Role == "admin"
	}
	return false
}

// ---- handlers

func (s *Server) handleLogin2FA(w http.ResponseWriter, r *http.Request) {
	u, who, ok := s.mfaUser(r)
	if !ok {
		http.Redirect(w, r, loginNext(r.FormValue("next")), http.StatusSeeOther)
		return
	}
	page := func(msg string) {
		s.render(w, r, "login2fa", pageData{Title: "Two-factor authentication", Error: msg, Data: map[string]any{"Keys": s.loginKeys(r, u.ID)}})
	}
	if r.Method == http.MethodGet {
		page("")
		return
	}
	if !sameOrigin(r) {
		http.Error(w, "cross-site request rejected", http.StatusForbidden)
		return
	}
	release, wait := s.guard.Begin(r, u.Username)
	defer release()
	if wait > 0 {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusTooManyRequests)
		page(fmt.Sprintf("Too many failed attempts. Try again in %d minutes.", int(wait.Minutes())+1))
		return
	}
	if r.FormValue("assertion") != "" {
		name, err := s.checkLoginKey(r, u, who)
		if err != nil {
			s.guard.Fail(r, u.Username, "two-factor codes")
			s.auditAs(r, u.Username, "login.2fa_failed", "security key")
			s.log.Info("security key refused at the sign-in", "user", u.Username, "err", err)
			page("The security key was not accepted. Try again or enter a code.")
			return
		}
		s.endMFA(w, r)
		s.startSession(w, r, u, fmt.Sprintf("two-factor with the security key %q", name), r.FormValue("next"))
		return
	}
	usedRecovery, err := s.store.checkSecondFactor(r.Context(), u.ID, r.FormValue("code"), s.clock())
	if err != nil {
		s.guard.Fail(r, u.Username, "two-factor codes")
		s.auditAs(r, u.Username, "login.2fa_failed", "")
		page("Invalid code. Try the current code from your app.")
		return
	}
	s.endMFA(w, r)
	detail := "two-factor"
	if usedRecovery {
		detail = "two-factor with a recovery code"
	}
	s.startSession(w, r, u, detail, r.FormValue("next"))
}

// endMFA deletes the cookie of the sign-in that waited for its second factor.
func (s *Server) endMFA(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: mfaCookie, Value: "", Path: "/login", MaxAge: -1, HttpOnly: true, Secure: s.guard.Secure(r), SameSite: http.SameSiteStrictMode}) // #nosec G124 -- Secure is set when the console is reached over HTTPS (guard.Secure); HttpOnly and SameSite are set
}

// startSession signs the user in and redirects to next, the console page
// the user came from (checked by safeNext), or to the dashboard.
func (s *Server) startSession(w http.ResponseWriter, r *http.Request, u User, how, next string) {
	if to, ok := s.openSession(w, r, u, how, next); ok {
		http.Redirect(w, r, to, http.StatusSeeOther) // #nosec G710 -- safeNext allows only paths on this console
	}
}

// startSessionPage is startSession for a sign-in that another site sent the
// browser back from (single sign-on). The session cookie is
// SameSite=Strict, and a browser leaves such a cookie out of every request
// of a redirect chain that began elsewhere: the page would show the sign-in
// again although the user is signed in (#201). A page of this console ends
// the chain, and opens the page itself.
func (s *Server) startSessionPage(w http.ResponseWriter, r *http.Request, u User, how, next string) {
	if to, ok := s.openSession(w, r, u, how, next); ok {
		s.continuePage(w, r, to)
	}
}

// continuePage ends a chain that another site began and opens to, a page of
// this console.
func (s *Server) continuePage(w http.ResponseWriter, r *http.Request, to string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	s.render(w, r, "login_continue", pageData{Title: "Sign in",
		Head: template.HTML(`<meta http-equiv="refresh" content="0;url=` + html.EscapeString(to) + `">`), // #nosec G203 -- a path on this console (safeNext), escaped
		Data: map[string]any{"To": to}})
}

// openSession signs the user in and returns the page to go to. When it
// fails it has answered the request.
func (s *Server) openSession(w http.ResponseWriter, r *http.Request, u User, how, next string) (string, bool) {
	s.guard.Success(r, u.Username)
	sess := s.sessionSettings(r.Context())
	tok, err := s.store.newSession(r.Context(), u, sess.Lifetime())
	if errors.Is(err, errSignInOver) {
		s.render(w, r, "login", pageData{Title: "Sign in", Error: err.Error()})
		return "", false
	}
	if err != nil {
		s.serverError(w, err)
		return "", false
	}
	s.auditAs(r, u.Username, "login", u.Source+", role "+u.Role+", "+how)
	s.signedInAt(r, u)
	http.SetCookie(w, &http.Cookie{ // #nosec G124 -- Secure is set when the console is reached over HTTPS (guard.Secure); HttpOnly and SameSite are set
		Name: sessionCookie, Value: tok, Path: "/", HttpOnly: true, Secure: s.guard.Secure(r),
		SameSite: http.SameSiteStrictMode, MaxAge: int(sess.Lifetime().Seconds()),
	})
	to := "/"
	if n := safeNext(next); n != "" {
		to = n
	}
	return to, true
}

func (s *Server) handleAccount2FA(w http.ResponseWriter, r *http.Request, user string) {
	me := currentUser(r)
	t, err := s.store.getTwoFactor(r.Context(), me.ID)
	if err != nil {
		s.serverError(w, err)
		return
	}
	data := map[string]any{"Enabled": t.Enabled, "CodesLeft": len(t.Codes),
		"Required": s.sessionSettings(r.Context()).mustUse2FA(me)}
	if t.Enabled {
		if err := s.factorData(r, data); err != nil {
			s.serverError(w, err)
			return
		}
	} else if err := setupData(r, me.Username, newTOTPSecret(), s.clock(), data); err != nil {
		s.serverError(w, err)
		return
	}
	s.render(w, r, "account2fa", pageData{Title: "Two-factor authentication", Nav: "account", User: user, Data: data})
}

func groupSecret(s string) string {
	var b strings.Builder
	for i, r := range s {
		if i > 0 && i%4 == 0 {
			b.WriteByte(' ')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func (s *Server) handleAccount2FAEnable(w http.ResponseWriter, r *http.Request, user string) {
	me := currentUser(r)
	if me.TwoFactor { // before anything is confirmed: M2 of the 0.83 review
		redirectErr(w, r, "/account/2fa", errOnAlready)
		return
	}
	secret, ok := setupSecret(r, s.clock())
	if !ok {
		redirectErr(w, r, "/account/2fa", errSetupAgain)
		return
	}
	// A mistake shows the same key again: the phone has it already.
	again := func(err error) {
		data := map[string]any{"Enabled": false, "Required": s.sessionSettings(r.Context()).mustUse2FA(me)}
		if e := setupData(r, me.Username, secret, s.clock(), data); e != nil {
			s.serverError(w, e)
			return
		}
		s.render(w, r, "account2fa", pageData{Title: "Two-factor authentication", Nav: "account", User: user, Error: err.Error(), Data: data})
	}
	if err := s.confirmEnrollment(r); err != nil {
		again(err)
		return
	}
	step, ok := totpVerify(secret, r.FormValue("code"), s.clock(), 0)
	if !ok {
		again(errNewCode)
		return
	}
	plain, hashed := newRecoveryCodes()
	if err := s.store.addApp(r.Context(), me.ID, sessionToken(r), factorName(r, "Authenticator app"), secret, step, hashed); err != nil {
		redirectErr(w, r, "/account/2fa", s.factorErr(err))
		return
	}
	s.auditDone(r, "account.2fa_enabled", "")
	s.mailFactorNotice(r, noticeOn, "")
	s.showNewCodes(w, r, user, plain, "Two-factor authentication is on.")
}

// showNewCodes shows the account page with recovery codes, the only time.
func (s *Server) showNewCodes(w http.ResponseWriter, r *http.Request, user string, plain []string, flash string) {
	data := map[string]any{"Enabled": true, "NewCodes": plain, "CodesLeft": len(plain), "Required": s.sessionSettings(r.Context()).mustUse2FA(currentUser(r))}
	if err := s.factorData(r, data); err != nil {
		s.serverError(w, err)
		return
	}
	s.render(w, r, "account2fa", pageData{Title: "Two-factor authentication", Nav: "account", User: user, Flash: flash, Data: data})
}

// handleAccount2FACodes makes new recovery codes. Each of them passes every
// confirmation, so it takes what adding an app takes (M4): with a code alone a
// stolen session that saw one code had ten lasting ones.
func (s *Server) handleAccount2FACodes(w http.ResponseWriter, r *http.Request, user string) {
	me := currentUser(r)
	release, err := s.confirmFactorChange(r)
	defer release()
	if err != nil {
		redirectErr(w, r, "/account/2fa", err)
		return
	}
	plain, hashed := newRecoveryCodes()
	if err := s.store.changeFactors(r.Context(), me.ID, sessionToken(r), func(tx pgx.Tx, _ []Factor) error {
		_, err := tx.Exec(r.Context(), `UPDATE users SET totp_recovery=$2 WHERE id=$1 AND totp_enabled`, me.ID, hashed)
		return err
	}); err != nil {
		redirectErr(w, r, "/account/2fa", s.factorErr(err))
		return
	}
	s.auditDone(r, "account.2fa_codes", "new recovery codes")
	s.mailFactorNotice(r, noticeCodes, "")
	s.showNewCodes(w, r, user, plain, "")
}

func (s *Server) handleAccount2FADisable(w http.ResponseWriter, r *http.Request, _ string) {
	me := currentUser(r)
	if s.sessionSettings(r.Context()).mustUse2FA(me) {
		redirectErr(w, r, "/account/2fa", errors.New("two-factor authentication is required for your account"))
		return
	}
	release, err := s.confirmFactorChange(r)
	defer release()
	if err != nil {
		redirectErr(w, r, "/account/2fa", err)
		return
	}
	if err := s.store.disableTwoFactor(r.Context(), me.ID, sessionToken(r)); err != nil {
		redirectErr(w, r, "/account/2fa", s.factorErr(err))
		return
	}
	s.auditDone(r, "account.2fa_disabled", "")
	s.mailFactorNotice(r, noticeOff, "")
	redirectMsg(w, r, "/account/2fa", "Two-factor authentication is off.")
}

func (s *Server) handleUser2FAReset(w http.ResponseWriter, r *http.Request, _ string) {
	u, ok := s.userFromPath(w, r)
	if !ok {
		return
	}
	if u.ID == currentUser(r).ID {
		// Without a code: a stolen session could reset it and enroll anew.
		redirectErr(w, r, fmt.Sprintf("/users/%d", u.ID), errOwn2FAReset)
		return
	}
	if err := s.confirmAdmin(r); err != nil {
		redirectErr(w, r, fmt.Sprintf("/users/%d", u.ID), err)
		return
	}
	if canApproveRole(u.Role) &&
		s.needsApproval(w, r, fmt.Sprintf("/users/%d", u.ID), "user.2fa_reset", u.ID, u.Username, nil) {
		return
	}
	if err := s.store.resetTwoFactorFor(r.Context(), u.ID); err != nil {
		s.serverError(w, err)
		return
	}
	s.audit(r, "user.2fa_reset", "%s", u.Username)
	if u.TwoFactor {
		s.mailFactorNoticeTo(&u, s.guard.ClientIP(r), noticeOff, "")
	}
	redirectMsg(w, r, fmt.Sprintf("/users/%d", u.ID), "Two-factor authentication reset; the user sets it up again at the next sign-in if required.")
}

// ResetTwoFactor turns off two-factor sign-in of a user from the server's
// command line: the way back for a last administrator who lost both the
// authenticator and the recovery codes. Whoever runs it has the server
// itself (database and secrets key), so it gives nothing away. The user is
// signed out everywhere, their API tokens are deleted, and the audit log
// records it.
func (s *Store) ResetTwoFactor(ctx context.Context, username string) error {
	var id int64
	if err := s.db.QueryRow(ctx, `SELECT id FROM users WHERE username=$1`, username).Scan(&id); err != nil {
		return fmt.Errorf("no user %q", username)
	}
	if err := s.resetTwoFactorFor(ctx, id); err != nil {
		return err
	}
	_, err := s.AppendAudit(ctx, "", "user.2fa_reset", fmt.Sprintf("%s (on the server's command line)", username), "command line")
	return err
}
