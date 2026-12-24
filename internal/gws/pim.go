package gws

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // the local times of series, also where the system has no zones

	"github.com/max-zit/backupzit/internal/repo"
)

// Calendars and contacts are stored in the standard formats that Google and
// other programs import: one iCalendar file (.ics) per event (a series once,
// with its rule and its changed occurrences) and one vCard (.vcf) per
// contact.

type calendar struct {
	ID       string     `json:"id"`
	Summary  string     `json:"summary"`
	Override string     `json:"summaryOverride"`
	Role     string     `json:"accessRole"`
	Deleted  bool       `json:"deleted"`
	Reminder []reminder `json:"defaultReminders"`
}

type reminder struct {
	Method  string      `json:"method"`
	Minutes json.Number `json:"minutes"`
}

type eventTime struct {
	Date     string `json:"date"`     // an all-day event
	DateTime string `json:"dateTime"` // with its offset from UTC
	Zone     string `json:"timeZone"`
}

type attendee struct {
	Email    string `json:"email"`
	Name     string `json:"displayName"`
	Response string `json:"responseStatus"`
	Optional bool   `json:"optional"`
	Resource bool   `json:"resource"`
}

// event is a single event, a series, or a changed occurrence of one.
type event struct {
	ID           string      `json:"id"`
	UID          string      `json:"iCalUID"`
	Status       string      `json:"status"`
	Created      string      `json:"created"`
	Updated      string      `json:"updated"`
	Summary      string      `json:"summary"`
	Description  string      `json:"description"`
	Location     string      `json:"location"`
	Organizer    attendee    `json:"organizer"`
	Attendees    []attendee  `json:"attendees"`
	Start        eventTime   `json:"start"`
	End          eventTime   `json:"end"`
	Recurrence   []string    `json:"recurrence"`
	SeriesID     string      `json:"recurringEventId"`
	Original     eventTime   `json:"originalStartTime"`
	Transparency string      `json:"transparency"`
	Visibility   string      `json:"visibility"`
	Sequence     json.Number `json:"sequence"`
	Hangout      string      `json:"hangoutLink"`
	Conference   struct {
		Entries []struct {
			Type string `json:"entryPointType"`
			URI  string `json:"uri"`
			PIN  string `json:"pin"`
		} `json:"entryPoints"`
	} `json:"conferenceData"`
	Attachments []struct {
		URL string `json:"fileUrl"`
	} `json:"attachments"`
	Reminders struct {
		UseDefault bool       `json:"useDefault"`
		Overrides  []reminder `json:"overrides"`
	} `json:"reminders"`
}

const eventFields = "nextPageToken,items(id,iCalUID,status,created,updated,summary,description,location,organizer,attendees," +
	"start,end,recurrence,recurringEventId,originalStartTime,transparency,visibility,sequence,hangoutLink," +
	"conferenceData/entryPoints,attachments/fileUrl,reminders)"

// icsText escapes a value of an iCalendar or vCard property.
func icsText(s string) string {
	s = strings.NewReplacer(`\`, `\\`, ";", `\;`, ",", `\,`, "\r\n", `\n`, "\n", `\n`, "\r", `\n`).Replace(s)
	return strings.Map(func(r rune) rune {
		if r < 32 && r != '\t' || r == 0x7f {
			return -1
		}
		return r
	}, s)
}

// icsValue is a value that is not escaped (an address or ID): it must not
// bring lines of its own.
func icsValue(s string) string {
	return strings.Map(func(r rune) rune {
		if r <= 32 || r == 0x7f {
			return -1
		}
		return r
	}, s)
}

// icsParam quotes a parameter value.
func icsParam(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '"':
			return '\''
		case r < 32 || r == 0x7f:
			return ' '
		}
		return r
	}, s)
	if strings.ContainsAny(s, ";:,") {
		return `"` + s + `"`
	}
	return s
}

// foldLines writes content lines folded at 75 octets (RFC 5545 3.1).
func foldLines(lines []string) []byte {
	var b bytes.Buffer
	for _, l := range lines {
		for limit := 75; len(l) > limit; limit = 74 { // the space counts
			cut := limit
			for cut > limit-4 && l[cut]&0xC0 == 0x80 {
				cut--
			}
			b.WriteString(l[:cut] + "\r\n ")
			l = l[cut:]
		}
		b.WriteString(l + "\r\n")
	}
	return b.Bytes()
}

// Properties of our own, as in Microsoft 365 backups: the time zone of a
// series and its times there. Other programs ignore them.
const (
	icsZone       = "X-BACKUPZIT-TIMEZONE"
	icsLocalStart = "X-BACKUPZIT-LOCAL-START"
	icsLocalEnd   = "X-BACKUPZIT-LOCAL-END"
	icsLocal      = "20060102T150405"
	icsUTC        = "20060102T150405Z"
)

// zone is the time zone of a series: a weekly meeting keeps its local time
// when daylight saving time starts, so its times are written there (TZID
// with the IANA name; Google and other programs know it without a
// definition in the file). loc is nil for UTC.
type zone struct {
	name string
	loc  *time.Location
}

var zoneRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+-]*(/[A-Za-z0-9_+-]+){0,3}$`)

func eventZone(name string) zone {
	if len(name) > 64 || !zoneRE.MatchString(name) || strings.EqualFold(name, "UTC") || strings.EqualFold(name, "Local") {
		return zone{}
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return zone{}
	}
	return zone{name, loc}
}

// when is the time in UTC; all-day events start at midnight.
func (t eventTime) when() (time.Time, bool) {
	if t.Date != "" {
		d, err := time.Parse("2006-01-02", t.Date)
		return d, err == nil && d.Year() > 0
	}
	d := parseTime(t.DateTime)
	return d, d.Year() > 1 && d.Year() <= 9999
}

// line is a property with this time.
func (t eventTime) line(prop string, z zone) (string, error) {
	d, ok := t.when()
	switch {
	case !ok:
		return "", errors.New("the event has a time that cannot be read")
	case t.Date != "":
		return prop + ";VALUE=DATE:" + d.Format("20060102"), nil
	case z.loc != nil:
		return prop + ";TZID=" + z.name + ":" + d.In(z.loc).Format(icsLocal), nil
	}
	return prop + ":" + d.Format(icsUTC), nil
}

// series is what one file holds: an event, and of a series its changed
// occurrences.
type series struct {
	main       *event // nil: only single occurrences of somebody's series
	exceptions []*event
}

func (s *series) first() *event {
	if s.main != nil {
		return s.main
	}
	return s.exceptions[0]
}

// updated is the newest change. That of the series alone does not tell a
// changed occurrence.
func (s *series) updated() time.Time {
	var t time.Time
	if s.main != nil {
		t = parseTime(s.main.Updated)
	}
	for _, e := range s.exceptions {
		if u := parseTime(e.Updated); u.After(t) {
			t = u
		}
	}
	return t
}

// groupEvents joins the changed and cancelled occurrences to their series.
func groupEvents(evs []event) []*series {
	byID := map[string]*series{}
	var out []*series
	for i := range evs {
		e := &evs[i]
		if e.ID == "" || e.SeriesID != "" || e.Status == "cancelled" || byID[e.ID] != nil {
			continue
		}
		s := &series{main: e}
		byID[e.ID] = s
		out = append(out, s)
	}
	seen := map[string]bool{}
	for i := range evs {
		e := &evs[i]
		if e.ID == "" || e.SeriesID == "" || seen[e.ID] {
			continue
		}
		seen[e.ID] = true
		s := byID[e.SeriesID]
		if s == nil {
			if e.Status == "cancelled" {
				continue // of a series that is gone
			}
			// The account was invited to this occurrence only.
			s = &series{}
			byID[e.SeriesID] = s
			out = append(out, s)
		}
		if s.main == nil && e.Status == "cancelled" {
			continue
		}
		s.exceptions = append(s.exceptions, e)
	}
	for _, s := range out {
		slices.SortFunc(s.exceptions, func(a, b *event) int {
			at, _ := a.Original.when()
			bt, _ := b.Original.when()
			return cmp.Or(at.Compare(bt), strings.Compare(a.ID, b.ID))
		})
	}
	return out
}

// ics is the event or series as an iCalendar file. account gets the
// reminders by mail.
func (s *series) ics(cal *calendar, account string) ([]byte, error) {
	l := []string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//MaxZit//BackupZit//EN"}
	var z zone
	if m := s.main; m == nil {
		z = eventZone(s.exceptions[0].Original.Zone)
	} else if len(m.Recurrence) > 0 {
		z = eventZone(m.Start.Zone)
	}
	if m := s.main; m != nil {
		var rules []string
		for _, r := range m.Recurrence {
			if r, ok := recurrenceLine(r); ok {
				rules = append(rules, r)
			}
		}
		if len(rules) > 0 {
			start, ok1 := m.Start.when()
			end, ok2 := m.End.when()
			if ok1 && ok2 && m.Start.Date == "" && (z.loc != nil || strings.EqualFold(m.Start.Zone, "UTC")) {
				name, loc := z.name, z.loc
				if loc == nil {
					name, loc = "UTC", time.UTC
				}
				rules = append(rules, icsZone+":"+icsText(name), icsLocalStart+":"+start.In(loc).Format(icsLocal), icsLocalEnd+":"+end.In(loc).Format(icsLocal))
			}
			for _, e := range s.exceptions {
				if e.Status == "cancelled" {
					x, err := e.Original.line("EXDATE", z)
					if err != nil {
						return nil, err
					}
					rules = append(rules, x)
				}
			}
		}
		v, err := m.vevent(cal, account, z, rules)
		if err != nil {
			return nil, err
		}
		l = append(l, v...)
	}
	for _, e := range s.exceptions {
		if e.Status == "cancelled" {
			continue
		}
		id, err := e.Original.line("RECURRENCE-ID", z)
		if err != nil {
			return nil, err
		}
		x := *e
		if s.main != nil {
			x.UID = s.main.UID // the occurrence belongs to it by this
			if x.UID == "" {
				x.UID = s.main.ID
			}
		}
		v, err := x.vevent(cal, account, z, []string{id})
		if err != nil {
			return nil, err
		}
		l = append(l, v...)
	}
	return foldLines(append(l, "END:VCALENDAR")), nil
}

// recurrenceLine checks a line of a series' rule before it goes into the
// file as it is.
func recurrenceLine(r string) (string, bool) {
	i := strings.IndexAny(r, ":;")
	if i < 0 || strings.ContainsFunc(r, func(c rune) bool { return c < 32 || c > 126 }) {
		return "", false
	}
	switch strings.ToUpper(r[:i]) {
	case "RRULE", "EXRULE", "RDATE", "EXDATE":
		return r, true
	}
	return "", false
}

// vevent is one VEVENT; rules are the lines on its repetition.
func (e *event) vevent(cal *calendar, account string, z zone, rules []string) ([]string, error) {
	start, err := e.Start.line("DTSTART", z)
	if err != nil {
		return nil, err
	}
	uid := icsValue(e.UID)
	if uid == "" {
		uid = icsValue(e.ID)
	}
	changed := stamp(parseTime(e.Updated)).Format(icsUTC)
	l := []string{"BEGIN:VEVENT", "UID:" + uid, "DTSTAMP:" + changed, start}
	if end, err := e.End.line("DTEND", z); err == nil {
		l = append(l, end)
	}
	l = append(l, rules...)
	l = append(l, "SUMMARY:"+icsText(e.Summary))
	if s := strings.TrimSpace(e.Location); s != "" {
		l = append(l, "LOCATION:"+icsText(s))
	}
	if s := e.text(); s != "" {
		l = append(l, "DESCRIPTION:"+icsText(s))
	}
	if a := icsValue(e.Organizer.Email); a != "" {
		l = append(l, "ORGANIZER;CN="+icsParam(cmp.Or(e.Organizer.Name, a))+":mailto:"+a)
	}
	for _, a := range e.Attendees {
		addr := icsValue(a.Email)
		if addr == "" {
			continue
		}
		role, kind := "REQ-PARTICIPANT", ""
		if a.Optional {
			role = "OPT-PARTICIPANT"
		}
		if a.Resource {
			kind = ";CUTYPE=RESOURCE"
		}
		stat := map[string]string{"accepted": "ACCEPTED", "declined": "DECLINED", "tentative": "TENTATIVE"}[a.Response]
		l = append(l, fmt.Sprintf("ATTENDEE;CN=%s%s;ROLE=%s;PARTSTAT=%s:mailto:%s", icsParam(cmp.Or(a.Name, addr)), kind, role, cmp.Or(stat, "NEEDS-ACTION"), addr))
	}
	for _, a := range e.Attachments {
		if u := icsValue(a.URL); u != "" {
			l = append(l, "ATTACH:"+u)
		}
	}
	switch e.Visibility {
	case "public", "private", "confidential":
		l = append(l, "CLASS:"+strings.ToUpper(e.Visibility))
	}
	if e.Transparency == "transparent" {
		l = append(l, "TRANSP:TRANSPARENT")
	}
	switch e.Status {
	case "confirmed", "tentative":
		l = append(l, "STATUS:"+strings.ToUpper(e.Status))
	}
	if n, err := strconv.ParseUint(e.Sequence.String(), 10, 31); err == nil && n > 0 {
		l = append(l, fmt.Sprintf("SEQUENCE:%d", n))
	}
	if t := parseTime(e.Created); !t.IsZero() {
		l = append(l, "CREATED:"+stamp(t).Format(icsUTC))
	}
	l = append(l, "LAST-MODIFIED:"+changed)
	rem := e.Reminders.Overrides
	if e.Reminders.UseDefault {
		rem = cal.Reminder
	}
	for _, r := range rem {
		n, err := strconv.ParseUint(r.Minutes.String(), 10, 31)
		if err != nil {
			continue
		}
		title := icsText(cmp.Or(strings.TrimSpace(e.Summary), "Reminder"))
		if r.Method == "email" {
			l = append(l, "BEGIN:VALARM", "ACTION:EMAIL", "SUMMARY:"+title, "DESCRIPTION:"+title, "ATTENDEE:mailto:"+icsValue(account))
		} else {
			l = append(l, "BEGIN:VALARM", "ACTION:DISPLAY", "DESCRIPTION:"+title)
		}
		l = append(l, fmt.Sprintf("TRIGGER:-PT%dM", n), "END:VALARM")
	}
	return append(l, "END:VEVENT"), nil
}

// text is the description with the ways to join the conference, which have
// no property of their own.
func (e *event) text() string {
	s := strings.TrimSpace(e.Description)
	var join []string
	add := func(uri, pin string) {
		if uri = icsValue(uri); uri == "" || strings.Contains(s, uri) || slices.Contains(join, uri) {
			return
		}
		if pin != "" {
			uri += " (PIN " + pin + ")"
		}
		join = append(join, uri)
	}
	for _, x := range e.Conference.Entries {
		add(x.URI, x.PIN)
	}
	if len(e.Conference.Entries) == 0 {
		add(e.Hangout, "")
	}
	if len(join) == 0 {
		return s
	}
	return strings.TrimSpace(s + "\n\nConference:\n" + strings.Join(join, "\n"))
}

// name is the file name: the start, the title and a hash of the ID.
func (s *series) name() string {
	e := s.first()
	id := e.ID
	if s.main == nil {
		id = e.SeriesID
	}
	title := "(no title)"
	if strings.TrimSpace(e.Summary) != "" {
		title = cleanName(e.Summary, 80)
	}
	t, _ := e.Start.when()
	ts := stamp(t).Format("2006-01-02 1504")
	if e.Start.Date != "" {
		ts = stamp(t).Format("2006-01-02")
	}
	return fmt.Sprintf("%s %s [%s].ics", ts, title, idHash(id))
}

// madeItem is a file made from a list instead of downloaded. Its size counts
// as well as its time: not every change (a reminder, a renamed label of
// contacts) moves the time.
func madeItem(name string, changed time.Time, content []byte, err error) item {
	return item{name: name, mtime: changed, size: int64(len(content)), sized: err == nil,
		open: func(context.Context) (io.ReadCloser, error) {
			if err != nil {
				return nil, err
			}
			return io.NopCloser(bytes.NewReader(content)), nil
		}}
}

// calendars stores each calendar an account owns as a folder of .ics files.
func (b *backup) calendars(ctx context.Context, u User, at string, ptree *repo.Tree) (*repo.Tree, error) {
	s := b.c.As(u.Email, ScopeCalendar)
	var cals []calendar
	q := url.Values{"maxResults": {"250"}, "minAccessRole": {"owner"}, "showHidden": {"true"},
		"fields": {"nextPageToken,items(id,summary,summaryOverride,accessRole,deleted,defaultReminders)"}}
	err := pages(ctx, s, CalendarURL+"/users/me/calendarList?"+q.Encode(), "items", 0, func(cs []calendar) error {
		for _, c := range cs {
			if c.ID != "" && c.Role == "owner" && !c.Deleted {
				cals = append(cals, c)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(cals, func(i, j int) bool { return cals[i].ID < cals[j].ID })
	cals = slices.CompactFunc(cals, func(a, b calendar) bool { return a.ID == b.ID })
	es := make([]named, len(cals))
	for i, c := range cals {
		es[i] = named{id: c.ID, name: cleanName(cmp.Or(c.Override, c.Summary, c.ID), 120)}
	}
	names := stableNames(es)
	t := &repo.Tree{}
	for i := range cals {
		cal, name := &cals[i], names[i]
		pt := b.subtree(ctx, ptree, name)
		var evs []event
		// Without showDeleted the list still has the cancelled occurrences
		// of series, as long as they are not expanded.
		q := url.Values{"singleEvents": {"false"}, "showDeleted": {"false"}, "maxResults": {"2500"}, "fields": {eventFields}}
		err := pages(ctx, s, CalendarURL+"/calendars/"+url.PathEscape(cal.ID)+"/events?"+q.Encode(), "items", 0, func(es []event) error {
			evs = append(evs, es...)
			return nil
		})
		if err != nil {
			if fatal(ctx, err) {
				return nil, err
			}
			if IsNotFound(err) {
				continue // deleted meanwhile
			}
			b.addError(at+"/"+name, err)
			n, ok, err := b.keep(ctx, name, pt)
			if err != nil {
				return nil, err
			}
			if ok {
				t.Nodes = append(t.Nodes, n)
			}
			continue
		}
		var items []item
		used := map[string]bool{}
		for _, sr := range groupEvents(evs) {
			body, err := sr.ics(cal, u.Email)
			items = append(items, madeItem(uniqueName(used, sr.name()), sr.updated(), body, err))
		}
		nodes, err := b.files(ctx, at+"/"+name, items, pt)
		if err != nil {
			return nil, err
		}
		n, err := b.dirNode(ctx, name, &repo.Tree{Nodes: nodes})
		if err != nil {
			return nil, err
		}
		t.Nodes = append(t.Nodes, n)
	}
	return t, nil
}

// person is a contact.
type person struct {
	Resource string `json:"resourceName"`
	Metadata struct {
		Sources []struct {
			Type    string `json:"type"`
			Updated string `json:"updateTime"`
		} `json:"sources"`
	} `json:"metadata"`
	Names []struct {
		Display string `json:"displayName"`
		Family  string `json:"familyName"`
		Given   string `json:"givenName"`
		Middle  string `json:"middleName"`
		Prefix  string `json:"honorificPrefix"`
		Suffix  string `json:"honorificSuffix"`
	} `json:"names"`
	Nicknames     []typed `json:"nicknames"`
	Emails        []typed `json:"emailAddresses"`
	Phones        []typed `json:"phoneNumbers"`
	URLs          []typed `json:"urls"`
	Notes         []typed `json:"biographies"`
	Organizations []struct {
		Name       string `json:"name"`
		Department string `json:"department"`
		Title      string `json:"title"`
	} `json:"organizations"`
	Addresses []struct {
		Type     string `json:"type"`
		Text     string `json:"formattedValue"`
		POBox    string `json:"poBox"`
		Street   string `json:"streetAddress"`
		Extended string `json:"extendedAddress"`
		City     string `json:"city"`
		Region   string `json:"region"`
		Postal   string `json:"postalCode"`
		Country  string `json:"country"`
	} `json:"addresses"`
	Birthdays []struct {
		Date personDate `json:"date"`
	} `json:"birthdays"`
	Events []struct {
		Type string     `json:"type"`
		Date personDate `json:"date"`
	} `json:"events"`
	Relations []struct {
		Person string `json:"person"`
		Type   string `json:"type"`
	} `json:"relations"`
	IMs []struct {
		Username string `json:"username"`
		Protocol string `json:"protocol"`
	} `json:"imClients"`
	Custom []struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	} `json:"userDefined"`
	Memberships []struct {
		Group struct {
			Resource string `json:"contactGroupResourceName"`
		} `json:"contactGroupMembership"`
	} `json:"memberships"`
}

type typed struct {
	Value string `json:"value"`
	Type  string `json:"type"`
}

// personDate may have no year (a birthday).
type personDate struct {
	Year  json.Number `json:"year"`
	Month json.Number `json:"month"`
	Day   json.Number `json:"day"`
}

func (d personDate) String() string {
	n := func(v json.Number, most uint64) uint64 {
		if x, err := strconv.ParseUint(v.String(), 10, 32); err == nil && x <= most {
			return x
		}
		return 0
	}
	y, m, day := n(d.Year, 9999), n(d.Month, 12), n(d.Day, 31)
	switch {
	case m == 0 || day == 0:
		return ""
	case y == 0:
		return fmt.Sprintf("--%02d-%02d", m, day)
	}
	return fmt.Sprintf("%04d-%02d-%02d", y, m, day)
}

const personFields = "names,nicknames,emailAddresses,phoneNumbers,urls,biographies,organizations,addresses,birthdays,events,relations,imClients,userDefined,memberships,metadata"

func (p *person) updated() time.Time {
	var t time.Time
	for _, s := range p.Metadata.Sources {
		if u := parseTime(s.Updated); u.After(t) {
			t = u
		}
	}
	return t
}

// title is the name to show and to name the file by.
func (p *person) title() string {
	for _, n := range p.Names {
		if s := strings.TrimSpace(cmp.Or(n.Display, strings.TrimSpace(n.Given+" "+n.Family))); s != "" {
			return s
		}
	}
	for _, o := range p.Organizations {
		if s := strings.TrimSpace(o.Name); s != "" {
			return s
		}
	}
	for _, l := range [][]typed{p.Nicknames, p.Emails, p.Phones} {
		for _, v := range l {
			if s := strings.TrimSpace(v.Value); s != "" {
				return s
			}
		}
	}
	return "(no name)"
}

var phoneTypes = map[string]string{"home": "HOME,VOICE", "work": "WORK,VOICE", "mobile": "CELL", "homefax": "HOME,FAX", "workfax": "WORK,FAX",
	"otherfax": "FAX", "pager": "PAGER", "workmobile": "WORK,CELL", "workpager": "WORK,PAGER", "main": "PREF,VOICE"}

// vcard is the contact as a vCard 3.0 file; groups are the names of the
// labels by their resource name.
func (p *person) vcard(groups map[string]string) []byte {
	l := []string{"BEGIN:VCARD", "VERSION:3.0", "FN:" + icsText(p.title())}
	if len(p.Names) > 0 {
		n := p.Names[0]
		l = append(l, "N:"+strings.Join([]string{icsText(n.Family), icsText(n.Given), icsText(n.Middle), icsText(n.Prefix), icsText(n.Suffix)}, ";"))
	} else {
		l = append(l, "N:;;;;")
	}
	for _, n := range p.Nicknames {
		l = append(l, "NICKNAME:"+icsText(n.Value))
	}
	for _, o := range p.Organizations {
		if o.Name != "" || o.Department != "" {
			l = append(l, "ORG:"+icsText(o.Name)+";"+icsText(o.Department))
		}
		if o.Title != "" {
			l = append(l, "TITLE:"+icsText(o.Title))
		}
	}
	place := func(t string) string { // HOME or WORK as a further type
		if t = strings.ToUpper(t); t == "HOME" || t == "WORK" {
			return t
		}
		return "OTHER"
	}
	for i, e := range p.Emails {
		if a := icsValue(e.Value); a != "" {
			typ := "INTERNET"
			if t := place(e.Type); t != "OTHER" {
				typ += "," + t
			}
			if i == 0 {
				typ += ",PREF"
			}
			l = append(l, "EMAIL;TYPE="+typ+":"+a)
		}
	}
	for _, t := range p.Phones {
		l = append(l, "TEL;TYPE="+cmp.Or(phoneTypes[strings.ToLower(t.Type)], "VOICE")+":"+icsText(t.Value))
	}
	for _, a := range p.Addresses {
		street := a.Street
		if street+a.POBox+a.Extended+a.City+a.Region+a.Postal+a.Country == "" {
			street = a.Text
		}
		l = append(l, "ADR;TYPE="+place(a.Type)+":"+strings.Join([]string{icsText(a.POBox), icsText(a.Extended), icsText(street),
			icsText(a.City), icsText(a.Region), icsText(a.Postal), icsText(a.Country)}, ";"))
	}
	for _, d := range p.Birthdays {
		if s := d.Date.String(); s != "" {
			l = append(l, "BDAY:"+s)
			break
		}
	}
	for _, u := range p.URLs {
		if s := icsValue(u.Value); s != "" {
			l = append(l, "URL:"+s)
		}
	}
	for _, m := range p.IMs {
		if m.Username != "" {
			l = append(l, "X-IM;TYPE="+icsParam(cmp.Or(m.Protocol, "other"))+":"+icsText(m.Username))
		}
	}
	// What vCard 3.0 has no property for goes to the note, where a person
	// can read it.
	var notes []string
	for _, n := range p.Notes {
		notes = append(notes, n.Value)
	}
	for _, e := range p.Events {
		if s := e.Date.String(); s != "" {
			notes = append(notes, cmp.Or(e.Type, "event")+": "+s)
		}
	}
	for _, r := range p.Relations {
		notes = append(notes, cmp.Or(r.Type, "relation")+": "+r.Person)
	}
	for _, c := range p.Custom {
		notes = append(notes, c.Key+": "+c.Value)
	}
	if s := strings.TrimSpace(strings.Join(notes, "\n")); s != "" {
		l = append(l, "NOTE:"+icsText(s))
	}
	var cats []string
	for _, m := range p.Memberships {
		if g := groups[m.Group.Resource]; g != "" {
			cats = append(cats, icsText(g))
		}
	}
	if len(cats) > 0 {
		sort.Strings(cats)
		l = append(l, "CATEGORIES:"+strings.Join(cats, ","))
	}
	return foldLines(append(l, "REV:"+stamp(p.updated()).Format(icsUTC), "END:VCARD"))
}

// contacts stores the contacts of an account as .vcf files.
func (b *backup) contacts(ctx context.Context, u User, at string, ptree *repo.Tree) (*repo.Tree, error) {
	s := b.c.As(u.Email, ScopeContacts)
	groups := map[string]string{}
	err := pages(ctx, s, PeopleURL+"/contactGroups?pageSize=1000&groupFields=name,groupType", "contactGroups", 0, func(gs []struct {
		Resource string `json:"resourceName"`
		Name     string `json:"name"`
		Type     string `json:"groupType"`
	}) error {
		for _, g := range gs {
			switch {
			case g.Type == "USER_CONTACT_GROUP":
				groups[g.Resource] = g.Name
			case g.Resource == "contactGroups/starred":
				groups[g.Resource] = "Starred"
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var items []item
	used := map[string]bool{}
	seen := map[string]bool{}
	q := url.Values{"pageSize": {"1000"}, "personFields": {personFields}, "sources": {"READ_SOURCE_TYPE_CONTACT"}}
	err = pages(ctx, s, PeopleURL+"/people/me/connections?"+q.Encode(), "connections", 0, func(ps []person) error {
		for i := range ps {
			p := &ps[i]
			if p.Resource == "" || seen[p.Resource] {
				continue
			}
			seen[p.Resource] = true
			name := fmt.Sprintf("%s [%s].vcf", cleanName(p.title(), 80), idHash(p.Resource))
			items = append(items, madeItem(uniqueName(used, name), p.updated(), p.vcard(groups), nil))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	nodes, err := b.files(ctx, at, items, ptree)
	if err != nil {
		return nil, err
	}
	return &repo.Tree{Nodes: nodes}, nil
}
