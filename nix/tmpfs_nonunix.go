//go:build !(linux || darwin || freebsd || netbsd || openbsd || dragonfly)

package nix

import (
	"fmt"
	"os"
)

func defaultFileInfoUID(os.FileInfo) (uint32, bool) {
	return 0, false
}

func platformOpenDir(string) (*os.File, error) {
	return nil, fmt.Errorf("dir open is not supported on this platform")
}

func platformOpenDirAt(int, string) (*os.File, error) {
	return nil, fmt.Errorf("openat is not supported on this platform")
}

func platformRmdir(string) error {
	return fmt.Errorf("rmdir is not supported on this platform")
}

func platformRmdirAt(int, string) error {
	return fmt.Errorf("unlinkat is not supported on this platform")
}

func platformUnlinkAt(int, string) error {
	return fmt.Errorf("unlinkat is not supported on this platform")
}

func platformOpenOwnerPIDReadOnly(string) (*os.File, error) {
	return nil, fmt.Errorf("owner pid open is not supported on this platform")
}

func platformTryLockFile(*os.File) (bool, error) {
	return false, fmt.Errorf("flock is not supported on this platform")
}

func platformUnlockAndClose(f *os.File) error {
	if f == nil {
		return nil
	}
	return f.Close()
}

func isSymlinkLoopErr(error) bool {
	return false
}

func isNotDirOrSymlinkErr(error) bool {
	return false
}

func isPermanentDirRemovalErr(error) bool {
	return false
}
