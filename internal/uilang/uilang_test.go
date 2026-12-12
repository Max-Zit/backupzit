package uilang

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestNorm(t *testing.T) {
	for in, want := range map[string]string{
		"de-DE": "de", "DE": "de", "en-GB": "en", "sr-Latn-RS": "sr", "zh-CN": "zh", "zh_TW": "zh",
		"pt-BR": "pt", "ja-jp": "ja", " tr-TR ": "tr",
		// European Portuguese only for Portugal.
		"pt-PT": "pt-PT", "pt_pt": "pt-PT", "PT-PT": "pt-PT", "pt": "pt", "pt-AO": "pt",
		// No texts in these: English is chosen by Detect.
		"hr-HR": "", "ko-KR": "", "": "", "x": "",
	} {
		if got := Norm(in); got != want {
			t.Errorf("Norm(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDetect(t *testing.T) {
	sys := func(l string) func() string { return func() string { return l } }
	for _, c := range []struct {
		name   string
		args   []string
		env    string
		system string
		want   string
	}{
		{"the command line wins", []string{"--open=restore", "--lang=fr"}, "de", "ja-JP", "fr"},
		{"then the language the medium was built with", nil, "sr-latn-rs", "en-US", "sr"},
		{"then the display language", nil, "", "pl-PL", "pl"},
		{"European Portuguese from the build", nil, "pt-pt", "en-US", "pt-PT"},
		{"European Portuguese from the agent's --lang", []string{"--lang=pt-PT"}, "", "pt-BR", "pt-PT"},
		{"an unknown language on the command line is passed over", []string{"--lang=xx"}, "", "it-IT", "it"},
		{"an empty language on the command line is passed over", []string{"--lang="}, "tr-TR", "it-IT", "tr"},
		{"an unknown build language is passed over", nil, "hr-hr", "cs-CZ", "cs"},
		{"English when nothing fits", nil, "", "ko-KR", "en"},
		{"English when the display language cannot be read", nil, "", "", "en"},
	} {
		if got := Detect(c.args, c.env, sys(c.system)); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestCatalogText(t *testing.T) {
	c := Catalog{"fr": {"Restart": "Redémarrer"}}
	for _, x := range []struct{ lang, want string }{
		{"de", "Neu starten"}, {"en", "Restart"}, {"fr", "Redémarrer"},
		// A text without a translation stays English.
		{"it", "Restart"},
	} {
		if got := c.Text(x.lang, "Neu starten", "Restart"); got != x.want {
			t.Errorf("%s: got %q, want %q", x.lang, got, x.want)
		}
	}
}

// TestLanguagesAreTheConsoles keeps the recovery environment in the
// languages of the console: a language added there must be added here too.
func TestLanguagesAreTheConsoles(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "server", "i18n", "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("console catalogs: %v %v", files, err)
	}
	var console []string
	for _, f := range files {
		console = append(console, strings.TrimSuffix(filepath.Base(f), ".json"))
	}
	have := slices.Clone(Languages)
	slices.Sort(console)
	slices.Sort(have)
	if !slices.Equal(console, have) {
		t.Errorf("console languages %v, recovery environment %v", console, have)
	}
}
