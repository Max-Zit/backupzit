package server

import (
	"strings"
	"testing"
	"time"
)

// Every console language writes a date and time its usual way (#175);
// English keeps ISO 8601.
func TestDateTimeTextPerLanguage(t *testing.T) {
	at := time.Date(2026, 10, 7, 23, 4, 5, 0, time.Local)
	want := map[string]string{
		"en":    "2026-10-07 23:04:05",
		"de":    "07.10.2026 23:04:05",
		"fr":    "07/10/2026 23:04:05",
		"es":    "07/10/2026 23:04:05",
		"it":    "07/10/2026 23:04:05",
		"pt":    "07/10/2026 23:04:05",
		"pt-PT": "07/10/2026 23:04:05",
		"nl":    "07-10-2026 23:04:05",
		"pl":    "07.10.2026 23:04:05",
		"cs":    "7. 10. 2026 23:04:05",
		"sr":    "07.10.2026. 23:04:05",
		"tr":    "07.10.2026 23:04:05",
		"ru":    "07.10.2026 23:04:05",
		"zh":    "2026/10/07 23:04:05",
		"ja":    "2026/10/07 23:04:05",
	}
	for _, l := range languages {
		w, ok := want[l.Code]
		if !ok {
			t.Errorf("%s: no expected format in this test", l.Code)
			continue
		}
		if _, ok := dateStyles[l.Code]; !ok {
			t.Errorf("%s: no date style", l.Code)
		}
		if got := dateTimeText(l, at); got != w {
			t.Errorf("%s: dateTimeText = %q, want %q", l.Code, got, w)
		}
		if got, w := tsText(l, at), w; got != w {
			t.Errorf("%s: ts = %q, want %q", l.Code, got, w)
		}
		if got, w := tsText(l, &at), w; got != w {
			t.Errorf("%s: ts of a pointer = %q, want %q", l.Code, got, w)
		}
		if got := dateTimeMinText(l, at); got != strings.TrimSuffix(w, ":05") {
			t.Errorf("%s: dateTimeMinText = %q", l.Code, got)
		}
	}
	if len(want) != len(languages) {
		t.Errorf("%d languages expected, %d offered", len(want), len(languages))
	}
	var none *time.Time
	if got := tsText(languages[0], none); got != "—" {
		t.Errorf("ts of nil = %q", got)
	}
	if got := tsText(languages[0], "x"); got != "" {
		t.Errorf("ts of a string = %q", got)
	}
}

// Relative times go both ways and are translated.
func TestRelText(t *testing.T) {
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, time.Local)
	en, de, sr, ru, ja := languageByCode("en"), languageByCode("de"), languageByCode("sr"), languageByCode("ru"), languageByCode("ja")
	for _, c := range []struct {
		l    *language
		d    time.Duration
		want string
	}{
		{en, -20 * time.Second, "just now"},
		{en, 20 * time.Second, "just now"},
		{en, -5 * time.Minute, "5 min ago"},
		{en, 5 * time.Minute, "in 5 min"},
		{en, -3 * time.Hour, "3 h ago"},
		{en, 5*time.Hour + 10*time.Minute, "in 5 h"},
		{en, 47 * time.Hour, "in 47 h"},
		{en, 24 * time.Hour * 3, "in 3 days"},
		{en, 24 * time.Hour * 49, "in 49 days"},
		{de, -3 * time.Hour, "vor 3 h"},
		{de, 5 * time.Hour, "in 5 h"},
		{de, 24 * time.Hour * 3, "in 3 Tagen"},
		{sr, 24 * time.Hour * 2, "za 2 dana"},
		{sr, 24 * time.Hour * 21, "za 21 dan"},
		{ru, 24 * time.Hour * 5, "через 5 дней"},
		{ru, -24 * time.Hour * 3, "3 дня назад"},
		{ja, 30 * time.Minute, "30 分後"},
	} {
		if got := relText(c.l, now.Add(c.d), now); got != c.want {
			t.Errorf("%s %v: %q, want %q", c.l.Code, c.d, got, c.want)
		}
	}
	// Every language has its own words for the future (minutes and hours
	// may read as in English, e.g. German "in 5 h").
	for _, l := range languages[1:] {
		d := 5 * 24 * time.Hour
		if got := relText(l, now.Add(d), now); got == relText(en, now.Add(d), now) {
			t.Errorf("%s: %q is not translated", l.Code, got)
		}
	}
}

// {{when}} shows the relative time with the exact time in the tooltip and
// the machine-readable time in datetime.
func TestWhenHTML(t *testing.T) {
	at := time.Now().Add(-3*time.Hour - 10*time.Minute).Truncate(time.Second)
	fr := languageByCode("fr")
	got := string(whenHTML(fr, at))
	want := `<time datetime="` + at.UTC().Format(time.RFC3339) + `" title="` + dateTimeText(fr, at) + `">il y a 3 h</time>`
	if got != want {
		t.Errorf("when = %s\nwant   %s", got, want)
	}
	if got := string(whenHTML(fr, &at)); got != want {
		t.Errorf("when of a pointer = %s", got)
	}
	var none *time.Time
	if got := string(whenHTML(fr, none)); got != "jamais" {
		t.Errorf("when of nil = %q", got)
	}
	if got := string(whenHTML(fr, time.Time{})); got != "jamais" {
		t.Errorf("when of zero = %q", got)
	}
	// The tooltip and text are escaped.
	if got := timeElement(at, `"<x>`, "a&b"); !strings.Contains(string(got), `title="&#34;&lt;x&gt;"`) || !strings.Contains(string(got), ">a&amp;b<") {
		t.Errorf("not escaped: %s", got)
	}
	// The next run of a job follows the same rule, with the weekday in the tooltip.
	de := languageByCode("de")
	next := string(nextWhenHTML(de, Schedule{Kind: SchedDaily, Times: []string{"03:00"}, Days: []int{0, 1, 2, 3, 4, 5, 6}}.Encode()))
	if !strings.HasPrefix(next, `<time datetime="`) || !strings.Contains(next, `title="`) || !strings.Contains(next, ">in ") {
		t.Errorf("nextwhen = %s", next)
	}
	if got := nextWhenHTML(de, Schedule{Kind: SchedManual}.Encode()); got != "—" {
		t.Errorf("nextwhen of a manual job = %q", got)
	}
}

// Month headings, short days and report periods are translated too.
func TestDatePartsPerLanguage(t *testing.T) {
	day := time.Date(2026, 10, 27, 0, 0, 0, 0, time.Local) // a Tuesday
	for code, want := range map[string][3]string{
		"en": {"October 2026", "Tue 27 Oct", "Tue 2026-10-27"},
		"de": {"Oktober 2026", "Di 27.10.", "Di 27.10.2026"},
		"fr": {"Octobre 2026", "mar. 27/10", "mar. 27/10/2026"},
		"ru": {"Октябрь 2026", "Вт 27.10", "Вт 27.10.2026"},
		"sr": {"Oktobar 2026", "Uto 27.10.", "Uto 27.10.2026."},
		"zh": {"2026年10月", "周二 10/27", "周二 2026/10/27"},
		"ja": {"2026年10月", "火 10/27", "火 2026/10/27"},
	} {
		l := languageByCode(code)
		if got := monthYearText(l, day); got != want[0] {
			t.Errorf("%s: month %q, want %q", code, got, want[0])
		}
		if got := dayMonthText(l, day, true); got != want[1] {
			t.Errorf("%s: day %q, want %q", code, got, want[1])
		}
		if got := periodLabel(l, Period{From: day, To: day.AddDate(0, 0, 1)}); got != want[2] {
			t.Errorf("%s: period %q, want %q", code, got, want[2])
		}
	}
	de := languageByCode("de")
	if got := periodLabel(de, Period{From: day, To: day.AddDate(0, 0, 7)}); got != "27.10.2026 – 02.11.2026" {
		t.Errorf("week: %q", got)
	}
}

// The sidebar clock in app.js gets the same format as a token pattern.
func TestClockPattern(t *testing.T) {
	for code, want := range map[string]string{
		"en": "YYYY-MM-DD hh:mm:ss",
		"de": "DD.MM.YYYY hh:mm:ss",
		"cs": "D. M. YYYY hh:mm:ss",
		"sr": "DD.MM.YYYY. hh:mm:ss",
		"zh": "YYYY/MM/DD hh:mm:ss",
	} {
		c := clockData(languageByCode(code))
		if c["Fmt"] != want {
			t.Errorf("%s: %q, want %q", code, c["Fmt"], want)
		}
	}
}
