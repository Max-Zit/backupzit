package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"html/template"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

// CONNECT v1 (0.80): FullZit, the central console, gets its API tokens by a
// click of an administrator here instead of copied tokens. FullZit opens
// /connect in the administrator's browser, Allow sends the browser back with
// a code, and FullZit's server exchanges the code for the tokens (OAuth 2.0
// authorization code with PKCE, reduced to this one client). The same rules
// hold in all MaxZit products.
//
// The page is reached by a link anyone can make, so nothing in the link is
// believed: a wrong request gets an error page here and never a redirect, an
// address that is not connected yet must be typed by the administrator, and
// the code goes only to that address. Nothing changes before the exchange.

const (
	connectCallback = "/connect/callback"
	maxConnectName  = 60
	maxConnectURI   = 300
	// connectFormTTL is how long the page may stay open before Allow.
	connectFormTTL = 30 * time.Minute
	// connectFresh is how recent a single sign-on must be to confirm Allow
	// for an account without a password and without two-factor sign-in.
	connectFresh = 5 * time.Minute
)

// connectRequest is a checked request of a FullZit.
type connectRequest struct {
	Name        string // what the link calls itself: no proof of anything
	RedirectURI string // as sent; the exchange must repeat it
	Origin      string // of RedirectURI, in punycode
	State       string
	Challenge   string
	Actions     bool // access=read_act
}

var (
	connectState     = regexp.MustCompile(`^[A-Za-z0-9_-]{32,200}$`)
	connectChallenge = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	connectVerifier  = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)
	connectHost      = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)
	connectNumeric   = regexp.MustCompile(`(^|\.)([0-9]+|0x[0-9a-f]*)$`)
	connectPort      = regexp.MustCompile(`^[1-9][0-9]{0,4}$`)
)

// connectOrigin is the origin of an https address without a path: lower
// case, international names in punycode, no port 443. Its characters are
// safe in a header (Content-Security-Policy, Location). IPv6 addresses are
// refused: a Content-Security-Policy cannot name them, so the browser would
// not go back to such a FullZit.
func connectOrigin(host string) (string, bool) {
	name, port, hasPort := strings.Cut(host, ":")
	if hasPort {
		if n, err := strconv.Atoi(port); err != nil || !connectPort.MatchString(port) || n > 65535 {
			return "", false
		}
	}
	if strings.ContainsFunc(name, func(r rune) bool { return r >= utf8.RuneSelf }) {
		ascii, err := idna.Lookup.ToASCII(name)
		if err != nil {
			return "", false
		}
		name = ascii
	}
	name = strings.ToLower(name)
	if len(name) > 253 || !connectHost.MatchString(name) {
		return "", false
	}
	// "2130706433" and "0x7f.1" are IPv4 addresses to a browser: only the
	// usual form.
	if connectNumeric.MatchString(name) {
		if a, err := netip.ParseAddr(name); err != nil || !a.Is4() {
			return "", false
		}
	}
	if hasPort && port != "443" {
		name += ":" + port
	}
	return "https://" + name, true
}

// typedOrigin is the origin of an address an administrator typed: https://
// and a slash at the end may be there or not.
func typedOrigin(v string) (string, bool) {
	v = strings.TrimSpace(v)
	if len(v) >= 8 && strings.EqualFold(v[:8], "https://") {
		v = v[8:]
	}
	return connectOrigin(strings.TrimSuffix(v, "/"))
}

var errConnectRequest = errors.New("the link is not a valid FullZit request")

// parseConnect checks the query of /connect. bounced: the page has already
// loaded itself again (b=1, see handleConnect).
func parseConnect(rawQuery string) (c connectRequest, bounced bool, err error) {
	if len(rawQuery) > 4096 {
		return c, false, errConnectRequest
	}
	q, err := url.ParseQuery(rawQuery)
	if err != nil {
		return c, false, errConnectRequest
	}
	for k, v := range q {
		if len(v) != 1 || !slices.Contains([]string{"client", "v", "name", "redirect_uri", "state", "code_challenge", "access", "b"}, k) {
			return c, false, errConnectRequest // unknown or repeated
		}
	}
	if q.Has("b") && q.Get("b") != "1" {
		return c, false, errConnectRequest
	}
	c = connectRequest{Name: q.Get("name"), RedirectURI: q.Get("redirect_uri"), State: q.Get("state"), Challenge: q.Get("code_challenge"), Actions: q.Get("access") == "read_act"}
	u, uerr := url.Parse(c.RedirectURI)
	switch {
	case q.Get("client") != "fullzit", q.Get("v") != "1",
		q.Get("access") != "read" && q.Get("access") != "read_act",
		!connectState.MatchString(c.State), !connectChallenge.MatchString(c.Challenge),
		strings.TrimSpace(c.Name) == "", !utf8.ValidString(c.Name), utf8.RuneCountInString(c.Name) > maxConnectName, !noControlChars(c.Name),
		len(c.RedirectURI) > maxConnectURI, uerr != nil,
		// Put together again it must be the same: no user info, other path,
		// query, fragment or escapes.
		"https://"+u.Host+connectCallback != c.RedirectURI:
		return connectRequest{}, false, errConnectRequest
	}
	var ok bool
	if c.Origin, ok = connectOrigin(u.Host); !ok {
		return connectRequest{}, false, errConnectRequest
	}
	return c, q.Has("b"), nil
}

// query is the request as a query again, made from the checked values.
func (c connectRequest) query() string {
	access := "read"
	if c.Actions {
		access = "read_act"
	}
	return url.Values{"client": {"fullzit"}, "v": {"1"}, "name": {c.Name}, "redirect_uri": {c.RedirectURI}, "state": {c.State},
		"code_challenge": {c.Challenge}, "access": {access}}.Encode()
}

func (c connectRequest) address() string { return "/connect?" + c.query() }

// callback is the address of FullZit the browser goes back to.
func (c connectRequest) callback(key, value string) string {
	return c.Origin + connectCallback + "?" + url.Values{key: {value}, "state": {c.State}}.Encode()
}

// connectTicket signs a checked request for the form of one administrator:
// Allow works on this, not on what the form or the address says.
func connectTicket(c connectRequest, userID int64, until time.Time) string {
	payload := base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(userID, 10) + "\n" + strconv.FormatInt(until.Unix(), 10) + "\n" + c.query()))
	return payload + "." + connectSig(payload)
}

func connectSig(payload string) string {
	m := hmac.New(sha256.New, flashKey)
	m.Write([]byte("connect:" + payload))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func parseConnectTicket(ticket string, userID int64, now time.Time) (connectRequest, bool) {
	payload, sig, ok := strings.Cut(ticket, ".")
	if !ok || !hmac.Equal([]byte(sig), []byte(connectSig(payload))) {
		return connectRequest{}, false
	}
	b, err := base64.RawURLEncoding.DecodeString(payload)
	f := strings.SplitN(string(b), "\n", 3)
	if err != nil || len(f) != 3 || f[0] != strconv.FormatInt(userID, 10) {
		return connectRequest{}, false
	}
	if until, err := strconv.ParseInt(f[1], 10, 64); err != nil || now.Unix() > until {
		return connectRequest{}, false
	}
	c, _, err := parseConnect(f[2]) // all checks once more
	return c, err == nil
}

// ---- the page

// handleConnect serves GET /connect.
func (s *Server) handleConnect(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	c, bounced, err := parseConnect(r.URL.RawQuery)
	if err != nil {
		s.connectMessage(w, r, http.StatusBadRequest, "This link does not work", "It is not a valid request of a FullZit. Nothing was changed. Start again in FullZit with “Connect”.")
		return
	}
	var left time.Duration
	if ck, err := r.Cookie(sessionCookie); err == nil && ck.Value != "" && len(ck.Value) <= 256 {
		left = s.store.sessionLeft(r.Context(), ck.Value, s.sessionSettings(r.Context()).Idle())
	}
	if left <= 0 && !bounced {
		// The session cookie is SameSite=Strict: a browser that comes from
		// FullZit's site does not send it. This page opens the same address
		// once more, now from here.
		again := c.address() + "&b=1"
		w.Header().Set("Referrer-Policy", "no-referrer")
		s.render(w, r, "connect_continue", pageData{Title: "Connect FullZit",
			Head: template.HTML(`<meta http-equiv="refresh" content="0;url=` + html.EscapeString(again) + `">`), // #nosec G203 -- a path on this console with a query encoded by url.Values, escaped
			Data: map[string]any{"Again": again}})
		return
	}
	if left <= 0 {
		http.Redirect(w, r, loginNext(c.address()), http.StatusSeeOther)
		return
	}
	// The page's own address without the marker: after a later sign-in it
	// starts over.
	r = r.Clone(r.Context())
	r.URL.RawQuery = c.query()
	s.ui(PermUsers, func(w http.ResponseWriter, r *http.Request, user string) {
		known, err := s.store.connectionByOrigin(r.Context(), c.Origin)
		if err != nil {
			s.serverError(w, err)
			return
		}
		s.audit(r, "connect.shown", "%s asks for %s, %s", c.Origin, connectRights(c.Actions, false), knownText(known))
		s.connectPage(w, r, user, http.StatusOK, c, known, connectForm{Actions: c.Actions, restoreRights: restoreRights{RestoreAsk: true}}, "")
	})(w, r)
}

// connectForm is what the administrator chose, to show it again after an
// error.
type connectForm struct {
	Address             string
	Actions, CreateJobs bool
	restoreRights
}

func (s *Server) connectPage(w http.ResponseWriter, r *http.Request, user string, code int, c connectRequest, known *FullZitConnection, f connectForm, msg string) {
	me := currentUser(r)
	data := map[string]any{"Req": c, "Known": known, "Form": f, "Action": c.address(), "Days": connectTokenDays(*me),
		"Ticket": connectTicket(c, me.ID, s.clock().Add(connectFormTTL))}
	if me.Source == "sso" && !me.TwoFactor {
		data["OwnSSO"] = known == nil && s.ssoIsAt(r, c.Origin)
		data["SignInAgain"] = !s.ssoConfirmed(r, connectFresh)
		data["SignIn"] = ssoConfirmURL(c.address())
	}
	// Chrome applies form-action to the redirect after a form as well: this
	// page alone may go to the FullZit that asks (connectOrigin made it safe
	// for a header).
	h := w.Header()
	h.Set("Content-Security-Policy", strings.Replace(h.Get("Content-Security-Policy"), "form-action 'self'", "form-action 'self' "+c.Origin, 1))
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	s.render(w, r, "connect", pageData{Title: "Connect FullZit", Nav: "settings", User: user, Error: msg, Data: data})
}

// connectMessage is a page with a fixed text and nothing to do.
func (s *Server) connectMessage(w http.ResponseWriter, r *http.Request, code int, heading, text string) {
	d := pageData{Title: "Connect FullZit", Data: map[string]any{"Heading": heading, "Text": text}}
	if me := currentUser(r); me != nil {
		d.User, d.Nav = me.Username, "settings"
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	s.render(w, r, "connect_message", d)
}

// handleConnectDecision serves POST /connect: Allow or Cancel.
func (s *Server) handleConnectDecision(w http.ResponseWriter, r *http.Request, user string) {
	ctx, me := r.Context(), currentUser(r)
	c, ok := parseConnectTicket(r.PostFormValue("request"), me.ID, s.clock())
	if !ok {
		s.audit(r, "connect.refused", "the form was changed, is of another user or too old")
		s.connectMessage(w, r, http.StatusBadRequest, "This page was open too long", "Nothing was changed. Start again in FullZit with “Connect”.")
		return
	}
	known, err := s.store.connectionByOrigin(ctx, c.Origin)
	if err != nil {
		s.serverError(w, err)
		return
	}
	f := connectForm{Address: clip(r.PostFormValue("address"), maxConnectURI), Actions: r.PostFormValue("actions") == "on", CreateJobs: r.PostFormValue("create_jobs") == "on",
		restoreRights: restoreRights{RestoreFiles: r.PostFormValue("restore_files") == "on", RestoreOther: r.PostFormValue("restore_other") == "on", RestoreAsk: r.PostFormValue("restore_free") != "on"}}
	typed, ok := typedOrigin(f.Address)
	right := known != nil || ok && typed == c.Origin
	switch r.PostFormValue("do") {
	case "cancel":
		s.audit(r, "connect.cancel", "%s, %s", c.Origin, knownText(known))
		if !right {
			// Not an address the administrator vouches for: the browser
			// stays here.
			s.connectMessage(w, r, http.StatusOK, "Cancelled", "Nothing was changed. You can close this page.")
			return
		}
		http.Redirect(w, r, c.callback("error", "access_denied"), http.StatusSeeOther) // #nosec G710 -- the origin is a connected FullZit or was typed by the administrator
		return
	case "allow":
	default:
		s.connectMessage(w, r, http.StatusBadRequest, "This link does not work", "Nothing was changed. Start again in FullZit with “Connect”.")
		return
	}
	refuse := func(code int, err error) {
		s.audit(r, "connect.refused", "%s, %s: %v", c.Origin, knownText(known), err)
		s.connectPage(w, r, user, code, c, known, f, err.Error())
	}
	if !right {
		refuse(http.StatusBadRequest, errors.New("This is not the address of the FullZit that asks. Do not allow it if you did not start this in your FullZit."))
		return
	}
	if f.CreateJobs && !f.Actions {
		refuse(http.StatusBadRequest, errors.New("Creating jobs needs “Carry out actions” as well."))
		return
	}
	if f.RestoreFiles && !f.Actions || f.RestoreOther && !f.RestoreFiles {
		refuse(http.StatusBadRequest, errors.New("Restoring files needs “Carry out actions” as well, and another computer needs “Restore files beside the original”."))
		return
	}
	if err := s.confirmConnect(r, c, known != nil); err != nil {
		refuse(http.StatusForbidden, err)
		return
	}
	// The password check of a directory account also updates its role.
	if u, err := s.store.GetUser(ctx, me.ID); err != nil || !s.mayConnect(ctx, u) {
		refuse(http.StatusForbidden, errors.New("Your account is not an administrator any more, or its directory could not be asked."))
		return
	}
	code, err := s.store.newConnectCode(ctx, connectAllow{UserID: me.ID, Origin: c.Origin, RedirectURI: c.RedirectURI, Challenge: c.Challenge, Actions: f.Actions, CreateJobs: f.CreateJobs, restoreRights: f.restoreRights})
	if err != nil {
		s.serverError(w, err)
		return
	}
	s.audit(r, "connect.allow", "%s, %s: %s", c.Origin, knownText(known), connectRights(f.Actions, f.CreateJobs)+f.audit())
	http.Redirect(w, r, c.callback("code", code), http.StatusSeeOther) // #nosec G710 -- the origin is a connected FullZit or was typed by the administrator
}

// confirmConnect makes the administrator prove who they are, like
// confirmAdmin; an account without a password and without two-factor sign-in
// by a confirming single sign-on of the last minutes. When the identity provider is the
// FullZit that asks and that one is not connected yet, its word does not
// count: it could approve itself.
func (s *Server) confirmConnect(r *http.Request, c connectRequest, known bool) error {
	me := currentUser(r)
	if me.Source != "sso" || me.TwoFactor {
		return s.confirmAdmin(r)
	}
	if !known && s.ssoIsAt(r, c.Origin) {
		return errors.New("This FullZit is also your single sign-on, so it cannot confirm itself. Sign in with a local administrator account.")
	}
	if !s.ssoConfirmed(r, connectFresh) {
		return errors.New("Sign in again through single sign-on, then allow within 5 minutes.")
	}
	return nil
}

// ssoIsAt tells whether the identity provider is on the host of origin
// (on any port). When that cannot be found out, it says yes.
func (s *Server) ssoIsAt(r *http.Request, origin string) bool {
	var at []string
	cfg := s.ssoSettings(r.Context())
	switch cfg.Protocol {
	case "oidc":
		oc, _, err := s.oidcConfig(r.Context(), cfg, r)
		if err != nil {
			return true
		}
		at = append(at, cfg.Issuer, oc.Endpoint.AuthURL, oc.Endpoint.TokenURL)
	case "saml":
		sp, err := s.serviceProvider(r.Context(), cfg, r)
		if err != nil {
			return true
		}
		at = append(at, cfg.MetadataURL, sp.IDPMetadata.EntityID)
		for _, d := range sp.IDPMetadata.IDPSSODescriptors {
			for _, e := range d.SingleSignOnServices {
				at = append(at, e.Location)
			}
		}
	}
	host := func(v string) string {
		u, err := url.Parse(v)
		if err != nil || u.Host == "" {
			return ""
		}
		o, _ := connectOrigin(u.Hostname())
		return o
	}
	want := host(origin)
	return slices.ContainsFunc(at, func(v string) bool { return host(v) == want })
}

// mayConnect tells whether u is an administrator the API would accept as the
// owner of a token now: enabled, still one in the directory, with two-factor
// sign-in when it is required.
func (s *Server) mayConnect(ctx context.Context, u User) bool {
	if !u.Can(string(PermUsers)) || s.tokenNeeds2FA(ctx, u) {
		return false
	}
	if u.Source == "ldap" {
		role, err := s.checkLDAPToken(ctx, u)
		return err == nil && roleCan(role, PermUsers)
	}
	return true
}

// audit names the rights to restore files for the audit log.
func (r restoreRights) audit() string {
	if !r.RestoreFiles {
		return ""
	}
	out := ", restore files into a new folder"
	if r.RestoreOther {
		out += ", also on another computer"
	}
	if !r.RestoreAsk {
		out += ", without asking an administrator each time"
	}
	return out
}

// connectRights names the rights for the audit log.
func connectRights(actions, createJobs bool) string {
	out := "read"
	if actions {
		out += ", actions"
	}
	if createJobs {
		out += ", create jobs from templates"
	}
	return out
}

func knownText(c *FullZitConnection) string {
	if c == nil {
		return "not connected before"
	}
	return "connected already"
}

// ---- the exchange, server to server

const (
	connectWrongMax    = 10
	connectWrongWindow = time.Minute
	connectWrongAddrs  = 10000
)

// connectLimiter counts wrong codes per address. It is separate from the
// sign-in protection on purpose: wrong codes must never block the sign-in.
type connectLimiter struct {
	mu sync.Mutex
	m  map[string]connectWrong
}

type connectWrong struct {
	since time.Time
	n     int
}

// take counts an attempt before it is checked (so that many at once cannot
// pass together) and returns how long to wait when there were too many.
func (l *connectLimiter) take(ip string, now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	x, ok := l.m[ip]
	if !ok || now.Sub(x.since) >= connectWrongWindow {
		x = connectWrong{since: now}
	}
	if x.n >= connectWrongMax {
		return x.since.Add(connectWrongWindow).Sub(now)
	}
	if !ok && len(l.m) >= connectWrongAddrs {
		for k, v := range l.m {
			if now.Sub(v.since) >= connectWrongWindow {
				delete(l.m, k)
			}
		}
		if len(l.m) >= connectWrongAddrs {
			l.m = nil // the codes are too long to guess: forgetting counts costs nothing
		}
	}
	if l.m == nil {
		l.m = map[string]connectWrong{}
	}
	x.n++
	l.m[ip] = x
	return 0
}

// give takes an attempt back that was not wrong.
func (l *connectLimiter) give(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if x, ok := l.m[ip]; ok && x.n > 0 {
		x.n--
		l.m[ip] = x
	}
}

// handleConnectVersion serves GET /api/v1/connect: this console can be
// connected with one click. No sign-in, nothing else in the answer.
func (s *Server) handleConnectVersion(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]int{"version": 1})
}

// handleConnectToken serves POST /api/v1/connect/token. Everything wrong
// gets the same answer.
func (s *Server) handleConnectToken(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ip := s.guard.ClientIP(r)
	if wait := s.connectWrong.take(ip, s.clock()); wait > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many wrong codes from this address"})
		return
	}
	g, instance, err := s.connectExchange(w, r)
	var wrong errConnectCode
	switch {
	case errors.As(err, &wrong):
		s.auditAs(r, g.Approver, "connect.refused", strings.TrimSpace(g.Origin+" exchange refused: "+err.Error()))
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "the code is not valid"})
		return
	case err != nil:
		s.connectWrong.give(ip)
		s.log.Error("connect: exchange", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	s.connectWrong.give(ip)
	what := "renewed"
	if g.New {
		what = "connected"
	}
	s.auditAs(r, g.Approver, "connect.exchange", fmt.Sprintf("%s %s: %s, until %s", g.Origin, what, connectRights(g.Actions, g.CreateJobs)+g.audit(), g.ExpiresAt.Format(time.DateOnly)))
	if g.New || g.Wider {
		s.noticeConnected(r.Context(), g, ip)
	}
	out := map[string]any{"product": "backupzit", "instance_id": instance, "read_token": g.ReadToken, "action_token": nil, "expires_at": g.ExpiresAt, "service": nil}
	if g.ActionToken != "" {
		out["action_token"] = g.ActionToken
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) connectExchange(w http.ResponseWriter, r *http.Request) (g connectGrant, instance string, err error) {
	ctx := r.Context()
	var in struct {
		Code        string `json:"code"`
		Verifier    string `json:"code_verifier"`
		RedirectURI string `json:"redirect_uri"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	dec.DisallowUnknownFields() // a public_key belongs to another product
	if dec.Decode(&in) != nil || !errors.Is(dec.Decode(&struct{}{}), io.EOF) {
		return g, "", errConnectCode("not a valid request")
	}
	if !connectChallenge.MatchString(in.Code) { // 32 bytes too
		return g, "", errConnectCode("unknown code")
	}
	u, err := s.store.connectCodeUser(ctx, in.Code)
	if errors.Is(err, ErrNotFound) {
		return g, "", errConnectCode("unknown code")
	} else if err != nil {
		return g, "", err
	}
	// Before the exchange, so that a failure here loses nothing.
	if instance, err = s.store.instanceID(ctx); err != nil {
		return g, "", err
	}
	if !connectVerifier.MatchString(in.Verifier) {
		in.Verifier = "" // matches no challenge, and uses the code up
	}
	g, err = s.store.exchangeConnectCode(ctx, u.ID, in.Code, in.Verifier, in.RedirectURI, s.mayConnect(ctx, u))
	if g.Approver == "" {
		g.Approver = u.Username
	}
	return g, instance, err
}

// noticeConnected tells the administrators that a new address was connected:
// the recipients of the notifications and every other administrator with an
// email address.
func (s *Server) noticeConnected(ctx context.Context, g connectGrant, ip string) {
	var e EmailSettings
	if err := s.store.GetSetting(ctx, settingEmail, &e); err != nil || !e.Enabled || e.Host == "" {
		return
	}
	users, err := s.store.ListUsers(ctx)
	if err != nil {
		s.log.Error("connect: notice", "err", err)
	}
	to := slices.Clone(e.To)
	for _, u := range users {
		if u.Email != "" && u.Username != g.Approver && u.Can(string(PermUsers)) && !slices.ContainsFunc(to, func(a string) bool { return strings.EqualFold(a, u.Email) }) {
			to = append(to, u.Email)
		}
	}
	if len(to) == 0 {
		return
	}
	e.To = to
	l := notifyLanguage(e)
	rights := []string{l.T("Read")}
	if g.Actions {
		rights = append(rights, l.T("Carry out actions"))
	}
	if g.CreateJobs {
		rights = append(rights, l.T("Create jobs from job templates"))
	}
	if g.RestoreFiles {
		rights = append(rights, l.T("Restore files beside the original"))
		if g.RestoreOther {
			rights = append(rights, l.T("Restore files on another computer"))
		}
		if !g.RestoreAsk {
			rights = append(rights, l.T("Restore files without asking an administrator each time"))
		}
	}
	title := l.T("A FullZit was connected: %s", strings.TrimPrefix(g.Origin, "https://"))
	if g.Wider {
		title = l.T("A FullZit got more rights: %s", strings.TrimPrefix(g.Origin, "https://"))
	}
	subject := "[BackupZit] " + title
	body := l.T("%s allowed the FullZit at %s to use this console.", g.Approver, g.Origin) + "\n\n" +
		l.T("Rights:") + " " + strings.Join(rights, ", ") + "\n" +
		l.T("Address that fetched the tokens:") + " " + ip + "\n" +
		l.T("Valid until:") + " " + g.ExpiresAt.Local().Format(time.DateOnly) + "\n\n" +
		l.T("If you do not know this FullZit, end the connection in the console under Settings → FullZit connections and check that administrator's account.") + "\n" + s.ConsoleURL() + "/settings/fullzit\n"
	// FullZit waits for its answer: not for the mail server.
	go func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := sendMail(ctx, e, subject, body); err != nil {
			s.log.Error("email", "subject", subject, "err", err)
		}
	}()
}

// ---- end

// handleConnectEnd serves DELETE /api/v1/connect: FullZit gives its tokens
// back, with the connection's token for reading.
func (s *Server) handleConnectEnd(_ http.ResponseWriter, r *http.Request) (any, error) {
	c, _ := r.Context().Value(apiCallerKey).(apiCaller)
	if c.ConnectionID == nil {
		return nil, apiErr(http.StatusForbidden, "only the token for reading of a FullZit connection can end it")
	}
	origin, err := s.store.EndConnection(r.Context(), *c.ConnectionID)
	if err != nil {
		return nil, err
	}
	s.audit(r, "connect.end", "%s, by FullZit", origin)
	return map[string]bool{"ended": true}, nil
}

// handleConnectionEnd serves POST /settings/fullzit/{id}/end.
func (s *Server) handleConnectionEnd(w http.ResponseWriter, r *http.Request, _ string) {
	const back = "/settings/fullzit"
	id, _ := pathID(r)
	origin, err := s.store.EndConnection(r.Context(), id)
	if errors.Is(err, ErrNotFound) {
		redirectErr(w, r, back, errors.New("This connection has ended already."))
		return
	} else if err != nil {
		s.serverError(w, err)
		return
	}
	s.audit(r, "connect.end", "%s, in the console", origin)
	redirectMsg(w, r, back, "Connection ended. Its tokens no longer work.")
}
