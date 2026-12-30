package mssql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"
	"unsafe"

	mssqldb "github.com/microsoft/go-mssqldb"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// The agent signs in to SQL Server as SYSTEM. While an instance is stopped,
// every user of the computer can open its pipe or port and would be the one it
// signs in to. So the service has to run, and what answers has to be its
// process: for a pipe asked before each connection, for TCP of the connection
// itself.

// serviceWait is how long an instance that is just starting is waited for.
const serviceWait = 30 * time.Second

func serviceName(instance string) string {
	if instance == "" {
		return "MSSQLSERVER"
	}
	return "MSSQL$" + instance
}

// instancePID returns the process of the instance's service (tests replace it).
var instancePID = func(ctx context.Context, instance string) (uint32, error) {
	name := serviceName(instance)
	n, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, err
	}
	scm, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return 0, fmt.Errorf("ask Windows for the service %s: %w", name, err)
	}
	defer windows.CloseServiceHandle(scm) //nolint:errcheck // read-only handle
	svc, err := windows.OpenService(scm, n, windows.SERVICE_QUERY_STATUS)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) || errors.Is(err, windows.ERROR_INVALID_NAME) {
		return 0, fmt.Errorf("this computer has no service %s", name)
	}
	if err != nil {
		return 0, fmt.Errorf("ask Windows for the service %s: %w", name, err)
	}
	defer windows.CloseServiceHandle(svc) //nolint:errcheck // read-only handle
	for deadline := time.Now().Add(serviceWait); ; {
		var st windows.SERVICE_STATUS_PROCESS
		var need uint32
		if err := windows.QueryServiceStatusEx(svc, windows.SC_STATUS_PROCESS_INFO, (*byte)(unsafe.Pointer(&st)), uint32(unsafe.Sizeof(st)), &need); err != nil { // #nosec G103 -- a fixed structure
			return 0, fmt.Errorf("ask Windows for the service %s: %w", name, err)
		}
		switch {
		case st.CurrentState == windows.SERVICE_RUNNING && st.ProcessId != 0:
			return st.ProcessId, nil
		case st.CurrentState != windows.SERVICE_START_PENDING || time.Now().After(deadline):
			return 0, fmt.Errorf("the service %s is not running", name)
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// checkInstance fails when the instance does not run.
func checkInstance(ctx context.Context, instance string) error {
	_, err := instancePID(ctx, instance)
	return err
}

// connector checks who answers before the agent signs in.
type connector struct {
	*mssqldb.Connector
	instance string
	pipe     string // "" for TCP, see dialer
}

func (c *connector) Connect(ctx context.Context) (driver.Conn, error) {
	if c.pipe != "" {
		pid, err := instancePID(ctx, c.instance)
		if err != nil {
			return nil, err
		}
		if err := checkPipe(ctx, c.pipe, pid); err != nil {
			return nil, err
		}
	}
	return c.Connector.Connect(ctx)
}

// openDB prepares connections to one of the hosts.
func openDB(host, instance string) (*sql.DB, error) {
	c := &connector{instance: instance}
	s := dsn(host)
	switch {
	case strings.HasPrefix(host, "lpc:"):
		name := instance
		if name == "" {
			name = "MSSQLSERVER"
		}
		c.pipe = `\\.\pipe\SQLLocal\` + name
	case strings.HasPrefix(host, "np:"):
		// Named here: the driver would ask the SQL Server Browser, whose port
		// anybody can open while that service does not run.
		p := pipeName(instance)
		c.pipe = `\\.\pipe\` + p
		s += ";pipe=" + p
	}
	var err error
	if c.Connector, err = mssqldb.NewConnector(s); err != nil {
		return nil, err
	}
	c.Dialer = dialer{instance}
	return sql.OpenDB(c), nil
}

// pipeName is the name of the instance's named pipe, without \\.\pipe\.
func pipeName(instance string) string {
	name, def := instance, `sql\query`
	if instance == "" {
		name = "MSSQLSERVER"
	} else {
		def = `MSSQL$` + instance + `\sql\query`
	}
	const base = `SOFTWARE\Microsoft\Microsoft SQL Server\`
	read := func(key, value string) string {
		k, err := registry.OpenKey(registry.LOCAL_MACHINE, base+key, registry.QUERY_VALUE)
		if err != nil {
			return ""
		}
		defer k.Close()
		s, _, _ := k.GetStringValue(value)
		return s
	}
	if id := read(`Instance Names\SQL`, name); id != "" {
		p, ok := strings.CutPrefix(read(id+`\MSSQLServer\SuperSocketNetLib\Np`, "PipeName"), `\\.\pipe\`)
		if ok && p != "" && !strings.ContainsAny(p, `;="{}'`) {
			return p
		}
	}
	return def
}

var (
	kernel32                = windows.NewLazySystemDLL("kernel32.dll")
	procPipeServerProcessID = kernel32.NewProc("GetNamedPipeServerProcessId")
	procExtendedTCPTable    = windows.NewLazySystemDLL("iphlpapi.dll").NewProc("GetExtendedTcpTable")
)

// errNotInstance: somebody else answers in the instance's place.
func errNotInstance(what string, pid uint32) error {
	return fmt.Errorf("%s belongs to another program (process %d), not to the SQL Server instance; BackupZit does not sign in to it", what, pid)
}

// checkPipe makes sure that the pipe is served by process pid. It connects
// without letting the server act in its name.
func checkPipe(ctx context.Context, pipe string, pid uint32) error {
	n, err := windows.UTF16PtrFromString(pipe)
	if err != nil {
		return err
	}
	const sqosIdentification = 0x00100000 | 0x00010000 // SECURITY_SQOS_PRESENT | SECURITY_IDENTIFICATION
	var h windows.Handle
	for deadline := time.Now().Add(10 * time.Second); ; {
		h, err = windows.CreateFile(n, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, sqosIdentification, 0)
		if !errors.Is(err, windows.ERROR_PIPE_BUSY) || time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	if err != nil {
		return fmt.Errorf("open %s: %w", pipe, err)
	}
	defer windows.CloseHandle(h) //nolint:errcheck // nothing was written
	var server uint32
	if r, _, err := procPipeServerProcessID.Call(uintptr(h), uintptr(unsafe.Pointer(&server))); r == 0 { // #nosec G103 -- the result of the call
		return fmt.Errorf("whose pipe is %s: %w", pipe, err)
	}
	if server != pid {
		return errNotInstance("the pipe "+pipe, server)
	}
	return nil
}

// dialer connects over TCP and makes sure that the other end is the instance.
type dialer struct{ instance string }

func (d dialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	pid, err := instancePID(ctx, d.instance)
	if err != nil {
		return nil, err
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(network, "udp") {
		// The question for the port of a named instance (SQL Server Browser). A
		// wrong answer leads to a TCP connection, which is looked at below.
		return conn, nil
	}
	server, err := tcpServer(conn)
	if err == nil && server != pid {
		err = errNotInstance("the address "+addr, server)
	}
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

// tcpServer returns the process at the other end of a connection within this
// computer.
func tcpServer(conn net.Conn) (uint32, error) {
	addr := func(a net.Addr) netip.AddrPort {
		t, _ := a.(*net.TCPAddr)
		p := t.AddrPort()
		return netip.AddrPortFrom(p.Addr().Unmap().WithZone(""), p.Port())
	}
	server, client := addr(conn.RemoteAddr()), addr(conn.LocalAddr())
	port := func(b []byte) uint16 { return binary.BigEndian.Uint16(b) }
	for _, t := range []struct{ family, row, ip, local, localPort, remote, remotePort, pid int }{
		{windows.AF_INET, 24, 4, 4, 8, 12, 16, 20},
		{windows.AF_INET6, 56, 16, 0, 20, 24, 44, 52},
	} {
		b, err := tcpTable(t.family)
		if err != nil {
			return 0, err
		}
		for r := b[min(4, len(b)):]; len(r) >= t.row; r = r[t.row:] {
			at := func(ip, p int) netip.AddrPort {
				a, _ := netip.AddrFromSlice(r[ip : ip+t.ip])
				return netip.AddrPortFrom(a.Unmap(), port(r[p:]))
			}
			if at(t.local, t.localPort) == server && at(t.remote, t.remotePort) == client {
				return binary.LittleEndian.Uint32(r[t.pid:]), nil
			}
		}
	}
	return 0, fmt.Errorf("whose address is %s: not found in the connections of this computer", server)
}

// tcpTable is the list of TCP connections with their processes
// (MIB_TCPTABLE_OWNER_PID, MIB_TCP6TABLE_OWNER_PID): the number of rows, then
// the rows.
func tcpTable(family int) ([]byte, error) {
	const allWithPID = 5 // TCP_TABLE_OWNER_PID_ALL
	size := uint32(64 << 10)
	for range 10 {
		b := make([]byte, size)
		r, _, _ := procExtendedTCPTable.Call(uintptr(unsafe.Pointer(&b[0])), uintptr(unsafe.Pointer(&size)), 0, uintptr(family), allWithPID, 0) // #nosec G103 G115 -- a buffer of this size
		switch windows.Errno(r) {
		case windows.ERROR_SUCCESS:
			row := map[int]int{windows.AF_INET: 24, windows.AF_INET6: 56}[family]
			return b[:min(len(b), 4+int(binary.LittleEndian.Uint32(b))*row)], nil
		case windows.ERROR_INSUFFICIENT_BUFFER:
			size += 16 << 10 // it grows meanwhile
		default:
			return nil, fmt.Errorf("list the connections of this computer: %w", windows.Errno(r))
		}
	}
	return nil, errors.New("list the connections of this computer: it changes all the time")
}
