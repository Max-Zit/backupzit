package instantnfs

import (
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"

	nfs "github.com/willscott/go-nfs"
)

// rpcCall sends one ONC RPC call (AUTH_NULL, no arguments) over c and
// returns the accept_stat of the reply and the words after it.
func rpcCall(t *testing.T, c net.Conn, xid, prog, vers, proc uint32) (uint32, []uint32) {
	t.Helper()
	words := []uint32{xid, 0, 2, prog, vers, proc, 0, 0, 0, 0}
	msg := make([]byte, 4+4*len(words))
	binary.BigEndian.PutUint32(msg, uint32(4*len(words))|0x80000000)
	for i, w := range words {
		binary.BigEndian.PutUint32(msg[4+4*i:], w)
	}
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := c.Write(msg); err != nil {
		t.Fatal(err)
	}
	var mark [4]byte
	if _, err := io.ReadFull(c, mark[:]); err != nil {
		t.Fatal(err)
	}
	body := make([]byte, binary.BigEndian.Uint32(mark[:])&0x7fffffff)
	if _, err := io.ReadFull(c, body); err != nil {
		t.Fatal(err)
	}
	var reply []uint32
	for i := 0; i+4 <= len(body); i += 4 {
		reply = append(reply, binary.BigEndian.Uint32(body[i:]))
	}
	// xid, REPLY, MSG_ACCEPTED, verifier (flavor, empty body), accept_stat
	if len(reply) < 6 || reply[0] != xid || reply[1] != 1 || reply[2] != 0 {
		t.Fatalf("reply: %v", reply)
	}
	return reply[5], reply[6:]
}

func serveTest(t *testing.T, srv *nfs.Server) net.Conn {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); _ = srv.Serve(l) }()
	c, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(); _ = srv.Close(); <-done })
	return c
}

// go-nfs 0.1.0 serves NFSv4 by default; instant recovery serves NFSv3
// only (what ESXi mounts and what was tested): an NFSv4 call gets
// PROG_MISMATCH naming version 3, NFSv3 and MOUNT v3 answer.
func TestServerNFSv3Only(t *testing.T) {
	const (
		success      = 0
		progMismatch = 2
	)
	c := serveTest(t, newServer(&Handler{}))
	for i, call := range []struct {
		prog, vers, proc uint32
		want             uint32
	}{
		{progNFS, 3, 0, success},      // NFSv3 NULL
		{progMount, 3, 0, success},    // MOUNT v3 NULL
		{progNFS, 4, 0, progMismatch}, // NFSv4 NULL
		{progNFS, 4, 1, progMismatch}, // NFSv4 COMPOUND
		{progNFS, 3, 0, success},      // the connection still works
	} {
		stat, rest := rpcCall(t, c, uint32(100+i), call.prog, call.vers, call.proc) // #nosec G115 -- small test index
		if stat != call.want {
			t.Errorf("program %d v%d proc %d: accept_stat %d, want %d", call.prog, call.vers, call.proc, stat, call.want)
		}
		if stat == progMismatch && (len(rest) < 2 || rest[0] != 3 || rest[1] != 3) {
			t.Errorf("program %d v%d: versions served %v, want 3 to 3", call.prog, call.vers, rest)
		}
	}

	// The check itself: the library's default answers NFSv4.
	c = serveTest(t, &nfs.Server{Handler: &Handler{}})
	if stat, _ := rpcCall(t, c, 1, progNFS, 4, 0); stat != success {
		t.Fatalf("default server: NFSv4 NULL accept_stat %d; the test no longer proves the v3-only setting", stat)
	}
}
