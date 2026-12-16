//go:build linux

package nix

import (
	"errors"
	"syscall"

	"github.com/hashicorp/nomad/plugins/drivers"
)

func linuxTmpfsMountOps() tmpfsMountOps {
	return tmpfsMountOps{
		mount:   syscall.Mount,
		unmount: syscall.Unmount,
		isBusy: func(err error) bool {
			return errors.Is(err, syscall.EBUSY)
		},
		isGone: func(err error) bool {
			return errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOENT)
		},
		flagBind:    syscall.MS_BIND,
		flagNoSuid:  syscall.MS_NOSUID,
		flagNoDev:   syscall.MS_NODEV,
		flagNoExec:  syscall.MS_NOEXEC,
		flagRdOnly:  syscall.MS_RDONLY,
		flagPrivate: syscall.MS_PRIVATE,
		detachFlag:  syscall.MNT_DETACH,
	}
}

func mountTmpfsMounts(specs []tmpfsMountSpec) ([]*drivers.MountConfig, func() error, error) {
	return mountTmpfsSpecsWithOps("", specs, linuxTmpfsMountOps())
}
