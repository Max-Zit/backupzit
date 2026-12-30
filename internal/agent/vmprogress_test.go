package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/max-zit/backupzit/internal/api"
)

// #44: the progress of a VM backup names the VM it is on and lists the
// VMs finished, with their result; a finished run reports nothing more.
func TestVMProgress(t *testing.T) {
	a := &Agent{}
	ctx := withRunID(context.Background(), 7)
	a.runStarted(api.Run{ID: 7, Kind: api.KindVMBackup})
	a.vmStarted(ctx, "db", 3)
	a.vmFinished(ctx, "db", true)
	a.vmStarted(ctx, "web", 3)
	p := a.runProgress()
	if len(p) != 1 || p[0].VM != "web" || p[0].VMsDone != 1 || p[0].VMsTotal != 3 || len(p[0].VMsFinished) != 1 || !p[0].VMsFinished[0].Failed {
		t.Fatalf("progress %+v", p)
	}
	a.vmFinished(ctx, "web", false)
	if p := a.runProgress(); p[0].VM != "" || p[0].VMsDone != 2 || p[0].VMsFinished[1].Failed {
		t.Fatalf("after web: %+v", p)
	}
	a.vmFinished(withRunID(context.Background(), 8), "other", false) // another run: ignored
	a.runFinished(7, api.RunResult{Status: api.StatusSuccess})
	if p := a.runProgress(); len(p) != 0 {
		t.Fatalf("finished run still reports %+v", p)
	}
}

// #222: a running file backup names the file it works on, for the console and
// not on the local channel, which every user of the computer can ask.
func TestWorkingOn(t *testing.T) {
	a := &Agent{}
	ctx := withRunID(context.Background(), 7)
	a.progressPath(ctx, "/early") // not running yet: ignored
	a.runStarted(api.Run{ID: 7, Kind: api.KindBackup})
	a.progressPath(ctx, "/srv/a")
	a.progressPath(ctx, "/srv/big.iso")
	p := a.runProgress()
	if len(p) != 1 || p[0].Path != "/srv/big.iso" {
		t.Fatalf("progress %+v", p)
	}
	if b, _ := json.Marshal(a.local().st); strings.Contains(string(b), "big.iso") {
		t.Errorf("the local channel tells it: %s", b)
	}
	long := "/start/" + strings.Repeat("ž", 2000) + "/end.txt"
	a.progressPath(ctx, long)
	if s := a.runProgress()[0].Path; len(s) > api.MaxProgressPath || !strings.HasPrefix(s, "/start/") || !strings.HasSuffix(s, "/end.txt") || !utf8.ValidString(s) {
		t.Errorf("long path: %d bytes, %.20s", len(s), s)
	}
	a.progressStage(ctx, "locks", 1, 2) // the files are done
	if s := a.runProgress()[0].Path; s != "" {
		t.Errorf("after the data: %q", s)
	}
	a.runFinished(7, api.RunResult{Status: api.StatusSuccess})
	if len(a.local().paths) != 0 || len(a.runProgress()) != 0 {
		t.Error("kept after the run")
	}
}
