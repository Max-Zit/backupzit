package server

import (
	"bufio"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// 0.72 review R2-6: an append that reaches the head file after a newer one
// does not put the older head back (it would hide deleting the newest
// entry); parallel writers leave a readable file.
func TestAuditHeadNeverGoesBack(t *testing.T) {
	s := &Store{auditHeadFile: filepath.Join(t.TempDir(), "audit-head.json")}
	s.writeAuditHead(auditHead{ID: 11, Hash: "h11"})
	s.writeAuditHead(auditHead{ID: 10, Hash: "h10"})
	if h, ok := s.readAuditHead(); !ok || h.ID != 11 || h.Hash != "h11" {
		t.Fatalf("head %+v %v", h, ok)
	}
	var wg sync.WaitGroup
	for i := int64(12); i < 60; i++ {
		wg.Add(1)
		go func(id int64) {
			defer wg.Done()
			s.writeAuditHead(auditHead{ID: id, Hash: "h"})
		}(i)
	}
	wg.Wait()
	if h, ok := s.readAuditHead(); !ok || h.ID != 59 {
		t.Fatalf("after parallel writes: %+v %v", h, ok)
	}
	if left, _ := filepath.Glob(s.auditHeadFile + ".*"); len(left) != 0 {
		t.Errorf("temporary files left: %v", left)
	}
}

// A failed TLS dial must not leave a nil *tls.Conn behind (the next send
// crashed the server).
func TestSyslogSenderFailedTLS(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	x := &syslogSender{}
	x.configure(AuditSyslog{Address: addr, Protocol: "tls"})
	for i := 0; i < 2; i++ {
		if err := x.send("line"); err == nil {
			t.Fatal("send to a closed port succeeded")
		}
	}
}

// When the syslog server closes the connection (restart), the next entry
// goes over a new connection instead of being lost.
func TestSyslogSenderReconnect(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan string, 10)
	go func() {
		first := true
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			r := bufio.NewReader(c)
			line, _ := r.ReadString('\n')
			got <- strings.TrimSpace(line)
			if first { // the server restarts after the first message
				first = false
				c.Close()
				continue
			}
			go func() {
				for {
					l, err := r.ReadString('\n')
					if err != nil {
						return
					}
					got <- strings.TrimSpace(l)
				}
			}()
		}
	}()
	x := &syslogSender{}
	x.configure(AuditSyslog{Address: ln.Addr().String(), Protocol: "tcp"})
	want := []string{"one", "two", "three"}
	for _, w := range want {
		if err := x.send(w + "\n"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	for _, w := range want {
		select {
		case l := <-got:
			if !strings.HasSuffix(l, w) {
				t.Errorf("got %q, want %q", l, w)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%q was lost", w)
		}
	}
}
