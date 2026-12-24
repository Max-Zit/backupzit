package localipc

import (
	"context"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// A client that connects and says nothing, one that sends a request without
// end and one that never reads the answer do not hold the service: the
// connection ends at its deadline (or at the size limit).
func TestPipeClientCannotHoldTheService(t *testing.T) {
	old := connTimeout
	connTimeout = 300 * time.Millisecond
	defer func() { connTimeout = old }()
	for name, talk := range map[string]func(c *pipeConn){
		"silent":  func(*pipeConn) {},
		"endless": func(c *pipeConn) { _, _ = c.Write(append([]byte(`{"cmd":"`), make([]byte, maxRequest)...)) },
		"no read": func(c *pipeConn) { _, _ = c.Write([]byte(`{"cmd":"status"}`)) },
	} {
		t.Run(name, func(t *testing.T) {
			// Both ends are made here: the test's account may not open the
			// service's pipe unless it is signed in interactively.
			l := &pipeListener{name: pipeName + "-deadline-" + time.Now().Format("150405.000000000"), done: make(chan struct{})}
			h, err := l.create(true)
			if err != nil {
				t.Fatal(err)
			}
			client, err := openPipe(l.name)
			if err != nil {
				t.Fatal(err)
			}
			defer client.File.Close()
			if err := windows.ConnectNamedPipe(h, nil); err != nil && err != windows.ERROR_PIPE_CONNECTED {
				t.Fatal(err)
			}
			srv := newPipeConn(h, l.name)
			go talk(client)
			done := make(chan struct{})
			go func() {
				defer close(done)
				serveConn(context.Background(), srv, func(context.Context, Request) Response {
					// More than the pipe's buffer: writing it waits for the client.
					return Response{OK: true, Status: &Status{Version: string(make([]byte, 1<<20))}}
				})
			}()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the connection is still served after 10 s")
			}
		})
	}
}
