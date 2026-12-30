package hyperv

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/max-zit/backupzit/internal/vmlock"
)

var errVMBusy = errors.New("another BackupZit operation is using this Hyper-V VM")

// lockVM serializes cooperating processes on this host, across Windows
// sessions. A Windows mutex is owned by an OS thread: callers must release it
// on this goroutine, after all disk reads and checkpoint cleanup finish.
// Windows abandons the mutex if its owning process dies.
//
// Every user of the computer can create a mutex of that name first and hold it
// for ever. One that is not of the system or an administrator is not waited
// for: then only this process is kept out of the VM, as on other systems when
// the lock file cannot be used (vmlock).
func lockVM(ctx context.Context, id string, wait bool) (func(), error) {
	if !guidRe.MatchString(id) {
		return nil, fmt.Errorf("invalid Hyper-V VM GUID %q", id)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := "hyperv-" + strings.ToLower(id)
	var mine func()
	if wait {
		var err error
		if mine, err = vmlock.Lock(ctx, key); err != nil {
			return nil, err
		}
	} else {
		var free bool
		if mine, free = vmlock.TryLock(key); !free {
			return nil, errVMBusy
		}
	}
	shared, err := lockShared(ctx, id, wait)
	if err != nil {
		mine()
		return nil, err
	}
	return func() { shared(); mine() }, nil
}

// lockWarn reports a mutex that cannot be used (tests replace it).
var lockWarn = func(msg string, args ...any) { slog.Warn(msg, args...) }

// openLock opens or creates the mutex of a VM: for the system, administrators
// and Hyper-V administrators, who manage the VMs anyway.
func openLock(name *uint16) (windows.Handle, error) {
	const access = windows.SYNCHRONIZE | windows.MUTEX_MODIFY_STATE | windows.READ_CONTROL
	var h windows.Handle
	var err error
	// Only an administrator can make the group the owner.
	for _, owner := range []string{"O:BA", ""} {
		sd, serr := windows.SecurityDescriptorFromString(owner + "D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;GA;;;OW)(A;;0x120001;;;S-1-5-32-578)")
		if serr != nil {
			return 0, serr
		}
		sa := windows.SecurityAttributes{SecurityDescriptor: sd}
		sa.Length = uint32(unsafe.Sizeof(sa)) // #nosec G103 -- the size of a fixed structure
		h, err = windows.CreateMutexEx(&sa, name, 0, access)
		if !errors.Is(err, windows.ERROR_INVALID_OWNER) {
			break
		}
	}
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) && h != 0 {
		err = nil
	}
	return h, err
}

// lockTrusted tells whether the mutex is of the system, an administrator or
// this user (tests replace it).
var lockTrusted = func(h windows.Handle) bool {
	sd, err := windows.GetSecurityInfo(h, windows.SE_KERNEL_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return false
	}
	if owner.IsWellKnown(windows.WinLocalSystemSid) || owner.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		return true
	}
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	return err == nil && me.User.Sid.Equals(owner)
}

// lockShared takes the mutex that keeps other processes out of the VM.
func lockShared(ctx context.Context, id string, wait bool) (func(), error) {
	name, err := windows.UTF16PtrFromString(`Global\BackupZit.HyperV.` + strings.ToLower(id))
	if err != nil {
		return nil, err
	}
	h, err := openLock(name)
	foreign := errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_INVALID_HANDLE) // of another kind
	if err == nil && !lockTrusted(h) {
		foreign = true
		_ = windows.CloseHandle(h)
	}
	if foreign {
		lockWarn("hyperv: another user of this computer holds the name of the VM's lock, so another BackupZit process (a command line run) is not kept out of this VM", "vm", id)
		return func() {}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open Hyper-V VM lock: %w", err)
	}
	runtime.LockOSThread()
	for {
		if err := ctx.Err(); err != nil {
			_ = windows.CloseHandle(h)
			runtime.UnlockOSThread()
			return nil, err
		}
		state, err := windows.WaitForSingleObject(h, 0)
		if err != nil {
			_ = windows.CloseHandle(h)
			runtime.UnlockOSThread()
			return nil, fmt.Errorf("wait for Hyper-V VM lock: %w", err)
		}
		switch state {
		case windows.WAIT_OBJECT_0, windows.WAIT_ABANDONED:
			return func() {
				_ = windows.ReleaseMutex(h)
				_ = windows.CloseHandle(h)
				runtime.UnlockOSThread()
			}, nil
		case uint32(windows.WAIT_TIMEOUT):
			if !wait {
				_ = windows.CloseHandle(h)
				runtime.UnlockOSThread()
				return nil, errVMBusy
			}
		default:
			_ = windows.CloseHandle(h)
			runtime.UnlockOSThread()
			return nil, fmt.Errorf("unexpected Hyper-V VM lock wait status %d", state)
		}
		select {
		case <-ctx.Done():
		case <-time.After(50 * time.Millisecond):
		}
	}
}
