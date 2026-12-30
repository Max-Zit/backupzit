package vmware

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/ssh"
)

// The password goes only to an SSH server whose host key was confirmed: with
// none pinned (SSH was off when the host was added) the connection stops
// before it and names the key.
func TestSSHNeedsConfirmedHostKey(t *testing.T) {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	hk, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	var passwords atomic.Int32
	cfg := &ssh.ServerConfig{PasswordCallback: func(_ ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
		passwords.Add(1)
		return nil, nil
	}}
	cfg.AddHostKey(hk)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			nc, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				if c, chans, reqs, err := ssh.NewServerConn(nc, cfg); err == nil {
					go ssh.DiscardRequests(reqs)
					go func() {
						for ch := range chans {
							_ = ch.Reject(ssh.UnknownChannelType, "")
						}
					}()
					_ = c.Wait()
				}
			}()
		}
	}()
	fp := ssh.FingerprintSHA256(hk.PublicKey())
	dial := func(pinned string) (*Client, error) {
		c := &Client{conn: Conn{Host: "127.0.0.1", User: "root", Password: "secret", SSHHostKey: pinned, SSHPort: l.Addr().(*net.TCPAddr).Port}}
		_, err := c.sshClient()
		if c.ssh != nil {
			defer c.ssh.Close()
		}
		return c, err
	}
	for _, pinned := range []string{"", SSHKeyUnconfirmed} {
		c, err := dial(pinned)
		var ke *SSHKeyError
		if !errors.As(err, &ke) || ke.Key != fp || c.SSHHostKey != fp || strings.Contains(err.Error(), "enable SSH") {
			t.Errorf("pinned %q: %v", pinned, err)
		}
	}
	if _, err := dial("SHA256:" + strings.Repeat("A", 43)); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Errorf("another key: %v", err)
	}
	if n := passwords.Load(); n != 0 {
		t.Fatalf("the password was sent %d times to a server nobody confirmed", n)
	}
	if _, err := dial(fp); err != nil || passwords.Load() != 1 {
		t.Fatalf("confirmed key: %v, %d", err, passwords.Load())
	}
}
