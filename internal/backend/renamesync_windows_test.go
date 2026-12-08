//go:build windows

package backend

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestLongPath(t *testing.T) {
	long := `C:\` + strings.Repeat(`x\`, 130) + "f"
	unc := `\\srv\share\` + strings.Repeat(`y\`, 130) + "f"
	for _, c := range []struct{ in, want string }{
		{`C:\short\f`, `C:\short\f`},
		{long, `\\?\` + long},
		{strings.ReplaceAll(long, `\`, `/`), `\\?\` + long},
		{unc, `\\?\UNC\srv\share\` + strings.Repeat(`y\`, 130) + "f"},
		{`\\?\` + long, `\\?\` + long},
	} {
		if got := longPath(c.in); got != c.want {
			t.Errorf("longPath(%.40q…) = %.60q…", c.in, got)
		}
	}
}

// A repository whose objects end up longer than MAX_PATH still saves: the
// durable rename used the plain path and failed there.
func TestLocalSaveBeyondMaxPath(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), strings.Repeat("d", 100), strings.Repeat("e", 100))
	l, err := OpenLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	name := "data/ab/" + strings.Repeat("ab", 32)
	if n := len(filepath.Join(dir, name)); n < 260 {
		t.Fatalf("setup: path only %d characters", n)
	}
	if err := l.Save(ctx, name, []byte("payload")); err != nil {
		t.Fatalf("save beyond MAX_PATH: %v", err)
	}
	got, err := l.Load(ctx, name)
	if err != nil || !bytes.Equal(got, []byte("payload")) {
		t.Fatalf("load: %q %v", got, err)
	}
}
