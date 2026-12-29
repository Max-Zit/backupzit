package main

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/uilang"
	"github.com/max-zit/backupzit/internal/uilang/uilangtest"
)

func TestPromptStopsAtEndOfInput(t *testing.T) {
	in := bufio.NewReader(strings.NewReader("https://srv:8443\n"))
	if s, err := prompt(in, "Server: "); err != nil || s != "https://srv:8443" {
		t.Fatalf("first answer: %q, %v", s, err)
	}
	// No more input (stdin closed): an error instead of an endless loop
	// of empty answers.
	if _, err := prompt(in, "Server: "); err == nil {
		t.Fatal("no error at the end of input")
	}
	// A last line without a newline still counts.
	in = bufio.NewReader(strings.NewReader("y"))
	if s, err := prompt(in, "OK? "); err != nil || s != "y" {
		t.Fatalf("last line: %q, %v", s, err)
	}
}

// withLang switches the console mode texts to language l for the rest of
// the test.
func withLang(t *testing.T, l string) {
	t.Helper()
	old := lang
	lang = l
	t.Cleanup(func() { lang = old })
}

// The console mode speaks the language of the recovery program: the one
// it passes on (--lang), else the one the medium was built with
// (BACKUPZIT_LANG), else the display language.
func TestRecoveryLang(t *testing.T) {
	sys := func(l string) func() string { return func() string { return l } }
	for _, c := range []struct {
		name, flag, env, system, want string
	}{
		{"the program's language wins", "fr", "de-DE", "ja-JP", "fr"},
		{"then the language of the medium", "", "de-DE", "en-US", "de"},
		{"then the display language", "", "", "pl-PL", "pl"},
		{"an unknown language is passed over", "xx", "sr-Latn-RS", "", "sr"},
		{"English when nothing fits", "", "", "ko-KR", "en"},
	} {
		if got := recoveryLang(c.flag, c.env, sys(c.system)); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// BACKUPZIT_LANG alone is enough for a translated console mode: the agent
// started by startnet.cmd gets no --lang.
func TestRecoveryTextsFollowBackupzitLang(t *testing.T) {
	t.Setenv("BACKUPZIT_LANG", "de-DE")
	withLang(t, recoveryLang("", os.Getenv("BACKUPZIT_LANG"), func() string { return "" }))
	if got := waitingText(); !strings.Contains(got, "Wiederherstellung") {
		t.Errorf("de: %q", got)
	}
	for _, l := range uilang.Languages {
		withLang(t, l)
		got := waitingText()
		if (l == "en") != strings.Contains(got, "Waiting for a restore") {
			t.Errorf("%s: %q", l, got)
		}
	}
}

// The answer to the fingerprint question: "y" in every language, and the
// language's own word for yes.
func TestConfirmed(t *testing.T) {
	withLang(t, "de")
	for a, want := range map[string]bool{"y": true, "Y": true, "j": true, "J": true, "ja": true, "": false, "n": false, "x": false} {
		if got := confirmed(a); got != want {
			t.Errorf("de: confirmed(%q) = %v", a, got)
		}
	}
	withLang(t, "en")
	if confirmed("j") || !confirmed("yes") {
		t.Error("en: only y/yes")
	}
}

// TestRecoveryTextsAreTranslated checks the console mode texts against
// their translations, as the recovery program does: every language has
// every text with the format verbs of the English one.
func TestRecoveryTextsAreTranslated(t *testing.T) {
	uilangtest.CheckCatalog(t, ".", recoveryTexts, 15)
}

// The fingerprint question must never be answered yes by accident: an
// empty answer, and every word or letter for no in any of the languages,
// is no in every language; the yes letter the question shows and the
// language's word for yes are yes, and so are y and yes everywhere (#95).
func TestConfirmedNeverTakesNo(t *testing.T) {
	no := []string{"", " ", "\r\n", "\t", "n", "N", "no", "NO", "nein", "ne", "nee", "nie", "non", "não", "nao",
		"нет", "н", "Н", "h", "H", "hayır", "hayir", "いいえ", "不", "否", "x", "yy", "yes!", "y y", "ｙ"}
	for _, l := range uilang.Languages {
		withLang(t, l)
		for _, a := range no {
			if confirmed(a) {
				t.Errorf("%s: %q confirms the fingerprint", l, a)
			}
		}
		word := recoveryTexts.Text(l, "ja", "yes")
		for _, a := range []string{"y", "Y", "yes", " YES ", "y\r\n", yesLetter(), strings.ToUpper(yesLetter()), word, strings.ToUpper(word)} {
			if !confirmed(a) {
				t.Errorf("%s: %q does not confirm", l, a)
			}
		}
		// The letter is the start of the word, and the question shows it.
		if !strings.HasPrefix(word, yesLetter()) {
			t.Errorf("%s: yes letter %q, word %q", l, yesLetter(), word)
		}
		q := recoveryTexts.Text(l, "Stimmt er mit dem Fingerabdruck in der Konsole überein? [%s/N]: ", "Does it match the fingerprint shown in the console? [%s/N]: ")
		if !strings.Contains(fmt.Sprintf(q, yesLetter()), "["+yesLetter()+"/") {
			t.Errorf("%s: the question does not show the yes letter: %q", l, q)
		}
	}
}

// Settings that are not on the boot medium are used only after a yes: any
// user of a computer can put a recovery.json on its disks, and the console
// named there would get full control of it.
func TestRecoveryConfigFromAnotherDiskAsks(t *testing.T) {
	withLang(t, "en")
	dir := t.TempDir()
	write := func(name, s string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	planted := write("planted.json", `{"server":"https://evil:8443","token":"x","fingerprint":"SHA256:aa"}`)
	mine := write("mine.json", `{"server":"https://mine:8443","token":"y","fingerprint":"SHA256:bb"}`)
	escape := write("escape.json", `{"server":"https://evil\u001b[2K:8443"}`)
	big := write("big.json", `{"server":"https://big"}`+strings.Repeat(" ", 70<<10))
	choose := func(answers string, onBoot string, paths ...string) (string, bool) {
		c, ok := chooseRecoveryConfig(bufio.NewReader(strings.NewReader(answers)),
			readRecoveryConfigs(paths, func(p string) bool { return p == onBoot }))
		return c.Server, ok
	}
	for _, c := range []struct {
		name, answers, boot string
		paths               []string
		want                string
	}{
		{"the boot medium wins without a question", "", mine, []string{planted, mine}, "https://mine:8443"},
		{"no answer is no", "", "", []string{planted}, ""},
		{"Enter is no", "\n", "", []string{planted}, ""},
		{"no, then yes to the other one", "n\ny\n", "", []string{planted, mine}, "https://mine:8443"},
		{"control characters are refused", "y\n", "", []string{escape}, ""},
		{"a big file is refused", "y\n", big, []string{big}, ""},
	} {
		if got, ok := choose(c.answers, c.boot, c.paths...); got != c.want || ok != (c.want != "") {
			t.Errorf("%s: %q %v", c.name, got, ok)
		}
	}
}
