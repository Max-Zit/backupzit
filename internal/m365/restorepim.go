package m365

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/max-zit/backupzit/internal/repo"
)

// Events and contacts are made again from the .ics and .vcf files a backup
// wrote (Event.ICS, Contact.VCard).

// pimWorkers: Exchange Online takes four requests at once per app and
// mailbox.
const pimWorkers = 4

// headerDates reads when a message was received last and its Date header.
func headerDates(head []byte) (received, date time.Time) {
	m, err := mail.ReadMessage(bytes.NewReader(head))
	if err != nil {
		return
	}
	date, _ = m.Header.Date()
	if r := m.Header["Received"]; len(r) > 0 {
		if i := strings.LastIndexByte(r[0], ';'); i >= 0 {
			received, _ = mail.ParseDate(strings.TrimSpace(r[0][i+1:]))
		}
	}
	return received, date
}

// ---- iCalendar and vCard

// cardLine is a content line of an iCalendar or vCard file.
type cardLine struct {
	name   string
	params map[string]string
	value  string
}

// cardLines reads the lines of a file our backup wrote.
func cardLines(b []byte) ([]cardLine, error) {
	if !utf8.Valid(b) {
		return nil, errors.New("not valid text")
	}
	text := strings.ReplaceAll(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n ", "")
	var out []cardLine
	for l := range strings.SplitSeq(text, "\n") {
		if l == "" {
			continue
		}
		// The first colon outside quotes ends the name and parameters.
		quoted, colon, from := false, -1, 0
		var parts []string
		for i := 0; i < len(l) && colon < 0; i++ {
			switch {
			case l[i] == '"':
				quoted = !quoted
			case quoted:
			case l[i] == ';':
				parts, from = append(parts, l[from:i]), i+1
			case l[i] == ':':
				parts, colon = append(parts, l[from:i]), i
			}
		}
		if colon < 0 {
			return nil, fmt.Errorf("a line without a value (%.40q)", l)
		}
		c := cardLine{name: strings.ToUpper(parts[0]), value: l[colon+1:], params: map[string]string{}}
		for _, p := range parts[1:] {
			k, v, _ := strings.Cut(p, "=")
			c.params[strings.ToUpper(k)] = strings.Trim(v, `"`)
		}
		out = append(out, c)
	}
	return out, nil
}

// cardText undoes icsText.
func cardText(s string) string { return strings.Join(cardFields(s, 0), "") }

// cardFields splits a value at sep (';' or ',', 0: nowhere) where it is
// not escaped, and undoes icsText.
func cardFields(s string, sep byte) []string {
	var out []string
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '\\' && i+1 < len(s):
			i++
			if s[i] == 'n' || s[i] == 'N' {
				b.WriteByte('\n')
			} else {
				b.WriteByte(s[i])
			}
		case sep != 0 && s[i] == sep:
			out = append(out, b.String())
			b.Reset()
		default:
			b.WriteByte(s[i])
		}
	}
	return append(out, b.String())
}

// ---- calendars

func (x *restore) calendars(ctx context.Context, part *restorePart) error {
	scope := x.plan.graphScopes()
	return x.plan.walk(ctx, x.r, part, func(comps []string, files []*repo.Node) error {
		if len(files) == 0 || len(comps) < 3 {
			return nil
		}
		name := x.name
		if part.calendars > 1 {
			name += " - " + comps[2]
		}
		id, name, err := x.named(ctx, scope, "/users/"+url.PathEscape(part.to)+"/calendars", "name", name)
		if err != nil {
			return partErr(err, "no calendar can be made for "+part.to+" (the restore account needs Full Access to the mailbox)")
		}
		x.place("calendar %q of %s", name, part.to)
		at := "/users/" + url.PathEscape(part.to) + "/calendars/" + url.PathEscape(id) + "/events"
		return x.each(ctx, pimWorkers, comps, files, func(ctx context.Context, _ int, f *repo.Node) error {
			b, err := x.small(ctx, f)
			if err != nil {
				return err
			}
			ev, zoneless, err := graphEvent(b)
			if err != nil {
				return err
			}
			// Graph makes an event with the same ID only once, so a lost
			// answer does not double it.
			ev["transactionId"] = rand.Text()
			if err := x.add(ctx, scope, at, ev, f); err != nil {
				return err
			}
			if zoneless {
				x.zoneless.Add(1)
			}
			return nil
		})
	})
}

// add makes an event or contact.
func (x *restore) add(ctx context.Context, scope, at string, v map[string]any, f *repo.Node) error {
	err := x.s.call(ctx, scope, http.MethodPost, at, v, nil)
	if full(err) {
		return &stopPart{fmt.Errorf("the mailbox is full: %w", err)}
	}
	if err == nil {
		x.sent(int64(f.Size)) // #nosec G115 -- a small file
	}
	return err
}

// named makes a calendar or contact folder; a name that is taken gets a
// number.
func (x *restore) named(ctx context.Context, scope, at, key, name string) (id, made string, err error) {
	made = name
	for i := 2; ; i++ {
		var a struct {
			ID string `json:"id"`
		}
		err = x.s.call(ctx, scope, http.MethodPost, at, map[string]any{key: made}, &a)
		var e *Error
		if errors.As(err, &e) && i < 10 && (e.Status == http.StatusConflict || strings.EqualFold(e.Code, "ErrorFolderExists") || strings.EqualFold(e.Code, "ErrorCalendarFolderExists")) {
			made = fmt.Sprintf("%s (%d)", name, i)
			continue
		}
		if err == nil && a.ID == "" {
			err = errors.New("Microsoft Graph did not name the new folder")
		}
		if err != nil {
			return "", "", err
		}
		x.folders.Add(1)
		return a.ID, made, nil
	}
}

// graphEvent is the event of an .ics file for Graph. People are named in
// its text only: Graph would invite attendees again. zoneless: a series
// without its time zone, which then repeats at the same UTC time.
func graphEvent(b []byte) (ev map[string]any, zoneless bool, err error) {
	lines, err := cardLines(b)
	if err != nil {
		return nil, false, err
	}
	ev = map[string]any{"isReminderOn": false}
	var start, end, zone, localStart, localEnd, rule, organizer, text string
	var people []string
	allDay, cancelled, alarm, event := false, false, false, false
	person := func(c cardLine) string {
		addr := c.value
		if len(addr) > 7 && strings.EqualFold(addr[:7], "mailto:") {
			addr = addr[7:]
		}
		if n := c.params["CN"]; n != "" && n != addr {
			return n + " <" + addr + ">"
		}
		return addr
	}
	for _, c := range lines {
		if c.name == "BEGIN" {
			alarm = alarm || c.value == "VALARM"
			event = event || c.value == "VEVENT"
		}
		if c.name == "END" && c.value == "VALARM" {
			alarm = false
		}
		if alarm {
			continue
		}
		switch c.name {
		case "DTSTART":
			start, allDay = c.value, c.params["VALUE"] == "DATE"
		case "DTEND":
			end = c.value
		case icsZone:
			zone = cardText(c.value)
		case icsLocalStart:
			localStart = c.value
		case icsLocalEnd:
			localEnd = c.value
		case "RRULE":
			rule = c.value
		case "SUMMARY":
			ev["subject"] = cardText(c.value)
		case "LOCATION":
			ev["location"] = map[string]any{"displayName": cardText(c.value)}
		case "DESCRIPTION":
			text = cardText(c.value)
		case "CATEGORIES":
			ev["categories"] = cardFields(c.value, ',')
		case "CLASS":
			ev["sensitivity"] = strings.ToLower(c.value)
		case "TRANSP":
			if c.value == "TRANSPARENT" {
				ev["showAs"] = "free"
			}
		case "STATUS":
			cancelled = c.value == "CANCELLED"
		case "ORGANIZER":
			organizer = person(c)
		case "ATTENDEE":
			p := person(c)
			if s := map[string]string{"ACCEPTED": "accepted", "DECLINED": "declined", "TENTATIVE": "tentative"}[c.params["PARTSTAT"]]; s != "" {
				p += " (" + s + ")"
			}
			people = append(people, p)
		}
	}
	if !event {
		return nil, false, errors.New("not a calendar entry")
	}
	format := "20060102T150405Z"
	if allDay {
		format = "20060102"
	}
	tz := "UTC"
	if zone != "" && localStart != "" && localEnd != "" && !allDay {
		start, end, tz, format = localStart, localEnd, zone, icsLocal
	}
	from, err1 := time.Parse(format, start)
	to, err2 := time.Parse(format, end)
	if err1 != nil || err2 != nil || from.Year() < 1601 {
		return nil, false, errors.New("the entry has no usable start and end")
	}
	const graphFormat = "2006-01-02T15:04:05"
	ev["start"] = map[string]string{"dateTime": from.Format(graphFormat), "timeZone": tz}
	ev["end"] = map[string]string{"dateTime": to.Format(graphFormat), "timeZone": tz}
	ev["isAllDay"] = allDay
	if rule != "" {
		r, err := graphRecurrence(rule, from)
		if err != nil {
			return nil, false, err
		}
		ev["recurrence"] = r
		zoneless = zone == "" && !allDay
	}
	var note []string
	if cancelled {
		note = append(note, "This meeting was cancelled.")
	}
	if organizer != "" && len(people) > 0 {
		note = append(note, "Organizer: "+organizer)
	}
	if len(people) > 0 {
		note = append(note, "Attendees (not invited again): "+strings.Join(people, ", "))
	}
	if len(note) > 0 {
		text = strings.TrimSpace(text + "\n\n---\n" + strings.Join(note, "\n"))
	}
	if text != "" {
		ev["body"] = map[string]string{"contentType": "text", "content": text}
	}
	return ev, zoneless, nil
}

// graphRecurrence undoes Event.rrule.
func graphRecurrence(rule string, start time.Time) (map[string]any, error) {
	f := map[string]string{}
	for p := range strings.SplitSeq(rule, ";") {
		k, v, _ := strings.Cut(p, "=")
		f[k] = v
	}
	var bad error
	num := func(k string, least, most int) int {
		n, err := strconv.Atoi(f[k])
		if err != nil || n < least || n > most {
			bad = fmt.Errorf("the entry repeats in a way BackupZit does not know (%.100s)", rule)
		}
		return n
	}
	var days []string
	names := map[string]string{}
	for long, short := range icsDays {
		names[short] = long
	}
	for d := range strings.SplitSeq(f["BYDAY"], ",") {
		if n := names[d]; n != "" {
			days = append(days, n)
		}
	}
	p := map[string]any{"interval": 1}
	if f["INTERVAL"] != "" {
		p["interval"] = num("INTERVAL", 1, 999)
	}
	relative := func() {
		if len(days) == 0 {
			bad = fmt.Errorf("the entry repeats in a way BackupZit does not know (%.100s)", rule)
		}
		p["daysOfWeek"] = days
		if i := map[string]string{"1": "first", "2": "second", "3": "third", "4": "fourth", "-1": "last"}[f["BYSETPOS"]]; i != "" {
			p["index"] = i
		}
	}
	switch freq := f["FREQ"]; {
	case freq == "DAILY":
		p["type"] = "daily"
	case freq == "WEEKLY":
		if len(days) == 0 {
			days = []string{strings.ToLower(start.Weekday().String())}
		}
		p["type"], p["daysOfWeek"], p["firstDayOfWeek"] = "weekly", days, "sunday"
		if d := names[f["WKST"]]; d != "" {
			p["firstDayOfWeek"] = d
		}
	case freq == "MONTHLY" && f["BYMONTHDAY"] != "":
		p["type"], p["dayOfMonth"] = "absoluteMonthly", num("BYMONTHDAY", 1, 31)
	case freq == "MONTHLY":
		p["type"] = "relativeMonthly"
		relative()
	case freq == "YEARLY" && f["BYMONTHDAY"] != "":
		p["type"], p["month"], p["dayOfMonth"] = "absoluteYearly", num("BYMONTH", 1, 12), num("BYMONTHDAY", 1, 31)
	case freq == "YEARLY":
		p["type"], p["month"] = "relativeYearly", num("BYMONTH", 1, 12)
		relative()
	default:
		bad = fmt.Errorf("the entry repeats in a way BackupZit does not know (%.100s)", rule)
	}
	const day = "2006-01-02"
	r := map[string]any{"type": "noEnd", "startDate": start.Format(day)}
	switch {
	case f["COUNT"] != "":
		r["type"], r["numberOfOccurrences"] = "numbered", num("COUNT", 1, 1<<30)
	case f["UNTIL"] != "":
		u, err := time.Parse("20060102T150405Z", f["UNTIL"])
		if err != nil {
			return nil, fmt.Errorf("the entry repeats until %.40q", f["UNTIL"])
		}
		r["type"], r["endDate"] = "endDate", u.Format(day)
	}
	if bad != nil {
		return nil, bad
	}
	return map[string]any{"pattern": p, "range": r}, nil
}

// ---- contacts

func (x *restore) contacts(ctx context.Context, part *restorePart) error {
	scope := x.plan.graphScopes()
	user := "/users/" + url.PathEscape(part.to) + "/contactFolders"
	root, name, err := x.named(ctx, scope, user, "displayName", x.name)
	if err != nil {
		return partErr(err, "no contact folder can be made for "+part.to+" (the restore account needs Full Access to the mailbox)")
	}
	x.place("contact folder %q of %s", name, part.to)
	ids := map[string]string{"": root}
	return x.plan.walk(ctx, x.r, part, func(comps []string, files []*repo.Node) error {
		at, id := "", root
		for _, c := range comps[2:] {
			at += "/" + c
			if ids[at] == "" {
				n, _, err := x.named(ctx, scope, user+"/"+url.PathEscape(id)+"/childFolders", "displayName", c)
				if err != nil {
					var ge *Error
					if !errors.As(err, &ge) || full(err) {
						return partErr(err, "no contact folder can be made for "+part.to)
					}
					x.fail(strings.Join(comps, "/"), fmt.Errorf("the folder could not be made, its %d contacts were not restored: %w", len(files), err))
					return nil
				}
				ids[at] = n
			}
			id = ids[at]
		}
		return x.each(ctx, pimWorkers, comps, files, func(ctx context.Context, _ int, f *repo.Node) error {
			b, err := x.small(ctx, f)
			if err != nil {
				return err
			}
			k, err := graphContact(b)
			if err != nil {
				return err
			}
			return x.add(ctx, scope, user+"/"+url.PathEscape(id)+"/contacts", k, f)
		})
	})
}

// graphContact is the contact of a .vcf file for Graph.
func graphContact(b []byte) (map[string]any, error) {
	lines, err := cardLines(b)
	if err != nil {
		return nil, err
	}
	k := map[string]any{}
	set := func(key, v string) {
		if v != "" {
			k[key] = v
		}
	}
	field := func(f []string, i int) string {
		if i < len(f) {
			return f[i]
		}
		return ""
	}
	var mails []map[string]string
	phones := map[string][]string{}
	card, name := false, ""
	for _, c := range lines {
		typ := strings.Split(strings.ToUpper(c.params["TYPE"]), ",")
		is := func(t string) bool { return slices.Contains(typ, t) }
		switch c.name {
		case "BEGIN":
			card = card || c.value == "VCARD"
		case "FN":
			name = cardText(c.value)
			set("displayName", name)
		case "N":
			f := cardFields(c.value, ';')
			set("surname", field(f, 0))
			set("givenName", field(f, 1))
			set("middleName", field(f, 2))
			set("title", field(f, 3))
		case "NICKNAME":
			set("nickName", cardText(c.value))
		case "ORG":
			f := cardFields(c.value, ';')
			set("companyName", field(f, 0))
			set("department", field(f, 1))
		case "TITLE":
			set("jobTitle", cardText(c.value))
		case "EMAIL":
			mails = append(mails, map[string]string{"address": c.value})
		case "TEL":
			switch {
			case is("CELL"):
				set("mobilePhone", cardText(c.value))
			case is("HOME"):
				phones["homePhones"] = append(phones["homePhones"], cardText(c.value))
			default:
				phones["businessPhones"] = append(phones["businessPhones"], cardText(c.value))
			}
		case "ADR":
			f := cardFields(c.value, ';')
			a := physicalAddress{Street: field(f, 2), City: field(f, 3), State: field(f, 4), PostalCode: field(f, 5), CountryOrRegion: field(f, 6)}
			switch {
			case is("HOME"):
				k["homeAddress"] = a
			case is("OTHER"):
				k["otherAddress"] = a
			default:
				k["businessAddress"] = a
			}
		case "BDAY":
			if t, err := time.Parse("2006-01-02", c.value); err == nil {
				k["birthday"] = t.Format(time.RFC3339)
			}
		case "URL":
			set("businessHomePage", c.value)
		case "NOTE":
			set("personalNotes", cardText(c.value))
		case "CATEGORIES":
			k["categories"] = cardFields(c.value, ',')
		}
	}
	if !card {
		return nil, errors.New("not a contact")
	}
	for _, m := range mails {
		if m["name"] = name; name == "" {
			m["name"] = m["address"]
		}
	}
	if len(mails) > 0 {
		k["emailAddresses"] = mails
	}
	for key, v := range phones {
		k[key] = v
	}
	return k, nil
}
