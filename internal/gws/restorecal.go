package gws

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/max-zit/backupzit/internal/repo"
)

// Events are made with events.insert, not events.import: an imported event
// keeps its UID and with it its tie to the original and to the calendars of
// the attendees, while an inserted one is a new event of the new calendar.
// It has no attendees (its text names them), so nobody can get a mail. The
// ID is chosen here: a try whose answer was lost does not double an event.

// rstCalendarWorkers is low: Google limits the events an account makes in a
// short time.
const rstCalendarWorkers = 2

// rstMaxICS bounds an .ics file.
const rstMaxICS = 8 << 20

func (x *restorer) calendars(ctx context.Context, part *rstPart) error {
	s, err := x.session(ctx, part.to, ScopeRestoreCalendar)
	if err != nil {
		return err
	}
	return x.walk(ctx, part, func(comps []string, files []repo.Node) error {
		at := strings.Join(append([]string{part.path()}, comps...), "/")
		if len(files) == 0 {
			return nil
		}
		name := rstCalendar
		if len(comps) > 0 {
			name = strings.Join(comps, " - ")
		}
		if len(part.below) > 0 {
			name += " of " + strings.Join(part.below, " ")
		}
		name += " (restored by BackupZit " + x.when + ")"
		var a struct {
			ID string `json:"id"`
		}
		// A lost answer can leave an empty calendar behind: Google makes the
		// ID of a calendar itself.
		err := x.call(ctx, s, http.MethodPost, CalendarURL+"/calendars", map[string]any{"summary": name}, &a)
		if err == nil && (a.ID == "" || a.ID == "primary" || !rstName(a.ID)) {
			err = errors.New("Google did not name the new calendar")
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return x.ends(err, "no calendar can be made for "+part.to)
		}
		x.gate.add("calendar", a.ID)
		x.place("calendar %q of %s", name, part.to)
		u := CalendarURL + "/calendars/" + url.PathEscape(a.ID) + "/events?sendUpdates=none"
		return rstEach(ctx, x, rstCalendarWorkers, files, func(f repo.Node) string { return at + "/" + f.Name },
			func(ctx context.Context, _ int, f repo.Node) error { return x.events(ctx, s, u, &f) })
	})
}

// events makes the event of an .ics file, and those of a series that were
// changed.
func (x *restorer) events(ctx context.Context, s *Session, u string, f *repo.Node) error {
	if f.Size > rstMaxICS {
		return errors.New("larger than 8 MiB")
	}
	b, err := io.ReadAll(x.open(ctx, f))
	if err != nil {
		return err
	}
	evs, err := rstEvents(b)
	if err != nil {
		return err
	}
	failed := 0
	var first error
	for _, ev := range evs {
		ev["id"] = rstEventID()
		err := x.call(ctx, s, http.MethodPost, u, ev, nil)
		if err == nil || rstIsConflict(err) { // 409: made by a try whose answer was lost
			continue
		}
		var stop *rstStop
		if err = x.judge(err); ctx.Err() != nil || errors.As(err, &stop) || errors.Is(err, errRestoreGate) {
			return err
		}
		if failed++; first == nil {
			first = err
		}
	}
	if first != nil {
		if len(evs) > 1 {
			return fmt.Errorf("%d of the %d events of the series were not restored: %w", failed, len(evs), first)
		}
		return first
	}
	x.sent(int64(f.Size)) // #nosec G115 -- a small file
	return nil
}

// rstEventID is a new ID in the alphabet Google Calendar takes (base32hex).
func rstEventID() string {
	var b [20]byte
	_, _ = rand.Read(b[:]) // never fails
	return strings.ToLower(base32.HexEncoding.WithPadding(base32.NoPadding).EncodeToString(b[:]))
}
