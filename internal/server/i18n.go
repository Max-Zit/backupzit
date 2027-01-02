package server

import (
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

// The console speaks English and Serbian. Templates mark visible text with
// {{T "English text"}}; a catalog per language maps the English text to the
// translation (tools/i18n lists the texts and the missing translations).
// Untranslated texts stay English.

//go:embed i18n/*.json
var catalogFS embed.FS

// language is a console language.
type language struct {
	Code, Name string
	msgs       map[string]string
}

// languages are offered in this order; Name is the language's own name.
var languages = []*language{
	{Code: "en", Name: "English"},
	{Code: "de", Name: "Deutsch"},
	{Code: "fr", Name: "Français"},
	{Code: "es", Name: "Español"},
	{Code: "it", Name: "Italiano"},
	{Code: "pt", Name: "Português (Brasil)"},
	{Code: "pt-PT", Name: "Português (Portugal)"},
	{Code: "nl", Name: "Nederlands"},
	{Code: "pl", Name: "Polski"},
	{Code: "cs", Name: "Čeština"},
	{Code: "sr", Name: "Srpski"},
	{Code: "tr", Name: "Türkçe"},
	{Code: "ru", Name: "Русский"},
	{Code: "zh", Name: "中文（简体）"},
	{Code: "ja", Name: "日本語"},
}

const langCookie = "bz_lang"

func init() {
	var ok []*language
	for _, l := range languages {
		b, err := catalogFS.ReadFile("i18n/" + l.Code + ".json")
		if err != nil {
			if l.Code == "en" {
				ok = append(ok, l)
			}
			continue // no catalog yet: not offered
		}
		if err := json.Unmarshal(b, &l.msgs); err != nil {
			panic(fmt.Sprintf("i18n/%s.json: %v", l.Code, err))
		}
		ok = append(ok, l)
	}
	languages = ok
}

// T translates an English text (a fmt format when args are given). A
// translation may hold plural forms separated by "|"; the first argument
// chooses one (see pluralForm).
func (l *language) T(s string, args ...any) string {
	if t, ok := l.msgs[s]; ok && t != "" {
		s = t
		if strings.Contains(s, "|") && len(args) > 0 {
			if n, ok := args[0].(int); ok {
				s = pluralForm(l.Code, n, strings.Split(s, "|"))
			}
		}
	}
	if len(args) > 0 {
		return fmt.Sprintf(s, args...)
	}
	return s
}

// N is a noun for a count: the English singular or plural, or the
// language's plural form of the plural's translation.
func (l *language) N(n int, singular, plural string) string {
	if t, ok := l.msgs[plural]; ok && strings.Contains(t, "|") {
		return pluralForm(l.Code, n, strings.Split(t, "|"))
	}
	if n == 1 {
		return l.T(singular)
	}
	return l.T(plural)
}

// pluralForm picks one of the plural forms of a translation (the CLDR
// rules for integers): Chinese and Japanese have one form; English, German
// and most others two (1 / other; French and Brazilian Portuguese also
// count 0 as one, European Portuguese does not); Czech three (1 / 2–4 / other); Polish, Russian and Serbian three
// (one / few / many, by the last digits).
func pluralForm(code string, n int, forms []string) string {
	m10, m100 := n%10, n%100
	i := 1
	switch code {
	case "zh", "ja":
		i = 0
	case "fr", "pt":
		if n == 0 || n == 1 {
			i = 0
		}
	case "cs":
		switch {
		case n == 1:
			i = 0
		case n >= 2 && n <= 4:
			i = 1
		default:
			i = 2
		}
	case "pl":
		switch {
		case n == 1:
			i = 0
		case m10 >= 2 && m10 <= 4 && (m100 < 12 || m100 > 14):
			i = 1
		default:
			i = 2
		}
	case "sr", "ru":
		switch {
		case m10 == 1 && m100 != 11:
			i = 0
		case m10 >= 2 && m10 <= 4 && (m100 < 12 || m100 > 14):
			i = 1
		default:
			i = 2
		}
	default:
		if n == 1 {
			i = 0
		}
	}
	if i >= len(forms) {
		i = len(forms) - 1
	}
	return forms[i]
}

func languageByCode(code string) *language {
	for _, l := range languages {
		if l.Code == code {
			return l
		}
	}
	return nil
}

// requestLanguage is the language chosen with the switch in the console
// (cookie), else the browser's preference, else English.
func requestLanguage(r *http.Request) *language {
	if c, err := r.Cookie(langCookie); err == nil {
		if l := languageByCode(c.Value); l != nil {
			return l
		}
	}
	for _, part := range strings.Split(r.Header.Get("Accept-Language"), ",") {
		tag := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(strings.SplitN(part, ";", 2)[0])), "_", "-")
		// A language for one region (pt-PT) only for that region; the
		// other regions get the language's general catalog (pt-BR, pt-AO
		// and plain pt: pt).
		for _, l := range languages {
			if strings.Contains(l.Code, "-") && strings.EqualFold(l.Code, tag) {
				return l
			}
		}
		primary, _, _ := strings.Cut(tag, "-")
		if alias, ok := languageAliases[primary]; ok {
			primary = alias
		}
		if l := languageByCode(primary); l != nil {
			return l
		}
	}
	return languages[0]
}

// languageAliases map browser languages to a close console language.
var languageAliases = map[string]string{"hr": "sr", "bs": "sr", "sh": "sr", "cnr": "sr", "sk": "cs"}

// langFuncs are the template functions of a language: T, and the helpers
// whose output is text.
func langFuncs(l *language) template.FuncMap {
	return template.FuncMap{
		"T":         l.T,
		"N":         l.N,
		"lang":      func() string { return l.Code },
		"languages": func() []*language { return languages },
		// Dates and times: the rule is in datetime.go.
		"ago":           func(t any) string { return agoText(l, t) },
		"ts":            func(t any) string { return tsText(l, t) },
		"when":          func(t any) template.HTML { return whenHTML(l, t) },
		"reportleftout": func(rep *Report) string { return rep.LeftOutIn(l) },
		"nextwhen":      func(stored string) template.HTML { return nextWhenHTML(l, stored) },
		"monthyear":     func(t time.Time) string { return monthYearText(l, t) },
		"daymonth":      func(t time.Time) string { return dayMonthText(l, t, true) },
		"periodlabel":   func(p Period) string { return periodLabel(l, p) },
		"clock":         func() map[string]any { return clockData(l) },
		"schedule":      func(stored string) string { return describeSchedule(l, stored) },
		"nextrun":       func(stored string) string { return nextRunText(l, stored) },
		"kindtitle":     func(k string) string { return l.T(kindTitleEN(k)) },
		"stopquestion":  func(k string) string { return stopQuestion(l, k) },
		"jobkind":       func(k string) string { return l.T(jobKindTitle(k)) },
		"coverage":      func(c *JobCoverage) string { return c.SummaryIn(l) },
		"retention":     func(p repo.RetentionPolicy) string { return retentionText(l, p) },
		"minutesText":   func(m int) string { return minutesTextIn(l, m) },
		"usagechart":    func(u *TargetUsage) template.HTML { return usageChart(l, u) },
		"skew":          func(d time.Duration) string { return skewShort(l, d) },
		"groupscope":    func(scope string) string { return l.T(groupScopeTitle(scope)) },
		"reportsched":   func(rs ReportSchedule) string { return rs.DescribeIn(l) },
		"reportscope":   func(rep *Report) string { return rep.ScopeIn(l) },
		"reportnote":    func(rep *Report) string { return rep.NoteIn(l) },
		"rpotext":       func(st RPOState) string { return rpoText(l, st) },
		"vmsel":         func(paths []string, exclude ...[]string) string { return describeVMSelection(l, paths, exclude...) },
		"imagesel":      func(disk *int, parts []int) string { return describeImageSelection(l, disk, parts) },
	}
}

// retentionText describes a retention policy, e.g. "keep 7 daily and 4 weekly".
func retentionText(l *language, p repo.RetentionPolicy) string {
	if p.Empty() {
		return l.T("keep all backups")
	}
	var s []string
	add := func(n int, format string) {
		if n > 0 {
			s = append(s, l.T(format, n))
		}
	}
	add(p.KeepLast, "%d most recent")
	add(p.KeepDaily, "%d daily")
	add(p.KeepWeekly, "%d weekly")
	add(p.KeepMonthly, "%d monthly")
	add(p.KeepYearly, "%d yearly")
	list := s[len(s)-1]
	if len(s) > 1 {
		list = l.T("%s and %s", strings.Join(s[:len(s)-1], ", "), list)
	}
	return l.T("keep %s", list)
}

// handleLanguage serves POST /lang: remembers the language in a cookie and
// returns to the page.
func (s *Server) handleLanguage(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && !sameOrigin(r) {
		http.Error(w, "cross-site request rejected", http.StatusForbidden)
		return
	}
	if l := languageByCode(r.FormValue("lang")); l != nil {
		http.SetCookie(w, &http.Cookie{Name: langCookie, Value: l.Code, Path: "/", MaxAge: 5 * 365 * 24 * 3600, HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: s.guard.Secure(r)}) // #nosec G124 -- language choice, not sensitive
	}
	back := r.FormValue("back")
	if back == "" || !localPath(back) {
		back = refererPath(r)
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// refererPath is the console page a form was sent from (path and query,
// without a signed message so it does not show again), or "/".
func refererPath(r *http.Request) string {
	back := ""
	if u, err := url.Parse(r.Referer()); err == nil && u.Path != "" {
		back = u.Path
		if u.RawQuery != "" && !strings.Contains(u.RawQuery, "sig=") {
			back += "?" + u.RawQuery
		}
	}
	if !localPath(back) {
		return "/"
	}
	return back
}

// localPath tells whether p is a path on this console, safe to redirect to.
// Browsers read "/\host" like "//host", another site, and drop tabs and
// line breaks ("/<tab>/host" is "//host" too), so control characters are
// refused.
func localPath(p string) bool {
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.Contains(p, `\`) {
		return false
	}
	return !strings.ContainsFunc(p, func(r rune) bool { return r < 0x20 || r == 0x7f })
}
