// Package uilang is the language of the recovery environment: the
// recovery program (cmd/backupzit-recovery) and the console mode of the
// agent (backupzit-agent recovery) pick it the same way and look their
// texts up the same way, so both speak the language the medium was built
// with.
//
// German and English are written next to each other where a text is used
// (t("Deutsch", "English")), so the code reads in both; the other languages
// are in a Catalog of the program, looked up by the English text like the
// console's catalogs. uilangtest checks a program's texts against its
// Catalog.
package uilang

import (
	"slices"
	"strings"
)

// Languages are the languages of the recovery environment: the 15 of the
// console (internal/server/i18n). "pt" is Portuguese as in Brazil, "pt-PT"
// as in Portugal.
var Languages = []string{"en", "cs", "de", "es", "fr", "it", "ja", "nl", "pl", "pt", "pt-PT", "ru", "sr", "tr", "zh"}

// Env is the environment variable with the language the medium was built
// with (startnet.cmd sets it from build-winpe.ps1 -Language).
const Env = "BACKUPZIT_LANG"

// Detect picks the language: --lang=xx on the command line, then env
// (the value of BACKUPZIT_LANG, so the programs follow the build even when
// Windows PE has no language pack for it), then the display language of
// the system. It is English when there are no texts in any of them.
func Detect(args []string, env string, system func() string) string {
	for _, a := range args {
		if v, ok := strings.CutPrefix(a, "--lang="); ok {
			if l := Norm(v); l != "" {
				return l
			}
		}
	}
	if l := Norm(env); l != "" {
		return l
	}
	if l := Norm(system()); l != "" {
		return l
	}
	return "en"
}

// Norm turns a language tag such as "de-DE", "sr-Latn-RS", "pt_BR" or
// "zh" into one of Languages, or "" when there are no texts in that
// language (e.g. "hr-HR": English is the neutral choice there). A
// language for one region ("pt-PT") only for that region; the others get
// the general one ("pt-BR", "pt-AO": "pt").
func Norm(tag string) string {
	tag = strings.ReplaceAll(strings.ToLower(strings.TrimSpace(tag)), "_", "-")
	for _, l := range Languages {
		if strings.Contains(l, "-") && strings.EqualFold(l, tag) {
			return l
		}
	}
	base, _, _ := strings.Cut(tag, "-")
	if slices.Contains(Languages, base) {
		return base
	}
	return ""
}

// Catalog holds the texts of a program in the languages other than German
// and English: language → English text → text. The keys are the English
// texts of the program's t and tf calls exactly.
type Catalog map[string]map[string]string

// Text picks the text in language lang: German and English from the call,
// the others from the catalog. A text without a translation stays English.
func (c Catalog) Text(lang, de, en string) string {
	switch lang {
	case "de":
		return de
	case "en":
		return en
	}
	if s := c[lang][en]; s != "" {
		return s
	}
	return en
}
