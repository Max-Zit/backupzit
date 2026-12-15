package server_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

func TestChatNotifications(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")

	var mu sync.Mutex
	got := map[string][]http.Header{}
	bodies := map[string][]string{}
	hook := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got[r.URL.Path] = append(got[r.URL.Path], r.Header.Clone())
		bodies[r.URL.Path] = append(bodies[r.URL.Path], string(b))
		mu.Unlock()
		if r.URL.Path == "/broken" {
			http.Error(w, "nope", http.StatusForbidden)
		}
	}))
	defer hook.Close()
	old := http.DefaultTransport
	http.DefaultTransport = hook.Client().Transport // trust the test certificate
	defer func() { http.DefaultTransport = old }()
	defer server.TrustChatTLS(hook.Client())()

	add := func(v url.Values) string {
		v.Set("action", "add")
		_, loc, _ := admin.do("POST", "/settings/chat", v)
		return loc
	}
	if loc := add(url.Values{"name": {"x"}, "kind": {"slack"}, "url": {"http://insecure.example/hook"}}); !strings.Contains(loc, "err=") {
		t.Error("plain http Slack URL accepted")
	}
	add(url.Values{"name": {"#backups"}, "kind": {"slack"}, "url": {hook.URL + "/slack"}, "on_failure": {"on"}})
	add(url.Values{"name": {"IT team"}, "kind": {"teams"}, "url": {hook.URL + "/teams"}, "on_failure": {"on"}, "on_success": {"on"}})
	add(url.Values{"name": {"tickets"}, "kind": {"webhook"}, "url": {hook.URL + "/hook"}, "secret": {"s3cret"}, "on_failure": {"on"}, "on_warning": {"on"}})
	add(url.Values{"name": {"broken"}, "kind": {"webhook"}, "url": {hook.URL + "/broken"}, "on_failure": {"on"}})
	if _, _, body := admin.do("GET", "/settings/chat", nil); !strings.Contains(body, "#backups") || !strings.Contains(body, "Microsoft Teams") || !strings.Contains(body, "(signed)") || strings.Contains(body, hook.URL) {
		t.Error("settings page lacks the channels or shows the secret URLs")
	}

	// A failed backup goes to every channel that wants failures.
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	cfg, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test")
	if err != nil {
		t.Fatal(err)
	}
	_ = cfg
	agents, _ := e.store.ListAgents(ctx)
	target, _ := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	jobID, _ := e.store.CreateJob(ctx, server.Job{AgentID: agents[0].ID, TargetID: target, Name: "docs", Paths: []string{t.TempDir()}})
	runID, _ := e.store.QueueBackup(ctx, jobID, "manual")
	e.store.ClaimRun(ctx, agents[0].ID)
	e.store.FinishRun(ctx, agents[0].ID, runID, api.RunResult{Status: api.StatusFailed, Message: "disk <full>", Stats: json.RawMessage(`{"files":12,"bytes":4096,"bytes_read":2048,"bytes_stored":1024}`)})
	n := server.NewNotifier(e.store, slog.New(slog.NewTextHandler(io.Discard, nil)), func() string { return "https://backup.example" })
	n.Pass(ctx, time.Date(2026, 10, 2, 10, 0, 0, 0, time.Local))
	n.Pass(ctx, time.Date(2026, 10, 2, 10, 1, 0, 0, time.Local)) // not sent twice

	mu.Lock()

	var slack struct{ Text string }
	if len(bodies["/slack"]) == 1 {
		json.Unmarshal([]byte(bodies["/slack"][0]), &slack)
	}
	if !strings.Contains(slack.Text, "FAILED") || !strings.Contains(slack.Text, "disk &lt;full&gt;") || !strings.Contains(slack.Text, "<https://backup.example/runs/") {
		t.Errorf("slack: %v", bodies["/slack"])
	}
	if len(bodies["/teams"]) != 1 || !strings.Contains(bodies["/teams"][0], "AdaptiveCard") || !strings.Contains(bodies["/teams"][0], "Open in BackupZit") {
		t.Errorf("teams: %v", bodies["/teams"])
	}
	if len(bodies["/hook"]) != 1 {
		t.Fatalf("webhook: %v", bodies["/hook"])
	}
	var ev map[string]any
	json.Unmarshal([]byte(bodies["/hook"][0]), &ev)
	if ev["event"] != "run.finished" || ev["status"] != "failed" || ev["job"] != "docs" || ev["kind"] != "backup" ||
		ev["files"] != 12.0 || ev["bytes"] != 4096.0 || ev["bytes_read"] != 2048.0 || ev["bytes_stored"] != 1024.0 || ev["agent_id"] == nil || ev["duration_s"] == nil {
		t.Errorf("webhook event: %v", ev)
	}
	m := hmac.New(sha256.New, []byte("s3cret"))
	m.Write([]byte(bodies["/hook"][0]))
	if sig := got["/hook"][0].Get("X-BackupZit-Signature"); sig != "sha256="+hex.EncodeToString(m.Sum(nil)) {
		t.Errorf("signature %q", sig)
	}
	if len(bodies["/broken"]) != 1 {
		t.Errorf("broken channel called %d times", len(bodies["/broken"]))
	}
	mu.Unlock()

	// Notifications use the language chosen in the email settings.
	if _, loc, _ := admin.do("POST", "/settings/email", url.Values{"action": {"save"}, "language": {"sr"}, "port": {"587"}, "security": {"starttls"}}); strings.Contains(loc, "err=") {
		t.Fatalf("save email settings: %s", loc)
	}
	var es server.EmailSettings
	e.store.GetSetting(ctx, "email", &es)
	if es.Language != "sr" {
		t.Fatalf("language %q stored", es.Language)
	}
	runID, _ = e.store.QueueBackup(ctx, jobID, "manual")
	e.store.ClaimRun(ctx, agents[0].ID)
	e.store.FinishRun(ctx, agents[0].ID, runID, api.RunResult{Status: api.StatusFailed, Message: "disk full"})
	n.Pass(ctx, time.Date(2026, 10, 2, 11, 0, 0, 0, time.Local))
	mu.Lock()
	if len(bodies["/teams"]) != 2 || !strings.Contains(bodies["/teams"][1], "Otvori u BackupZit-u") || !strings.Contains(bodies["/teams"][1], `\"docs\" na `) {
		t.Errorf("teams in Serbian: %v", bodies["/teams"][1:])
	}
	mu.Unlock()

	// M-23 (0.55): a mail server that fails does not hold back chat; the
	// email is retried, the chat message is not sent twice.
	es.Enabled, es.Host, es.Port, es.From, es.To, es.OnFailure = true, "127.0.0.1", 1, "backup@example.com", []string{"it@example.com"}, true
	if err := e.store.SetSetting(ctx, "email", es); err != nil {
		t.Fatal(err)
	}
	runID, _ = e.store.QueueBackup(ctx, jobID, "manual")
	e.store.ClaimRun(ctx, agents[0].ID)
	e.store.FinishRun(ctx, agents[0].ID, runID, api.RunResult{Status: api.StatusFailed, Message: "disk full again"})
	n.Pass(ctx, time.Date(2026, 10, 2, 12, 0, 0, 0, time.Local))
	n.Pass(ctx, time.Date(2026, 10, 2, 12, 1, 0, 0, time.Local))
	mu.Lock()
	if len(bodies["/teams"]) != 3 {
		t.Errorf("teams messages with a broken mail server: %d, want 3", len(bodies["/teams"]))
	}
	mu.Unlock()
	var notified bool
	e.pool.QueryRow(ctx, `SELECT notified FROM runs WHERE id=$1`, runID).Scan(&notified)
	if notified {
		t.Error("the run counts as notified although its email was not sent")
	}
}

// #178: Discord, ntfy, Gotify and Telegram channels through the settings
// page: each type takes its own fields, tokens are never shown back,
// Send test reaches each service, and a failing test names no token.
func TestNativeChatChannels(t *testing.T) {
	e := setup(t)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")

	var mu sync.Mutex
	got := map[string]http.Header{}
	bodies := map[string]string{}
	hook := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got[r.URL.Path], bodies[r.URL.Path] = r.Header.Clone(), string(b)
		mu.Unlock()
		if strings.Contains(r.URL.Path, "failBotToken") {
			http.Error(w, `{"ok":false,"description":"Unauthorized"}`, http.StatusUnauthorized)
		}
	}))
	defer hook.Close()
	defer server.TrustChatTLS(hook.Client())()
	defer server.UseTelegramAPI(hook.URL)()

	bot := "123456789" + ":" + "AAH-secretBotToken_abcdefghijklmnop" // made up; split so secret scanners skip it
	badBot := "987654321" + ":" + "AAH-failBotToken_abcdefghijklmnopq"
	add := func(v url.Values) string {
		v.Set("action", "add")
		v.Set("on_failure", "on")
		_, loc, _ := admin.do("POST", "/settings/chat", v)
		return loc
	}
	for name, v := range map[string]url.Values{
		"discord":  {"kind": {"discord"}, "url": {hook.URL + "/api/webhooks/1/discordsecret"}},
		"ntfy":     {"kind": {"ntfy"}, "server_url": {hook.URL + "/ntfy"}, "topic": {"backups"}, "ntfy_token": {"tk_ntfysecret"}, "url": {"https://ignored.example"}},
		"gotify":   {"kind": {"gotify"}, "server_url": {hook.URL}, "gotify_token": {"Agotifysecret"}},
		"telegram": {"kind": {"telegram"}, "bot_token": {bot}, "chat_id": {"-1001234567890"}},
		"tgfail":   {"kind": {"telegram"}, "bot_token": {badBot}, "chat_id": {"42"}},
	} {
		v.Set("name", name)
		if loc := add(v); strings.Contains(loc, "err=") {
			t.Fatalf("add %s: %s", name, loc)
		}
	}
	if loc := add(url.Values{"name": {"x"}, "kind": {"telegram"}, "bot_token": {"1:x/../../y"}, "chat_id": {"1"}}); !strings.Contains(loc, "err=") {
		t.Error("bad bot token accepted")
	}
	if loc := add(url.Values{"name": {"x"}, "kind": {"discord"}, "url": {"http://discord.example/api/webhooks/1/x"}}); !strings.Contains(loc, "err=") {
		t.Error("plain http Discord URL accepted")
	}
	_, _, page := admin.do("GET", "/settings/chat", nil)
	for _, s := range []string{"discordsecret", "tk_ntfysecret", "Agotifysecret", "secretBotToken", "failBotToken", hook.URL} {
		if strings.Contains(page, s) {
			t.Errorf("settings page shows %q", s)
		}
	}
	for _, s := range []string{"Discord", "ntfy", "Gotify", "Telegram", `data-showfor="kind=telegram"`} {
		if !strings.Contains(page, s) {
			t.Errorf("settings page lacks %q", s)
		}
	}
	var cs server.ChatSettings
	if err := e.store.GetSetting(e.ctx, "chat_channels", &cs); err != nil || len(cs.Channels) != 5 {
		t.Fatalf("channels %+v %v", cs.Channels, err)
	}
	for _, c := range cs.Channels {
		if c.Kind == "ntfy" && (c.URL != hook.URL+"/ntfy" || c.Topic != "backups" || c.Token != "tk_ntfysecret") {
			t.Errorf("ntfy stored %+v", c)
		}
		if c.Kind == "telegram" && c.URL != "" {
			t.Errorf("telegram keeps a URL %+v", c)
		}
	}
	var raw string
	e.pool.QueryRow(e.ctx, `SELECT value::text FROM settings WHERE key='chat_channels'`).Scan(&raw)
	if strings.Contains(raw, "tk_ntfysecret") || strings.Contains(raw, "secretBotToken") {
		t.Error("tokens are stored in plain text")
	}

	for _, c := range cs.Channels {
		_, loc, _ := admin.do("POST", "/settings/chat", url.Values{"action": {"test"}, "id": {c.ID}})
		if c.Name == "tgfail" {
			if !strings.Contains(loc, "err=") || strings.Contains(loc, "failBotToken") || strings.Contains(loc, "987654321") {
				t.Errorf("failing test: %s", loc)
			}
			continue
		}
		if !strings.Contains(loc, "msg=") {
			t.Errorf("test %s: %s", c.Name, loc)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(bodies["/api/webhooks/1/discordsecret"], `"embeds"`) ||
		got["/ntfy/"].Get("Authorization") != "Bearer tk_ntfysecret" ||
		got["/message"].Get("X-Gotify-Key") != "Agotifysecret" ||
		!strings.Contains(bodies["/bot"+bot+"/sendMessage"], `"parse_mode":"HTML"`) {
		t.Errorf("test messages: %v %v", got, bodies)
	}
}
