//go:build !windows && !darwin

package localipc

import (
	"context"
	"errors"
	"net"
	"os"
)

// SocketPath is the agent's local socket (root only). An agent run without
// root (user mode) puts it in the user's own folder; "" means it has none.
var SocketPath = "/run/backupzit-agent.sock"

// errNoSocket: an agent in user mode found no private folder for it.
var errNoSocket = errors.New("no private folder for the status socket (set XDG_RUNTIME_DIR, or let the agent create ~/.local/state/backupzit)")

func Listen() (net.Listener, error) {
	if SocketPath == "" {
		return nil, errNoSocket // an empty name would be an abstract socket anyone can reach
	}
	_ = os.Remove(SocketPath)
	l, err := net.Listen("unix", SocketPath)
	if err != nil {
		return nil, err
	}
	_ = os.Chmod(SocketPath, 0o600)
	return l, nil
}

// authorize lets every caller through: the socket is 0600 and owned by the
// agent's user (root, or the user of an agent in user mode, whose folder
// for it is closed to others), so only that user can connect.
func authorize(net.Conn, string) error { return nil }

func dial(ctx context.Context) (net.Conn, error) {
	if SocketPath == "" {
		return nil, errNoSocket
	}
	var d net.Dialer
	return d.DialContext(ctx, "unix", SocketPath)
}
