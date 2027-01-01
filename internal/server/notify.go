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
	"net/textproto"
	"slices"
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

// settingDailyUntil is when the period of the last daily report ended: the
// next one goes on from there, so that no run is counted twice or left out.
const settingDailyUntil = "daily_report_until"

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
		if !validMailAddress(a) {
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

// validMailAddress reports whether a is a plain email address. Addresses go
// into message headers: line breaks there would let them add headers of
// their own.
func validMailAddress(a string) bool {
	p, err := mail.ParseAddress(a)
	return err == nil && p.Address == a && !strings.ContainsAny(a, "\r\n<>,")
}

// refusedRecipient is an address the mail server did not take a message for.
type refusedRecipient struct {
	Address, Reason string
	At              time.Time
}

// refusedMail is what the mail server refused since the console started, by
// address, until it takes a message for it again: the email settings show it
// (C8).
var refusedMail = struct {
	sync.Mutex
	m map[string]refusedRecipient
}{m: map[string]refusedRecipient{}}

// forgetRefusedRecipients empties refusedMail: the settings were changed.
func forgetRefusedRecipients() {
	refusedMail.Lock()
	defer refusedMail.Unlock()
	clear(refusedMail.m)
}

// refusedRecipients lists refusedMail, sorted by address.
func refusedRecipients() []refusedRecipient {
	refusedMail.Lock()
	defer refusedMail.Unlock()
	out := make([]refusedRecipient, 0, len(refusedMail.m))
	for _, r := range refusedMail.m {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b refusedRecipient) int { return strings.Compare(a.Address, b.Address) })
	return out
}

// sendMailFull sends a message to the recipients the mail server takes. One
// that is refused does not keep the others from getting it (C8): it is
// logged and remembered.
func sendMailFull(ctx context.Context, e EmailSettings, subject, body string, atts []attachment, extra []mailHeader) error {
	_, err := sendMailTo(ctx, e, subject, body, atts, extra)
	return err
}

// sendMailTo is sendMailFull that tells which recipients were refused.
func sendMailTo(ctx context.Context, e EmailSettings, subject, body string, atts []attachment, extra []mailHeader) (refused []refusedRecipient, err error) {
	if !validMailAddress(e.From) {
		return nil, fmt.Errorf("invalid email address %q", e.From)
	}
	var to, accepted []string
	for _, a := range e.To {
		if validMailAddress(a) {
			to = append(to, a)
		} else {
			refused = append(refused, refusedRecipient{clipName(a, 254), "invalid email address", time.Now()})
		}
	}
	if len(to) > 0 {
		var no []refusedRecipient
		accepted, no, err = deliverMail(ctx, e, to, subject, body, atts, extra)
		refused = append(refused, no...)
	}
	refusedMail.Lock()
	for _, a := range accepted {
		delete(refusedMail.m, a)
	}
	for _, r := range refused {
		refusedMail.m[r.Address] = r
		slog.Warn("email: recipient refused", "address", r.Address, "err", r.Reason, "subject", subject)
	}
	refusedMail.Unlock()
	if err == nil && len(accepted) == 0 {
		err = errors.New("no recipient")
		if len(refused) > 0 {
			err = fmt.Errorf("recipient %s rejected: %s", refused[0].Address, refused[0].Reason)
		}
	}
	return refused, err
}

// deliverMail hands a message to the mail server for the (valid) addresses
// to, and tells which of them it took.
func deliverMail(ctx context.Context, e EmailSettings, to []string, subject, body string, atts []attachment, extra []mailHeader) (accepted []string, refused []refusedRecipient, err error) {
	addr := net.JoinHostPort(e.Host, strconv.Itoa(e.Port))
	d := net.Dialer{Timeout: 20 * time.Second}
	var conn net.Conn
	if e.Security == "tls" {
		conn, err = tls.DialWithDialer(&d, "tcp", addr, &tls.Config{ServerName: e.Host, MinVersion: tls.VersionTLS12})
	} else {
		conn, err = d.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("connect to %s: %w", addr, err)
	}
	_ = conn.SetDeadline(time.Now().Add(60 * time.Second))
	c, err := smtp.NewClient(conn, e.Host)
	if err != nil {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("smtp: %w", err)
	}
	defer c.Close()
	if e.Security == "starttls" {
		if err := c.StartTLS(&tls.Config{ServerName: e.Host, MinVersion: tls.VersionTLS12}); err != nil {
			return nil, nil, fmt.Errorf("starttls: %w", err)
		}
	}
	if e.Username != "" {
		if err := c.Auth(smtp.PlainAuth("", e.Username, e.Password, e.Host)); err != nil {
			return nil, nil, fmt.Errorf("login: %w", err)
		}
	}
	if err := c.Mail(e.From); err != nil {
		return nil, nil, fmt.Errorf("sender rejected: %w", err)
	}
	for _, a := range to {
		if err := c.Rcpt(a); err != nil {
			refused = append(refused, refusedRecipient{a, clipName(err.Error(), 300), time.Now()})
		} else {
			accepted = append(accepted, a)
		}
	}
	if len(accepted) == 0 {
		return nil, refused, nil
	}
	w, err := c.Data()
	if err != nil {
		return nil, refused, err
	}
	var id [12]byte
	rand.Read(id[:])
	hdr := fmt.Sprintf("From: BackupZit <%s>\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMessage-ID: <%s@backupzit>\r\nMIME-Version: 1.0\r\n",
		e.From, strings.Join(accepted, ", "), mime.QEncoding.Encode("utf-8", subject), time.Now().Format(time.RFC1123Z), hex.EncodeToString(id[:]))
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
		return nil, refused, err
	}
	if err := w.Close(); err != nil {
		var te *textproto.Error
		if errors.As(err, &te) && te.Code >= 500 {
			err = messageRefusedError{err}
		}
		return nil, refused, err
	}
	// The server accepted the message with the end of DATA: a failing QUIT
	// must not count as an error, or the mail is sent again on every pass.
	_ = c.Quit()
	return accepted, refused, nil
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
	chatFailed time.Time // since when the chat channels cannot be read
	store      *Store
	log        *slog.Logger
	publicURL  func() string
	mu         sync.Mutex // one pass of alerts at a time
	// leftoverTold is when the leftovers of an agent were last notified.
	leftoverTold map[int64]time.Time
	reportMu     sync.Mutex // one pass of reports at a time
	send         func(ctx context.Context, e EmailSettings, subject, body string) error
	sendWith     func(ctx context.Context, e EmailSettings, subject, body string, atts []attachment) error
	// sendRun sends a run alert with its X-BackupZit headers and, when its
	// job asks for it, the report of the run (runAttachments).
	sendRun func(ctx context.Context, e EmailSettings, subject, body string, atts []attachment, hdr []mailHeader) error
	// refusedRuns are the runs whose mail the server refused (runAlerts).
	refusedRuns map[int64]refusedRun
	// unreadRuns are the runs the database could not hand out (runAlerts).
	unreadRuns map[int64]refusedRun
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

// Pass sends the alerts and the reports that are due.
func (n *Notifier) Pass(ctx context.Context, now time.Time) {
	n.Alerts(ctx, now)
	n.Reports(ctx, now)
}

// Alerts sends alerts for finished runs that have not been handled yet.
func (n *Notifier) Alerts(ctx context.Context, now time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()
	var e EmailSettings
	if err := n.store.GetSetting(ctx, settingEmail, &e); err != nil {
		n.log.Error("load email settings", "err", err)
		return
	}
	chat, err := n.store.readChatSettings(ctx)
	if err != nil {
		n.log.Error("load the chat channels", "err", err)
		if n.chatFailed.IsZero() {
			n.chatFailed = now
		}
		if now.Sub(n.chatFailed) < 10*time.Minute {
			return // nothing is marked as sent; the next round tries again
		}
		// It stays so: the emails must not wait for it.
	} else {
		n.chatFailed = time.Time{}
	}
	l := notifyLanguage(e)
	n.runAlerts(ctx, l, e, chat)
	n.rpoAlerts(ctx, l, e, chat, now)
	n.leftoverAlerts(ctx, l, e, chat, now)
	n.sizeAlerts(ctx, l, e, chat, now)
	n.scheduleMissAlerts(ctx, l, e, chat)
	n.copyStallAlerts(ctx, l, e, chat)
}

// Reports sends the scheduled reports and the daily one when they are due. It
// does not hold up the alerts: a report of many runs takes its time.
func (n *Notifier) Reports(ctx context.Context, now time.Time) {
	n.reportMu.Lock()
	defer n.reportMu.Unlock()
	var e EmailSettings
	if err := n.store.GetSetting(ctx, settingEmail, &e); err != nil {
		n.log.Error("load email settings", "err", err)
		return
	}
	if !e.Enabled {
		return
	}
	l := notifyLanguage(e)
	n.scheduledReports(ctx, l, e, now)
	if e.DailyReport && now.Hour() == e.DailyHour {
		var last string
		_ = n.store.GetSetting(ctx, settingDailySent, &last)
		today := now.Format("2006-01-02")
		if last != today {
			if err := n.dailyReport(ctx, l, e, now); err != nil {
				n.log.Error("daily report", "err", err)
			} else {
				_ = n.store.SetSetting(ctx, settingDailySent, today)
				_ = n.store.SetSetting(ctx, settingDailyUntil, dailyUntil(now))
			}
		}
	}
}

// messageRefusedError: the mail server took the connection, the sender and a
// recipient, but not this message (too large, taken for spam). Others may
// still go out.
type messageRefusedError struct{ error }

func (e messageRefusedError) Unwrap() error { return e.error }

// refusedRun is a run whose mail the server refused: it is tried again
// after a growing pause and does not hold up the others.
type refusedRun struct {
	tries int
	next  time.Time
}

// waitingRuns are the runs whose mail is not to be tried yet.
func (n *Notifier) waitingRuns(now time.Time) []int64 { return waiting(n.refusedRuns, now) }

func waiting(runs map[int64]refusedRun, now time.Time) []int64 {
	out := []int64{}
	for id, r := range runs {
		if now.Before(r.next) {
			out = append(out, id)
		}
	}
	return out
}

func (n *Notifier) noteRefusedRun(id int64, now time.Time) { postpone(&n.refusedRuns, id, now) }

func postpone(runs *map[int64]refusedRun, id int64, now time.Time) {
	if *runs == nil {
		*runs = map[int64]refusedRun{}
	}
	r := (*runs)[id]
	r.tries++
	r.next = now.Add(min(time.Minute<<min(r.tries, 10), 12*time.Hour))
	(*runs)[id] = r
}

// repeatedLocalFailure tells whether run is one more failure of a job started
// on its computer, within an hour of the last one: the first was reported, and
// a computer that fails again and again must not bury the alerts of others.
func (s *Store) repeatedLocalFailure(ctx context.Context, run Run) bool {
	if run.Trigger != localTrigger || run.Status != api.StatusFailed || run.JobID == nil {
		return false
	}
	var again bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM runs a JOIN runs b ON b.id=$2 WHERE a.job_id=$1 AND a.id<b.id
		AND a.trigger=$3 AND a.status='failed' AND a.finished_at > b.finished_at - interval '1 hour')`, *run.JobID, run.ID, localTrigger).Scan(&again)
	return err == nil && again
}

func (n *Notifier) runAlerts(ctx context.Context, l *language, e EmailSettings, chat ChatSettings) {
	// Runs whose chat alerts are still due come first: a backlog of emails
	// waiting for a broken mail server must not hold them back.
	rows, err := n.store.db.Query(ctx, `SELECT id, chat_notified FROM runs WHERE NOT notified AND finished_at IS NOT NULL
		AND NOT (chat_notified AND id = ANY($1)) AND NOT id = ANY($2) ORDER BY chat_notified, finished_at LIMIT 100`,
		n.waitingRuns(time.Now()), waiting(n.unreadRuns, time.Now()))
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
			// Tried again later: a run that cannot be read must not take the
			// place of the others (at most 100 a pass).
			if ctx.Err() == nil {
				n.log.Error("read a run to notify about", "run", p.ID, "err", err)
				postpone(&n.unreadRuns, p.ID, time.Now())
			}
			continue
		}
		delete(n.unreadRuns, p.ID)
		mailDone := true
		repeated := n.store.repeatedLocalFailure(ctx, run)
		if !repeated && e.Enabled && (wants(e, run.Status) || (run.Anomaly != "" && e.OnFailure)) {
			if mailBroken {
				mailDone = false
			} else {
				subject, body := n.runMessage(l, run)
				if err := n.sendRun(ctx, e, subject, body, n.runAttachments(ctx, l, run), runHeaders(run)); err != nil {
					// Retried on the next pass; no more mail this pass, so a
					// broken mail server is not hammered. Chat goes on.
					n.log.Warn("send run notification", "run", p.ID, "err", err)
					mailDone = false
					if errors.As(err, new(messageRefusedError)) {
						n.noteRefusedRun(p.ID, time.Now()) // only this message
					} else {
						mailBroken = true
					}
				} else {
					n.log.Info("notification sent", "run", p.ID, "status", run.Status)
				}
			}
		}
		// Chat and webhooks: once, best effort; a failing channel does not
		// hold back the others, later runs or the email.
		if !p.ChatSent {
			for _, c := range chat.Channels {
				if repeated || !c.wantsStatus(run.Status, run.Anomaly != "") {
					continue
				}
				if err := n.sendChat(ctx, l, c, run); err != nil {
					n.log.Warn("send chat notification", "run", p.ID, "channel", c.Name, "err", err)
				}
			}
			_, _ = n.store.db.Exec(ctx, `UPDATE runs SET chat_notified=true WHERE id=$1`, p.ID)
		}
		if mailDone {
			delete(n.refusedRuns, p.ID)
			_, _ = n.store.db.Exec(ctx, `UPDATE runs SET notified=true WHERE id=$1`, p.ID)
		}
	}
}

func kindName(k string) string {
	return map[string]string{
		api.KindBackup: "Backup", api.KindRestore: "Restore", api.KindImageBackup: "Image backup",
		api.KindImageRestore: "Image restore", api.KindImageFileRestore: "File restore from image", api.KindVMBackup: "VM backup", api.KindVMRestore: "VM restore", api.KindAgentUpdate: "Agent update", api.KindAgentLog: "Agent log", api.KindAgentUninstall: "Agent uninstall", api.KindRepoCheck: "Data check", api.KindRepoRepair: "Data repair", api.KindRepoScan: "Find existing backups", api.KindTargetTest: "Connection test", api.KindSystemBackup: "System backup", api.KindSystemRestore: "System restore", api.KindVMFileRestore: "File restore from VM", api.KindVMInstant: "Instant VM recovery", api.KindVMInstantFinish: "Instant recovery finish", api.KindVMInstantDiscard: "Instant recovery discard", api.KindVMReplica: "Replication", api.KindVMReplicaStart: "Replica start", api.KindSQLBackup: "Database backup", api.KindSQLLog: "Database log backup", api.KindSQLRestore: "Database restore", api.KindM365Restore: "Restore into Microsoft 365",
		api.KindCopy: "Backup copy", api.KindVerify: "Restore test", api.KindLeftoverCleanup: "Leftover clean-up", api.KindRecover: "Recovery of an interrupted backup",
	}[k]
}

// maxDailyProblems is how many problems the daily report lists, and
// maxMailLine how long each message in it may be: the console shows all.
const (
	maxDailyProblems = 200
	maxMailLine      = 2 << 10
)

func clipMail(s string) string {
	if len(s) > maxMailLine {
		return clip(s, maxMailLine) + "…"
	}
	return s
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
		if r.AnomalyAck { // the job only warns (#231)
			b.WriteString(l.T("Check the machine for ransomware or accidental mass deletion soon. This job only warns: its retention goes on and removes older backups as usual.") + "\n\n")
		} else {
			b.WriteString(l.T("Check the machine for ransomware or accidental mass deletion. Retention of this job is paused, so older backups are kept until you review it in the console.") + "\n\n")
		}
	}
	b.WriteString(l.T("%s%s on %s finished with status %s.", kind, job, r.Hostname, status) + "\n\n")
	if r.StartedAt != nil {
		fmt.Fprintf(&b, "%s %s\n", l.T("Started:"), r.StartedAt.Local().Format("2006-01-02 15:04:05"))
	}
	if r.FinishedAt != nil {
		fmt.Fprintf(&b, "%s %s (%s)\n", l.T("Finished:"), r.FinishedAt.Local().Format("2006-01-02 15:04:05"), r.Duration())
	}
	if r.Message != "" {
		fmt.Fprintf(&b, "%s %s\n", l.T("Message:"), clip(r.Message, maxResultMessage))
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
			// In a copy it is what the backup added at the source.
			if g.New != nil && r.Kind != api.KindCopy {
				b.WriteString("  " + l.T("%s: disks %s, used %s, new data stored %s — %s", name, humanBytes(g.Size), humanBytes(g.Stored), humanBytes(*g.New), g.Consistency) + "\n")
			} else {
				b.WriteString("  " + l.T("%s: disks %s, used %s — %s", name, humanBytes(g.Size), humanBytes(g.Stored), g.Consistency) + "\n")
			}
		}
		var st runStats
		if json.Unmarshal(r.Stats, &st) == nil {
			b.WriteString(l.T("New data stored by this run: %s", humanBytes(st.BytesStored)) + "\n")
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

// dailyUntil is the end of the period of a daily report sent at now. The last
// minute is left to the next one: a result being stored just now carries a
// time before now, but is not there to be read yet.
func dailyUntil(now time.Time) time.Time { return now.Add(-time.Minute) }

// maxDailyPeriod bounds a daily report after a time without any (the console
// or the report was off).
const maxDailyPeriod = 7 * 24 * time.Hour

func (n *Notifier) dailyReport(ctx context.Context, l *language, e EmailSettings, now time.Time) error {
	// The runs that finished since the last report (C9), counted in SQL: a
	// busy console (log backups every few minutes) has many.
	until := dailyUntil(now)
	var since time.Time
	if err := n.store.GetSetting(ctx, settingDailyUntil, &since); err != nil {
		return err
	}
	if since.IsZero() || since.After(until) || until.Sub(since) > maxDailyPeriod {
		since = until.Add(-24 * time.Hour)
	}
	count, problems, err := n.store.finishedRuns(ctx, since, until)
	if err != nil {
		return err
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
	figures := []any{count[api.StatusSuccess], count[api.StatusWarning], count[api.StatusFailed], count[api.StatusQueued] + count[api.StatusRunning]}
	if d := until.Sub(since) - 24*time.Hour; d.Abs() <= time.Hour {
		b.WriteString(l.T("Last 24 hours: %d successful, %d with warnings, %d failed, %d queued or running.", figures...) + "\n")
	} else {
		b.WriteString(l.T("Since the last report (%s): %d successful, %d with warnings, %d failed, %d queued or running.",
			append([]any{since.Local().Format("2006-01-02 15:04")}, figures...)...) + "\n")
	}
	if len(problems) > 0 {
		b.WriteString("\n" + l.T("Problems:") + "\n")
		for _, r := range problems {
			job := ""
			if r.JobName != nil {
				job = " \"" + *r.JobName + "\""
			}
			fmt.Fprintf(&b, "  %-7s %s\n", strings.ToUpper(l.T(r.Status)), l.T("%s%s on %s: %s", l.T(kindName(r.Kind)), job, r.Hostname, clipMail(r.Message)))
		}
		if more := count[api.StatusFailed] + count[api.StatusWarning] - len(problems); more > 0 {
			b.WriteString("  " + l.T("... and %d more", more) + "\n")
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

// finishedRuns counts the runs that finished in [from, to) by status, and
// those queued or running now, and returns the ones with problems, newest
// first and at most maxDailyProblems.
func (s *Store) finishedRuns(ctx context.Context, from, to time.Time) (count map[string]int, problems []Run, err error) {
	rows, err := s.db.Query(ctx, `SELECT status, count(*) FROM runs WHERE kind<>'vmware-probe'
		AND (finished_at >= $1 AND finished_at < $2 OR status IN ('queued','running')) GROUP BY status`, from, to)
	if err != nil {
		return nil, nil, err
	}
	count = map[string]int{}
	var status string
	var n int
	if _, err := pgx.ForEachRow(rows, []any{&status, &n}, func() error { count[status] = n; return nil }); err != nil {
		return nil, nil, err
	}
	// Only what the report shows, and as many as it lists: details and errors
	// of thousands of runs would fill the memory.
	if rows, err = s.db.Query(ctx, `SELECT r.id, `+agentNameSQL+`, COALESCE(j.name, NULLIF(r.job_name,'')), r.kind, r.status, r.message`+runFrom+`
		WHERE r.kind<>'vmware-probe' AND r.status IN ('failed','warning')
		AND r.finished_at >= $1 AND r.finished_at < $2 ORDER BY r.finished_at DESC, r.id DESC LIMIT $3`, from, to, maxDailyProblems); err != nil {
		return nil, nil, err
	}
	problems, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (r Run, err error) {
		err = row.Scan(&r.ID, &r.Hostname, &r.JobName, &r.Kind, &r.Status, &r.Message)
		return r, err
	})
	return count, problems, err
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
