package server

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
)

// EmailSettings configure notifications. Stored under settings key "email".
type EmailSettings struct {
	Enabled  bool     `json:"enabled"`
	Host     string   `json:"host"`
	Port     int      `json:"port"`
	Security string   `json:"security"` // "starttls", "tls" or "none"
	Username string   `json:"username,omitempty"`
	Password string   `json:"password,omitempty"`
	From     string   `json:"from"`
	To       []string `json:"to"`

	OnFailure bool `json:"on_failure"`
	OnWarning bool `json:"on_warning"`
	OnSuccess bool `json:"on_success"`
	// DailyReport sends a summary of the last 24 hours at DailyHour.
	DailyReport bool `json:"daily_report"`
	DailyHour   int  `json:"daily_hour"`
	// Language of emails, chat messages and reports (a console language
	// code; empty: English).
	Language string `json:"language,omitempty"`
}

const settingEmail = "email"
const settingDailySent = "daily_report_sent" // "2006-01-02" of the last report

// GetSetting loads a JSON setting into v; a missing key leaves v unchanged.
func (s *Store) GetSetting(ctx context.Context, key string, v any) error {
	var b []byte
	err := s.db.QueryRow(ctx, `SELECT value FROM settings WHERE key=$1`, key).Scan(&b)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if b, err = s.openSetting(key, b); err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// SetSetting stores v as JSON.
func (s *Store) SetSetting(ctx context.Context, key string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if b, err = s.sealSetting(key, b); err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `INSERT INTO settings(key, value, updated_at) VALUES($1,$2,now())
		ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value, updated_at=now()`, key, b)
	return err
}

// addSetting stores v under key only when the key has no value yet: of
// two callers that race, the first one's value stays.
func (s *Store) addSetting(ctx context.Context, key string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if b, err = s.sealSetting(key, b); err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `INSERT INTO settings(key, value, updated_at) VALUES($1,$2,now())
		ON CONFLICT (key) DO NOTHING`, key, b)
	return err
}

// Validate checks settings before they are saved or used.
func (e *EmailSettings) Validate() error {
	if !e.Enabled {
		return nil
	}
	e.Host = strings.TrimSpace(e.Host)
	e.From = strings.TrimSpace(e.From)
	if e.Host == "" || e.From == "" || len(e.To) == 0 {
		return errors.New("SMTP server, sender and at least one recipient are required")
	}
	if e.Port <= 0 || e.Port > 65535 {
		return errors.New("invalid SMTP port")
	}
	switch e.Security {
	case "starttls", "tls", "none":
	default:
		return fmt.Errorf("unknown security %q", e.Security)
	}
	if e.DailyHour < 0 || e.DailyHour > 23 {
		return errors.New("daily report hour must be 0-23")
	}
	for _, a := range append([]string{e.From}, e.To...) {
		if !strings.Contains(a, "@") || strings.ContainsAny(a, "\r\n<>,") {
			return fmt.Errorf("invalid email address %q", a)
		}
	}
	return nil
}

// sendMail delivers a plain text message.
// attachment is a file attached to an email.
type attachment struct {
	Name, ContentType string
	Data              []byte
}

func sendMail(ctx context.Context, e EmailSettings, subject, body string) error {
	return sendMailWith(ctx, e, subject, body, nil)
}

func sendMailWith(ctx context.Context, e EmailSettings, subject, body string, atts []attachment) error {
	return sendMailFull(ctx, e, subject, body, atts, nil)
}

// mailHeader is an extra header of a message (X-BackupZit-...).
type mailHeader struct{ Name, Value string }

// maxHeaderValue bounds an extra header value (in runes, before encoding).
const maxHeaderValue = 200

// headerLine renders an extra header. The values come from users (job
// names) and from agents (host names, untrusted): they are cut to
// maxHeaderValue runes and Q-encoded, which encodes every control
// character, so a line break can never start a header of its own.
func headerLine(h mailHeader) string {
	v := h.Value
	if r := []rune(v); len(r) > maxHeaderValue {
		v = string(r[:maxHeaderValue])
	}
	return h.Name + ": " + mime.QEncoding.Encode("utf-8", v) + "\r\n"
}

func sendMailFull(ctx context.Context, e EmailSettings, subject, body string, atts []attachment, extra []mailHeader) error {
	// Addresses go into message headers: whatever path they came from,
	// line breaks there would let them add headers of their own.
	for _, a := range append([]string{e.From}, e.To...) {
		if _, err := mail.ParseAddress(a); err != nil || strings.ContainsAny(a, "\r\n<>,") {
			return fmt.Errorf("invalid email address %q", a)
		}
	}
	addr := net.JoinHostPort(e.Host, strconv.Itoa(e.Port))
	d := net.Dialer{Timeout: 20 * time.Second}
	var conn net.Conn
	var err error
	if e.Security == "tls" {
		conn, err = tls.DialWithDialer(&d, "tcp", addr, &tls.Config{ServerName: e.Host, MinVersion: tls.VersionTLS12})
	} else {
		conn, err = d.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("connect to %s: %w", addr, err)
	}
	_ = conn.SetDeadline(time.Now().Add(60 * time.Second))
	c, err := smtp.NewClient(conn, e.Host)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("smtp: %w", err)
	}
	defer c.Close()
	if e.Security == "starttls" {
		if err := c.StartTLS(&tls.Config{ServerName: e.Host, MinVersion: tls.VersionTLS12}); err != nil {
			return fmt.Errorf("starttls: %w", err)
		}
	}
	if e.Username != "" {
		if err := c.Auth(smtp.PlainAuth("", e.Username, e.Password, e.Host)); err != nil {
			return fmt.Errorf("login: %w", err)
		}
	}
	if err := c.Mail(e.From); err != nil {
		return fmt.Errorf("sender rejected: %w", err)
	}
	for _, to := range e.To {
		if err := c.Rcpt(to); err != nil {
			return fmt.Errorf("recipient %s rejected: %w", to, err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	var id [12]byte
	rand.Read(id[:])
	hdr := fmt.Sprintf("From: BackupZit <%s>\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMessage-ID: <%s@backupzit>\r\nMIME-Version: 1.0\r\n",
		e.From, strings.Join(e.To, ", "), mime.QEncoding.Encode("utf-8", subject), time.Now().Format(time.RFC1123Z), hex.EncodeToString(id[:]))
	for _, h := range extra {
		hdr += headerLine(h)
	}
	text := strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\n", "\r\n")
	msg := hdr + "Content-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n" + text
	if len(atts) > 0 {
		boundary := "bz-" + hex.EncodeToString(id[:])
		var b strings.Builder
		b.WriteString(hdr + "Content-Type: multipart/mixed; boundary=\"" + boundary + "\"\r\n\r\n")
		b.WriteString("--" + boundary + "\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n" + text + "\r\n")
		clean := strings.NewReplacer("\"", "", "\r", "", "\n", "")
		for _, a := range atts {
			b.WriteString("--" + boundary + "\r\nContent-Type: " + clean.Replace(a.ContentType) + "\r\nContent-Transfer-Encoding: base64\r\n" +
				"Content-Disposition: " + attachmentDisposition(a.Name) + "\r\n\r\n")
			enc := base64.StdEncoding.EncodeToString(a.Data)
			for len(enc) > 76 {
				b.WriteString(enc[:76] + "\r\n")
				enc = enc[76:]
			}
			b.WriteString(enc + "\r\n")
		}
		b.WriteString("--" + boundary + "--\r\n")
		msg = b.String()
	}
	if _, err := w.Write([]byte(msg)); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	// The server accepted the message with the end of DATA: a failing QUIT
	// must not count as an error, or the mail is sent again on every pass.
	_ = c.Quit()
	return nil
}

// attachmentDisposition names an attached file. Headers are ASCII: a name
// with other letters (a tag in a report's file name) is encoded as in RFC
// 2231, like the names of downloads.
func attachmentDisposition(name string) string {
	name = strings.NewReplacer("\"", "", "\r", "", "\n", "").Replace(name)
	if strings.ContainsFunc(name, func(r rune) bool { return r > unicode.MaxASCII }) {
		if cd := mime.FormatMediaType("attachment", map[string]string{"filename": name}); cd != "" {
			return cd
		}
	}
	return `attachment; filename="` + name + `"`
}

// Notifier sends run alerts and daily reports.
type Notifier struct {
	store     *Store
	log       *slog.Logger
	publicURL func() string
	mu        sync.Mutex // one pass at a time
	send      func(ctx context.Context, e EmailSettings, subject, body string) error
	sendWith  func(ctx context.Context, e EmailSettings, subject, body string, atts []attachment) error
	// sendRun sends a run alert with its X-BackupZit headers and, when its
	// job asks for it, the report of the run (runAttachments).
	sendRun func(ctx context.Context, e EmailSettings, subject, body string, atts []attachment, hdr []mailHeader) error
}

func NewNotifier(store *Store, log *slog.Logger, publicURL func() string) *Notifier {
	return &Notifier{store: store, log: log, publicURL: publicURL, send: sendMail, sendWith: sendMailWith,
		sendRun: func(ctx context.Context, e EmailSettings, subject, body string, atts []attachment, hdr []mailHeader) error {
			return sendMailFull(ctx, e, subject, body, atts, hdr)
		}}
}

func wants(e EmailSettings, status string) bool {
	switch status {
	case api.StatusFailed:
		return e.OnFailure
	case api.StatusWarning:
		return e.OnWarning
	case api.StatusSuccess:
		return e.OnSuccess
	}
	return false
}

// Pass sends alerts for finished runs that have not been handled yet, and
// the daily report when it is due.
func (n *Notifier) Pass(ctx context.Context, now time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()
	var e EmailSettings
	if err := n.store.GetSetting(ctx, settingEmail, &e); err != nil {
		n.log.Error("load email settings", "err", err)
		return
	}
	l := notifyLanguage(e)
	n.runAlerts(ctx, l, e, n.store.chatSettings(ctx))
	n.rpoAlerts(ctx, l, e, n.store.chatSettings(ctx), now)
	n.leftoverAlerts(ctx, l, e, n.store.chatSettings(ctx), now)
	n.scheduleMissAlerts(ctx, l, e, n.store.chatSettings(ctx))
	n.copyStallAlerts(ctx, l, e, n.store.chatSettings(ctx))
	if e.Enabled {
		n.scheduledReports(ctx, l, e, now)
	}
	if e.Enabled && e.DailyReport && now.Hour() == e.DailyHour {
		var last string
		_ = n.store.GetSetting(ctx, settingDailySent, &last)
		today := now.Format("2006-01-02")
		if last != today {
			if err := n.dailyReport(ctx, l, e, now); err != nil {
				n.log.Error("daily report", "err", err)
			} else {
				_ = n.store.SetSetting(ctx, settingDailySent, today)
			}
		}
	}
}

func (n *Notifier) runAlerts(ctx context.Context, l *language, e EmailSettings, chat ChatSettings) {
	// Runs whose chat alerts are still due come first: a backlog of emails
	// waiting for a broken mail server must not hold them back.
	rows, err := n.store.db.Query(ctx, `SELECT id, chat_notified FROM runs WHERE NOT notified AND finished_at IS NOT NULL
		ORDER BY chat_notified, finished_at LIMIT 100`)
	if err != nil {
		n.log.Error("pending notifications", "err", err)
		return
	}
	type pending struct {
		ID       int64
		ChatSent bool
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (pending, error) {
		var p pending
		return p, r.Scan(&p.ID, &p.ChatSent)
	})
	if err != nil {
		return
	}
	mailBroken := false
	for _, p := range list {
		run, err := n.store.GetRun(ctx, p.ID)
		if err != nil {
			continue
		}
		mailDone := true
		if e.Enabled && (wants(e, run.Status) || (run.Anomaly != "" && e.OnFailure)) {
			if mailBroken {
				mailDone = false
			} else {
				subject, body := n.runMessage(l, run)
				if err := n.sendRun(ctx, e, subject, body, n.runAttachments(ctx, l, run), runHeaders(run)); err != nil {
					// Retried on the next pass; no more mail this pass, so a
					// broken mail server is not hammered. Chat goes on.
					n.log.Warn("send run notification", "run", p.ID, "err", err)
					mailBroken, mailDone = true, false
				} else {
					n.log.Info("notification sent", "run", p.ID, "status", run.Status)
				}
			}
		}
		// Chat and webhooks: once, best effort; a failing channel does not
		// hold back the others, later runs or the email.
		if !p.ChatSent {
			for _, c := range chat.Channels {
				if !c.wantsStatus(run.Status, run.Anomaly != "") {
					continue
				}
				if err := n.sendChat(ctx, l, c, run); err != nil {
					n.log.Warn("send chat notification", "run", p.ID, "channel", c.Name, "err", err)
				}
			}
			_, _ = n.store.db.Exec(ctx, `UPDATE runs SET chat_notified=true WHERE id=$1`, p.ID)
		}
		if mailDone {
			_, _ = n.store.db.Exec(ctx, `UPDATE runs SET notified=true WHERE id=$1`, p.ID)
		}
	}
}

func kindName(k string) string {
	return map[string]string{
		api.KindBackup: "Backup", api.KindRestore: "Restore", api.KindImageBackup: "Image backup",
		api.KindImageRestore: "Image restore", api.KindImageFileRestore: "File restore from image", api.KindVMBackup: "VM backup", api.KindVMRestore: "VM restore", api.KindAgentUpdate: "Agent update", api.KindAgentLog: "Agent log", api.KindAgentUninstall: "Agent uninstall", api.KindRepoCheck: "Data check", api.KindRepoRepair: "Data repair", api.KindRepoScan: "Find backups", api.KindTargetTest: "Connection test", api.KindSystemBackup: "System backup", api.KindSystemRestore: "System restore", api.KindVMFileRestore: "File restore from VM", api.KindVMInstant: "Instant VM recovery", api.KindVMInstantFinish: "Instant recovery finish", api.KindVMInstantDiscard: "Instant recovery discard", api.KindVMReplica: "Replication", api.KindVMReplicaStart: "Replica start", api.KindSQLBackup: "Database backup", api.KindSQLLog: "Database log backup", api.KindSQLRestore: "Database restore", api.KindM365Restore: "Restore into Microsoft 365",
		api.KindCopy: "Backup copy", api.KindVerify: "Restore test", api.KindLeftoverCleanup: "Leftover clean-up", api.KindRecover: "Recovery of an interrupted backup",
	}[k]
}

// maxMailGuests is how many guests of a VM backup a run email lists; the
// run page lists all of them.
const maxMailGuests = 50

func (n *Notifier) runMessage(l *language, r Run) (string, string) {
	job := ""
	if r.JobName != nil {
		job = " \"" + *r.JobName + "\""
	}
	kind := l.T(kindName(r.Kind))
	status := strings.ToUpper(l.T(r.Status))
	subject := "[BackupZit] " + l.T("%s %s%s on %s", status, kind, job, r.Hostname)
	var b strings.Builder
	if r.Anomaly != "" {
		subject = "[BackupZit] " + l.T("SUSPICIOUS %s%s on %s — possible ransomware or mass deletion", kind, job, r.Hostname)
		b.WriteString(l.T("WARNING: this backup looks unusual: %s.", r.Anomaly) + "\n\n")
		b.WriteString(l.T("Check the machine for ransomware or accidental mass deletion. Retention of this job is paused, so older backups are kept until you review it in the console.") + "\n\n")
	}
	b.WriteString(l.T("%s%s on %s finished with status %s.", kind, job, r.Hostname, status) + "\n\n")
	if r.StartedAt != nil {
		fmt.Fprintf(&b, "%s %s\n", l.T("Started:"), r.StartedAt.Local().Format("2006-01-02 15:04:05"))
	}
	if r.FinishedAt != nil {
		fmt.Fprintf(&b, "%s %s (%s)\n", l.T("Finished:"), r.FinishedAt.Local().Format("2006-01-02 15:04:05"), r.Duration())
	}
	if r.Message != "" {
		fmt.Fprintf(&b, "%s %s\n", l.T("Message:"), r.Message)
	}
	if errs := r.notifiedErrors(l.T(commandOutputNote)); len(errs) > 0 {
		b.WriteString("\n" + l.T("Errors (%d):", len(errs)) + "\n")
		for i, e := range errs {
			if i == 20 {
				b.WriteString("  " + l.T("... and %d more", len(errs)-20) + "\n")
				break
			}
			fmt.Fprintf(&b, "  %s\n", e)
		}
	}
	// VM backups and their copies name their guests (#107): "Backed up 6
	// guests" does not say which six, nor whether each was consistent.
	if d := vmDetails(r); d != nil {
		b.WriteString("\n" + l.T("Virtual machines and containers (%d):", len(d.Guests)) + "\n")
		for i, g := range d.Guests {
			if i == maxMailGuests {
				b.WriteString("  " + l.T("... and %d more", len(d.Guests)-maxMailGuests) + "\n")
				break
			}
			name := g.Name
			if g.Type == "qemu" || g.Type == "lxc" {
				name = strconv.Itoa(g.VMID) + " " + name
			}
			b.WriteString("  " + l.T("%s: %s, new data %s — %s", name, humanBytes(g.Size), humanBytes(g.Stored), g.Consistency) + "\n")
		}
	}
	if r.Kind == api.KindBackup && len(r.Stats) > 0 {
		var st repo.SnapshotStats
		if json.Unmarshal(r.Stats, &st) == nil && st.CloudOnlyFiles > 0 {
			b.WriteString("\n" + l.T("Only in the cloud, not backed up — files: %d (%s)", st.CloudOnlyFiles, humanBytes(st.CloudOnlyBytes)) + "\n")
			for i, f := range st.CloudOnly {
				if i == 20 {
					b.WriteString("  " + l.T("... and %d more", len(st.CloudOnly)-20) + "\n")
					break
				}
				fmt.Fprintf(&b, "  %s: %s\n", f.Path, l.T("%d files, %s", f.Files, humanBytes(f.Bytes)))
			}
		}
	}
	if u := n.publicURL(); u != "" {
		fmt.Fprintf(&b, "\n%s %s/runs/%d\n", l.T("Details:"), u, r.ID)
	}
	return subject, b.String()
}

func (n *Notifier) dailyReport(ctx context.Context, l *language, e EmailSettings, now time.Time) error {
	// All runs of the last 24 hours, selected in SQL: a busy console (log
	// backups every few minutes) has more than any fixed number of runs.
	since := now.Add(-24 * time.Hour)
	runs, err := n.store.ListRuns(ctx, RunFilter{Since: since, Limit: 1_000_000})
	if err != nil {
		return err
	}
	count := map[string]int{}
	var problems []Run
	for _, r := range runs {
		if r.QueuedAt.Before(since) {
			continue
		}
		count[r.Status]++
		if r.Status == api.StatusFailed || r.Status == api.StatusWarning {
			problems = append(problems, r)
		}
	}
	agents, err := n.store.ListAgents(ctx)
	if err != nil {
		return err
	}
	// Agents that count as missing by their own threshold (#84): an agent
	// that is not always on and away for less than its setting is no problem.
	var missing []string
	for _, a := range agents {
		if a.Missing(now) {
			name := a.Name()
			if a.LastSeen != nil {
				name += " (" + humanAge(l, now.Sub(*a.LastSeen)) + ")"
			}
			missing = append(missing, name)
		}
	}
	state := reportState(l, count[api.StatusFailed] > 0 || len(missing) > 0, count[api.StatusWarning] > 0)
	subject := "[BackupZit] " + l.T("Daily report %s: %s", now.Format("2006-01-02"), state)
	var b strings.Builder
	b.WriteString(l.T("Last 24 hours: %d successful, %d with warnings, %d failed, %d queued or running.",
		count[api.StatusSuccess], count[api.StatusWarning], count[api.StatusFailed], count[api.StatusQueued]+count[api.StatusRunning]) + "\n")
	if len(problems) > 0 {
		b.WriteString("\n" + l.T("Problems:") + "\n")
		for _, r := range problems {
			job := ""
			if r.JobName != nil {
				job = " \"" + *r.JobName + "\""
			}
			fmt.Fprintf(&b, "  %-7s %s\n", strings.ToUpper(l.T(r.Status)), l.T("%s%s on %s: %s", l.T(kindName(r.Kind)), job, r.Hostname, r.Message))
		}
	}
	if len(missing) > 0 {
		b.WriteString("\n" + l.T("Agents not seen for too long: %s", strings.Join(missing, ", ")) + "\n")
	}
	if u := n.publicURL(); u != "" {
		fmt.Fprintf(&b, "\n%s %s\n", l.T("Console:"), u)
	}
	return n.send(ctx, e, subject, b.String())
}

// reportState is the one-word state in report subjects.
func reportState(l *language, attention, warnings bool) string {
	switch {
	case attention:
		return l.T("ATTENTION")
	case warnings:
		return l.T("WARNINGS")
	}
	return l.T("OK")
}

// notifyLanguage is the language of emails, chat messages and reports.
func notifyLanguage(e EmailSettings) *language {
	if l := languageByCode(e.Language); l != nil {
		return l
	}
	return languages[0]
}

// runHeaders are the language-independent headers of a run alert, for mail
// filters: the subject is translated, these are not. A suspicious run is
// marked separately, so a filter on "success" cannot hide it.
func runHeaders(r Run) []mailHeader {
	h := []mailHeader{{"X-BackupZit-Status", r.Status}, {"X-BackupZit-Kind", r.Kind}, {"X-BackupZit-Run", strconv.FormatInt(r.ID, 10)}}
	if r.JobName != nil {
		h = append(h, mailHeader{"X-BackupZit-Job", *r.JobName})
	}
	host := r.ReportedHost
	if host == "" {
		host = r.Hostname
	}
	h = append(h, mailHeader{"X-BackupZit-Host", host}, mailHeader{"X-BackupZit-Agent", r.Hostname})
	if r.Anomaly != "" {
		h = append(h, mailHeader{"X-BackupZit-Suspicious", "yes"})
	}
	return h
}
