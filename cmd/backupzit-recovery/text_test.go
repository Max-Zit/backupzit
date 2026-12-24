package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/imaging"
	"github.com/max-zit/backupzit/internal/recovery"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/uilang"
	"github.com/max-zit/backupzit/internal/uilang/uilangtest"
)

// withLang switches the texts to language l for the rest of the test.
func withLang(t *testing.T, l string) {
	t.Helper()
	old := lang
	lang = l
	t.Cleanup(func() { lang = old })
}

func TestReasonTextIsTranslated(t *testing.T) {
	lim := imaging.PartitionLimits{Reason: "EFI System partitions keep their size", Why: imaging.ReasonFixedSize}
	withLang(t, "de")
	if got := reasonText(lim, "EFI System"); strings.Contains(got, "keep their size") || !strings.Contains(got, "EFI System") {
		t.Errorf("de: %q", got)
	}
	withLang(t, "en")
	if got := reasonText(lim, "EFI System"); !strings.Contains(got, "keep their size") {
		t.Errorf("en: %q", got)
	}
	withLang(t, "fr")
	if got := reasonText(lim, "EFI System"); strings.Contains(got, "keep their size") || !strings.Contains(got, "EFI System") {
		t.Errorf("fr: %q", got)
	}
	// A read error has no translation: its text is shown.
	withLang(t, "de")
	if got := reasonText(imaging.PartitionLimits{Reason: "read block 7: EOF", Why: imaging.ReasonError}, ""); !strings.Contains(got, "read block 7: EOF") {
		t.Errorf("error: %q", got)
	}
}

func TestHumanBytesUsesTheUnitsOfTheSizeFields(t *testing.T) {
	withLang(t, "de")
	for _, c := range []struct {
		b    uint64
		want string
	}{
		{512, "512 B"},
		{272629760, "260,0 MiB"},
		{42658168832, "39,7 GiB"},
		{40 << 30, "40,0 GiB"},
		{2 << 40, "2,0 TiB"},
	} {
		if got := humanBytes(c.b); got != c.want {
			t.Errorf("humanBytes(%d) = %q, want %q", c.b, got, c.want)
		}
	}
	// The decimal separator follows the language; the unit stays GiB, as
	// in the size fields.
	for l, want := range map[string]string{"en": "39.7 GiB", "ja": "39.7 GiB", "zh": "39.7 GiB", "fr": "39,7 GiB", "ru": "39,7 GiB", "sr": "39,7 GiB"} {
		withLang(t, l)
		if got := humanBytes(42658168832); got != want {
			t.Errorf("%s: humanBytes = %q, want %q", l, got, want)
		}
	}
}

func TestBarSpansKeepSmallPartitionsVisible(t *testing.T) {
	// The test disk: EFI 260 MiB, MSR 16 MiB, Windows 39.7 GiB on 40 GiB.
	parts := []span{{1 << 20, 272629760}, {273678336, 16777216}, {290455552, 42658168832}}
	got := barSpans(parts, 40<<30, 800, 60)
	if len(got) != 3 {
		t.Fatalf("got %v", got)
	}
	for i, g := range got {
		if g.w < 60 {
			t.Errorf("bar %d is %d px wide, want at least 60", i, g.w)
		}
		if i > 0 && g.x < got[i-1].x+got[i-1].w {
			t.Errorf("bar %d overlaps bar %d: %v", i, i-1, got)
		}
	}
	if end := got[2].x + got[2].w; end > 800 {
		t.Errorf("bars end at %d, wider than 800", end)
	}
	if got[2].w < 600 {
		t.Errorf("Windows should keep most of the width: %v", got)
	}
	// Free space at the end stays free.
	half := []span{{0, 20 << 30}}
	if g := barSpans(half, 40<<30, 800, 60); g[0].x != 0 || g[0].w != 400 {
		t.Errorf("half the disk: %v", g)
	}
}

func TestChooseBackupDir(t *testing.T) {
	cd, target, stick, other := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	for _, r := range []string{cd, target, stick} {
		if err := os.Mkdir(filepath.Join(r, "backupzit"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	readOnly := filepath.Join(cd, "backupzit")
	writable := func(dir string) bool { return dir != readOnly }
	avoid := map[string]bool{target: true}

	// The CD is read-only and the target is the disk being repaired: the stick wins.
	if got := chooseBackupDir([]string{cd, target, stick, other}, avoid, writable); got != filepath.Join(stick, "backupzit") {
		t.Errorf("got %q", got)
	}
	// Nothing suitable: the temp folder.
	if got := chooseBackupDir([]string{cd, target, other}, avoid, writable); got != os.TempDir() {
		t.Errorf("fallback: got %q", got)
	}
}

func TestLogTextInGerman(t *testing.T) {
	withLang(t, "de")
	for in, want := range map[string]string{
		`boot data backed up to D:\backupzit\boot-backup-disk0-1`:                `Bootdaten gesichert nach D:\backupzit\boot-backup-disk0-1`,
		"disk controller drivers set to start at boot: storahci stornvme pciide": "Treiber für 3 Disk-Controller beim Start aktiviert",
		"partition 1 is now active":                                              "Partition 1 ist jetzt aktiv",
		"MBR boot code written":                                                  "Windows-Bootcode in den MBR geschrieben",
		"boot files for UEFI":                                                    "Bootdateien für UEFI",
		"firmware UEFI (Secure Boot on), boot files for UEFI":                    "Firmware UEFI (Secure Boot an), Bootdateien für UEFI",
		"firmware unknown":                                                       "Firmware unbekannt",
		`Windows found on E:`:                                                    `Windows gefunden auf E:`,
		`new hardware: Windows found on E:`:                                      `Neue Hardware: Windows gefunden auf E:`,
		"wrote 3 partitions, 42947575808 bytes in 9m46s":                         "3 Partitionen geschrieben, 40,0 GiB in 9m46s",
		"verifying the snapshot":                                                 "Backup wird geprüft",
		"snapshot verified":                                                      "Backup geprüft, keine Fehler",
		"warning: rebuild the boot files: x":                                     "Hinweis: rebuild the boot files: x",
		"something new":                                                          "something new",
	} {
		if got := logText(in); got != want {
			t.Errorf("logText(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLogTextInOtherLanguages(t *testing.T) {
	// English keeps the lines, only the counts and sizes read better.
	withLang(t, "en")
	for in, want := range map[string]string{
		"disk controller drivers set to start at boot: a b":   "disk controller drivers enabled at start: 2",
		"wrote 3 partitions, 42947575808 bytes in 9m46s":      "wrote 3 partitions, 40.0 GiB in 9m46s",
		"firmware UEFI (Secure Boot on), boot files for UEFI": "firmware UEFI (Secure Boot on), boot files for UEFI",
		`new hardware: Windows found on E:`:                   `new hardware: Windows found on E:`,
		"something new":                                       "something new",
	} {
		if got := logText(in); got != want {
			t.Errorf("en: logText(%q) = %q, want %q", in, got, want)
		}
	}
	// The other languages take the translations; arguments stay as they are.
	withLang(t, "sr")
	for in, want := range map[string]string{
		"partition 1 is now active": "particija 1 je sada aktivna",
		`Windows found on E:`:       `Windows pronađen na E:`,
		"something new":             "something new",
	} {
		if got := logText(in); got != want {
			t.Errorf("sr: logText(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFirmwareText(t *testing.T) {
	for l, want := range map[string]string{"en": "UEFI (Secure Boot on)", "de": "UEFI (Secure Boot an)", "sr": "UEFI (Secure Boot uključen)"} {
		withLang(t, l)
		if got := firmwareText("UEFI (Secure Boot on)"); got != want {
			t.Errorf("%s: %q, want %q", l, got, want)
		}
	}
}

func TestProblemText(t *testing.T) {
	withLang(t, "de")
	if got := problemText("0xC0000490"); !strings.Contains(got, "kein passender Treiber") || !strings.Contains(got, "0xC0000490") {
		t.Errorf("missing driver: %q", got)
	}
	if got := problemText("CM_PROB_FAILED_INSTALL (28)"); !strings.Contains(got, "kein passender Treiber") {
		t.Errorf("code 28: %q", got)
	}
	if got := problemText("0x0000000A"); got != "0x0000000A" {
		t.Errorf("other: %q", got)
	}
}

func TestUntranslatedTextStaysEnglish(t *testing.T) {
	withLang(t, "fr")
	if got := t2("nicht übersetzt", "not translated yet"); got != "not translated yet" {
		t.Errorf("got %q", got)
	}
}

// t2 is the program's t for tests, where t is the *testing.T.
func t2(de, en string) string { return t(de, en) }

// TestEveryTextIsTranslated checks the texts against the translations:
// every language has every text, with the format verbs of the English
// one, the same spaces and line breaks at the ends, and no entries for
// texts the program no longer has.
func TestEveryTextIsTranslated(t *testing.T) {
	uilangtest.CheckCatalog(t, ".", translations, 150)
}

// #61 finding 1: a partition that can grow but not shrink says why its
// minimum is its size, in the language of the program; the explanation of
// the file system check stays as it is.
func TestLimitsInfoNamesTheReason(t *testing.T) {
	p := &repo.PartitionImage{Number: 3, Length: 58 << 30}
	held := imaging.PartitionLimits{Resizable: true, MinSize: 40 << 30, UsedBytes: 13 << 30, Why: imaging.ReasonNoShrink,
		Reason: imaging.NoShrinkPrefix + "the file system in the backup was not shut down cleanly"}
	for l, want := range map[string]string{
		"en": "used 13.0 GiB, at least 40.0 GiB – cannot be shrunk: the file system in the backup was not shut down cleanly",
		"de": "belegt 13,0 GiB, mindestens 40,0 GiB – nicht verkleinerbar: the file system in the backup was not shut down cleanly",
		"sr": "zauzeto 13,0 GiB, najmanje 40,0 GiB – ne može da se smanji: the file system in the backup was not shut down cleanly",
	} {
		withLang(t, l)
		if got := limitsInfo(held, p); got != want {
			t.Errorf("%s: %q, want %q", l, got, want)
		}
	}
	withLang(t, "de")
	if got := limitsInfo(imaging.PartitionLimits{Resizable: true, MinSize: 20 << 30, UsedBytes: 13 << 30}, p); got != "belegt 13,0 GiB, mindestens 20,0 GiB" {
		t.Errorf("without a reason: %q", got)
	}
}

// The "too small" errors of the layout page are in the language of the
// program and list the partitions held up by a reason.
func TestLayoutErrText(t *testing.T) {
	why := imaging.PartitionLimits{Resizable: true, Why: imaging.ReasonNoShrink, Reason: imaging.NoShrinkPrefix + "dirty"}
	small := &imaging.TooSmallError{DiskSize: 25 << 30, Needed: 40 << 30, Held: []imaging.HeldPartition{{Partition: 3, Limits: why}}}
	withLang(t, "de")
	if got, want := layoutErrText(fmt.Errorf("wrapped: %w", small)), "Die Zieldisk ist zu klein: 25,0 GiB, die Partitionen brauchen mindestens 40,0 GiB.\r\nPartition 3: nicht verkleinerbar: dirty"; got != want {
		t.Errorf("too small: %q, want %q", got, want)
	}
	minErr := &imaging.MinSizeError{Partition: 3, Min: 40 << 30, Length: 30 << 30, Limits: why}
	if got, want := layoutErrText(minErr), "Partition 3 braucht mindestens 40,0 GiB, das Layout gibt ihr 30,0 GiB.\r\nPartition 3: nicht verkleinerbar: dirty"; got != want {
		t.Errorf("needs at least: %q, want %q", got, want)
	}
	// Sizes that round alike are given in bytes, so the message does not
	// say "40,0 GiB, at least 40,0 GiB".
	withLang(t, "en")
	if got := layoutErrText(&imaging.TooSmallError{DiskSize: 40 << 30, Needed: 40<<30 + 1<<20}); !strings.Contains(got, "42949672960 B") || !strings.Contains(got, "42950721536 B") {
		t.Errorf("close sizes: %q", got)
	}
	if got := layoutErrText(errors.New("an MBR disk holds at most 4 partitions")); got != "an MBR disk holds at most 4 partitions" {
		t.Errorf("other errors stay as they are: %q", got)
	}
}

// #61: the warnings of a restore that the program knows are shown in its
// language (the line about shrunk partitions was English in the German
// program), in the final message and in the log; the English stays the
// text of the restore functions.
func TestWarningText(t *testing.T) {
	offline := fmt.Sprintf(imaging.SameIDOfflineWarning, 3, 2)
	withLang(t, "en")
	for _, s := range []string{recovery.WarnShrunk, offline, "rebuild the boot files: x"} {
		if got := warningText(s); got != s {
			t.Errorf("en: %q became %q", s, got)
		}
	}
	for _, l := range uilang.Languages {
		if l == "en" {
			continue
		}
		withLang(t, l)
		if got := warningText(recovery.WarnShrunk); got == recovery.WarnShrunk || !strings.Contains(got, "chkdsk") {
			t.Errorf("%s: shrunk: %q", l, got)
		}
		if got := warningText(offline); got == offline || !strings.Contains(got, "3") || !strings.Contains(got, "2") {
			t.Errorf("%s: offline: %q", l, got)
		}
		if got := warningText("partition 3: not extended, because of something else"); got != "partition 3: not extended, because of something else" {
			t.Errorf("%s: a text that only starts the same: %q", l, got)
		}
	}
	withLang(t, "de")
	if got := logText("warning: " + recovery.WarnShrunk); !strings.HasPrefix(got, "Hinweis: Partitionen wurden verkleinert") {
		t.Errorf("log line: %q", got)
	}
}

// #141: the warning after and the note before restoring a partition the
// disk could not read completely are in the program's language.
func TestUnreadableTexts(t *testing.T) {
	w := fmt.Sprintf(recovery.WarnUnreadable, 3, 12)
	parts := []*repo.PartitionImage{{Number: 3, UnreadableBytes: 12 << 10}, {Number: 4, UnreadableBytes: 3 << 20}}
	withLang(t, "en")
	if got := warningText(w); got != w {
		t.Errorf("en: %q became %q", w, got)
	}
	for _, l := range uilang.Languages {
		withLang(t, l)
		if got := warningText(w); (l != "en" && got == w) || !strings.Contains(got, "3") || !strings.Contains(got, "12 KiB") {
			t.Errorf("%s: warning: %q", l, got)
		}
		note := unreadableNoteText(parts)
		if !strings.Contains(note, "3") || !strings.Contains(note, "4") || !strings.Contains(note, "\r\n") || !strings.Contains(note, "MiB") {
			t.Errorf("%s: note: %q", l, note)
		}
		if unreadableNoteText(nil) != "" {
			t.Errorf("%s: note without damaged partitions", l)
		}
	}
}

// #61 finding 2: the warning before a restore next to the backed up disk
// names that disk and the option and the button it refers to, as the
// program calls them in each language.
func TestSourceDiskText(t *testing.T) {
	label := func(s string) string {
		if i := strings.IndexAny(s, "(（"); i > 0 {
			s = s[:i]
		}
		return strings.TrimSpace(s)
	}
	for _, l := range uilang.Languages {
		withLang(t, l)
		got := sourceDiskText(7)
		keep := label(t2("Zieldisk danach offline lassen (wenn die alte Disk noch im Rechner steckt)", "Leave the target disk offline (when the old disk is still in the computer)"))
		repair := t2("Boot reparieren", "Repair boot")
		if !strings.Contains(got, "7") || !strings.Contains(got, keep) || !strings.Contains(got, repair) {
			t.Errorf("%s: %q does not name disk 7, %q and %q", l, got, keep, repair)
		}
	}
}

// #61: a clone warns like a restore when the source disk stays in the
// computer next to the target.
func TestCloneSourceDiskText(t *testing.T) {
	for _, l := range uilang.Languages {
		withLang(t, l)
		if got := cloneSourceDiskText(7); !strings.Contains(got, "7") {
			t.Errorf("%s: %q does not name disk 7", l, got)
		}
	}
	withLang(t, "de")
	if got := cloneSourceDiskText(7); !strings.Contains(got, "Zieldisk danach offline lassen") || !strings.Contains(got, "Boot reparieren") {
		t.Errorf("de: %q does not tell to keep the target offline and repair boot", got)
	}
}

// #61: a disk that was never initialized is not listed as MBR.
// A disk whose last steps failed is not reported as done, in any language.
func TestResultText(t *testing.T) {
	old := lang
	defer func() { lang = old }()
	for _, l := range uilang.Languages {
		lang = l
		msg, phase, ok := resultText(false)
		badMsg, badPhase, badOK := resultText(true)
		if !ok || badOK || badMsg == "" || badPhase == "" || msg == badMsg || phase == badPhase {
			t.Errorf("%s: %q/%q and incomplete %q/%q", l, msg, phase, badMsg, badPhase)
		}
	}
}

func TestDiskStyleText(t *testing.T) {
	withLang(t, "de")
	if got := diskStyleText(imaging.StyleRaw); got != "nicht initialisiert" {
		t.Errorf("raw: %q", got)
	}
	if got := diskStyleText(imaging.StyleGPT); got != "GPT" {
		t.Errorf("gpt: %q", got)
	}
	withLang(t, "fr")
	if got := diskStyleText(imaging.StyleRaw); got != "non initialisé" {
		t.Errorf("fr raw: %q", got)
	}
}

// #61: the percentage keeps "%" with the number; a plain space let the
// label wrap it away and show "100".
func TestPercentText(t *testing.T) {
	for _, c := range []struct {
		done, total uint64
		want        string
	}{
		{1, 1, "100\u00a0%"},
		{0, 10, "0\u00a0%"},
		{5, 10, "50\u00a0%"},
		{11, 10, "100\u00a0%"},
		{0, 0, "100\u00a0%"},
	} {
		if got := percentText(c.done, c.total); got != c.want || strings.Contains(got, " ") {
			t.Errorf("percentText(%d, %d) = %q, want %q", c.done, c.total, got, c.want)
		}
	}
}

// #94: the note before a restore names the partitions that were BitLocker
// volumes; for a snapshot that does not tell, the general note stays; a
// snapshot that says none was shows nothing.
func TestBitLockerNoteText(t *testing.T) {
	withLang(t, "de")
	for _, tc := range []struct {
		on      []int
		unknown bool
		want    string
	}{
		{[]int{2}, false, "Hinweis: Partition 2 war beim Backup mit BitLocker verschlüsselt"},
		{[]int{2, 3}, true, "Hinweis: Die Partitionen 2, 3 waren beim Backup mit BitLocker verschlüsselt"},
		{nil, true, "Hinweis: War eine Partition mit BitLocker verschlüsselt und wurde über VSS gesichert"},
	} {
		if got := bitLockerNoteText(tc.on, tc.unknown); !strings.HasPrefix(got, tc.want) {
			t.Errorf("%v %v: %q", tc.on, tc.unknown, got)
		}
	}
	for _, l := range uilang.Languages {
		withLang(t, l)
		if got := bitLockerNoteText(nil, false); got != "" {
			t.Errorf("%s: no BitLocker partition: %q", l, got)
		}
		general := bitLockerNoteText(nil, true)
		for _, on := range [][]int{{7}, {7, 8}} {
			got := bitLockerNoteText(on, false)
			if got == general || !strings.Contains(got, "7") || !strings.Contains(got, "BitLocker") {
				t.Errorf("%s: %v: %q", l, on, got)
			}
		}
		if got := bitLockerNoteText([]int{7, 8}, false); !strings.Contains(got, "8") {
			t.Errorf("%s: second partition missing: %q", l, got)
		}
		if row := bitLockerRowText(); !strings.Contains(row, "BitLocker") || (l != "en" && row == "was encrypted with BitLocker: not encrypted after the restore") {
			t.Errorf("%s: sizes page row: %q", l, row)
		}
	}
}

func TestBitLockerWarningText(t *testing.T) {
	w := fmt.Sprintf(recovery.WarnBitLockerOff, 4)
	withLang(t, "en")
	if got := warningText(w); got != w {
		t.Errorf("en: %q", got)
	}
	for _, l := range uilang.Languages {
		if l == "en" {
			continue
		}
		withLang(t, l)
		if got := warningText(w); got == w || !strings.Contains(got, "4") || !strings.Contains(got, "BitLocker") {
			t.Errorf("%s: %q", l, got)
		}
	}
	withLang(t, "de")
	if got := logText("warning: " + w); got != "Hinweis: Partition 4 des Backups war mit BitLocker verschlüsselt und ist nach dem Restore unverschlüsselt: BitLocker in Windows wieder einschalten" {
		t.Errorf("log line: %q", got)
	}
}
