package server_test

import (
	"html"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/api"
)

// The installation scripts of an enrollment code (#207): the Linux one runs
// here with stand-ins for dpkg, sudo, the agent and systemctl.
func TestInstallScripts(t *testing.T) {
	e := setup(t)
	e.srv.DistDir = t.TempDir()
	put := func(name, content string) {
		if err := os.WriteFile(filepath.Join(e.srv.DistDir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []string{"backupzit-agent_0.83.0_amd64.deb", "backupzit-agent-0.83.0-1.x86_64.rpm", "backupzit-agent-0.83.0-x64.msi", "backupzit-agent-0.83.0-x64-legacy.msi", "backupzit-server_0.83.0_amd64.deb", "secret.txt"} {
		put(n, "package "+n)
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	_, _, page := admin.do("POST", "/agents/token", url.Values{"confirm": {"1"}, "reauth_password": {"admin-pass-123"}})
	script := func(id string) string {
		m := regexp.MustCompile(`(?s)<pre id="` + id + `"[^>]*>(.*?)</pre>`).FindStringSubmatch(page)
		if m == nil {
			t.Fatalf("no %s on the page", id)
		}
		return html.UnescapeString(m[1])
	}
	linux, windows, code := script("script-linux"), script("script-win"), strings.TrimSpace(script("code"))
	_, token, _, err := api.DecodeEnrollCode(code)
	if err != nil {
		t.Fatal(err)
	}
	link := regexp.MustCompile(`https://[^'\s]+/api/deploy/([A-Za-z0-9_-]+)/`)
	m := link.FindStringSubmatch(linux)
	if m == nil || link.FindString(windows) != m[0] {
		t.Fatal("no download address in the scripts")
	}
	if strings.Contains(m[0], token) {
		t.Error("the enrollment token is in the address")
	}
	for _, s := range []string{linux, windows} {
		if strings.Count(s, code) != 1 || regexp.MustCompile(`(?i)\biex\b|invoke-expression|base64 -d|\| *sh\b`).MatchString(s) {
			t.Error("the script runs something that cannot be read in it, or holds the code more than once")
		}
	}
	get := func(u string) int {
		resp, err := e.ts.Client().Get(u)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for name, want := range map[string]int{"backupzit-agent_0.83.0_amd64.deb": 200, "backupzit-agent-0.83.0-x64-legacy.msi": 200,
		"backupzit-server_0.83.0_amd64.deb": 404, "secret.txt": 404, "..%2fsecret.txt": 404, "backupzit-agent_9.9.9_amd64.deb": 404} {
		if got := get(m[0] + name); got != want {
			t.Errorf("%s: %d, want %d", name, got, want)
		}
	}
	if got := get(strings.Replace(m[0], m[1], token, 1) + "backupzit-agent_0.83.0_amd64.deb"); got != http.StatusNotFound {
		t.Errorf("the enrollment token downloads a package: %d", got)
	}

	if runtime.GOOS == "linux" {
		installed, answer := "", "enrolled as agent x"
		run := func() (string, string, error) {
			dir := t.TempDir()
			log := filepath.Join(dir, "log")
			for name, body := range map[string]string{
				"dpkg":            `echo "dpkg $1 $(cat "$2")" >>` + log,
				"backupzit-agent": `if [ "$1" = version ]; then echo "backupzit-agent ` + installed + `"; exit; fi; echo "agent $* code=$(cat)" >>` + log + `; echo "` + answer + `"`,
				"systemctl":       `echo "systemctl $*" >>` + log,
				"sudo":            `exec "$@"`,
				"uname":           `echo x86_64`,
			} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil { // #nosec G306 -- a program
					t.Fatal(err)
				}
			}
			cmd := exec.Command("sh")
			cmd.Stdin = strings.NewReader(linux)
			cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			b, _ := os.ReadFile(log)
			return string(out), string(b), err
		}
		out, log, err := run()
		if err != nil || !strings.Contains(out, "installed and enrolled") {
			t.Fatalf("%v\n%s", err, out)
		}
		for _, want := range []string{"dpkg -i package backupzit-agent_0.83.0_amd64.deb", "agent enroll --if-not-enrolled --replace-removed --code - code=" + code, "systemctl restart backupzit-agent"} {
			if !strings.Contains(log, want) {
				t.Errorf("not done: %s\n%s", want, log)
			}
		}
		// An older script does not put its package over a newer agent.
		for v, installs := range map[string]bool{"0.84.0": false, "0.100.0": false, "0.83.0-lto.1": false, "0.82.9": true, "0.9.0": true, "": true} {
			installed = v
			out, log, err := run()
			if err != nil || strings.Contains(log, "dpkg") != installs || !strings.Contains(log, "agent enroll") {
				t.Errorf("agent %q installed: %v\n%s\n%s", v, err, out, log)
			}
		}
		installed = ""
		// The same version is there and enrolled: nothing is installed again and
		// the agent, which may be backing up, is not restarted.
		installed, answer = "0.83.0", "agent is already enrolled with this console, keeping existing enrollment"
		if out, log, err = run(); err != nil || strings.Contains(log, "dpkg") || strings.Contains(log, "restart") || !strings.Contains(log, "systemctl start backupzit-agent") {
			t.Errorf("second run: %v\n%s\n%s", err, out, log)
		}
		// Removed in the console: enrolled again, and restarted for it.
		answer = "the console no longer knows this computer; enrolling again"
		if _, log, err = run(); err != nil || !strings.Contains(log, "systemctl restart backupzit-agent") {
			t.Errorf("after a removal: %v\n%s", err, log)
		}
		installed = "0.82.0"
		if _, log, err = run(); err != nil || !strings.Contains(log, "dpkg -i") {
			t.Errorf("an older version is not updated: %v\n%s", err, log)
		}
		// Another package under the same name, as somebody between the
		// computer and the console could send.
		put("backupzit-agent_0.83.0_amd64.deb", "something else")
		if out, log, err := run(); err == nil || log != "" || !strings.Contains(out, "not the one of this script") {
			t.Errorf("a swapped package was installed: %v\n%s\n%s", err, out, log)
		}
	}
	// Revoking the codes ends the downloads.
	if _, err := e.store.RevokeEnrollmentTokens(e.ctx); err != nil {
		t.Fatal(err)
	}
	if got := get(m[0] + "backupzit-agent_0.83.0_amd64.deb"); got != http.StatusNotFound {
		t.Errorf("downloads go on after the codes were revoked: %d", got)
	}
}
