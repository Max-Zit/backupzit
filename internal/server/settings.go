package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request, user string) {
	tab := r.PathValue("tab")
	switch tab {
	case "email", "chat", "security", "ldap", "sso", "tests", "certificate", "updates", "console", "network", "diagnostics", "fullzit":
	case "":
		http.Redirect(w, r, "/settings/email", http.StatusSeeOther)
		return
	default:
		http.NotFound(w, r)
		return
	}
	var e EmailSettings
	if err := s.store.GetSetting(r.Context(), settingEmail, &e); err != nil {
		s.serverError(w, err)
		return
	}
	if e.Port == 0 {
		e.Port, e.Security, e.OnFailure, e.OnWarning, e.DailyHour = 587, "starttls", true, true, 8
	}
	blocks, err := s.store.ListLoginBlocks(r.Context(), s.clock())
	if err != nil {
		s.serverError(w, err)
		return
	}
	var webInfo *CertInfo
	var webErr, webAddr string
	if s.web != nil {
		webInfo, webErr = s.web.status()
		webAddr = s.web.WebAddress()
	}
	var connections []FullZitConnection
	var pairs []RestorePair
	if tab == "fullzit" {
		if connections, err = s.store.ListConnections(r.Context()); err != nil {
			s.serverError(w, err)
			return
		}
		if pairs, err = s.store.listRestorePairs(r.Context()); err != nil {
			s.serverError(w, err)
			return
		}
	}
	s.render(w, r, "settings", pageData{Title: "Settings", Nav: "settings", User: user, Data: map[string]any{
		"Tab": tab, "Chat": s.store.chatSettings(r.Context()), "Tests": s.store.restoreTestSettings(r.Context()), "NeverChecked": s.neverCheckedJobs(r.Context(), tab), "SecretKeyID": s.store.SecretKeyID(), "Approvers": s.approvers(r.Context()), "SecretKeyFile": filepath.Join(filepath.Dir(s.DistDir), SecretKeyFile), "Email": e, "HasPassword": e.Password != "", "Sessions": s.sessionSettings(r.Context()),
		"Protection": s.guard.settings(r.Context()), "Blocks": blocks, "ClientIP": s.guard.ClientIP(r), "ProxyHint": s.unsetProxyHint(r.Context()),
		"LDAP": ldapForPage(r.Context(), s.store), "ADFilter": adUserFilter, "LDAPFilter": ldapUserFilter,
		"Cert": certForPage(s.certSettings(r.Context())), "CertInfo": webInfo, "CertErr": webErr, "WebAddress": webAddr, "ConsoleFingerprint": s.CertFingerprint, "Updates": s.updatePageData(r.Context()), "OS": s.osPageData(), "ConsoleBackup": s.consoleBackupPage(r.Context()), "Network": s.networkPageData(r.Context()), "WebAccess": s.webAccess(r.Context()), "WebPort": s.webPortActive(), "SSO": s.ssoPage(r), "AuditSyslog": s.auditSyslogSettings(r.Context()), "Diag": s.diagnosticsPage(r.Context()), "Connections": connections, "Pairs": pairs, "MailRefused": refusedRecipients(),
	}})
}

// emailFromForm reads the email form; an empty password keeps the stored one.
func (s *Server) emailFromForm(r *http.Request) (EmailSettings, error) {
	var old EmailSettings
	if err := s.store.GetSetting(r.Context(), settingEmail, &old); err != nil {
		return old, err
	}
	port, _ := strconv.Atoi(r.FormValue("port"))
	hour, _ := strconv.Atoi(r.FormValue("daily_hour"))
	e := EmailSettings{
		Enabled:     r.FormValue("enabled") == "on",
		Host:        r.FormValue("host"),
		Port:        port,
		Security:    r.FormValue("security"),
		Username:    strings.TrimSpace(r.FormValue("username")),
		Password:    r.FormValue("password"),
		From:        r.FormValue("from"),
		To:          splitAddrs(r.FormValue("to")),
		OnFailure:   r.FormValue("on_failure") == "on",
		OnWarning:   r.FormValue("on_warning") == "on",
		OnSuccess:   r.FormValue("on_success") == "on",
		DailyReport: r.FormValue("daily_report") == "on",
		DailyHour:   hour,
		Language:    r.FormValue("language"),
	}
	if languageByCode(e.Language) == nil {
		e.Language = ""
	}
	// The stored password only for the same account on the same server: a
	// stolen session must not send it to a server of its own (M-N5).
	if e.Password == "" && e.Username == old.Username && strings.EqualFold(strings.TrimSpace(e.Host), strings.TrimSpace(old.Host)) && e.Port == old.Port {
		e.Password = old.Password
	}
	return e, e.Validate()
}

// emailAudit is the audit entry of changed email settings: who gets the
// alerts now, and through which server (never the password).
func emailAudit(old, cur EmailSettings) string {
	out := fmt.Sprintf("email notifications enabled=%v", cur.Enabled)
	change := func(what, a, b string) {
		if a != b {
			out += fmt.Sprintf("; %s: %q → %q", what, a, b)
		}
	}
	change("recipients", strings.Join(old.To, ", "), strings.Join(cur.To, ", "))
	change("sender", old.From, cur.From)
	change("server", net.JoinHostPort(old.Host, strconv.Itoa(old.Port)), net.JoinHostPort(cur.Host, strconv.Itoa(cur.Port)))
	if old.Password != cur.Password || old.Username != cur.Username {
		out += "; account changed"
	}
	for _, x := range []struct {
		what     string
		old, cur bool
	}{{"failures", old.OnFailure, cur.OnFailure}, {"warnings", old.OnWarning, cur.OnWarning}, {"successes", old.OnSuccess, cur.OnSuccess}, {"daily report", old.DailyReport, cur.DailyReport}} {
		if x.old != x.cur {
			out += fmt.Sprintf("; %s %v → %v", x.what, x.old, x.cur)
		}
	}
	return out
}

// emailQuieter tells whether a change of the email settings may keep emails
// from somebody who gets them now: turned off, a recipient or a kind of
// result gone, another server, account or sender.
func emailQuieter(old, cur EmailSettings) bool {
	if !old.Enabled {
		return false
	}
	for _, a := range old.To {
		if !slices.ContainsFunc(cur.To, func(b string) bool { return strings.EqualFold(a, b) }) {
			return true
		}
	}
	return !cur.Enabled || !strings.EqualFold(old.Host, cur.Host) || old.Port != cur.Port || old.Security != cur.Security ||
		old.Username != cur.Username || old.Password != cur.Password || old.From != cur.From ||
		old.OnFailure && !cur.OnFailure || old.OnWarning && !cur.OnWarning || old.DailyReport && !cur.DailyReport
}

func splitAddrs(s string) []string {
	var out []string
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ';' || r == '\n' || r == ' ' }) {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

func (s *Server) handleSettingsEmail(w http.ResponseWriter, r *http.Request, _ string) {
	e, err := s.emailFromForm(r)
	if err != nil {
		redirectErr(w, r, "/settings/email", err)
		return
	}
	if r.FormValue("action") == "test" {
		if !e.Enabled {
			e.Enabled = true
			if err := e.Validate(); err != nil {
				redirectErr(w, r, "/settings/email", err)
				return
			}
		}
		ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
		defer cancel()
		l := notifyLanguage(e)
		body := l.T("This is a test message from BackupZit.") + "\n\n" + l.T("Email notifications are configured correctly.")
		refused, err := sendMailTo(ctx, e, "[BackupZit] "+l.T("Test message"), body, nil, nil)
		if err != nil {
			redirectErr(w, r, "/settings/email", errors.New("test email failed: "+err.Error()))
			return
		}
		if len(refused) > 0 {
			// The page lists them with the reasons.
			redirectErr(w, r, "/settings/email", errors.New("The mail server took the test email, but refused some of the recipients. Settings were not saved yet."))
			return
		}
		redirectMsg(w, r, "/settings/email", "Test email sent to "+strings.Join(e.To, ", ")+". Settings were not saved yet.")
		return
	}
	var before EmailSettings
	if err := s.store.GetSetting(r.Context(), settingEmail, &before); err != nil {
		s.serverError(w, err)
		return
	}
	// A stolen session must not silence the emails about approvals and
	// failed backups.
	if emailQuieter(before, e) {
		if err := s.confirmAdmin(r); err != nil {
			redirectErr(w, r, "/settings/email", err)
			return
		}
	}
	if err := s.store.SetSetting(r.Context(), settingEmail, e); err != nil {
		s.serverError(w, err)
		return
	}
	forgetRefusedRecipients()
	s.audit(r, "settings.email", "%s", emailAudit(before, e))
	redirectMsg(w, r, "/settings/email", "Settings saved.")
}
