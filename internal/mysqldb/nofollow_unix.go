//go:build !windows

package mysqldb

import "syscall"

const oNoFollow = syscall.O_NOFOLLOW
