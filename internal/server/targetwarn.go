package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Size warning of a storage target (0.82): object storage has no size of its
// own that could run full, so an administrator can name one, e.g. what is
// paid for. When the backups take more, the dashboard says so and a
// notification goes out once. It never stops or deletes a backup.

const (
	gib = int64(1) << 30
	tib = int64(1) << 40
	// maxWarnBytes is the largest size that can be set (100 PiB).
	maxWarnBytes = 100 << 50
)

var errWarnSize = errors.New("the size for the warning is a number from 1 GiB to 100 PiB, e.g. 500 GiB or 1.5 TiB (empty: no warning)")

// parseWarnSize reads the size of a form: a number with "." or "," and the
// unit "GiB" or "TiB". Empty and 0 turn the warning off.
func parseWarnSize(number, unit string) (int64, error) {
	number = strings.Replace(strings.TrimSpace(number), ",", ".", 1)
	if number == "" {
		return 0, nil
	}
	f, err := strconv.ParseFloat(number, 64)
	if err != nil || math.IsNaN(f) || f < 0 {
		return 0, errWarnSize
	}
	if f == 0 {
		return 0, nil
	}
	mul := gib
	switch unit {
	case "", "GiB":
	case "TiB":
		mul = tib
	default:
		return 0, errWarnSize
	}
	if f *= float64(mul); f < float64(gib) || f > maxWarnBytes {
		return 0, errWarnSize
	}
	return int64(math.Round(f)), nil
}

// WarnUnit and WarnNumber are the size of the warning as the form shows it.
func (t Target) WarnUnit() string {
	if t.WarnBytes >= tib {
		return "TiB"
	}
	return "GiB"
}

func (t Target) WarnNumber() string {
	if t.WarnBytes <= 0 {
		return ""
	}
	mul := gib
	if t.WarnBytes >= tib {
		mul = tib
	}
	return strconv.FormatFloat(math.Round(float64(t.WarnBytes)/float64(mul)*1000)/1000, 'f', -1, 64)
}

// WarnText is the size of the warning, e.g. "1.5 TiB" ("" without one).
func (t Target) WarnText() string {
	if t.WarnBytes <= 0 {
		return ""
	}
	return t.WarnNumber() + " " + t.WarnUnit()
}

// OverWarnSize reports whether the backups take more than the warning size.
func (u *TargetUsage) OverWarnSize() bool {
	return u != nil && u.WarnBytes > 0 && u.Used > uint64(u.WarnBytes) // #nosec G115 -- checked to be positive
}

// WarnPercent is the used space as a share of the warning size.
func (u *TargetUsage) WarnPercent() int {
	if u.WarnBytes <= 0 {
		return 0
	}
	return int(math.Floor(float64(u.Used) * 100 / float64(u.WarnBytes)))
}

// sizeWarningText says that a target passed its warning size.
func sizeWarningText(l *language, t Target, u *TargetUsage) string {
	return l.T("the backups take %s, more than the %s set for the warning", humanBytes(u.Used), t.WarnText())
}

// SetTargetWarnBytes sets the size of the warning (0: none).
func (s *Store) SetTargetWarnBytes(ctx context.Context, id, n int64) error {
	if n < 0 || n > maxWarnBytes {
		return errWarnSize
	}
	_, err := s.db.Exec(ctx, `UPDATE storage_targets SET warn_bytes=$2 WHERE id=$1`, id, n)
	return err
}

// handleTargetWarnSize serves POST /targets/{id}/warn-size.
func (s *Server) handleTargetWarnSize(w http.ResponseWriter, r *http.Request, user string) {
	id, _ := pathID(r)
	t, err := s.store.GetTarget(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	n, err := parseWarnSize(r.FormValue("warn_size"), r.FormValue("warn_unit"))
	if err == nil && n == 0 && t.WarnBytes > 0 &&
		!s.stepUp(w, r, user, "Size warning", requestLanguage(r).T("Switch off the size warning of %v?", t.Name), "/targets", "warn_size", "warn_unit") {
		return
	}
	if err == nil {
		err = s.store.SetTargetWarnBytes(r.Context(), id, n)
	}
	if err != nil {
		redirectErr(w, r, "/targets", err)
		return
	}
	text := func(t Target) string {
		if t.WarnBytes == 0 {
			return "off"
		}
		return t.WarnText()
	}
	was := text(t)
	t.WarnBytes = n
	s.audit(r, "storage.warn_size", "size warning of storage %s: %s (was %s)", t.Name, text(t), was)
	if n == 0 {
		redirectMsg(w, r, "/targets", "The size warning is off.")
		return
	}
	redirectMsg(w, r, "/targets", "Size warning saved. It only warns: backups go on and nothing is deleted.")
}

// settingSizeAlerts and settingSizeChatAlerts hold the targets whose size
// warning went out, by email and by chat.
const (
	settingSizeAlerts     = "size_alerts"
	settingSizeChatAlerts = "size_chat_alerts"
)

// sizeAlertKey names a target with its warning size: another size warns anew.
func sizeAlertKey(t Target) string { return fmt.Sprintf("%d:%d", t.ID, t.WarnBytes) }

// sizeWarningOver reports whether a target that was over its warning size is
// clearly below it again, so that the next time warns anew. Retention
// makes the size go up and down a little with every backup, so it must fall
// below 95 %. Rotating disks report the size of the disk that is connected:
// there every day of the last 30 must have been below the size.
func sizeWarningOver(t Target, u *TargetUsage) bool {
	if u == nil {
		return true // no reports left: the backups are gone
	}
	if t.Kind != "usb" {
		return float64(u.Used) < float64(t.WarnBytes)*0.95
	}
	days := u.Days
	if len(days) > 30 {
		days = days[len(days)-30:]
	}
	for _, d := range days {
		if d.Bytes > uint64(t.WarnBytes) { // #nosec G115 -- only called with a size set
			return false
		}
	}
	return true
}

// sizeAlerts notifies once when the backups on a storage target take more
// than its warning size (again after they were clearly below it).
func (n *Notifier) sizeAlerts(ctx context.Context, l *language, e EmailSettings, chat ChatSettings, now time.Time) {
	targets, err := n.store.ListTargets(ctx)
	if err != nil {
		n.log.Error("size warnings: read the storage targets", "err", err)
		return
	}
	sent, chatSent := map[string]bool{}, map[string]bool{}
	_ = n.store.GetSetting(ctx, settingSizeAlerts, &sent)
	_ = n.store.GetSetting(ctx, settingSizeChatAlerts, &chatSent)
	var watched []Target
	for _, t := range targets {
		if t.WarnBytes > 0 {
			watched = append(watched, t)
		}
	}
	if len(watched) == 0 && len(sent) == 0 && len(chatSent) == 0 {
		return
	}
	usage := map[int64]*TargetUsage{}
	if len(watched) > 0 {
		if usage, err = n.store.storageUsage(ctx, now); err != nil {
			n.log.Error("size warnings: read the used space", "err", err)
			return
		}
	}
	next, nextChat := map[string]bool{}, map[string]bool{}
	mailBroken := false // the mail server failed in this pass: no further tries
	for _, t := range watched {
		u, key := usage[t.ID], sizeAlertKey(t)
		if !u.OverWarnSize() {
			if !sizeWarningOver(t, u) {
				if sent[key] {
					next[key] = true
				}
				if chatSent[key] {
					nextChat[key] = true
				}
			}
			continue
		}
		next[key], nextChat[key] = true, true
		if sent[key] && chatSent[key] {
			continue
		}
		subject := "[BackupZit] " + l.T("Storage %s: size warning", t.Name)
		text := sizeWarningText(l, t, u)
		var b strings.Builder
		b.WriteString(l.T("Storage %s: %s.", t.Name, text) + "\n\n")
		b.WriteString(l.T("This is only a warning: backups go on and nothing is deleted. To use less space, shorten the retention of the jobs or delete backups you no longer need.") + "\n")
		if p := n.publicURL(); p != "" {
			fmt.Fprintf(&b, "\n%s %s/targets#usage\n", l.T("Details:"), p)
		}
		if !sent[key] && e.Enabled && e.OnFailure && e.Host != "" && len(e.To) > 0 {
			if mailBroken {
				delete(next, key)
			} else if err := n.send(ctx, e, subject, b.String()); err != nil {
				n.log.Warn("send size warning", "target", t.ID, "err", err)
				delete(next, key) // try again on the next pass
				mailBroken = true
			}
		}
		if chatSent[key] {
			continue
		}
		for _, c := range chat.Channels {
			if !c.OnFailure {
				continue
			}
			if err := n.sendChatText(ctx, l, c, strings.TrimPrefix(subject, "[BackupZit] "), text, "/targets#usage", map[string]any{
				"event": "storage.size_warning", "target_id": t.ID, "target": t.Name, "used_bytes": u.Used, "warn_bytes": t.WarnBytes}); err != nil {
				n.log.Warn("send size warning to chat", "target", t.ID, "channel", c.Name, "err", err)
			}
		}
		n.log.Warn("storage target passed its warning size", "target", t.Name, "used_bytes", u.Used, "warn_bytes", t.WarnBytes)
	}
	if b, _ := json.Marshal(sent); string(b) != mustJSON(next) {
		_ = n.store.SetSetting(ctx, settingSizeAlerts, next)
	}
	if b, _ := json.Marshal(chatSent); string(b) != mustJSON(nextChat) {
		_ = n.store.SetSetting(ctx, settingSizeChatAlerts, nextChat)
	}
}
