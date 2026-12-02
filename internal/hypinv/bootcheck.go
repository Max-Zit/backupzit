package hypinv

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Checks inside a boot-tested VM (0.61): a VM that boots may still be
// broken or already compromised when the backup was made. A job can name
// what must work in the booted copy: a service that runs, a file that
// exists, a port that listens, or a command of its own that succeeds.

// Check is one check of a boot test.
type Check struct {
	VMID  int    `json:"vmid,omitempty"` // only this VM of the backup; 0: every VM
	Kind  string `json:"kind"`           // service | file | port | command
	Value string `json:"value"`
}

// CheckResult is the outcome of a check.
type CheckResult struct {
	Check  string `json:"check"` // as written in the job ("service nginx")
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"` // why it failed
}

func (c Check) String() string {
	s := c.Kind + " " + c.Value
	if c.VMID != 0 {
		s = strconv.Itoa(c.VMID) + ": " + s
	}
	return s
}

const maxChecks = 20

var (
	serviceName = regexp.MustCompile(`^[A-Za-z0-9_.@:+-]{1,128}$`)
	checkVM     = regexp.MustCompile(`^(\d{1,9}):\s*(.*)$`)
)

// ParseChecks reads the checks of a job, one per line:
//
//	service sshd
//	file /etc/hostname           (Windows: C:\Windows\System32\drivers\etc\hosts)
//	port 443
//	command systemctl is-system-running
//	101: service nginx           (only for VM 101)
//
// Empty lines and lines starting with # are ignored.
func ParseChecks(lines []string) ([]Check, error) {
	var out []Check
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		var c Check
		if m := checkVM.FindStringSubmatch(l); m != nil {
			c.VMID, _ = strconv.Atoi(m[1])
			l = m[2]
		}
		kind, val, _ := strings.Cut(l, " ")
		c.Kind, c.Value = strings.ToLower(kind), strings.TrimSpace(val)
		if strings.ContainsAny(c.Value, "\x00\r\n") {
			return nil, fmt.Errorf("check %q: no control characters", l)
		}
		switch c.Kind {
		case "service":
			if !serviceName.MatchString(c.Value) {
				return nil, fmt.Errorf("check %q: enter a service name (letters, digits and . _ @ : + -)", l)
			}
		case "file":
			if c.Value == "" || len(c.Value) > 1024 {
				return nil, fmt.Errorf("check %q: enter the full path of the file", l)
			}
		case "port":
			if p, err := strconv.Atoi(c.Value); err != nil || p < 1 || p > 65535 {
				return nil, fmt.Errorf("check %q: enter a TCP port from 1 to 65535", l)
			}
		case "command":
			if c.Value == "" || len(c.Value) > 1000 {
				return nil, fmt.Errorf("check %q: enter the command (at most 1000 characters)", l)
			}
		default:
			return nil, fmt.Errorf("check %q: start it with service, file, port or command", l)
		}
		out = append(out, c)
	}
	if len(out) > maxChecks {
		return nil, fmt.Errorf("at most %d checks", maxChecks)
	}
	return out, nil
}

// For picks the checks that apply to VM vmid.
func For(checks []Check, vmid int) []Check {
	var out []Check
	for _, c := range checks {
		if c.VMID == 0 || c.VMID == vmid {
			out = append(out, c)
		}
	}
	return out
}
