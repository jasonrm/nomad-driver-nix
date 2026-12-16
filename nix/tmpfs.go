package nix

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/nomad/helper/pluginutils/hclutils"
	"github.com/hashicorp/nomad/plugins/drivers"
)

const (
	defaultTmpfsMode          uint32 = 0o1777
	tmpfsCleanupRetryAttempts        = 3
	tmpfsCleanupRetryBackoff         = 50 * time.Millisecond
)

var reservedTmpfsTargets = map[string]struct{}{
	"/alloc":   {},
	"/local":   {},
	"/secrets": {},
	"/dev":     {},
	"/proc":    {},
	"/sys":     {},
}

// TmpfsConfig configures a tmpfs mount inside the Linux task container.
type TmpfsConfig struct {
	Target   string `codec:"target"`
	Size     string `codec:"size"`
	Mode     string `codec:"mode"`
	ReadOnly bool   `codec:"readonly"`
	NoExec   bool   `codec:"noexec"`
}

// tmpfsMountSpec is a validated, normalized tmpfs mount ready for mount(2).
type tmpfsMountSpec struct {
	Target   string
	Data     string
	ReadOnly bool
	NoExec   bool
}

// tmpfsMountOps abstracts Linux mount/unmount syscalls and constants so the
// staging lifecycle and rollback logic can be tested cross-platform.
type tmpfsMountOps struct {
	mount       func(source, target, fstype string, flags uintptr, data string) error
	unmount     func(target string, flags int) error
	isBusy      func(err error) bool
	isGone      func(err error) bool
	flagBind    uintptr
	flagNoSuid  uintptr
	flagNoDev   uintptr
	flagNoExec  uintptr
	flagRdOnly  uintptr
	flagPrivate uintptr
	detachFlag  int
	sleep       func(time.Duration)
}

func validateTmpfsConfigs(tmpfs []TmpfsConfig, bind, bindReadOnly hclutils.MapStrStr) error {
	_, err := prepareTmpfsSpecs(tmpfs, bind, bindReadOnly)
	return err
}

// prepareTmpfsSpecs validates, normalizes, and sorts tmpfs mounts so parent
// directories are always mounted before nested child targets.
func prepareTmpfsSpecs(tmpfs []TmpfsConfig, bind, bindReadOnly hclutils.MapStrStr) ([]tmpfsMountSpec, error) {
	if len(tmpfs) == 0 {
		return nil, nil
	}

	bindTargets := make(map[string]struct{}, len(bind)+len(bindReadOnly))
	for _, target := range bind {
		if target != "" {
			bindTargets[path.Clean(target)] = struct{}{}
		}
	}
	for _, target := range bindReadOnly {
		if target != "" {
			bindTargets[path.Clean(target)] = struct{}{}
		}
	}

	seen := make(map[string]struct{}, len(tmpfs))
	specs := make([]tmpfsMountSpec, 0, len(tmpfs))

	for i, cfg := range tmpfs {
		target, err := parseTmpfsTarget(cfg.Target)
		if err != nil {
			return nil, fmt.Errorf("tmpfs[%d]: %w", i, err)
		}
		if _, dup := seen[target]; dup {
			return nil, fmt.Errorf("tmpfs[%d]: duplicate target %q", i, target)
		}
		if _, conflict := bindTargets[target]; conflict {
			return nil, fmt.Errorf("tmpfs[%d]: target %q conflicts with bind mount", i, target)
		}
		seen[target] = struct{}{}

		mode, err := parseTmpfsMode(cfg.Mode)
		if err != nil {
			return nil, fmt.Errorf("tmpfs[%d] (%s): %w", i, target, err)
		}

		sizeOpt, err := parseTmpfsSize(cfg.Size)
		if err != nil {
			return nil, fmt.Errorf("tmpfs[%d] (%s): %w", i, target, err)
		}

		data := fmt.Sprintf("mode=%04o", mode)
		if sizeOpt != "" {
			data += ",size=" + sizeOpt
		}

		specs = append(specs, tmpfsMountSpec{
			Target:   target,
			Data:     data,
			ReadOnly: cfg.ReadOnly,
			NoExec:   cfg.NoExec,
		})
	}

	// Lexicographical order on cleaned absolute POSIX paths guarantees any
	// ancestor path "/a" sorts strictly before any descendant "/a/b".
	sort.Slice(specs, func(i, j int) bool {
		return specs[i].Target < specs[j].Target
	})

	// Reject nested tmpfs targets or bind mounts beneath a readonly tmpfs
	// parent: runc cannot create child mountpoints inside an empty EROFS tmpfs.
	for i := range specs {
		if !specs[i].ReadOnly {
			continue
		}
		prefix := specs[i].Target + "/"
		for j := i + 1; j < len(specs); j++ {
			if strings.HasPrefix(specs[j].Target, prefix) {
				return nil, fmt.Errorf("tmpfs target %q cannot be mounted beneath readonly tmpfs %q", specs[j].Target, specs[i].Target)
			}
		}
		for bindTarget := range bindTargets {
			if strings.HasPrefix(bindTarget, prefix) {
				return nil, fmt.Errorf("bind mount target %q cannot be mounted beneath readonly tmpfs %q", bindTarget, specs[i].Target)
			}
		}
	}

	return specs, nil
}

// validateTmpfsAgainstMounts checks tmpfs specs against all existing container
// mounts (Nix closure, /etc files, volume_mounts, bind mounts) before mounting.
func validateTmpfsAgainstMounts(baseMounts []*drivers.MountConfig, specs []tmpfsMountSpec) error {
	if len(specs) == 0 || len(baseMounts) == 0 {
		return nil
	}

	specByTarget := make(map[string]tmpfsMountSpec, len(specs))
	var roPrefixes []string
	for _, s := range specs {
		specByTarget[s.Target] = s
		if s.ReadOnly {
			roPrefixes = append(roPrefixes, s.Target)
		}
	}

	for _, m := range baseMounts {
		if m == nil || m.TaskPath == "" {
			continue
		}
		target := path.Clean(m.TaskPath)
		if _, dup := specByTarget[target]; dup {
			return fmt.Errorf("tmpfs target %q conflicts with existing container mount", target)
		}
		for _, roParent := range roPrefixes {
			if strings.HasPrefix(target, roParent+"/") {
				return fmt.Errorf("container mount %q cannot be mounted beneath readonly tmpfs %q", target, roParent)
			}
		}
	}

	return nil
}

// mergeExecMounts combines non-nil base container mounts with tmpfs mounts and
// stable-sorts by cleaned TaskPath so ancestor mounts always precede
// descendant mounts (preventing a parent tmpfs from shadowing child mounts).
func mergeExecMounts(baseMounts, tmpfsMounts []*drivers.MountConfig) []*drivers.MountConfig {
	merged := make([]*drivers.MountConfig, 0, len(baseMounts)+len(tmpfsMounts))
	for _, m := range baseMounts {
		if m != nil {
			merged = append(merged, m)
		}
	}
	for _, m := range tmpfsMounts {
		if m != nil {
			merged = append(merged, m)
		}
	}

	sort.SliceStable(merged, func(i, j int) bool {
		return path.Clean(merged[i].TaskPath) < path.Clean(merged[j].TaskPath)
	})

	return merged
}

func parseTmpfsTarget(raw string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("target is required")
	}
	if strings.ContainsRune(raw, '\x00') {
		return "", fmt.Errorf("target %q must not contain NUL bytes", raw)
	}
	if !strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("target %q must be an absolute path", raw)
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return "", fmt.Errorf("target %q must not contain \"..\" path segments", raw)
		}
	}
	cleaned := path.Clean(raw)
	if cleaned == "/" {
		return "", fmt.Errorf("target cannot be \"/\"")
	}
	if _, reserved := reservedTmpfsTargets[cleaned]; reserved ||
		strings.HasPrefix(cleaned, "/proc/") ||
		strings.HasPrefix(cleaned, "/sys/") {
		return "", fmt.Errorf("target %q is a reserved container path", cleaned)
	}
	return cleaned, nil
}

func parseTmpfsMode(raw string) (uint32, error) {
	if raw == "" {
		return defaultTmpfsMode, nil
	}
	if len(raw) > 5 {
		return 0, fmt.Errorf("invalid mode %q: expected octal permission bits (e.g. \"1777\" or \"0755\")", raw)
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '7' {
			return 0, fmt.Errorf("invalid mode %q: expected octal digits 0-7", raw)
		}
	}
	v, err := strconv.ParseUint(raw, 8, 32)
	if err != nil || v > 0o7777 {
		return 0, fmt.Errorf("invalid mode %q: must be between 0000 and 7777", raw)
	}
	return uint32(v), nil
}

// parseTmpfsSize parses a tmpfs size specification into the value passed to
// Linux tmpfs's "size=<value>" mount option (either decimal bytes or "<1..100>%").
func parseTmpfsSize(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}

	digitEnd := 0
	for digitEnd < len(raw) && raw[digitEnd] >= '0' && raw[digitEnd] <= '9' {
		digitEnd++
	}
	if digitEnd == 0 {
		return "", fmt.Errorf("invalid size %q: must start with a positive integer", raw)
	}

	val, err := strconv.ParseUint(raw[:digitEnd], 10, 64)
	if err != nil || val == 0 {
		return "", fmt.Errorf("invalid size %q: must be a positive integer", raw)
	}

	suffix := strings.ToLower(raw[digitEnd:])
	if suffix == "%" {
		if val > 100 {
			return "", fmt.Errorf("invalid size %q: percentage must be between 1%% and 100%%", raw)
		}
		return strconv.FormatUint(val, 10) + "%", nil
	}

	var mult uint64
	switch suffix {
	case "", "b":
		mult = 1
	case "k", "ki", "kb", "kib":
		mult = 1 << 10
	case "m", "mi", "mb", "mib":
		mult = 1 << 20
	case "g", "gi", "gb", "gib":
		mult = 1 << 30
	case "t", "ti", "tb", "tib":
		mult = 1 << 40
	default:
		return "", fmt.Errorf("invalid size %q: unknown unit %q", raw, raw[digitEnd:])
	}

	if val > math.MaxInt64/mult {
		return "", fmt.Errorf("invalid size %q: value overflows maximum size", raw)
	}
	return strconv.FormatUint(val*mult, 10), nil
}

type stagedTmpfsDir struct {
	path    string
	mounted bool
}

func unmountWithDetachFallback(target string, ops tmpfsMountOps) error {
	if err := ops.unmount(target, 0); err != nil && !ops.isGone(err) {
		if ops.isBusy(err) {
			if detachErr := ops.unmount(target, ops.detachFlag); detachErr != nil && !ops.isGone(detachErr) {
				return fmt.Errorf("unmount %s (detach): %w", target, detachErr)
			}
			return nil
		}
		return fmt.Errorf("unmount %s: %w", target, err)
	}
	return nil
}

func cleanupWithRetry(cleanup func() error, attempts int, backoff time.Duration, sleep func(time.Duration)) error {
	if attempts < 1 {
		attempts = 1
	}
	if sleep == nil {
		sleep = time.Sleep
	}
	var err error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 && backoff > 0 {
			sleep(backoff * time.Duration(attempt))
		}
		err = cleanup()
		if err == nil {
			return nil
		}
	}
	return err
}

func mountTmpfsSpecsWithOps(baseDir string, specs []tmpfsMountSpec, ops tmpfsMountOps) ([]*drivers.MountConfig, func() error, error) {
	if len(specs) == 0 {
		return nil, func() error { return nil }, nil
	}

	stagingRoot, err := os.MkdirTemp(baseDir, "nomad-nix-tmpfs-*")
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create tmpfs staging directory: %w", err)
	}

	var (
		mu          sync.Mutex
		staged      []stagedTmpfsDir
		rootMounted bool
		rootRemoved bool
	)

	// cleanup unmounts and removes only still-outstanding staging mounts/dirs.
	// It never calls os.RemoveAll (rmdir fails safely with EBUSY if a mountpoint
	// is unexpectedly still attached) and can be retried after transient errors.
	cleanup := func() error {
		mu.Lock()
		defer mu.Unlock()

		var errs []error
		var remaining []stagedTmpfsDir

		for i := len(staged) - 1; i >= 0; i-- {
			entry := staged[i]
			if entry.mounted {
				if err := unmountWithDetachFallback(entry.path, ops); err != nil {
					errs = append(errs, err)
					remaining = append(remaining, entry)
					continue
				}
				entry.mounted = false
			}
			if err := os.Remove(entry.path); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("remove staging dir %s: %w", entry.path, err))
				remaining = append(remaining, entry)
			}
		}

		// Preserve original order among any remaining entries for future retries.
		for i, j := 0, len(remaining)-1; i < j; i, j = i+1, j-1 {
			remaining[i], remaining[j] = remaining[j], remaining[i]
		}
		staged = remaining

		if len(staged) == 0 {
			if rootMounted {
				if err := unmountWithDetachFallback(stagingRoot, ops); err != nil {
					errs = append(errs, err)
				} else {
					rootMounted = false
				}
			}
			if !rootMounted && !rootRemoved {
				if err := os.Remove(stagingRoot); err != nil && !errors.Is(err, os.ErrNotExist) {
					errs = append(errs, fmt.Errorf("remove staging root %s: %w", stagingRoot, err))
				} else {
					rootRemoved = true
				}
			}
		}

		return errors.Join(errs...)
	}

	fail := func(msg string, err error) ([]*drivers.MountConfig, func() error, error) {
		if cleanErr := cleanupWithRetry(cleanup, tmpfsCleanupRetryAttempts, tmpfsCleanupRetryBackoff, ops.sleep); cleanErr != nil {
			return nil, nil, fmt.Errorf("%s: %w (cleanup failed: %v)", msg, err, cleanErr)
		}
		return nil, nil, fmt.Errorf("%s: %w", msg, err)
	}

	// Establish a private mount boundary at stagingRoot BEFORE mounting any
	// tmpfs children beneath it so child tmpfs mounts cannot propagate to peer
	// mount namespaces when the host's parent filesystem is MS_SHARED.
	if err := ops.mount(stagingRoot, stagingRoot, "", ops.flagBind, ""); err != nil {
		return fail("failed to bind-mount tmpfs staging root", err)
	}
	rootMounted = true

	if err := ops.mount("", stagingRoot, "", ops.flagPrivate, ""); err != nil {
		return fail("failed to set private propagation on tmpfs staging root", err)
	}

	mounts := make([]*drivers.MountConfig, 0, len(specs))
	for i, spec := range specs {
		mountDir := filepath.Join(stagingRoot, strconv.Itoa(i))
		if err := os.Mkdir(mountDir, 0o700); err != nil {
			return fail(fmt.Sprintf("failed to create staging dir for tmpfs %q", spec.Target), err)
		}
		staged = append(staged, stagedTmpfsDir{path: mountDir, mounted: false})

		flags := ops.flagNoSuid | ops.flagNoDev
		if spec.NoExec {
			flags |= ops.flagNoExec
		}
		if spec.ReadOnly {
			flags |= ops.flagRdOnly
		}

		if err := ops.mount("tmpfs", mountDir, "tmpfs", flags, spec.Data); err != nil {
			return fail(fmt.Sprintf("failed to mount tmpfs for %q", spec.Target), err)
		}
		staged[len(staged)-1].mounted = true

		// Flags (including MS_NOSUID, MS_NODEV, and optional MS_NOEXEC /
		// MS_RDONLY) are already applied to the tmpfs mount above. Leaving
		// Readonly=false prevents runc from issuing MS_BIND|MS_REMOUNT,
		// which would otherwise clear nosuid/nodev/noexec on the bind mount.
		mounts = append(mounts, &drivers.MountConfig{
			TaskPath:        spec.Target,
			HostPath:        mountDir,
			Readonly:        false,
			PropagationMode: "private",
		})
	}

	return mounts, cleanup, nil
}
