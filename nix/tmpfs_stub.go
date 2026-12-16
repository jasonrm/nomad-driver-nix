//go:build !linux

package nix

import (
	"fmt"

	"github.com/hashicorp/nomad/plugins/drivers"
)

func mountTmpfsMounts(specs []tmpfsMountSpec) ([]*drivers.MountConfig, func() error, error) {
	if len(specs) == 0 {
		return nil, func() error { return nil }, nil
	}
	return nil, nil, fmt.Errorf("tmpfs mounts are only supported on Linux")
}
