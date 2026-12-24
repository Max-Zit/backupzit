package gws

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // Windows has no zoneinfo
	"unicode/utf8"
)

// The .ics files of a backup, read for Google Calendar. The reader takes
// what other programs write too, within bounds: nothing of a file reaches
// Google unparsed but texts.

const (
	rstMaxICSLines  = 200000
	rstMaxICSEvents = 5000
	rstMaxICSDates  = 20000 // of one event
	// rstMaxText is where Google cuts the text of an event; the names of
	// the attendees are added only up to it.
	rstMaxText = 8192
)

// rstLine is a content line of an iCalendar file.
type rstLine struct {
	name   string
	params map[string]string
	value  string
}

// rstLines unfolds and splits the lines of a file.
func rstLines(b []byte) ([]rstLine, error) {
	if !utf8.Valid(b) {
		return nil, errors.New("not valid text")
	}
	text := strings.ReplaceAll(strings.TrimPrefix(string(b), "\ufeff"), "\r\n", "\n")
	text = strings.NewReplacer("\n ", "", "\n\t", "").Replace(text)
	var out []rstLine
	for l := range strings.SplitSeq(text, "\n") {
		if strings.TrimSpace(l) == "" {
			continue
		}
		if len(out) == rstMaxICSLines {
			return nil, errors.New("the file has too many lines")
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
			continue
		}
		c := rstLine{name: strings.ToUpper(parts[0]), value: l[colon+1:], params: map[string]string{}}
		for _, p := range parts[1:] {
			k, v, _ := strings.Cut(p, "=")
			c.params[strings.ToUpper(k)] = strings.Trim(v, `"`)
		}
		out = append(out, c)
	}
	return out, nil
}

// rstText undoes the escapes of a text value.
func rstText(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			if i++; s[i] == 'n' || s[i] == 'N' {
				b.WriteByte('\n')
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// rstTime is a date, a time in UTC, or a local time in a zone.
type rstTime struct {
	t    time.Time // a local time is kept as if it were UTC
	day  bool
	zone string // IANA name; "" for a date and for UTC
}

const (
	rstDay   = "20060102"
	rstLocal = "20060102T150405"
	rstUTC   = "20060102T150405Z"
)

var rstZoneRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+-]*(/[A-Za-z0-9_+-]+){0,3}$`)

func rstParseTime(v string, zone string) (rstTime, error) {
	v = strings.TrimSpace(v)
	if t, err := time.Parse(rstDay, v); err == nil {
		return rstTime{t: t, day: true}, nil
	}
	if t, err := time.Parse(rstUTC, v); err == nil {
		return rstTime{t: t}, nil
	}
	t, err := time.Parse(rstLocal, v)
	if err != nil {
		return rstTime{}, fmt.Errorf("the time %.40q cannot be read", v)
	}
	zone = strings.TrimPrefix(zone, "/")
	switch strings.ToUpper(zone) {
	case "", "UTC", "GMT", "Z", "ETC/UTC":
		return rstTime{t: t}, nil
	}
	if !rstZoneRE.MatchString(zone) {
		return rstTime{}, fmt.Errorf("the time zone %.80q is not known", zone)
	}
	return rstTime{t: t, zone: zone}, nil
}

// utc is the moment of a time, false if its zone is not known here (Google
// may know it).
func (v rstTime) utc() (time.Time, bool) {
	if v.zone == "" {
		return v.t, true
	}
	l, err := rstZone(v.zone)
	if err != nil {
		return time.Time{}, false
	}
	t := v.t
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, l).UTC(), true
}

// google is the time as a start or end of an event.
func (v rstTime) google() map[string]string {
	switch {
	case v.day:
		return map[string]string{"date": v.t.Format("2006-01-02")}
	case v.zone == "":
		return map[string]string{"dateTime": v.t.Format("2006-01-02T15:04:05Z"), "timeZone": "UTC"}
	}
	return map[string]string{"dateTime": v.t.Format("2006-01-02T15:04:05"), "timeZone": v.zone}
}

// like is v in the form of a series' start: Google finds an occurrence by
// it.
func (v rstTime) like(start rstTime) rstTime {
	switch {
	case start.day:
		return rstTime{t: v.t.Truncate(24 * time.Hour), day: true}
	case v.day: // the day of an occurrence: it starts when all do
		h, m, s := start.t.Clock()
		return rstTime{t: time.Date(v.t.Year(), v.t.Month(), v.t.Day(), h, m, s, 0, time.UTC), zone: start.zone}
	case v.zone == start.zone:
		return v
	}
	at, ok := v.utc()
	if !ok {
		return v
	}
	if start.zone == "" {
		return rstTime{t: at}
	}
	l, err := rstZone(start.zone)
	if err != nil {
		return rstTime{t: at}
	}
	at = at.In(l)
	return rstTime{t: time.Date(at.Year(), at.Month(), at.Day(), at.Hour(), at.Minute(), at.Second(), 0, time.UTC), zone: start.zone}
}

// line is the time as an EXDATE or RDATE line.
func (v rstTime) line(name string) string {
	switch {
	case v.day:
		return name + ";VALUE=DATE:" + v.t.Format(rstDay)
	case v.zone == "":
		return name + ":" + v.t.Format(rstUTC)
	}
	return name + ";TZID=" + v.zone + ":" + v.t.Format(rstLocal)
}

var rstDurationRE = regexp.MustCompile(`^([+-]?)P(?:(\d{1,4})W)?(?:(\d{1,5})D)?(?:T(?:(\d{1,6})H)?(?:(\d{1,7})M)?(?:(\d{1,9})S)?)?$`)

func rstDuration(s string) (time.Duration, bool) {
	m := rstDurationRE.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, false
	}
	var d time.Duration
	for i, unit := range []time.Duration{7 * 24 * time.Hour, 24 * time.Hour, time.Hour, time.Minute, time.Second} {
		n, _ := strconv.Atoi("0" + m[i+2])
		d += time.Duration(n) * unit
	}
	if m[1] == "-" {
		d = -d
	}
	return d, true
}

var rstRuleRE = regexp.MustCompile(`^(FREQ|UNTIL|COUNT|INTERVAL|BYSECOND|BYMINUTE|BYHOUR|BYDAY|BYMONTHDAY|BYYEARDAY|BYWEEKNO|BYMONTH|BYSETPOS|WKST)=[A-Z0-9,+-]{1,500}$`)

// rstRule checks a recurrence rule.
func rstRule(name, v string) (string, error) {
	v = strings.ToUpper(strings.Trim(strings.TrimSpace(v), ";"))
	freq := false
	for p := range strings.SplitSeq(v, ";") {
		if !rstRuleRE.MatchString(p) {
			return "", fmt.Errorf("the event repeats in a way BackupZit does not know (%.100q)", v)
		}
		freq = freq || strings.HasPrefix(p, "FREQ=")
	}
	if !freq {
		return "", fmt.Errorf("the event repeats in a way BackupZit does not know (%.100q)", v)
	}
	return name + ":" + v, nil
}

// rstEvent is a VEVENT.
type rstEvent struct {
	uid        string
	start, end rstTime
	rules      []string
	dates      map[string][]rstTime // EXDATE, RDATE
	recurrence *rstTime             // RECURRENCE-ID
	cancelled  bool
	body       map[string]any
}

// rstEvents are the events of an .ics file for events.insert: the series
// (or single event) first. Occurrences that were changed are left out of
// their series and come as events of their own: Google changes an
// occurrence only with a call that can change any event, which a restore
// never makes.
func rstEvents(b []byte) ([]map[string]any, error) {
	lines, err := rstLines(b)
	if err != nil {
		return nil, err
	}
	zone := ""
	for _, l := range lines {
		if l.name == "X-WR-TIMEZONE" {
			zone = strings.TrimSpace(rstText(l.value))
		}
		if l.name == "BEGIN" && strings.EqualFold(l.value, "VEVENT") {
			break
		}
	}
	var all []*rstEvent
	for i := 0; i < len(lines); i++ {
		if lines[i].name != "BEGIN" || !strings.EqualFold(strings.TrimSpace(lines[i].value), "VEVENT") {
			continue
		}
		from := i + 1
		for i++; i < len(lines) && (lines[i].name != "END" || !strings.EqualFold(strings.TrimSpace(lines[i].value), "VEVENT")); i++ {
		}
		if i >= len(lines) {
			return nil, errors.New("the event is cut off")
		}
		if len(all) == rstMaxICSEvents {
			return nil, errors.New("the file has too many events")
		}
		e, err := rstParseEvent(lines[from:i], zone)
		if err != nil {
			return nil, err
		}
		all = append(all, e)
	}
	if len(all) == 0 {
		return nil, errors.New("not a calendar entry")
	}
	series := map[string]*rstEvent{}
	for _, e := range all {
		if e.recurrence == nil && len(e.rules)+len(e.dates["RDATE"]) > 0 {
			series[e.uid] = e
		}
	}
	var first, own []*rstEvent
	for _, e := range all {
		s := series[e.uid]
		if e.recurrence == nil || s == nil {
			first = append(first, e)
			continue
		}
		s.dates["EXDATE"] = append(s.dates["EXDATE"], *e.recurrence)
		if !e.cancelled {
			own = append(own, e)
		}
	}
	var out []map[string]any
	for _, e := range append(first, own...) {
		out = append(out, e.google())
	}
	return out, nil
}

func rstParseEvent(lines []rstLine, zone string) (*rstEvent, error) {
	e := &rstEvent{dates: map[string][]rstTime{}, body: map[string]any{}}
	var haveStart, haveEnd bool
	var length time.Duration
	var ownZone, ownStart, ownEnd, organizer, text string
	var people []string
	var minutes []int
	within := "" // a component inside the event
	person := func(l rstLine) string {
		addr := l.value
		if len(addr) > 7 && strings.EqualFold(addr[:7], "mailto:") {
			addr = addr[7:]
		}
		if n := l.params["CN"]; n != "" && n != addr {
			addr = n + " (" + addr + ")"
		}
		// The text of an event is HTML.
		return strings.NewReplacer("<", "", ">", "").Replace(addr)
	}
	when := func(l rstLine, v string) (rstTime, error) {
		z := l.params["TZID"]
		if z == "" {
			z = zone
		}
		return rstParseTime(v, z)
	}
	for _, l := range lines {
		var err error
		switch {
		case l.name == "BEGIN":
			if within == "" {
				within = strings.ToUpper(strings.TrimSpace(l.value))
			}
			continue
		case l.name == "END":
			if strings.EqualFold(strings.TrimSpace(l.value), within) {
				within = ""
			}
			continue
		case within == "VALARM" && l.name == "TRIGGER" && !strings.EqualFold(l.params["RELATED"], "END"):
			if d, ok := rstDuration(l.value); ok && d <= 0 && -d <= 40320*time.Minute {
				if m := int(-d / time.Minute); !slices.Contains(minutes, m) {
					minutes = append(minutes, m)
				}
			}
			continue
		case within != "":
			continue
		}
		switch l.name {
		case "UID":
			e.uid = l.value
		case "DTSTART":
			e.start, err = when(l, l.value)
			haveStart = true
		case "DTEND":
			e.end, err = when(l, l.value)
			haveEnd = true
		case "DURATION":
			length, _ = rstDuration(l.value)
		case "RECURRENCE-ID":
			var t rstTime
			if t, err = when(l, l.value); err == nil {
				e.recurrence = &t
			}
		case "RRULE", "EXRULE":
			var r string
			if r, err = rstRule(l.name, l.value); err == nil {
				e.rules = append(e.rules, r)
			}
		case "EXDATE", "RDATE":
			for v := range strings.SplitSeq(l.value, ",") {
				v, _, _ = strings.Cut(v, "/") // a period: its start
				var t rstTime
				if t, err = when(l, v); err != nil {
					break
				}
				if len(e.dates[l.name]) == rstMaxICSDates {
					err = errors.New("the event has too many dates")
					break
				}
				e.dates[l.name] = append(e.dates[l.name], t)
			}
		case "X-BACKUPZIT-TIMEZONE":
			ownZone = rstText(l.value)
		case "X-BACKUPZIT-LOCAL-START":
			ownStart = l.value
		case "X-BACKUPZIT-LOCAL-END":
			ownEnd = l.value
		case "SUMMARY":
			e.body["summary"] = rstText(l.value)
		case "LOCATION":
			e.body["location"] = rstText(l.value)
		case "DESCRIPTION":
			text = rstText(l.value)
		case "CLASS":
			if v := strings.ToLower(strings.TrimSpace(l.value)); v == "public" || v == "private" || v == "confidential" {
				e.body["visibility"] = v
			}
		case "TRANSP":
			if strings.EqualFold(strings.TrimSpace(l.value), "TRANSPARENT") {
				e.body["transparency"] = "transparent"
			}
		case "STATUS":
			switch strings.ToUpper(strings.TrimSpace(l.value)) {
			case "TENTATIVE":
				e.body["status"] = "tentative"
			case "CANCELLED":
				e.cancelled = true
			}
		case "ORGANIZER":
			organizer = person(l)
		case "ATTENDEE":
			p := person(l)
			if s := map[string]string{"ACCEPTED": "accepted", "DECLINED": "declined", "TENTATIVE": "tentative"}[strings.ToUpper(l.params["PARTSTAT"])]; s != "" {
				p += " - " + s
			}
			people = append(people, p)
		}
		if err != nil {
			return nil, err
		}
	}
	if !haveStart {
		return nil, errors.New("the entry has no start")
	}
	if ownZone != "" && ownStart != "" && ownEnd != "" && !e.start.day {
		from, err1 := rstParseTime(ownStart, ownZone)
		to, err2 := rstParseTime(ownEnd, ownZone)
		if err1 == nil && err2 == nil {
			e.start, e.end, haveEnd = from, to, true
		}
	}
	if !haveEnd {
		e.end = e.start
		e.end.t = e.start.t.Add(max(length, 0))
	}
	if e.start.day != e.end.day {
		return nil, errors.New("the entry has no usable start and end")
	}
	if e.start.day && !e.end.t.After(e.start.t) {
		e.end.t = e.start.t.AddDate(0, 0, 1)
	}
	// The person's own reminders; without this the new calendar's default
	// ones would be added.
	reminders := []map[string]any{}
	for _, m := range minutes[:min(len(minutes), 5)] { // Google takes five
		reminders = append(reminders, map[string]any{"method": "popup", "minutes": m})
	}
	e.body["reminders"] = map[string]any{"useDefault": false, "overrides": reminders}
	e.describe(text, organizer, people)
	return e, nil
}

// describe sets the text of the event, with the people below it: named as
// attendees Google would invite them again.
func (e *rstEvent) describe(text, organizer string, people []string) {
	var note []string
	if e.cancelled {
		note = append(note, "This event was cancelled.")
	}
	if organizer != "" && len(people) > 0 {
		note = append(note, "Organizer: "+organizer)
	}
	if len(people) > 0 {
		l := "Attendees (not invited again): "
		room := rstMaxText - utf8.RuneCountInString(text+organizer) - 200
		for i, p := range people {
			if room -= utf8.RuneCountInString(p) + 2; room < 0 {
				l += fmt.Sprintf(" and %d more", len(people)-i)
				break
			}
			if i > 0 {
				l += ", "
			}
			l += p
		}
		note = append(note, l)
	}
	if len(note) > 0 {
		text = strings.TrimSpace(text + "\n\n---\n" + strings.Join(note, "\n"))
	}
	if text != "" {
		e.body["description"] = text
	}
}

// google is the event for events.insert.
func (e *rstEvent) google() map[string]any {
	e.body["start"], e.body["end"] = e.start.google(), e.end.google()
	if e.recurrence != nil {
		return e.body // one occurrence
	}
	if len(e.rules)+len(e.dates["RDATE"]) == 0 {
		return e.body
	}
	rec := slices.Clone(e.rules)
	seen := map[string]bool{}
	for _, name := range []string{"RDATE", "EXDATE"} {
		for _, t := range e.dates[name] {
			if l := t.like(e.start).line(name); !seen[l] {
				seen[l] = true
				rec = append(rec, l)
			}
		}
	}
	e.body["recurrence"] = rec
	return e.body
}

var (
	rstZoneMu sync.Mutex
	rstZones  = map[string]*time.Location{} // nil: not known here
)

// rstZone is time.LoadLocation with a memory: a name that is not known is
// looked for on the disk every time.
func rstZone(name string) (*time.Location, error) {
	rstZoneMu.Lock()
	defer rstZoneMu.Unlock()
	l, known := rstZones[name]
	if !known {
		if len(rstZones) > 1000 {
			clear(rstZones)
		}
		l, _ = time.LoadLocation(name)
		rstZones[name] = l
	}
	if l == nil {
		return nil, fmt.Errorf("the time zone %.80q is not known", name)
	}
	return l, nil
}
