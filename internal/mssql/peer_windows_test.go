package mssql

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/microsoft/go-mssqldb/msdsn"
	"golang.org/x/sys/windows"
)

// servePipe opens a pipe as another program could and counts what is sent to it.
func servePipe(t *testing.T) (name string) {
	t.Helper()
	name = fmt.Sprintf(`\\.\pipe\bz-test-%d-%s`, os.Getpid(), t.Name())
	n, err := windows.UTF16PtrFromString(name)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateNamedPipe(n, windows.PIPE_ACCESS_DUPLEX, 0, 1, 4096, 4096, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = windows.CloseHandle(h) })
	return name
}

func withPID(t *testing.T, pid uint32, err error) {
	t.Helper()
	old := instancePID
	t.Cleanup(func() { instancePID = old })
	instancePID = func(context.Context, string) (uint32, error) { return pid, err }
}

// The pipe has to be the one of the instance's process.
func TestPipeOfAnotherProgram(t *testing.T) {
	name := servePipe(t)
	me := uint32(os.Getpid()) // #nosec G115 -- a process ID
	if err := checkPipe(t.Context(), name, me+4); err == nil || !strings.Contains(err.Error(), "another program") {
		t.Errorf("a pipe of another process: %v", err)
	}
	if err := checkPipe(t.Context(), name+"-none", me); !errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		t.Errorf("no pipe: %v", err)
	}
}

func TestPipeOfTheInstance(t *testing.T) {
	if err := checkPipe(t.Context(), servePipe(t), uint32(os.Getpid())); err != nil { // #nosec G115 -- a process ID
		t.Error(err)
	}
}

// So has the TCP port.
func TestPortOfAnotherProgram(t *testing.T) {
	for _, a := range []string{"127.0.0.1:0", "[::1]:0", ":0"} {
		l, err := net.Listen("tcp", a)
		if err != nil {
			t.Logf("%s: %v", a, err)
			continue
		}
		defer l.Close()
		_, port, _ := net.SplitHostPort(l.Addr().String())
		host := "127.0.0.1"
		if strings.Contains(a, "::1") {
			host = "::1"
		}
		to := net.JoinHostPort(host, port)
		me := uint32(os.Getpid()) // #nosec G115 -- a process ID
		withPID(t, me, nil)
		conn, err := dialer{}.DialContext(t.Context(), "tcp", to)
		if err != nil {
			t.Errorf("%s: the instance's own port: %v", to, err)
		} else {
			_ = conn.Close()
		}
		withPID(t, me+4, nil)
		if conn, err := (dialer{}).DialContext(t.Context(), "tcp", to); err == nil || !strings.Contains(err.Error(), "another program") {
			t.Errorf("%s: another program's port: %v", to, err)
			if conn != nil {
				_ = conn.Close()
			}
		}
	}
}

// An instance that does not run: nobody is signed in to, whoever has its port.
func TestStoppedInstance(t *testing.T) {
	var asked atomic.Int32
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			asked.Add(1)
			_ = c.Close()
		}
	}()
	withPID(t, 0, errors.New("the service MSSQLSERVER is not running"))
	if _, err := Open(t.Context(), "MSSQLSERVER"); err == nil || !strings.Contains(err.Error(), "SQL Server the default instance: the service MSSQLSERVER is not running") {
		t.Errorf("open: %v", err)
	}
	if _, err := (dialer{}).DialContext(t.Context(), "tcp", l.Addr().String()); err == nil || asked.Load() != 0 {
		t.Errorf("dial: %v, %d connections", err, asked.Load())
	}
}

// Windows' own answers: a service that runs has a process, one that is not
// there is an error that names it.
func TestInstanceService(t *testing.T) {
	if _, err := instancePID(t.Context(), "BZ-NO-SUCH-INSTANCE"); err == nil || !strings.Contains(err.Error(), "no service MSSQL$BZ-NO-SUCH-INSTANCE") {
		t.Errorf("%v", err)
	}
	if serviceName("") != "MSSQLSERVER" || serviceName("X") != "MSSQL$X" {
		t.Error("service names")
	}
}

// The named pipe is known without the SQL Server Browser: the driver has it
// from the connection string.
func TestPipeWithoutBrowser(t *testing.T) {
	for instance, want := range map[string]string{"": `\\.\pipe\sql\query`, "BZ-NONE": `\\.\pipe\MSSQL$BZ-NONE\sql\query`} {
		if instance == "" && pipeName("") != `sql\query` {
			continue // this computer has a default instance with another name
		}
		cfg, err := msdsn.Parse(dsn(hosts(instance)[1]) + ";pipe=" + pipeName(instance))
		if err != nil {
			t.Fatal(err)
		}
		np, ok := cfg.ProtocolParameters["np"]
		if got := fmt.Sprintf("%+v", np); !ok || got != "{PipeName:"+want+"}" || cfg.Host != "localhost" || cfg.Instance != instance {
			t.Errorf("%q: %s, host %q, instance %q", instance, got, cfg.Host, cfg.Instance)
		}
	}
	for _, host := range hosts("X") {
		db, err := openDB(host, "X")
		if err != nil {
			t.Errorf("%s: %v", host, err)
			continue
		}
		_ = db.Close()
	}
}

// The port of a named instance is asked of the SQL Server Browser over UDP:
// that is no connection of the instance, and refusing it left instances with
// TCP only unreachable.
func TestBrowserIsAsked(t *testing.T) {
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	withPID(t, 4, nil) // no process of this test
	conn, err := (dialer{"X"}).DialContext(t.Context(), "udp", c.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
}
