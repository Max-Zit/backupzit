package server

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
)

func TestGuardAddr(t *testing.T) {
	for in, want := range map[string]string{
		"2001:db8:1:2:aaaa::1": "2001:db8:1:2::/64", "2001:db8:1:2:bbbb::9": "2001:db8:1:2::/64", "2001:db8:1:3::1": "2001:db8:1:3::/64",
		"203.0.113.7": "203.0.113.7", "192.168.1.5": "192.168.1.5", "fd00:1::5": "fd00:1::5", "fe80::1": "fe80::1", "::1": "::1", "x": "x",
	} {
		if got := guardAddr(in); got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
}

func TestBlockMailsPerHour(t *testing.T) {
	now := time.Now()
	g := &loginGuard{now: func() time.Time { return now }}
	for i := 1; i <= maxBlockMails; i++ {
		if ok, last := g.mailBlock(); !ok || last != (i == maxBlockMails) {
			t.Fatalf("mail %d: %v %v", i, ok, last)
		}
	}
	if ok, _ := g.mailBlock(); ok {
		t.Error("one more than the limit")
	}
	now = now.Add(61 * time.Minute)
	if ok, _ := g.mailBlock(); !ok {
		t.Error("no mail an hour later")
	}
}

// Empty entries have no size: their number is bounded too.
func TestResultListsAreBounded(t *testing.T) {
	var res api.RunResult
	res.Errors = make([]string, 1_000_000)
	res.Commands = make([]api.CommandResult, 1_000_000)
	res.Stats = json.RawMessage(`{}`)
	capResult(&res)
	if len(res.Errors) > maxResultErrors+1 || len(res.Commands) > maxResultCommands {
		t.Errorf("%d errors, %d commands kept", len(res.Errors), len(res.Commands))
	}
}
