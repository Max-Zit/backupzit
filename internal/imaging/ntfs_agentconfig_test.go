package imaging

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// X2: RealPath names a path as the volume lists it (case, and no short
// names), and is an error for a component that is not listed.
func TestNTFSRealPath(t *testing.T) {
	v := openLinksStreams(t)
	for in, want := range map[string]string{
		`\`:                  `\`,
		`\DIR1\ONE.TXT`:      `\dir1\one.txt`,
		`/dir2//two.txt`:     `\dir2\two.txt`,
		`\ADS.TXT:secret`:    `\ads.txt:secret`,
		`\many\..\a.txt`:     `\a.txt`,
		`\Many\file-001.txt`: `\many\file-001.txt`,
	} {
		got, err := v.RealPath(in)
		if err != nil || got != want {
			t.Errorf("RealPath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, p := range []string{`\nope`, `\dir1\nope.txt`, `\many\file-002.txt`} {
		if got, err := v.RealPath(p); err == nil {
			t.Errorf("RealPath(%q) = %q, want an error", p, got)
		}
	}
}

// X2: a file restore from an image leaves the configuration of a
// BackupZit agent out, inside a folder and ticked itself (by any case),
// streams included, and lists it as not restored.
func TestNTFSExtractSkipsAgentConfig(t *testing.T) {
	v := openLinksStreams(t)
	old := agentConfigPath
	defer func() { agentConfigPath = old }()
	// The test volume has no agent.json: \dir1\one.txt and \ads.txt (with
	// its streams) stand in for it.
	agentConfigPath = func(p string) bool {
		base := strings.ToLower(CleanPath(p))
		if i := strings.IndexByte(base, ':'); i >= 0 {
			base = base[:i]
		}
		return base == `\dir1\one.txt` || base == `\ads.txt`
	}
	for _, sel := range [][]string{{`\`}, {`\dir1`, `\DIR1\ONE.TXT`, `\ads.txt:secret`, `\dir2`}} {
		dir := t.TempDir()
		st, err := v.ExtractBelow(context.Background(), sel, dir, func(p string) string {
			return filepath.Join(dir, filepath.FromSlash(strings.ReplaceAll(p, `\`, "/")))
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(dir, "dir1", "one.txt")); err == nil {
			t.Errorf("%q: dir1/one.txt was restored", sel)
		}
		if _, err := os.Stat(filepath.Join(dir, "ads.txt")); err == nil && sel[0] == `\` {
			t.Errorf("%q: ads.txt was restored", sel)
		}
		if _, err := os.Stat(filepath.Join(dir, "dir2", "two.txt")); err != nil {
			t.Errorf("%q: dir2/two.txt was not restored: %v", sel, err)
		}
		got := strings.Join(st.Errors, "\n")
		if !strings.Contains(got, `\dir1\one.txt: configuration of a BackupZit agent`) {
			t.Errorf("%q: errors %q do not list dir1\\one.txt", sel, st.Errors)
		}
	}
}
