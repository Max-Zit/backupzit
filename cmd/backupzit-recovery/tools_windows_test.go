//go:build windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/uilang"
)

// A program started in its own console window must write to and read
// from that console, not from NUL: otherwise the window stays empty and a
// command prompt closes at once (stdin at its end).
//
// The test needs an interactive desktop: CI runs in the services session
// (0), where a new console window is never shown and the spawned program
// cannot report anything. Some runners report an interactive session but
// still have no usable desktop, so CI is skipped as a whole (M-37).
func TestStartDetachedGetsARealConsole(t *testing.T) {
	if os.Getenv("CI") != "" || !interactiveDesktop() {
		t.Skip("needs an interactive desktop; CI runners are headless")
	}
	out := filepath.Join(t.TempDir(), "redirected.txt")
	if err := startDetached("powershell.exe", "-NoProfile", "-Command",
		"Set-Content -LiteralPath '"+out+"' -Value ([Console]::IsOutputRedirected.ToString() + ' ' + [Console]::IsInputRedirected.ToString())"); err != nil {
		t.Fatalf("startDetached: %v", err)
	}
	var got []byte
	for i := 0; i < 200; i++ {
		if b, err := os.ReadFile(out); err == nil && len(b) > 0 {
			got = b
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if s := strings.TrimSpace(string(got)); s != "False False" {
		t.Fatalf("output/input redirected: %q, want \"False False\"", s)
	}
}

// A missing program must be reported to the caller instead of leaving the
// button silently doing nothing.
func TestStartDetachedReportsAMissingProgram(t *testing.T) {
	if err := startDetached("backupzit-missing-program-for-test-42.exe"); err == nil {
		t.Fatal("startDetached accepted a program that does not exist")
	}
}

// "Connect to the console" hands the program's language to the console
// mode of the agent, which picks it with uilang.Detect from --lang (#95).
func TestConsoleModeGetsTheLanguage(t *testing.T) {
	for _, l := range uilang.Languages {
		withLang(t, l)
		args := consoleModeArgs("backupzit-agent.exe")
		if args[0] != "/k" || args[1] != "backupzit-agent.exe" || args[2] != "recovery" {
			t.Fatalf("%s: %q", l, args)
		}
		if got := uilang.Detect(args[3:], "", func() string { return "" }); got != l {
			t.Errorf("%s: the console mode would speak %q (%q)", l, got, args)
		}
	}
}
