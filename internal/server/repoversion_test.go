package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// The console learns the version of a hardened repository with the access
// key and says on the storage page when it is older than itself, with the
// command that updates it.
func TestOutdatedHardenedRepository(t *testing.T) {
	v := newHardenedVault(t)
	test := fmt.Sprintf("/targets/%d/test", v.targetID)
	if _, loc, _ := v.admin.do("POST", test, url.Values{"test_from": {"console"}}); strings.Contains(loc, "err=") {
		t.Fatalf("test connection: %s", unflash(loc))
	}
	if got := v.e.srv.RepoVersionForTest(v.targetID); got != "test" {
		t.Errorf("version after the connection test: %q", got)
	}
	old := v.e.srv.Version
	defer func() { v.e.srv.Version = old }()
	v.e.srv.Version = "0.86.0"
	const script, update = "install-repo.sh | sudo sh", "sudo backupzit-repo update"
	for _, c := range []struct {
		repo           string
		script, update bool
	}{
		{"test", false, false}, {"", false, false}, {"0.86.0", false, false}, {"0.87.0", false, false},
		{"0.84.0", true, false}, {"0.85.0", false, true},
	} {
		v.e.srv.SetRepoVersionForTest(v.targetID, c.repo)
		_, _, body := v.admin.do("GET", "/targets", nil)
		if strings.Contains(body, script) != c.script || strings.Contains(body, update) != c.update {
			t.Errorf("repository %q: script %v, update %v", c.repo, strings.Contains(body, script), strings.Contains(body, update))
		}
	}
}
