//go:build darwin || freebsd || openbsd || netbsd || dragonfly

package nix

import (
	"os/exec"
	"syscall"
)

func configureNixSubprocessAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
}

func lockNixSubprocessThread() func() {
	return func() {}
}

// waitLeaderExitNoReap blocks until pid exits without reaping it using
// kqueue(2) EVFILT_PROC | NOTE_EXIT so cmd.Wait() remains the sole reaper and
// cancellation stays active even after a subprocess closes stdout/stderr early.
func waitLeaderExitNoReap(pid int) error {
	kq, err := syscall.Kqueue()
	if err != nil {
		return err
	}
	defer syscall.Close(kq)

	var ev syscall.Kevent_t
	syscall.SetKevent(&ev, pid, syscall.EVFILT_PROC, syscall.EV_ADD|syscall.EV_ONESHOT)
	ev.Fflags = syscall.NOTE_EXIT

	var out [1]syscall.Kevent_t
	for {
		n, err := syscall.Kevent(kq, []syscall.Kevent_t{ev}, out[:], nil)
		if err == syscall.EINTR {
			continue
		}
		if err == syscall.ESRCH {
			return nil
		}
		if err != nil {
			return err
		}
		if n > 0 {
			if out[0].Flags&syscall.EV_ERROR != 0 {
				errno := syscall.Errno(out[0].Data)
				if errno == syscall.ESRCH {
					return nil
				}
				return errno
			}
			return nil
		}
	}
}
