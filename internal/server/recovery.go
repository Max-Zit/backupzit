package server

import (
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/max-zit/backupzit/internal/recovery"
)

// Recovery codes are enrollment tokens with a longer lifetime, meant to be
// stored on recovery media.
const recoveryTokenTTL = 30 * 24 * time.Hour

// LinuxRecoveryISO is the name of the Linux recovery ISO in each release.
const LinuxRecoveryISO = "backupzit-recovery-linux.iso"

func (s *Server) recoveryPage(w http.ResponseWriter, r *http.Request, user string, token string, exp time.Time) {
	s.recoveryPageWith(w, r, user, token, exp, "")
}

func (s *Server) recoveryPageWith(w http.ResponseWriter, r *http.Request, user string, token string, exp time.Time, errMsg string) {
	var isos []download
	for _, d := range s.downloads() {
		if strings.HasSuffix(strings.ToLower(d.Name), ".iso") {
			isos = append(isos, d)
		}
	}
	agents, err := s.store.ListAgents(r.Context())
	if err != nil {
		s.serverError(w, err)
		return
	}
	// Without a Linux recovery ISO here, offer the one published with the
	// release at the update source (GitHub by default).
	var online string
	hasLinux := false
	for _, d := range isos {
		hasLinux = hasLinux || strings.Contains(strings.ToLower(d.Name), "linux")
	}
	if src := s.updateSettings(r.Context()).Source; !hasLinux && (strings.HasPrefix(src, "https://") || strings.HasPrefix(src, "http://")) {
		online = strings.TrimRight(src, "/") + "/" + LinuxRecoveryISO
	}
	var rec []Agent
	for _, a := range agents {
		if a.Recovery {
			rec = append(rec, a)
		}
	}
	repos, err := s.store.recoveryRepos(r.Context())
	if err != nil {
		s.serverError(w, err)
		return
	}
	targets, err := s.store.ListTargets(r.Context())
	if err != nil {
		s.serverError(w, err)
		return
	}
	records, _ := s.store.loadAccessRecords(r.Context())
	// A fresh random passphrase to copy into the form; it is not kept.
	suggested, _ := recovery.GeneratePassphrase()
	s.render(w, r, "recovery", pageData{Title: "Recovery", Nav: "recovery", User: user, Error: errMsg, Data: map[string]any{
		"ISOs": isos, "Token": token, "Expires": exp, "ServerURL": s.publicURL(r),
		"Fingerprint": s.CertFingerprint, "Agents": rec, "OnlineISO": online,
		"Repos": repos, "AccessPackages": records, "StaleAccess": staleAccessPackages(requestLanguage(r), records, targets),
		"MinPassphrase": recovery.MinPassphraseLength, "MinPassphraseTwoKinds": recovery.MinPassphraseLengthTwoKinds,
		"MinPassphraseOneKind": recovery.MinPassphraseLengthOneKind, "SuggestedPassphrase": suggested,
	}})
}

// publicURL is how agents reach the console: PublicURL, or the host name
// the browser used with the agents' port. The page may be open on the web
// port (with another certificate), which agents must not use: they pin
// the certificate of the agents' port. A host name with characters that no
// host name has (quotes, a backslash, $, `, ;, spaces) is refused: ""
// (0.78 S5): the address goes into install scripts and enrollment codes.
func (s *Server) publicURL(r *http.Request) string {
	if s.PublicURL != "" {
		return s.PublicURL
	}
	if !safeConsoleAddress(r.Host) {
		return ""
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(r.Host); err == nil {
		host = h
	}
	if s.AgentPort == "" {
		return "https://" + r.Host // one listener (tests, --listen only)
	}
	return "https://" + net.JoinHostPort(strings.Trim(host, "[]"), s.AgentPort)
}

// safeConsoleAddress tells whether a console address (a host name from a
// request, a URL) is free of characters that no host name or URL of the
// console has but that mean something in a shell or PowerShell script:
// quotes, a backslash, $, `, ;, spaces and control characters.
func safeConsoleAddress(a string) bool {
	return !strings.ContainsFunc(a, func(c rune) bool {
		return strings.ContainsRune("'\"‘’‚‛“”„\\$`;", c) || c < ' ' || c == 0x7f || unicode.IsSpace(c)
	})
}

func (s *Server) handleRecovery(w http.ResponseWriter, r *http.Request, user string) {
	s.recoveryPage(w, r, user, "", time.Time{})
}

func (s *Server) handleRecoveryToken(w http.ResponseWriter, r *http.Request, user string) {
	if !s.stepUp(w, r, user, "Create recovery code", "A recovery code lets a machine started from the recovery media connect to this console for 30 days. Confirm that it is you.", "/recovery") {
		return
	}
	tok, exp, err := s.store.CreateRecoveryToken(r.Context(), recoveryTokenTTL)
	if err != nil {
		s.serverError(w, err)
		return
	}
	// The code itself is a secret and stays out of the log.
	s.audit(r, "recovery.code", "recovery code created, valid until %s", exp.UTC().Format(time.RFC3339))
	s.recoveryPage(w, r, user, tok, exp)
}

// handleRecoveryJSON returns recovery.json for the token posted in the
// form (tokens are never put into URLs).
func (s *Server) handleRecoveryJSON(w http.ResponseWriter, r *http.Request, _ string) {
	tok := strings.TrimSpace(r.FormValue("token"))
	if tok == "" {
		http.Error(w, "missing token", http.StatusBadRequest)
		return
	}
	b, _ := json.MarshalIndent(map[string]string{
		"server": s.publicURL(r), "token": tok, "fingerprint": s.CertFingerprint,
	}, "", "  ")
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", `attachment; filename="recovery.json"`)
	_, _ = w.Write(b)
}
