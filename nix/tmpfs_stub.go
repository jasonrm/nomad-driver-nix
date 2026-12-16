//go:build !linux

package nix

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/hashicorp/nomad/plugins/drivers"
)

func defaultTmpfsStagingBaseDir() string {
	return filepath.Join(os.TempDir(), tmpfsStagingBaseDirName)
}

func mountTmpfsMounts(specs []tmpfsMountSpec) ([]*drivers.MountConfig, func() error, error) {
	return mountTmpfsMountsWithReaper(specs, nil)
}

func mountTmpfsMountsWithReaper(specs []tmpfsMountSpec, _ *tmpfsReaper) ([]*drivers.MountConfig, func() error, error) {
	if len(specs) == 0 {
		return nil, func() error { return nil }, nil
	}
	return nil, nil, fmt.Errorf("tmpfs mounts are only supported on Linux")
}

func (r *tmpfsReaper) startStartupSweep() {}
