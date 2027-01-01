package agent

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/api"
)

// A boot test that cannot open the repository for the oldest backup says so.
func TestOldestBootTestNotSilent(t *testing.T) {
	a := &Agent{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	sn, note := a.oldestForBoot(context.Background(), api.Run{VerifyBootAlso: "aa",
		Repository: api.Repository{URL: filepath.Join(t.TempDir(), "missing")}})
	if sn != nil || !strings.Contains(note, "could not be loaded for its boot test") {
		t.Errorf("snapshot %v, note %q", sn, note)
	}
}
