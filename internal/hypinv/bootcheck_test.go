package hypinv

import "testing"

func TestParseChecks(t *testing.T) {
	checks, err := ParseChecks([]string{"service sshd", "", "# a note", "FILE /etc/hostname", "port 443", "101: command systemctl is-system-running", "102:service nginx.service"})
	if err != nil {
		t.Fatal(err)
	}
	want := []Check{{0, "service", "sshd"}, {0, "file", "/etc/hostname"}, {0, "port", "443"}, {101, "command", "systemctl is-system-running"}, {102, "service", "nginx.service"}}
	if len(checks) != len(want) {
		t.Fatalf("%+v", checks)
	}
	for i := range want {
		if checks[i] != want[i] {
			t.Errorf("check %d: %+v, want %+v", i, checks[i], want[i])
		}
	}
	if got := For(checks, 101); len(got) != 4 || got[3].VMID != 101 {
		t.Errorf("for VM 101: %+v", got)
	}
	for _, bad := range [][]string{{"service ssh; reboot"}, {"service"}, {"port 0"}, {"port 70000"}, {"port 44x"}, {"file "}, {"ping 8.8.8.8"}, {"command "}, {"file /x\x00y"}} {
		if _, err := ParseChecks(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	many := make([]string, maxChecks+1)
	for i := range many {
		many[i] = "port 22"
	}
	if _, err := ParseChecks(many); err == nil {
		t.Error("accepted too many checks")
	}
}
