package agent

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"
)

// utf16le encodes s as UTF-16LE, with a BOM when bom is set.
func utf16le(s string, bom bool) []byte {
	var b bytes.Buffer
	if bom {
		b.Write([]byte{0xFF, 0xFE})
	}
	for _, u := range utf16.Encode([]rune(s)) {
		b.WriteByte(byte(u))
		b.WriteByte(byte(u >> 8))
	}
	return b.Bytes()
}

// #129: an MSI log larger than the tail limit was sent as raw UTF-16 (the
// tail started one byte into a code unit, the BOM was gone).
func TestInstallerLogTailUTF16LargerThanTheLimit(t *testing.T) {
	var sb strings.Builder
	for i := 0; i < 5000; i++ {
		fmt.Fprintf(&sb, "MSI (s) (5C:10) [12:00:%02d:%03d]: Line %d of the log\r\n", i%60, i%1000, i)
	}
	sb.WriteString("Größe: 12 € — 😀 last line\r\n")
	p := filepath.Join(t.TempDir(), "backupzit-agent-0.67.1-x64.log")
	if err := os.WriteFile(p, utf16le(sb.String(), true), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, max := range []int64{128 << 10, 128<<10 + 1, 4097} { // even and odd limits
		got, err := installerLogTail(p, max)
		if err != nil {
			t.Fatal(err)
		}
		s := string(got)
		if strings.ContainsRune(s, 0) || strings.ContainsRune(s, '�') || strings.Contains(s, "\r") {
			t.Fatalf("max %d: not decoded: %q", max, s[:min(len(s), 80)])
		}
		if !strings.HasPrefix(s, "MSI (s)") {
			t.Errorf("max %d: does not start with a whole line: %q", max, s[:min(len(s), 80)])
		}
		if !strings.HasSuffix(s, "Größe: 12 € — 😀 last line\n") {
			t.Errorf("max %d: last line wrong: %q", max, s[max64(0, len(s)-60):])
		}
		if int64(len(got)) > max {
			t.Errorf("max %d: %d bytes", max, len(got))
		}
	}
}

func max64(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// A small UTF-16 log (BOM kept) and a plain text log both come out as UTF-8.
func TestInstallerLogTailSmallAndPlain(t *testing.T) {
	dir := t.TempDir()
	small := filepath.Join(dir, "small.log")
	os.WriteFile(small, utf16le("Installation success or error status: 0.\r\n", true), 0o600)
	if got, _ := installerLogTail(small, 128<<10); string(got) != "Installation success or error status: 0.\n" {
		t.Errorf("small UTF-16 log: %q", got)
	}
	plain := filepath.Join(dir, "plain.log")
	os.WriteFile(plain, []byte("dpkg: done\n"), 0o600)
	if got, _ := installerLogTail(plain, 128<<10); string(got) != "dpkg: done\n" {
		t.Errorf("plain log: %q", got)
	}
}

// The fallback also takes UTF-16 that starts one byte into a code unit.
func TestUTF16ToUTF8OddStart(t *testing.T) {
	b := utf16le("\nMSI (s) line\r\n", false)[1:] // starts with the 00 of "\n"
	if got := string(utf16ToUTF8(b)); got != "MSI (s) line\n" {
		t.Errorf("odd start: %q", got)
	}
	if got := string(utf16ToUTF8([]byte("plain text"))); got != "plain text" {
		t.Errorf("plain text changed: %q", got)
	}
}
