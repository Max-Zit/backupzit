package server

import (
	"fmt"
	"html/template"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Dates and times in the console follow the selected language (#175). The
// helpers here are the one place that formats a time for a person; the
// templates reach them through langFuncs.
//
// The rule:
//   - Tables and lists show a time as relative text ("3 h ago", "in 5 h")
//     with the exact date and time in the tooltip: {{when .T}}, and
//     {{nextwhen .Schedule}} for the next run of a job.
//   - Where the exact time is the point, the absolute date and time is
//     shown: {{ts .T}} (sometimes followed by {{ago .T}}). That is detail
//     pages (the fields of a run, a job, a user …), sentences, restore
//     points (they are named by their time), file modification times, audit
//     log rows and the report page (it is printed and read later).
//   - Both use the usual numeric date of the language with a 24-hour clock,
//     in the console's time zone as before (Local). English keeps ISO 8601
//     (2026-10-27 23:00:05): it reads the same to US and UK readers, sorts,
//     and matches the API, CSV files and logs.
//   - CSV exports, the REST API, logs, file names and other machine-readable
//     output stay RFC 3339 / ISO and do not use these helpers.

// dateStyle is how a language writes dates (Go layouts).
type dateStyle struct {
	date      string // day, month and year
	dayMonth  string // day and month: calendar agenda, chart axis
	monthYear string // month heading; "" = month name + year
}

// dateStyles hold the usual short date of each console language (CLDR,
// with day and month padded where the language does so).
var dateStyles = map[string]dateStyle{
	"en":    {date: "2006-01-02", dayMonth: "2 Jan"},
	"de":    {date: "02.01.2006", dayMonth: "2.1."},
	"fr":    {date: "02/01/2006", dayMonth: "02/01"},
	"es":    {date: "02/01/2006", dayMonth: "2/1"},
	"it":    {date: "02/01/2006", dayMonth: "2/1"},
	"pt":    {date: "02/01/2006", dayMonth: "02/01"},
	"pt-PT": {date: "02/01/2006", dayMonth: "02/01"},
	"nl":    {date: "02-01-2006", dayMonth: "2-1"},
	"pl":    {date: "02.01.2006", dayMonth: "02.01"},
	"cs":    {date: "2. 1. 2006", dayMonth: "2. 1."},
	"sr":    {date: "02.01.2006.", dayMonth: "2.1."},
	"tr":    {date: "02.01.2006", dayMonth: "02.01"},
	"ru":    {date: "02.01.2006", dayMonth: "02.01"},
	"zh":    {date: "2006/01/02", dayMonth: "1/2", monthYear: "2006年1月"},
	"ja":    {date: "2006/01/02", dayMonth: "1/2", monthYear: "2006年1月"},
}

// style is the date style of the language (English for an unknown one).
func (l *language) style() dateStyle {
	if s, ok := dateStyles[l.Code]; ok {
		return s
	}
	return dateStyles["en"]
}

// dateTimeText is the date and time with seconds, e.g. 27.10.2026 23:00:05.
func dateTimeText(l *language, t time.Time) string {
	return t.Local().Format(l.style().date + " 15:04:05")
}

// dateTimeMinText is the date and time without seconds (schedules).
func dateTimeMinText(l *language, t time.Time) string {
	return t.Local().Format(l.style().date + " 15:04")
}

// dateText is the date alone.
func dateText(l *language, t time.Time) string {
	return t.Format(l.style().date)
}

// dayMonthText is a short day and month with the weekday, e.g. "Mo 27.10."
// (calendar agenda), or without it.
func dayMonthText(l *language, t time.Time, weekday bool) string {
	s := t.Format(l.style().dayMonth)
	if weekday {
		s = l.T(t.Format("Mon")) + " " + s
	}
	return s
}

// monthYearText is a month heading, e.g. "Oktober 2026", "2026年10月".
func monthYearText(l *language, t time.Time) string {
	if f := l.style().monthYear; f != "" {
		return t.Format(f)
	}
	m := l.T(t.Format("January"))
	if r, n := utf8.DecodeRuneInString(m); r != utf8.RuneError {
		m = string(unicode.ToUpper(r)) + m[n:]
	}
	return m + " " + t.Format("2006")
}

// periodLabel names a report period on the console page: the day with its
// weekday, or the first and the last day.
func periodLabel(l *language, p Period) string {
	last := p.To.AddDate(0, 0, -1)
	if p.From.Equal(last) {
		return l.T(p.From.Format("Mon")) + " " + dateText(l, p.From)
	}
	return dateText(l, p.From) + " – " + dateText(l, last)
}

// relText says how long ago t was, or how soon it comes ("in 5 h").
func relText(l *language, t, now time.Time) string {
	d := now.Sub(t)
	if d < 0 {
		f := -d
		switch {
		case f < time.Minute:
			return l.T("just now")
		case f < time.Hour:
			return l.T("in %d min", int(f.Minutes()))
		case f < 48*time.Hour:
			return l.T("in %d h", int(f.Hours()))
		}
		return l.T("in %d days", int(f.Hours()/24))
	}
	switch {
	case d < time.Minute:
		return l.T("just now")
	case d < time.Hour:
		return l.T("%d min ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return l.T("%d h ago", int(d.Hours()))
	}
	return l.T("%d days ago", int(d.Hours()/24))
}

// timeArg reads a template argument: a time or a pointer to one. nilPtr
// tells a nil pointer from a value of another type.
func timeArg(v any) (t time.Time, ok, nilPtr bool) {
	switch x := v.(type) {
	case time.Time:
		return x, true, false
	case *time.Time:
		if x == nil {
			return time.Time{}, false, true
		}
		return *x, true, false
	}
	return time.Time{}, false, false
}

// tsText is {{ts}}: the absolute date and time, "—" for none.
func tsText(l *language, v any) string {
	t, ok, nilPtr := timeArg(v)
	switch {
	case nilPtr:
		return "—"
	case !ok:
		return ""
	}
	return dateTimeText(l, t)
}

// agoText is {{ago}}: how long ago t was as plain text (for sentences and
// next to an absolute time); "never" for none.
func agoText(l *language, v any) string {
	t, ok, nilPtr := timeArg(v)
	switch {
	case nilPtr:
		return l.T("never")
	case !ok:
		return ""
	}
	return relText(l, t, time.Now())
}

// whenHTML is {{when}}, the time of a table cell or list: the relative
// text, the exact date and time in the tooltip; "never" for none.
func whenHTML(l *language, v any) template.HTML {
	t, ok, nilPtr := timeArg(v)
	switch {
	case nilPtr || (ok && t.IsZero()):
		return template.HTML(template.HTMLEscapeString(l.T("never"))) // #nosec G203 -- escaped
	case !ok:
		return ""
	}
	return timeElement(t, dateTimeText(l, t), relText(l, t, time.Now()))
}

// nextWhenHTML is {{nextwhen}}: the next run of a schedule like {{when}},
// with the weekday in the tooltip; "—" when it does not run by itself.
func nextWhenHTML(l *language, stored string) template.HTML {
	t := NextRun(stored, time.Now())
	if t.IsZero() {
		return "—"
	}
	return timeElement(t, nextRunAt(l, t), relText(l, t, time.Now()))
}

// nextRunAt is a next run with its weekday, e.g. "Di 27.10.2026 23:00".
func nextRunAt(l *language, t time.Time) string {
	t = t.Local()
	return l.T(t.Format("Mon")) + " " + dateTimeMinText(l, t)
}

// timeElement is <time> with the machine-readable time, the tooltip and
// the visible text.
func timeElement(t time.Time, title, text string) template.HTML {
	return template.HTML(fmt.Sprintf(`<time datetime="%s" title="%s">%s</time>`, // #nosec G203 -- every value is escaped
		t.UTC().Format(time.RFC3339), template.HTMLEscapeString(title), template.HTMLEscapeString(text)))
}

// clockData is the sidebar clock: the console's current time in the
// language's format; app.js keeps it ticking (MS: Unix ms, Off: zone offset
// in s, Fmt: the pattern with YYYY MM DD M D hh mm ss).
func clockData(l *language) map[string]any {
	now := time.Now()
	_, off := now.Zone()
	return map[string]any{"Text": dateTimeText(l, now), "MS": now.UnixMilli(), "Off": off, "Fmt": jsDatePattern(l.style().date + " 15:04:05")}
}

// jsDatePattern turns a Go layout into the token pattern of the sidebar
// clock in app.js.
func jsDatePattern(layout string) string {
	return strings.NewReplacer("2006", "YYYY", "01", "MM", "02", "DD", "15", "hh", "04", "mm", "05", "ss", "1", "M", "2", "D").Replace(layout)
}
