package server

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/gws"
)

// The scopes a job needs follow its parts, and none of them writes.
func TestGWSScopes(t *testing.T) {
	short := func(o JobOptions) string {
		var out []string
		for _, s := range gwsScopes(o) {
			out = append(out, s[strings.LastIndex(s, "/")+1:])
		}
		return strings.Join(out, " ")
	}
	for _, c := range []struct {
		o    JobOptions
		want string
	}{
		{JobOptions{}, "admin.directory.user.readonly gmail.readonly drive.readonly"},
		{JobOptions{GWSNoDrive: true, GWSCalendar: true}, "admin.directory.user.readonly gmail.readonly calendar.readonly contacts.readonly"},
		{JobOptions{GWSNoGmail: true, GWSNoDrive: true, GWSSharedDrives: true}, "admin.directory.user.readonly drive.readonly"},
	} {
		if got := short(c.o); got != c.want {
			t.Errorf("%+v: %s", c.o, got)
		}
	}
	for _, s := range gwsScopes(JobOptions{GWSCalendar: true, GWSSharedDrives: true}) {
		if !strings.HasSuffix(s, ".readonly") {
			t.Errorf("a backup asks for %s", s)
		}
	}
}

func TestGWSCapableAndRepoDir(t *testing.T) {
	for v, want := range map[string]bool{"0.81.0+gws.1": true, "0.81.0": false, "test": false, "0.80.0+lto.1": false, "": false} {
		if gwsCapable(Agent{Version: v}) != want {
			t.Errorf("%q: %v", v, !want)
		}
	}
	if d := gwsRepoDir("Admin@Example.COM"); d != "gws-example.com" {
		t.Error(d)
	}
	// A domain's folder is no agent's, that of a computer named gws-… is.
	if (Agent{RepoDir: "gws-example.com"}).ownRepo() || !(Agent{RepoDir: agentRepoDir("gws-1.example.com", "01234567-89ab-cdef-0123-456789abcdef")}).ownRepo() {
		t.Error("ownRepo")
	}
}

func TestGWSLists(t *testing.T) {
	if l, err := gwsUserList([]string{" Ana@Example.com ", "", "ana@example.com"}); err != nil || len(l) != 1 || l[0] != "ana@example.com" {
		t.Errorf("%v %v", l, err)
	}
	for _, bad := range []string{"ana", "ana@example", "a b@example.com", "ana@example.com/x", "ana\x00@example.com", "../x@example.com?"} {
		if _, err := gwsUserList([]string{bad}); err == nil {
			t.Errorf("account %q accepted", bad)
		}
	}
	for _, bad := range []string{"abc", "0A/../x", "0ABC DEF", strings.Repeat("x", 101)} {
		if _, err := gwsDriveList([]string{bad}); err == nil {
			t.Errorf("shared drive %q accepted", bad)
		}
	}
}

func TestGWSHints(t *testing.T) {
	for _, c := range []struct {
		err  gws.Error
		want string
	}{
		{gws.Error{Status: 403, Reason: "accessNotConfigured", Message: "Admin SDK API has not been used"}, "enable this API"},
		{gws.Error{Status: 403, Reason: "forbidden", Message: "Not Authorized to access this resource/api"}, "administrator role"},
		{gws.Error{Status: 400, Reason: "invalid_grant", Message: "Invalid email or User ID"}, "no such account"},
		{gws.Error{Status: 400, Reason: "invalid_grant", Message: "Invalid JWT Signature."}, "create a new key"},
	} {
		if err := gwsHint(languages[0], &c.err); !strings.Contains(err.Error(), c.want) || !errors.As(err, new(*gws.Error)) {
			t.Errorf("%+v: %v", c.err, err)
		}
	}
}

// Another domain waits for the approval with its accounts and parts; the
// request holds no key, and a key of another service account has to be
// entered after it.
func TestGWSHoldWeakened(t *testing.T) {
	old := Job{Kind: JobGWS, Name: "g", Paths: []string{}, Options: JobOptions{GWSAdmin: "a@one.com", GWSClient: "11111", GWSKey: "enc"}}
	cur := old
	cur.Name, cur.Options.GWSAdmin, cur.Options.GWSClient, cur.Options.GWSKey, cur.Options.GWSCalendar = "g2", "a@two.com", "22222", "topsecret", true
	c, ok := holdWeakened(old, &cur)
	if !ok || cur.Name != "g2" || cur.Options.GWSAdmin != "a@one.com" || cur.Options.GWSClient != "11111" || cur.Options.GWSKey != "enc" || cur.Options.GWSCalendar {
		t.Fatalf("saved now: %+v", cur.Options)
	}
	b, _ := json.Marshal(c)
	if strings.Contains(string(b), "topsecret") {
		t.Error("the request holds the key")
	}
	var stored jobChange
	if err := json.Unmarshal(b, &stored); err != nil {
		t.Fatal(err)
	}
	changed := cur
	if err := applyHeld(&cur, stored); err != nil || cur.Options.GWSAdmin != "a@two.com" || cur.Options.GWSKey != "" || !cur.Options.gwsKeyLater || !cur.Options.GWSCalendar {
		t.Errorf("approved: %+v %v", cur.Options, err)
	}
	changed.Options.GWSAdmin = "b@one.com"
	if err := applyHeld(&changed, stored); !errors.Is(err, errJobChangedMeanwhile) {
		t.Errorf("overwrote a newer edit: %v", err)
	}
}

// Settings of a cloud job never stay with a job for several agents.
func TestGWSNotInGroups(t *testing.T) {
	g := JobGroup{Name: "g", Kind: JobFiles, Scope: GroupAll, Paths: []string{"/srv"}, Options: JobOptions{GWSKey: "secret", GWSAdmin: "a@b.com", M365Secret: "secret"}}
	_ = g.check()
	if b, _ := json.Marshal(g.Options); strings.Contains(string(b), "secret") || strings.Contains(string(b), "gws") {
		t.Errorf("%s", b)
	}
}
