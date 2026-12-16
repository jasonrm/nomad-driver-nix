//go:build linux

package nix

import (
	"os/exec"
	"runtime"
	"syscall"
	"unsafe"
)

func configureNixSubprocessAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGTERM,
	}
}

// lockNixSubprocessThread pins the calling goroutine to its OS thread from
// before cmd.Start() through cmd.Wait(). On Linux, Pdeathsig is bound to the
// spawning OS thread rather than the process, so without LockOSThread the Go
// runtime could retire an idle M and spuriously deliver SIGTERM to a running
// nix build.
func lockNixSubprocessThread() func() {
	runtime.LockOSThread()
	return runtime.UnlockOSThread
}

// waitLeaderExitNoReap blocks until pid exits without reaping it (WEXITED|WNOWAIT)
// so cmd.Wait() remains the sole reaper and cancellation stays active even after
// a subprocess closes stdout/stderr early.
func waitLeaderExitNoReap(pid int) error {
	const (
		pPID    = 1
		wExited = 0x00000004
		wNoWait = 0x01000000
	)
	var siginfo [16]uint64
	for {
		_, _, errno := syscall.Syscall6(
			syscall.SYS_WAITID,
			pPID,
			uintptr(pid),
			uintptr(unsafe.Pointer(&siginfo[0])),
			wExited|wNoWait,
			0,
			0,
		)
		if errno == 0 || errno == syscall.ECHILD {
			return nil
		}
		if errno == syscall.EINTR {
			continue
		}
		return errno
	}
}
