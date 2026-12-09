package server

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Session end (#153): every signed-in page carries how long its session
// lasts without further activity (data-session-left on <body>). app.js
// shows the sign-in page as soon as that time is over, so no backup data
// stays on the screen of an unattended browser, and comes back to the same
// page after the sign-in (data-session-next → /login?next=).
//
// The page asks the console only when its own timer runs out, and asks
// GET /session/left, which never counts as a failed sign-in and never
// extends the session: another tab may have kept the session alive, then
// the timer is set again. Tabs also tell each other about a newer end (and
// a sign-out) through localStorage, so they rarely need to ask at all.

// nextCookie carries the page to come back to through single sign-on.
const nextCookie = "bz_next"

// maxNext caps the length of a return path.
const maxNext = 2048

// safeNext returns p when it is a page on this console to go to after
// signing in, otherwise "": a path (one leading slash, no "//", no
// backslash, no scheme, no control characters, see localPath), not a
// sign-in or sign-out page (no loop), not too long. "/" is "" as well: the
// dashboard is where a sign-in goes anyway.
func safeNext(p string) string {
	if p == "/" || len(p) > maxNext || !localPath(p) {
		return ""
	}
	path, _, _ := strings.Cut(p, "?")
	path, _, _ = strings.Cut(path, "#")
	if path == "/login" || strings.HasPrefix(path, "/login/") || path == "/logout" || strings.HasPrefix(path, "/session/") {
		return ""
	}
	return p
}

// returnPath is the page to come back to after signing in again: for a
// page that was loaded (GET) its own path and query, without a signed
// message so it does not show again; for a page shown after a form was
// sent, the page the form was on.
func returnPath(r *http.Request) string {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return safeNext(refererPath(r))
	}
	p := r.URL.Path
	if r.URL.RawQuery != "" {
		q := r.URL.Query()
		if q.Has("sig") {
			q.Del("msg")
			q.Del("err")
			q.Del("sig")
			if enc := q.Encode(); enc != "" {
				p += "?" + enc
			}
		} else {
			p += "?" + r.URL.RawQuery
		}
	}
	return safeNext(p)
}

// loginURL is the sign-in page that comes back to the requested page.
func loginURL(r *http.Request) string {
	return loginNext(returnPath(r))
}

// loginNext is the sign-in page that goes on to next after signing in.
func loginNext(next string) string {
	if next = safeNext(next); next == "" {
		return "/login"
	}
	return "/login?" + url.Values{"next": {next}}.Encode()
}

// handleSessionLeft tells a signed-in page how many milliseconds its
// session still lasts without activity: {"left": 0} when it has ended (or
// there is none). It answers 200 either way and does not touch the
// sign-in counters, so a page whose session ended is not taken for a
// guessing attacker. It only reads the session: asking is not activity.
func (s *Server) handleSessionLeft(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	var left int64
	if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" && len(c.Value) <= 256 {
		left = s.store.sessionLeft(r.Context(), c.Value, s.sessionSettings(r.Context()).Idle()).Milliseconds()
	}
	_, _ = w.Write([]byte(`{"left":` + strconv.FormatInt(left, 10) + "}"))
}

// setNextCookie keeps the page to come back to while the user signs in
// through single sign-on (the identity provider's answer arrives without
// it). Like the sign-in state cookie, it must reach the SAML answer.
func (s *Server) setNextCookie(w http.ResponseWriter, r *http.Request, next string) {
	if next = safeNext(next); next == "" {
		return
	}
	ss := http.SameSiteLaxMode
	if s.guard.Secure(r) {
		ss = http.SameSiteNoneMode
	}
	http.SetCookie(w, &http.Cookie{Name: nextCookie, Value: url.QueryEscape(next), Path: "/login/sso", MaxAge: 600, HttpOnly: true, // #nosec G124 -- Secure is set when the console is reached over HTTPS (guard.Secure); HttpOnly and SameSite are set
		Secure: s.guard.Secure(r), SameSite: ss})
}

// takeNextCookie reads and clears the page kept by setNextCookie.
func (s *Server) takeNextCookie(w http.ResponseWriter, r *http.Request) string {
	c, err := r.Cookie(nextCookie)
	if err != nil {
		return ""
	}
	http.SetCookie(w, &http.Cookie{Name: nextCookie, Value: "", Path: "/login/sso", MaxAge: -1, HttpOnly: true, Secure: s.guard.Secure(r), SameSite: http.SameSiteLaxMode}) // #nosec G124 -- Secure is set when the console is reached over HTTPS (guard.Secure); HttpOnly and SameSite are set
	next, err := url.QueryUnescape(c.Value)
	if err != nil {
		return ""
	}
	return safeNext(next)
}
