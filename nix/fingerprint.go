package nix

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"time"

	"github.com/hashicorp/nomad/plugins/drivers"
	pstructs "github.com/hashicorp/nomad/plugins/shared/structs"
)

type fingerprintEnv struct {
	goos             string
	getuid           func() int
	lookPath         func(string) (string, error)
	nixVersion       func(context.Context) (string, error)
	sandboxAvailable func() bool
}

func defaultFingerprintEnv() fingerprintEnv {
	return fingerprintEnv{
		goos:             runtime.GOOS,
		getuid:           os.Getuid,
		lookPath:         exec.LookPath,
		nixVersion:       nixVersion,
		sandboxAvailable: sandboxAvailable,
	}
}

func (d *Driver) Fingerprint(ctx context.Context) (<-chan *drivers.Fingerprint, error) {
	ch := make(chan *drivers.Fingerprint)
	go d.handleFingerprintWith(ctx, ch, fingerprintPeriod, defaultFingerprintEnv())
	return ch, nil
}

func (d *Driver) handleFingerprintWith(ctx context.Context, ch chan<- *drivers.Fingerprint, period time.Duration, env fingerprintEnv) {
	defer close(ch)
	if period <= 0 {
		period = fingerprintPeriod
	}

	fpCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopDriverWatch := context.AfterFunc(d.ctx, cancel)
	defer stopDriverWatch()
	if ctx.Err() != nil || d.ctx.Err() != nil {
		return
	}

	ticker := time.NewTimer(0)
	defer ticker.Stop()

	for {
		select {
		case <-fpCtx.Done():
			return
		case <-d.ctx.Done():
			return
		case <-ticker.C:
			ticker.Reset(period)
			if fpCtx.Err() != nil || d.ctx.Err() != nil {
				return
			}
			fp := d.buildFingerprintWithCtx(fpCtx, env)
			if fp == nil || fpCtx.Err() != nil || d.ctx.Err() != nil {
				return
			}
			select {
			case <-fpCtx.Done():
				return
			case <-d.ctx.Done():
				return
			case ch <- fp:
			}
		}
	}
}

func (d *Driver) buildFingerprintWith(env fingerprintEnv) *drivers.Fingerprint {
	return d.buildFingerprintWithCtx(context.Background(), env)
}

func (d *Driver) buildFingerprintWithCtx(ctx context.Context, env fingerprintEnv) *drivers.Fingerprint {
	if ctx.Err() != nil || (d.ctx != nil && d.ctx.Err() != nil) {
		return nil
	}
	fp := d.detectFingerprint(ctx, env)
	if ctx.Err() != nil || (d.ctx != nil && d.ctx.Err() != nil) {
		return nil
	}
	if fp.Health == drivers.HealthStateHealthy {
		d.setFingerprintSuccess()
	} else {
		d.setFingerprintFailure()
	}
	return fp
}

func (d *Driver) detectFingerprint(ctx context.Context, env fingerprintEnv) *drivers.Fingerprint {
	fp := &drivers.Fingerprint{
		Attributes:        map[string]*pstructs.Attribute{},
		Health:            drivers.HealthStateHealthy,
		HealthDescription: drivers.DriverHealthy,
	}

	// Check that nix is on PATH
	nixPath, err := env.lookPath("nix")
	if err != nil {
		fp.Health = drivers.HealthStateUnhealthy
		fp.HealthDescription = "nix binary not found on PATH"
		if d.fingerprintSuccessful() {
			d.logger.Warn(fp.HealthDescription)
		}
		return fp
	}

	// Report nix version
	if ctx.Err() != nil || (d.ctx != nil && d.ctx.Err() != nil) {
		return fp
	}
	ver, err := env.nixVersion(ctx)
	if err != nil {
		if ctx.Err() == nil && (d.ctx == nil || d.ctx.Err() == nil) {
			d.logger.Warn("could not determine nix version", "error", err)
		}
	} else {
		fp.Attributes["driver.nix.nix_version"] = pstructs.NewStringAttribute(ver)
	}

	fp.Attributes["driver.nix"] = pstructs.NewBoolAttribute(true)
	fp.Attributes["driver.nix.version"] = pstructs.NewStringAttribute(PluginVersion)
	fp.Attributes["driver.nix.build_sha"] = pstructs.NewStringAttribute(PluginBuildSHA)
	fp.Attributes["driver.nix.os_type"] = pstructs.NewStringAttribute(env.goos)
	fp.Attributes["driver.nix.nix_path"] = pstructs.NewStringAttribute(nixPath)

	switch env.goos {
	case "linux":
		fingerprintLinux(fp, env.getuid)
	case "darwin":
		fingerprintDarwin(fp, env.sandboxAvailable)
	default:
		fp.Health = drivers.HealthStateUndetected
		fp.HealthDescription = fmt.Sprintf("nix driver unsupported on %s", env.goos)
	}

	return fp
}

func fingerprintLinux(fp *drivers.Fingerprint, getuid func() int) {
	if getuid() != 0 {
		fp.Health = drivers.HealthStateUndetected
		fp.HealthDescription = "nix driver requires root on Linux for isolation"
		return
	}
	fp.Attributes["driver.nix.isolation"] = pstructs.NewStringAttribute("libcontainer")
}

func fingerprintDarwin(fp *drivers.Fingerprint, sandboxAvailable func() bool) {
	if sandboxAvailable() {
		fp.Attributes["driver.nix.isolation"] = pstructs.NewStringAttribute("sandbox")
	} else {
		fp.Attributes["driver.nix.isolation"] = pstructs.NewStringAttribute("none")
	}
}
