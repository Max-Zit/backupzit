package server

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

func TestScheduleInSerbian(t *testing.T) {
	sr := languageByCode("sr")
	for stored, want := range map[string]string{
		"0 22 * * *":         "Svaki dan u 22:00",
		"0 22 * * 1,2,3,4,5": "Pon–pet u 22:00",
		"0 3 * * 6":          "Sub u 03:00",
	} {
		if got := describeSchedule(sr, stored); got != want {
			t.Errorf("%s: %q, want %q", stored, got, want)
		}
	}
	if got := agoText(sr, time.Now().Add(-3*24*time.Hour)); got != "pre 3 dana" {
		t.Errorf("ago: %q", got)
	}
	if got := describeVMSelection(sr, []string{"*"}); got != "Svi VM-ovi (i kontejneri) na hostu" {
		t.Errorf("vm selection: %q", got)
	}
}

func TestRequestLanguage(t *testing.T) {
	for header, want := range map[string]string{"": "en", "sr-Latn-RS,sr;q=0.9": "sr", "hr-HR": "sr", "de-DE,en;q=0.8": "de", "fr-CA": "fr", "zh-CN,zh;q=0.9": "zh", "sk": "cs", "ko-KR,ko;q=0.9": "en"} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Accept-Language", header)
		if got := requestLanguage(r).Code; got != want {
			t.Errorf("%q: %s, want %s", header, got, want)
		}
	}
}

// European Portuguese only for Portugal; Brazil, plain "pt" and the other
// regions keep the existing Portuguese. A choice in the console wins.
func TestRequestLanguagePortuguese(t *testing.T) {
	for _, c := range []struct{ cookie, header, want string }{
		{"", "pt-PT", "pt-PT"},
		{"", "pt-pt,pt;q=0.9,en;q=0.8", "pt-PT"},
		{"", "pt_PT", "pt-PT"},
		{"", "pt-BR", "pt"},
		{"", "pt-BR,pt-PT;q=0.5", "pt"},
		{"", "pt", "pt"},
		{"", "pt,pt-PT;q=0.9", "pt"},
		{"", "pt-AO", "pt"},
		{"", "en-GB,pt-PT;q=0.8", "en"},
		{"pt", "pt-PT", "pt"},
		{"pt-PT", "pt-BR", "pt-PT"},
		{"de", "pt-PT", "de"},
		{"pt-pt", "", "en"}, // cookie values are exact codes
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Accept-Language", c.header)
		if c.cookie != "" {
			r.AddCookie(&http.Cookie{Name: langCookie, Value: c.cookie})
		}
		if got := requestLanguage(r).Code; got != c.want {
			t.Errorf("cookie %q, %q: %s, want %s", c.cookie, c.header, got, c.want)
		}
	}
	if l := languageByCode("pt-PT"); l == nil || l.Name != "Português (Portugal)" || languageByCode("pt").Name != "Português (Brasil)" {
		t.Errorf("language names: %+v", l)
	}
}

// European Portuguese counts 0 as plural, Brazilian Portuguese as singular
// (CLDR).
func TestPortuguesePlurals(t *testing.T) {
	forms := []string{"one", "other"}
	for _, c := range []struct {
		code string
		n    int
		want string
	}{{"pt", 0, "one"}, {"pt", 1, "one"}, {"pt", 2, "other"}, {"pt-PT", 0, "other"}, {"pt-PT", 1, "one"}, {"pt-PT", 2, "other"}} {
		if got := pluralForm(c.code, c.n, forms); got != c.want {
			t.Errorf("%s %d: %s, want %s", c.code, c.n, got, c.want)
		}
	}
}

func TestSerbianPlurals(t *testing.T) {
	sr := languageByCode("sr")
	for n, want := range map[int]string{1: "tačka vraćanja", 3: "tačke vraćanja", 5: "tačaka vraćanja", 12: "tačaka vraćanja", 21: "tačka vraćanja", 22: "tačke vraćanja"} {
		if got := sr.N(n, "restore point", "restore points"); got != want {
			t.Errorf("%d: %q, want %q", n, got, want)
		}
	}
	if got := languages[0].N(2, "restore point", "restore points"); got != "restore points" {
		t.Errorf("en: %q", got)
	}
	every := Schedule{Kind: SchedInterval, EveryMinutes: 120, FromHour: 8, ToHour: 18, Days: []int{1, 2, 3, 4, 5}}
	if got := every.DescribeIn(sr); got != "Na svaka 2 sata između 08:00 i 18:00, pon–pet" {
		t.Errorf("interval: %q", got)
	}
	if got := (JobCoverage{Unit: "database", Items: []string{"a", "b"}}).SummaryIn(sr); got != "2 baze: a, b" {
		t.Errorf("coverage: %q", got)
	}
}

func TestRetentionText(t *testing.T) {
	p := repo.RetentionPolicy{KeepDaily: 7, KeepWeekly: 4, KeepMonthly: 12}
	if got := retentionText(languages[0], p); got != p.String() {
		t.Errorf("en: %q, want %q", got, p.String())
	}
	if got := retentionText(languageByCode("sr"), p); got != "čuvaj 7 dnevnih, 4 nedeljna i 12 mesečnih" {
		t.Errorf("sr: %q", got)
	}
}

func TestShorterRetention(t *testing.T) {
	all := repo.RetentionPolicy{}
	p := repo.RetentionPolicy{KeepDaily: 7, KeepWeekly: 4}
	for _, c := range []struct {
		old, cur repo.RetentionPolicy
		want     bool
	}{
		{all, p, true},
		{p, all, false},
		{p, repo.RetentionPolicy{KeepDaily: 7, KeepWeekly: 4, KeepMonthly: 12}, false},
		{p, repo.RetentionPolicy{KeepDaily: 3, KeepWeekly: 4}, true},
		{p, repo.RetentionPolicy{KeepDaily: 14, KeepWeekly: 8}, false},
	} {
		if got := shorterRetention(c.old, c.cur); got != c.want {
			t.Errorf("%v → %v: %v", c.old, c.cur, got)
		}
	}
}

// TestCatalogs keeps every language in step with the Serbian catalog: the
// same texts, the same format verbs and as many plural forms as the
// language's plural rule picks from.
func TestCatalogs(t *testing.T) {
	verbs := regexp.MustCompile(`%(\[\d+\])?[-+# 0]*\d*(\.\d+)?[a-z%]`)
	sorted := func(s string) string {
		v := verbs.FindAllString(s, -1)
		sort.Strings(v)
		return strings.Join(v, " ")
	}
	sr := languageByCode("sr")
	for _, l := range languages {
		if l.Code == "en" || l.Code == "sr" {
			continue
		}
		want := map[string]int{"zh": 1, "ja": 1, "pl": 3, "cs": 3, "ru": 3}[l.Code]
		if want == 0 {
			want = 2
		}
		for k, s := range sr.msgs {
			v, ok := l.msgs[k]
			if !ok || v == "" {
				t.Errorf("%s: %q not translated", l.Code, k)
				continue
			}
			if strings.Contains(s, "|") {
				if n := len(strings.Split(v, "|")); n != want {
					t.Errorf("%s: %q has %d plural forms, want %d", l.Code, k, n, want)
				}
				for _, f := range strings.Split(v, "|") {
					if sorted(f) != sorted(strings.Split(s, "|")[0]) {
						t.Errorf("%s: %q form %q: format verbs differ", l.Code, k, f)
					}
				}
			} else if sorted(v) != sorted(k) {
				t.Errorf("%s: %q => %q: format verbs differ", l.Code, k, v)
			}
		}
		for k := range l.msgs {
			if _, ok := sr.msgs[k]; !ok {
				t.Errorf("%s: %q is not in the Serbian catalog", l.Code, k)
			}
		}
	}
}

func TestLocalPathAndNames(t *testing.T) {
	for p, want := range map[string]bool{"/jobs?q=1": true, "/": true, "": false, "//evil.example": false, `/\evil.example`: false, "https://evil.example": false, "/x\r\nSet-Cookie: a=b": false,
		"/\t/evil.example": false, "/x\x00": false, "/docs/jobs#rpo": true} {
		if localPath(p) != want {
			t.Errorf("localPath(%q) = %v", p, !want)
		}
	}
	for n, want := range map[string]bool{"sales_restored": true, "Prodaja 2026": true, "shop-copy$1": true, `x\' OR 1=1 -- `: false, "a`b": false, "a]b": false, "": false, "--file=/etc/x": false, "-x": false} {
		if dbName.MatchString(n) != want {
			t.Errorf("dbName(%q) = %v", n, !want)
		}
	}
	for n, want := range map[string]bool{"jobs": true, "agent_runs": true, "../etc/passwd": false, "Jobs": false} {
		if tableName.MatchString(n) != want {
			t.Errorf("tableName(%q) = %v", n, !want)
		}
	}
}

// X9: an approved user change that a newer change overtook says so in
// every language.
func TestUserChangedMeanwhileTranslated(t *testing.T) {
	for _, l := range languages {
		if l.Code == "en" {
			continue
		}
		if got := l.T(errUserChangedMeanwhile.Error()); got == errUserChangedMeanwhile.Error() {
			t.Errorf("%s: not translated", l.Code)
		}
	}
}
