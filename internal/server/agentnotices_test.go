package server_test

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/leftover"
	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/testutil"
)

// One agent cannot fill the administrators' mailbox and the audit log with what
// it reports.
func TestAgentNoticesAreBounded(t *testing.T) {
	x := newFixF(t)
	srv, err := testutil.StartSMTPServer()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	mail := func(addr string) {
		host, port, _ := net.SplitHostPort(addr)
		p, _ := strconv.Atoi(port)
		if err := x.store.SetSetting(x.ctx, "email", server.EmailSettings{Enabled: true, OnFailure: true, Host: host, Port: p, Security: "none", From: "b@example.com", To: []string{"it@example.com"}}); err != nil {
			t.Fatal(err)
		}
	}
	mail(srv.Addr)
	poll := func(p api.PollRequest) {
		t.Helper()
		p.Arch, p.Version, p.Instance = "amd64", "0.88.0", "one"
		b, _ := json.Marshal(p)
		r, _ := http.NewRequest("POST", x.ts.URL+api.PathPoll, strings.NewReader(string(b)))
		r.Header.Set("Authorization", "Bearer "+x.cfg.AgentUUID+":"+x.cfg.Secret)
		resp, err := x.ts.Client().Do(r)
		if err != nil || resp.StatusCode != 200 {
			t.Fatal(resp, err)
		}
		resp.Body.Close()
	}
	for i := range 30 {
		poll(api.PollRequest{Hostname: fmt.Sprintf("pc-%d", i), OS: []string{"Debian 13", "Windows 11"}[i%2]})
	}
	audited := func(action string) int64 { return x.id(t, `SELECT count(*) FROM audit_log WHERE action=$1`, action) }
	if r, o := audited("agent.rename"), audited("agent.os_family"); r != 10 || o != 10 {
		t.Errorf("audit: %d names, %d systems, want 10 of each", r, o)
	}
	if n := x.id(t, `SELECT count(*) FROM audit_log WHERE detail LIKE '%not recorded'`); n != 2 {
		t.Errorf("%d entries say that no more follow", n)
	}
	for range 50 {
		if len(srv.Messages()) > 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(time.Second)
	if n := len(srv.Messages()); n != 1 {
		t.Errorf("%d emails about the system, want 1", n)
	}

	// Leftovers: one email for all, and the next hours later.
	n := server.NewNotifier(x.store, slog.New(slog.NewTextHandler(io.Discard, nil)), func() string { return "" })
	report := func(prefix string) {
		var items []leftover.Item
		for i := range 200 {
			items = append(items, leftover.Item{Platform: leftover.Proxmox, Kind: leftover.KindSnapshot, VM: strconv.Itoa(100 + i), Name: prefix + strconv.Itoa(i), Created: time.Now().Add(-2 * time.Hour), Tries: 1, Error: "busy"})
		}
		poll(api.PollRequest{Hostname: "pc", OS: "Debian 13", Leftovers: mustItems(t, items)})
	}
	before, now := len(srv.Messages()), time.Now()
	sent := func() int { return len(srv.Messages()) - before }
	report("a")
	n.Alerts(x.ctx, now)
	if sent() != 1 || !strings.Contains(srv.Messages()[before].Data, "200") {
		t.Fatalf("%d emails about 200 leftovers", sent())
	}
	report("b")
	if n.Alerts(x.ctx, now.Add(time.Minute)); sent() != 1 {
		t.Errorf("new names: %d emails", sent())
	}
	if n.Alerts(x.ctx, now.Add(7*time.Hour)); sent() != 2 {
		t.Errorf("hours later: %d emails, want 2", sent())
	}
	if n.Alerts(x.ctx, now.Add(14*time.Hour)); sent() != 2 {
		t.Errorf("told twice: %d emails", sent())
	}

	// A mail server that fails is asked once in a pass.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var calls atomic.Int32
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			calls.Add(1)
			c.Close()
		}
	}()
	mail(l.Addr().String())
	for i := range 4 {
		id, err := x.store.CreateJob(x.ctx, server.Job{AgentID: x.agentID, TargetID: x.target, Name: fmt.Sprint("job", i), Paths: []string{"/data"}, Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		x.exec(t, `UPDATE jobs SET options=options || '{"rpo_hours":1}'::jsonb, created_at=now() - interval '9 days' WHERE id=$1`, id)
	}
	x.exec(t, `UPDATE agents SET leftovers='[]'`)
	if n.Alerts(x.ctx, now); calls.Load() != 1 {
		t.Errorf("the failing mail server was asked %d times in one pass", calls.Load())
	}
}
