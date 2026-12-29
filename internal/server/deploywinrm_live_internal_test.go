package server

import (
	"context"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/masterzen/winrm"
)

// Against a real Windows, only when BACKUPZIT_TEST_WINRM=user:password@host:port
// is set; port 5986 needs BACKUPZIT_TEST_WINRM_PIN (SHA256:...). It runs three
// scripts: a short one, one that is silent for longer than a minute, as an
// installation is, and one with a lot of output.
func TestWinRMLive(t *testing.T) {
	v := os.Getenv("BACKUPZIT_TEST_WINRM")
	if v == "" {
		t.Skip("BACKUPZIT_TEST_WINRM is not set")
	}
	cred, addr, _ := strings.Cut(v, "@")
	user, pw, _ := strings.Cut(cred, ":")
	host, p, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(p)
	dial := (&net.Dialer{Timeout: 30 * time.Second}).Dial
	if port == 5986 {
		dial = pinnedTLSDial(os.Getenv("BACKUPZIT_TEST_WINRM_PIN"))
	}
	link, closeAll := newWinRMDialer(context.Background(), dial)
	defer closeAll()
	params := *winrm.DefaultParameters
	params.TransportDecorator = func() winrm.Transporter { return winrm.NewClientNTLMWithDial(link.Dial) }
	c, err := winrm.NewClientWithParameters(winrm.NewEndpoint(host, port, false, false, nil, nil, nil, 60*time.Second), user, pw, &params)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct{ name, script, want string }{
		{"short", `$env:COMPUTERNAME; [Environment]::OSVersion.Version.Major`, "10"},
		{"silent for 75 s", `Start-Sleep 75; 'awake'`, "awake"},
		{"300 KB of output", `1..3000 | ForEach-Object { 'x' * 98 }; 'last line'`, "last line"},
	} {
		start := time.Now()
		out, errOut, code, err := link.runWinRM(context.Background(), c, x.script)
		if err != nil || code != 0 || !strings.Contains(out, x.want) {
			t.Fatalf("%s: code %d, %v, %d bytes: %.200s", x.name, code, err, len(out), errOut)
		}
		t.Logf("%s: %d bytes in %s", x.name, len(out), time.Since(start).Round(time.Second))
	}
}
