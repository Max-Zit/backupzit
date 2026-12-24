package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/server"
)

// #124: the buffer folder and its chunk size are set when the target is
// added or later on the tape page, and the agent gets them with its runs.
func TestTapeBufferFolder(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	lin := enrollTapeAgent(t, e, "tapehost", "Debian GNU/Linux 13 (trixie)", "amd64")
	tid, err := e.store.CreateTarget(ctx, server.Target{Name: "LTO", Kind: "tape", TapeTarget: server.TapeTarget{TapeAgentID: lin.id, TapeDrive: "/dev/nst0"}})
	if err != nil {
		t.Fatal(err)
	}
	get := func() server.Target {
		t.Helper()
		x, err := e.store.GetTarget(ctx, tid)
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	if x := get(); x.TapeBufferDir != "" || x.TapeBufferGiB != 5 {
		t.Fatalf("a new target has buffer %q, %d GiB", x.TapeBufferDir, x.TapeBufferGiB)
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	save := func(dir, gib string) string {
		_, loc, _ := admin.do("POST", fmt.Sprintf("/targets/%d/tape/devices", tid), url.Values{"drive": {"/dev/nst0"}, "drive_index": {"0"}, "buffer": {dir}, "buffer_gib": {gib}})
		return loc
	}
	for _, bad := range [][2]string{{"ssd", "5"}, {"/etc/x", "5"}, {"/dev/shm", "5"}, {"/mnt/../etc", "5"}, {"/mnt/ssd", "0"}, {"/mnt/ssd", "-1"}, {"/mnt/ssd", "201"}, {"/mnt/ssd", "x"}} {
		if loc := save(bad[0], bad[1]); !strings.Contains(loc, "err=") {
			t.Errorf("%v accepted: %s", bad, loc)
		}
	}
	if x := get(); x.TapeBufferDir != "" || x.TapeBufferGiB != 5 {
		t.Fatalf("refused values were stored: %q, %d", x.TapeBufferDir, x.TapeBufferGiB)
	}
	if loc := save(" /mnt/ssd/tape-buffer ", "10"); !strings.Contains(loc, "msg=") {
		t.Fatal(loc)
	}
	if x := get(); x.TapeBufferDir != "/mnt/ssd/tape-buffer" || x.TapeBufferGiB != 10 {
		t.Fatalf("stored %q, %d GiB", x.TapeBufferDir, x.TapeBufferGiB)
	}
	run := lin.poll(t, e)
	repo, _ := run["repository"].(map[string]any)
	if repo["tape_buffer_dir"] != "/mnt/ssd/tape-buffer" || repo["tape_buffer_gib"] != float64(10) {
		t.Fatalf("the agent got %v", repo)
	}
	_, _, page := admin.do("GET", fmt.Sprintf("/targets/%d/tape", tid), nil)
	if !strings.Contains(page, `name="buffer" value="/mnt/ssd/tape-buffer"`) || !strings.Contains(page, `name="buffer_gib" type="number" min="1" max="200" value="10"`) {
		t.Error("the tape page does not show the buffer settings")
	}
}
