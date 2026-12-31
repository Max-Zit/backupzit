//go:build !linux

package pve

import "errors"

var diskSpace = func(string) (free, total uint64, err error) {
	return 0, 0, errors.New("Proxmox VE runs on Linux")
}
