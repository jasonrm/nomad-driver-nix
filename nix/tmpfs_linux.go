//go:build linux

package nix

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"github.com/hashicorp/nomad/plugins/drivers"
	"golang.org/x/sys/unix"
)

const (
	linuxRunDir    = "/run"
	linuxAccessWOK = 0x2
	linuxAccessXOK = 0x1
)

func defaultTmpfsStagingBaseDir() string {
	return linuxDefaultTmpfsStagingBaseDir(linuxRunDir, os.TempDir(), func(p string) bool {
		return syscall.Access(p, linuxAccessWOK|linuxAccessXOK) == nil
	})
}

func linuxKnownTmpfsStagingBaseDirs() []string {
	return []string{
		filepath.Join(linuxRunDir, tmpfsStagingBaseDirName),
		filepath.Join(os.TempDir(), tmpfsStagingBaseDirName),
	}
}

func linuxTmpfsMountOps() tmpfsMountOps {
	return tmpfsMountOps{
		mount: syscall.Mount,
		unmount: func(target string, flags int) error {
			return syscall.Unmount(target, flags|unix.UMOUNT_NOFOLLOW)
		},
		rmdir:   platformRmdir,
		isBusy: func(err error) bool {
			return errors.Is(err, syscall.EBUSY)
		},
		isGone: func(err error) bool {
			return errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOENT)
		},
		flagBind:             syscall.MS_BIND,
		flagNoSuid:           syscall.MS_NOSUID,
		flagNoDev:            syscall.MS_NODEV,
		flagNoExec:           syscall.MS_NOEXEC,
		flagRdOnly:           syscall.MS_RDONLY,
		flagPrivate:          syscall.MS_PRIVATE,
		detachFlag:           syscall.MNT_DETACH,
		getpid:               os.Getpid,
		geteuid:              os.Geteuid,
		fileUID:              defaultFileInfoUID,
		openOwnerPIDReadOnly: platformOpenOwnerPIDReadOnly,
		tryLockFile:          platformTryLockFile,
		unlockAndClose:       platformUnlockAndClose,
		readMountInfo: func() (string, error) {
			data, err := os.ReadFile("/proc/self/mountinfo")
			if err != nil {
				return "", err
			}
			return string(data), nil
		},
	}
}

func mountTmpfsMounts(specs []tmpfsMountSpec) ([]*drivers.MountConfig, func() error, error) {
	return mountTmpfsMountsWithReaper(specs, nil)
}

func mountTmpfsMountsWithReaper(specs []tmpfsMountSpec, reaper *tmpfsReaper) ([]*drivers.MountConfig, func() error, error) {
	baseDir := defaultTmpfsStagingBaseDir()
	if reaper != nil && reaper.baseDir != "" {
		baseDir = reaper.baseDir
	}
	return mountTmpfsSpecsWithReaper(baseDir, specs, linuxTmpfsMountOps(), reaper)
}

func (r *tmpfsReaper) startStartupSweep() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.ctx.Err() != nil {
		r.mu.Unlock()
		return
	}
	r.wg.Add(1)
	r.mu.Unlock()

	baseDirs := make([]string, 0, 3)
	if r.baseDir != "" {
		baseDirs = append(baseDirs, r.baseDir)
	}
	baseDirs = append(baseDirs, linuxKnownTmpfsStagingBaseDirs()...)

	go func() {
		defer r.wg.Done()
		if err := reconcileOrphanedTmpfsBases(r.ctx, baseDirs, r, linuxTmpfsMountOps(), r.logger); err != nil && r.ctx.Err() == nil && r.logger != nil {
			r.logger.Warn("orphaned tmpfs staging reconciliation completed with errors", "base_dirs", baseDirs, "error", err)
		}
	}()
}
