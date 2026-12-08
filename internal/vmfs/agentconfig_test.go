package vmfs

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

// linkMapFS is a MapFS whose Stat does not follow a symbolic link, like
// the ext4, XFS and btrfs readers.
type linkMapFS struct{ fstest.MapFS }

func (m linkMapFS) Stat(name string) (fs.FileInfo, error) { return m.MapFS.Lstat(name) }

func agentConfigGuest() *ioFS {
	dir := func() *fstest.MapFile { return &fstest.MapFile{Mode: fs.ModeDir | 0o755} }
	file := func(s string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(s), Mode: 0o600} }
	link := func(to string) *fstest.MapFile {
		return &fstest.MapFile{Data: []byte(to), Mode: fs.ModeSymlink | 0o777}
	}
	return &ioFS{fsys: linkMapFS{fstest.MapFS{
		"etc":                                   dir(),
		"etc/hosts":                             file("127.0.0.1 localhost"),
		"etc/backupzit":                         dir(),
		"etc/backupzit/agent.json":              file(`{"secret":"s3cr3t"}`),
		"etc/backupzit/agent.json.replaced-x":   file(`{"secret":"old"}`),
		"etc/backupzit/pending-enrollment.json": file(`{"token":"t0k"}`),
		"etc/backupzit/server.env":              file("x=1"),
		"home":                                  dir(),
		"home/bob":                              dir(),
		"home/bob/notes.txt":                    file("notes"),
		"home/bob/cfg":                          link("/etc/backupzit/agent.json"),
		"home/bob/rel":                          link("../../etc/backupzit/pending-enrollment.json"),
		"home/bob/d":                            link("../../etc/backupzit"),
		"home/bob/loop":                         link("loop"),
	}}}
}

// X2: RealPath follows every symbolic link in a path, also links to
// folders on the way.
func TestRealPathFollowsLinks(t *testing.T) {
	f := agentConfigGuest()
	for in, want := range map[string]string{
		"/":                        "/",
		"/etc/hosts":               "/etc/hosts",
		"/home/bob/cfg":            "/etc/backupzit/agent.json",
		"/home/bob/rel":            "/etc/backupzit/pending-enrollment.json",
		"/home/bob/d":              "/etc/backupzit",
		"/home/bob/d/agent.json":   "/etc/backupzit/agent.json",
		`\home\bob\d\..\notes.txt`: "/home/bob/notes.txt", // paths are cleaned first, as everywhere in vmfs
	} {
		got, err := RealPath(safeFS{f}, in)
		if err != nil || got != want {
			t.Errorf("RealPath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if got, err := RealPath(f, "/home/bob/loop"); err == nil {
		t.Errorf("a link loop resolved to %q", got)
	}
	for p, want := range map[string]bool{"/home/bob/cfg": true, "/home/bob/d/agent.json": true, "/etc/backupzit/agent.json": true, "/home/bob/notes.txt": false, "/home/bob/d": false, "/home/bob/loop": false} {
		if got := NewAgentConfigCheck(f, p).Selected(); got != want {
			t.Errorf("Selected(%q) = %v, want %v", p, got, want)
		}
	}
}

// X2: a file restore from a VM disk leaves out the configuration of a
// BackupZit agent: in a folder, ticked itself, by a link to it or through
// a link to its folder; the rest is restored and the skipped files listed.
func TestExtractSkipsAgentConfig(t *testing.T) {
	f := agentConfigGuest()
	for _, sel := range [][]string{
		{"/etc", "/home"},
		{"/etc/backupzit/agent.json", "/home/bob/cfg", "/home/bob/rel", "/home/bob/d/agent.json", "/etc/hosts"},
	} {
		dir := t.TempDir()
		st, err := Extract(context.Background(), safeFS{f}, sel, dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{"etc/backupzit/agent.json", "etc/backupzit/agent.json.replaced-x", "etc/backupzit/pending-enrollment.json", "home/bob/cfg", "home/bob/rel", "home/bob/d/agent.json"} {
			if _, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(p))); err == nil {
				t.Errorf("%q: %s was restored", sel, p)
			}
		}
		if b, err := os.ReadFile(filepath.Join(dir, "etc", "hosts")); err != nil || string(b) != "127.0.0.1 localhost" {
			t.Errorf("%q: etc/hosts: %q %v", sel, b, err)
		}
		got := strings.Join(st.Errors, "\n")
		if !strings.Contains(got, "configuration of a BackupZit agent") {
			t.Errorf("%q: errors %q do not list the agent configuration", sel, st.Errors)
		}
		if sel[0] == "/etc" {
			if _, err := os.Stat(filepath.Join(dir, "etc", "backupzit", "server.env")); err != nil {
				t.Errorf("server.env was not restored: %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, "home", "bob", "notes.txt")); err != nil {
				t.Errorf("notes.txt was not restored: %v", err)
			}
		}
	}
}

// NewPathCheck checks other files the same way (the console's server.env
// for users who are no administrators): ticked, by a link to it, through a
// link to its folder, and as an entry below a ticked folder.
func TestPathCheckOtherFile(t *testing.T) {
	f := agentConfigGuest()
	f.fsys.(linkMapFS).MapFS["home/bob/env"] = &fstest.MapFile{Data: []byte("/etc/backupzit/server.env"), Mode: fs.ModeSymlink | 0o777}
	isEnv := func(p string) bool { return p == "/etc/backupzit/server.env" }
	for p, want := range map[string]bool{"/etc/backupzit/server.env": true, "/home/bob/env": true, "/home/bob/d/server.env": true,
		"/etc/backupzit/agent.json": false, "/home/bob/cfg": false, "/etc": false} {
		if got := NewPathCheck(f, p, isEnv).Selected(); got != want {
			t.Errorf("Selected(%q) = %v, want %v", p, got, want)
		}
	}
	c := NewPathCheck(f, "/home/bob/d", isEnv)
	if !c.Entry(Entry{Path: "/home/bob/d/server.env"}) || c.Entry(Entry{Path: "/home/bob/d/agent.json"}) {
		t.Error("Entry below a link to the folder")
	}
	if NewAgentConfigCheck(f, "/home/bob/d").Entry(Entry{Path: "/home/bob/d/server.env"}) {
		t.Error("the agent check matched server.env")
	}
}
