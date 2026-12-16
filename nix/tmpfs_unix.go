//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package nix

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func defaultFileInfoUID(fi os.FileInfo) (uint32, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, false
	}
	return st.Uid, true
}

func platformOpenDir(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
}

func platformOpenDirAt(parentFD int, name string) (*os.File, error) {
	fd, err := unix.Openat(parentFD, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

func platformRmdir(dir string) error {
	return syscall.Rmdir(dir)
}

func platformRmdirAt(parentFD int, name string) error {
	return unix.Unlinkat(parentFD, name, unix.AT_REMOVEDIR)
}

func platformUnlinkAt(parentFD int, name string) error {
	return unix.Unlinkat(parentFD, name, 0)
}

func platformOpenOwnerPIDReadOnly(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
}

func platformTryLockFile(f *os.File) (bool, error) {
	if f == nil {
		return false, os.ErrInvalid
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func platformUnlockAndClose(f *os.File) error {
	if f == nil {
		return nil
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return f.Close()
}

func isSymlinkLoopErr(err error) bool {
	return errors.Is(err, syscall.ELOOP)
}

func isNotDirOrSymlinkErr(err error) bool {
	return errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR)
}

func isPermanentDirRemovalErr(err error) bool {
	return errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST)
}
