package server

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/max-zit/backupzit/internal/api"
)

// testBotToken is a made-up token in the BotFather shape, put together at run
// time so secret scanners do not take it for a real one.
var testBotToken = "123456789" + ":" + "AAH-secretBotToken_abcdefghijklmnop"

type capturedReq struct {
	path   string
	header http.Header
	body   map[string]any
}

func captureServer(t *testing.T, status int, answer string) (*httptest.Server, func() []capturedReq) {
	t.Helper()
	var mu sync.Mutex
	var got []capturedReq
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var v map[string]any
		if err := json.Unmarshal(b, &v); err != nil {
			t.Errorf("%s: body is not JSON: %s", r.URL.Path, b)
		}
		mu.Lock()
		got = append(got, capturedReq{r.URL.Path, r.Header.Clone(), v})
		mu.Unlock()
		w.WriteHeader(status)
		io.WriteString(w, answer)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []capturedReq {
		mu.Lock()
		defer mu.Unlock()
		out := got
		got = nil
		return out
	}
}

func useTelegramAPI(t *testing.T, u string) {
	old := telegramAPI
	telegramAPI = u
	t.Cleanup(func() { telegramAPI = old })
}

// #178: each native channel gets its own payload, chosen by the result,
// with agent text escaped for its format.
func TestNativeChatPayloads(t *testing.T) {
	srv, reqs := captureServer(t, http.StatusOK, `{"ok":true}`)
	useTelegramAPI(t, srv.URL)
	n := &Notifier{publicURL: func() string { return "https://console.example" }}
	l := languageByCode("en")
	job := `<b>Nightly</b> @everyone "q" [x](http://evil.example)`
	channels := []ChatChannel{
		{Name: "d", Kind: "discord", URL: srv.URL + "/api/webhooks/1/secretpath"},
		{Name: "n", Kind: "ntfy", URL: srv.URL + "/", Topic: "backups", Token: "tk_secretntfy"},
		{Name: "g", Kind: "gotify", URL: srv.URL + "/gotify", Token: "AgotifySecret"},
		{Name: "t", Kind: "telegram", Token: testBotToken, ChatID: "-1001234567890"},
	}
	for _, status := range []string{api.StatusSuccess, api.StatusWarning, api.StatusFailed} {
		run := Run{ID: 7, Kind: api.KindBackup, Status: status, Hostname: "srv<1>", JobName: &job,
			Message: "disk <full> @here <@123> https://evil.example *bold* & more"}
		for _, c := range channels {
			if err := n.sendChat(context.Background(), l, c, run); err != nil {
				t.Fatalf("%s %s: %v", c.Kind, status, err)
			}
		}
		got := reqs()
		if len(got) != 4 {
			t.Fatalf("%s: %d requests", status, len(got))
		}
		d, nt, g, tg := got[0], got[1], got[2], got[3]

		// Discord: an embed coloured by the result; no mention pings.
		if d.path != "/api/webhooks/1/secretpath" {
			t.Errorf("discord path %s", d.path)
		}
		am, _ := d.body["allowed_mentions"].(map[string]any)
		if p, ok := am["parse"].([]any); !ok || len(p) != 0 {
			t.Errorf("discord allowed_mentions %v", d.body["allowed_mentions"])
		}
		embeds, _ := d.body["embeds"].([]any)
		if len(embeds) != 1 {
			t.Fatalf("discord embeds %v", d.body)
		}
		e := embeds[0].(map[string]any)
		if int(e["color"].(float64)) != discordColors[status] {
			t.Errorf("discord colour %v for %s", e["color"], status)
		}
		if e["url"] != "https://console.example/runs/7" {
			t.Errorf("discord url %v", e["url"])
		}
		title, _ := e["title"].(string)
		desc, _ := e["description"].(string)
		for _, s := range []string{title, desc} {
			for _, bad := range []string{" @everyone", " @here", " <@123>", "[x](", "https://evil", "*bold*", "<b>"} {
				if strings.Contains(s, bad) {
					t.Errorf("discord text keeps %q: %s", bad, s)
				}
			}
		}
		if !strings.Contains(title, `\@everyone`) || !strings.Contains(title, `"q"`) || !strings.Contains(desc, `https\://evil.example`) {
			t.Errorf("discord title %q, description %q", title, desc)
		}

		// ntfy: JSON to the server root with the topic, priority and tag.
		wantPrio := map[string]float64{api.StatusSuccess: 2, api.StatusWarning: 3, api.StatusFailed: 4}[status]
		wantTag := map[string]string{api.StatusSuccess: "white_check_mark", api.StatusWarning: "warning", api.StatusFailed: "x"}[status]
		if nt.path != "/" || nt.header.Get("Authorization") != "Bearer tk_secretntfy" || nt.body["topic"] != "backups" ||
			nt.body["priority"] != wantPrio || nt.body["click"] != "https://console.example/runs/7" {
			t.Errorf("ntfy %s %v %v", nt.path, nt.header, nt.body)
		}
		if tags, _ := nt.body["tags"].([]any); len(tags) != 1 || tags[0] != wantTag {
			t.Errorf("ntfy tags %v", nt.body["tags"])
		}
		if !strings.Contains(nt.body["title"].(string), job) || !strings.Contains(nt.body["message"].(string), "disk <full>") {
			t.Errorf("ntfy text %v", nt.body)
		}

		// Gotify: /message with the application token in a header.
		wantG := map[string]float64{api.StatusSuccess: 2, api.StatusWarning: 5, api.StatusFailed: 8}[status]
		if g.path != "/gotify/message" || g.header.Get("X-Gotify-Key") != "AgotifySecret" || g.body["priority"] != wantG ||
			!strings.Contains(g.body["message"].(string), "https://console.example/runs/7") {
			t.Errorf("gotify %s %v %v", g.path, g.header, g.body)
		}

		// Telegram: escaped HTML; the only link is the console's.
		text, _ := tg.body["text"].(string)
		if tg.path != "/bot"+testBotToken+"/sendMessage" || tg.body["chat_id"] != "-1001234567890" || tg.body["parse_mode"] != "HTML" {
			t.Errorf("telegram %s %v", tg.path, tg.body)
		}
		if strings.Contains(text, "<b>Nightly</b>") || !strings.Contains(text, "&lt;b&gt;Nightly&lt;/b&gt;") || !strings.Contains(text, "&lt;full&gt;") ||
			!strings.Contains(text, "&#34;q&#34;") || !strings.Contains(text, "&amp; more") {
			t.Errorf("telegram text not escaped: %s", text)
		}
		if strings.Count(text, "<a ") != 1 || !strings.Contains(text, `<a href="https://console.example/runs/7">`) {
			t.Errorf("telegram links: %s", text)
		}
	}

	// Unusual backups: red, highest priority, the note as its own line.
	run := Run{ID: 8, Kind: api.KindBackup, Status: api.StatusSuccess, Hostname: "h", JobName: &job, Anomaly: "90 % of files changed @everyone"}
	for _, c := range channels {
		if err := n.sendChat(context.Background(), l, c, run); err != nil {
			t.Fatal(err)
		}
	}
	got := reqs()
	e := got[0].body["embeds"].([]any)[0].(map[string]any)
	if int(e["color"].(float64)) != discordColors[api.StatusFailed] || e["fields"] == nil {
		t.Errorf("discord unusual %v", e)
	}
	if got[1].body["priority"] != 5.0 || got[2].body["priority"] != 10.0 || !strings.Contains(got[3].body["text"].(string), "Unusual backup:") {
		t.Errorf("unusual: %v %v %v", got[1].body, got[2].body, got[3].body)
	}

	// Messages that are not about one run (sendChatText) too.
	for _, c := range channels {
		if err := n.sendChatText(context.Background(), l, c, "RPO missed: <x>", "no backup @everyone", "/jobs/3", nil); err != nil {
			t.Fatalf("%s text: %v", c.Kind, err)
		}
	}
	if got := reqs(); len(got) != 4 || !strings.Contains(got[3].body["text"].(string), "RPO missed: &lt;x&gt;") || got[1].body["click"] != "https://console.example/jobs/3" {
		t.Errorf("text messages: %v", got)
	}
}

// #178: no error carries a token or a webhook URL's key: not when the
// connection fails (*url.Error holds the whole URL) and not when the
// service answers with an error that repeats it.
func TestNativeChatErrorsHoldNoSecret(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := "http://" + ln.Addr().String()
	ln.Close()
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, "bad token "+r.URL.Path+" "+r.Header.Get("X-Gotify-Key")+r.Header.Get("Authorization"))
	}))
	defer echo.Close()
	n := &Notifier{publicURL: func() string { return "" }}
	l := languageByCode("en")
	job := "j"
	run := Run{ID: 1, Kind: api.KindBackup, Status: api.StatusFailed, Hostname: "h", JobName: &job}
	secrets := []string{testBotToken, "AAH-secretBotToken", "secretpath", "tk_secretntfy", "AgotifySecret", "slacksecret"}
	for _, base := range []string{dead, echo.URL} {
		useTelegramAPI(t, base)
		for _, c := range []ChatChannel{
			{Name: "d", Kind: "discord", URL: base + "/api/webhooks/1/secretpath"},
			{Name: "s", Kind: "slack", URL: base + "/services/T/B/slacksecret"},
			{Name: "n", Kind: "ntfy", URL: base, Topic: "t", Token: "tk_secretntfy"},
			{Name: "g", Kind: "gotify", URL: base, Token: "AgotifySecret"},
			{Name: "t", Kind: "telegram", Token: testBotToken, ChatID: "1"},
		} {
			err := n.sendChat(context.Background(), l, c, run)
			if err == nil {
				t.Fatalf("%s via %s: no error", c.Kind, base)
			}
			for _, s := range secrets {
				if strings.Contains(err.Error(), s) {
					t.Errorf("%s via %s: error holds %q: %v", c.Kind, base, s, err)
				}
			}
			// The host stays, so the error still says where it failed.
			if !strings.Contains(err.Error(), "127.0.0.1") && base == dead {
				t.Errorf("%s: error lost the host: %v", c.Kind, err)
			}
		}
	}
}

// #178: the new channels use the webhook client: the metadata service and
// other link-local addresses are refused (private and loopback addresses
// stay allowed, as for webhooks: the delivery test above posts to
// 127.0.0.1), and redirects are not followed.
func TestNativeChatSSRF(t *testing.T) {
	n := &Notifier{publicURL: func() string { return "" }}
	l := languageByCode("en")
	job := "j"
	run := Run{ID: 1, Kind: api.KindBackup, Status: api.StatusFailed, Hostname: "h", JobName: &job}
	for _, base := range []string{"http://169.254.169.254", "http://[fe80::1]:80"} {
		useTelegramAPI(t, base)
		for _, c := range []ChatChannel{
			{Name: "d", Kind: "discord", URL: base + "/latest/meta-data/"},
			{Name: "n", Kind: "ntfy", URL: base, Topic: "t"},
			{Name: "g", Kind: "gotify", URL: base, Token: "x"},
			{Name: "t", Kind: "telegram", Token: testBotToken, ChatID: "1"},
		} {
			ctx, cancel := context.WithTimeout(context.Background(), 5e9)
			err := n.sendChat(ctx, l, c, run)
			cancel()
			if err == nil || !strings.Contains(err.Error(), "link-local") {
				t.Errorf("%s to %s: %v", c.Kind, base, err)
			}
		}
	}
	var inner atomic.Int32
	internal := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { inner.Add(1) }))
	defer internal.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, internal.URL, http.StatusTemporaryRedirect)
	}))
	defer redir.Close()
	useTelegramAPI(t, redir.URL)
	for _, c := range []ChatChannel{
		{Name: "d", Kind: "discord", URL: redir.URL},
		{Name: "n", Kind: "ntfy", URL: redir.URL, Topic: "t"},
		{Name: "g", Kind: "gotify", URL: redir.URL, Token: "x"},
		{Name: "t", Kind: "telegram", Token: testBotToken, ChatID: "1"},
	} {
		if err := n.sendChat(context.Background(), l, c, run); err == nil || !strings.Contains(err.Error(), "307") {
			t.Errorf("%s redirect: %v", c.Kind, err)
		}
	}
	if inner.Load() != 0 {
		t.Error("a redirect was followed")
	}
}

func TestNativeChatValidate(t *testing.T) {
	for _, tc := range []struct {
		c  ChatChannel
		ok bool
	}{
		{ChatChannel{Name: "d", Kind: "discord", URL: "https://discord.com/api/webhooks/1/x"}, true},
		{ChatChannel{Name: "d", Kind: "discord", URL: "http://discord.com/api/webhooks/1/x"}, false},
		{ChatChannel{Name: "n", Kind: "ntfy", Topic: "backups"}, true},
		{ChatChannel{Name: "n", Kind: "ntfy", URL: "http://ntfy.lan:8080", Topic: "backups", Token: "tk_abc"}, true},
		{ChatChannel{Name: "n", Kind: "ntfy", Topic: "a/b"}, false},
		{ChatChannel{Name: "n", Kind: "ntfy", Topic: ""}, false},
		{ChatChannel{Name: "n", Kind: "ntfy", Topic: "t", Token: "tk\r\nX-Evil: 1"}, false},
		{ChatChannel{Name: "n", Kind: "ntfy", URL: "https://ntfy.sh/?x=1", Topic: "t"}, false},
		{ChatChannel{Name: "n", Kind: "ntfy", URL: "ftp://ntfy.sh", Topic: "t"}, false},
		{ChatChannel{Name: "g", Kind: "gotify", URL: "http://gotify.lan", Token: "AbC.123"}, true},
		{ChatChannel{Name: "g", Kind: "gotify", URL: "http://gotify.lan"}, false},
		{ChatChannel{Name: "g", Kind: "gotify", URL: "https://user:pw@gotify.lan", Token: "A"}, false},
		{ChatChannel{Name: "t", Kind: "telegram", Token: testBotToken, ChatID: "-1001234567890"}, true},
		{ChatChannel{Name: "t", Kind: "telegram", Token: testBotToken, ChatID: "@my_channel"}, true},
		{ChatChannel{Name: "t", Kind: "telegram", Token: "123:short", ChatID: "1"}, false},
		{ChatChannel{Name: "t", Kind: "telegram", Token: "123456:AAAAAAAAAAAAAAAAAAAAAAAA/../../x", ChatID: "1"}, false},
		{ChatChannel{Name: "t", Kind: "telegram", Token: testBotToken, ChatID: "1?x"}, false},
		{ChatChannel{Name: "t", Kind: "telegram", Token: testBotToken}, false},
		{ChatChannel{Name: "x", Kind: "matrix", URL: "https://x"}, false},
	} {
		c := tc.c
		if err := c.Validate(); (err == nil) != tc.ok {
			t.Errorf("%+v: %v", tc.c, err)
		}
	}
	c := ChatChannel{Name: "n", Kind: "ntfy", Topic: "t", Secret: "s", ChatID: "1"}
	if err := c.Validate(); err != nil || c.URL != "https://ntfy.sh" || c.Secret != "" || c.ChatID != "" {
		t.Errorf("ntfy defaults: %+v %v", c, err)
	}
	c = ChatChannel{Name: "t", Kind: "telegram", URL: "https://evil.example", Token: testBotToken, ChatID: "1", Topic: "x"}
	if err := c.Validate(); err != nil || c.URL != "" || c.Topic != "" {
		t.Errorf("telegram fields: %+v %v", c, err)
	}
	c = ChatChannel{Name: "s", Kind: "slack", URL: "https://hooks.slack.com/x", Token: "t"}
	if err := c.Validate(); err != nil || c.Token != "" {
		t.Errorf("slack keeps a token: %+v %v", c, err)
	}
}

func TestDiscordEscape(t *testing.T) {
	in := "a*b_c~d`e|f>g<h@i:j[k](l)#m-n\\o"
	want := `a\*b\_c\~d` + "\\`" + `e\|f\>g\<h\@i\:j\[k\]\(l\)\#m\-n\\o`
	if got := discordEscape(in); got != want {
		t.Errorf("discordEscape = %s, want %s", got, want)
	}
	long := strings.Repeat("*", 5000)
	p := discordPayload(chatNote{Severity: api.StatusFailed, Title: long, Text: long})
	e := p["embeds"].([]any)[0].(map[string]any)
	if n := len([]rune(e["title"].(string))); n > 256 {
		t.Errorf("title %d runes", n)
	}
	if n := len([]rune(e["description"].(string))); n > 4096 {
		t.Errorf("description %d runes", n)
	}
}

// 0.77 T2: the ntfy message stays under ntfy's 4096 bytes also for text
// in Cyrillic or CJK (2-3 bytes a character), cut between characters.
func TestNtfyMessageBytes(t *testing.T) {
	for _, ch := range []string{"a", "ж", "備"} {
		long := strings.Repeat(ch, 5000)
		msg := ntfyPayload("alerts", chatNote{Severity: api.StatusFailed, Title: "t", Text: long, NoteLabel: "Note:", Note: long})["message"].(string)
		if len(msg) > ntfyMaxMessage || !utf8.ValidString(msg) || !strings.HasSuffix(msg, "…") {
			t.Errorf("%q: %d bytes, valid %v", ch, len(msg), utf8.ValidString(msg))
		}
	}
	if got := clipBytes("short", 10); got != "short" {
		t.Errorf("short text changed: %q", got)
	}
}
