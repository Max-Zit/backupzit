//go:build !windows

package agent

import "github.com/max-zit/backupzit/internal/localipc"

// UseUserSocket points the local status channel at the socket of user mode
// (UserSocketPath; "" when there is none) and returns it with a function
// that puts the system socket back.
func UseUserSocket() (string, func()) {
	old := localipc.SocketPath
	p := UserSocketPath()
	localipc.SocketPath = p
	return p, func() { localipc.SocketPath = old }
}
