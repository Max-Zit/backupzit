package server

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/max-zit/backupzit/internal/api"
)

// Native Discord, ntfy, Gotify and Telegram channels (#178, 0.77). They go
// through the webhook client (no redirects, no link-local addresses, the
// same timeouts) and postChatTo (errors without secrets), and carry job
// names, host names and messages as text: Discord markdown is escaped and
// mentions are off, Telegram gets escaped HTML, ntfy and Gotify plain text;
// every body is built with encoding/json.

// defaultNtfyServer is used when an ntfy channel names no server.
const defaultNtfyServer = "https://ntfy.sh"

// telegramAPI is the Bot API address (tests point it elsewhere).
var telegramAPI = "https://api.telegram.org"

var (
	ntfyTopicRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	// ntfy access tokens (tk_…) and Gotify application tokens; no
	// character that could end a header.
	chatTokenRe = regexp.MustCompile(`^[A-Za-z0-9_.~+/=-]{1,256}$`)
	// The bot token goes into the Bot API path, so it may hold nothing
	// that changes the path.
	telegramTokenRe = regexp.MustCompile(`^[0-9]{1,20}:[A-Za-z0-9_-]{20,100}$`)
	telegramChatRe  = regexp.MustCompile(`^(-?[0-9]{1,20}|@[A-Za-z][A-Za-z0-9_]{3,31})$`)
)

// validateNative checks the fields of ntfy, Gotify and Telegram channels.
func (c *ChatChannel) validateNative() error {
	switch c.Kind {
	case "telegram":
		c.URL = "" // the Bot API address is fixed
		if !telegramTokenRe.MatchString(c.Token) {
			return errors.New("enter the bot token from @BotFather (123456789:AA…)")
		}
		if !telegramChatRe.MatchString(c.ChatID) {
			return errors.New("enter the chat ID (a number such as -1001234567890, or @channelname)")
		}
		return nil
	case "ntfy":
		if c.URL == "" {
			c.URL = defaultNtfyServer
		}
		if !ntfyTopicRe.MatchString(c.Topic) {
			return errors.New("enter the ntfy topic (letters, digits, - and _)")
		}
		if c.Token != "" && !chatTokenRe.MatchString(c.Token) {
			return errors.New("the access token holds characters a token cannot have")
		}
	case "gotify":
		if !chatTokenRe.MatchString(c.Token) {
			return errors.New("enter the Gotify application token")
		}
	}
	// ntfy and Gotify are often self-hosted on the LAN: http is allowed,
	// as for generic webhooks.
	u, err := url.Parse(c.URL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return errors.New("enter the server URL (https://…)")
	}
	if u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return errors.New("enter the server URL without a query, fragment or user name")
	}
	return nil
}

// chatNote is one message for a native channel.
type chatNote struct {
	Severity        string // api.StatusFailed, StatusWarning or StatusSuccess
	Unusual         bool   // an unusual backup (possible ransomware)
	Title, Text     string
	NoteLabel, Note string // the unusual-backup line
	Link, LinkText  string
}

// postNative builds the request of a native channel and posts it.
func postNative(ctx context.Context, c ChatChannel, m chatNote) error {
	target, body, header, err := nativeRequest(c, m)
	if err != nil {
		return err
	}
	return postChatTo(ctx, c, target, body, header)
}

// nativeRequest returns the address, JSON body and extra headers for m.
func nativeRequest(c ChatChannel, m chatNote) (string, []byte, map[string]string, error) {
	var (
		body   []byte
		err    error
		header map[string]string
		target = c.URL
	)
	switch c.Kind {
	case "discord":
		body, err = json.Marshal(discordPayload(m))
	case "ntfy":
		target = strings.TrimRight(c.URL, "/") + "/"
		if c.Token != "" {
			header = map[string]string{"Authorization": "Bearer " + c.Token}
		}
		body, err = json.Marshal(ntfyPayload(c.Topic, m))
	case "gotify":
		target = strings.TrimRight(c.URL, "/") + "/message"
		header = map[string]string{"X-Gotify-Key": c.Token}
		body, err = json.Marshal(gotifyPayload(m))
	case "telegram":
		if !telegramTokenRe.MatchString(c.Token) {
			return "", nil, nil, errors.New("the channel has no valid bot token")
		}
		target = telegramAPI + "/bot" + c.Token + "/sendMessage"
		body, err = json.Marshal(telegramPayload(c.ChatID, m))
	default:
		return "", nil, nil, errors.New("unknown channel type")
	}
	return target, body, header, err
}

// clipRunes shortens s to at most n runes.
func clipRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}

// ntfyMaxMessage bounds the ntfy message in bytes: ntfy takes 4096 bytes by
// default and makes a longer one an attachment, which a server without
// attachment storage refuses (413), so the alert would be lost (0.77 T2).
const ntfyMaxMessage = 3500

// clipBytes shortens s to at most n bytes, cut between characters.
func clipBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	const ell = "…"
	cut := n - len(ell)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + ell
}

// Discord embed colours.
var discordColors = map[string]int{api.StatusSuccess: 0x2EA043, api.StatusWarning: 0xD29922, api.StatusFailed: 0xD1242F}

// discordEscape puts a backslash before every character Discord markdown
// reads (and ":" so a URL is not turned into a link, "<" and "@" so no
// mention or timestamp is shown).
func discordEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune("\\*_~`|>#-[]()<@:", r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func discordPayload(m chatNote) map[string]any {
	embed := map[string]any{
		"title":  clipRunes(discordEscape(m.Title), 256),
		"color":  discordColors[m.Severity],
		"footer": map[string]any{"text": "BackupZit"},
	}
	if m.Text != "" {
		embed["description"] = clipRunes(discordEscape(m.Text), 4000)
	}
	if m.Note != "" {
		embed["fields"] = []any{map[string]any{"name": clipRunes(discordEscape(m.NoteLabel), 256), "value": clipRunes(discordEscape(m.Note), 1000)}}
	}
	if m.Link != "" {
		embed["url"] = m.Link
	}
	// No @everyone, @here, user or role mention ever pings.
	return map[string]any{"embeds": []any{embed}, "allowed_mentions": map[string]any{"parse": []string{}}}
}

// plainText is the body of ntfy and Gotify messages.
func (m chatNote) plainText() string {
	var lines []string
	if m.Text != "" {
		lines = append(lines, clipRunes(m.Text, 3000))
	}
	if m.Note != "" {
		lines = append(lines, m.NoteLabel+" "+clipRunes(m.Note, 500))
	}
	if len(lines) == 0 {
		lines = append(lines, m.Title)
	}
	return strings.Join(lines, "\n")
}

func ntfyPayload(topic string, m chatNote) map[string]any {
	prio := map[string]int{api.StatusFailed: 4, api.StatusWarning: 3, api.StatusSuccess: 2}[m.Severity]
	tag := map[string]string{api.StatusFailed: "x", api.StatusWarning: "warning", api.StatusSuccess: "white_check_mark"}[m.Severity]
	if m.Unusual {
		prio, tag = 5, "rotating_light"
	}
	p := map[string]any{"topic": topic, "title": clipRunes(m.Title, 250), "message": clipBytes(m.plainText(), ntfyMaxMessage), "priority": prio, "tags": []string{tag}}
	if m.Link != "" {
		p["click"] = m.Link
	}
	return p
}

func gotifyPayload(m chatNote) map[string]any {
	prio := map[string]int{api.StatusFailed: 8, api.StatusWarning: 5, api.StatusSuccess: 2}[m.Severity]
	if m.Unusual {
		prio = 10
	}
	msg := m.plainText()
	if m.Link != "" {
		msg += "\n" + m.Link
	}
	extras := map[string]any{"client::display": map[string]any{"contentType": "text/plain"}}
	if m.Link != "" {
		extras["client::notification"] = map[string]any{"click": map[string]any{"url": m.Link}}
	}
	return map[string]any{"title": clipRunes(m.Title, 250), "message": msg, "priority": prio, "extras": extras}
}

func telegramPayload(chatID string, m chatNote) map[string]any {
	icon := map[string]string{api.StatusFailed: "🔴", api.StatusWarning: "🟡", api.StatusSuccess: "🟢"}[m.Severity]
	if m.Unusual {
		icon = "🚨"
	}
	text := icon + " <b>" + html.EscapeString(clipRunes(m.Title, 250)) + "</b>"
	if m.Text != "" {
		text += "\n" + html.EscapeString(clipRunes(m.Text, 2500))
	}
	if m.Note != "" {
		text += "\n<b>" + html.EscapeString(m.NoteLabel) + "</b> " + html.EscapeString(clipRunes(m.Note, 500))
	}
	if m.Link != "" {
		text += "\n<a href=\"" + html.EscapeString(m.Link) + "\">" + html.EscapeString(m.LinkText) + "</a>"
	}
	return map[string]any{"chat_id": chatID, "text": text, "parse_mode": "HTML", "link_preview_options": map[string]any{"is_disabled": true}}
}
