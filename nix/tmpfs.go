package nix

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	hclog "github.com/hashicorp/go-hclog"
	"github.com/hashicorp/nomad/helper/pluginutils/hclutils"
	"github.com/hashicorp/nomad/plugins/drivers"
)

const (
	defaultTmpfsMode          uint32 = 0o1777
	tmpfsCleanupRetryAttempts        = 3
	tmpfsCleanupRetryBackoff         = 50 * time.Millisecond

	tmpfsStagingBaseDirName = "nomad-driver-nix-tmpfs"
	tmpfsStagingDirPrefix   = "nomad-nix-tmpfs-"
	tmpfsOwnerPIDFile       = ".owner-pid"

	tmpfsReaperMinBackoff = 1 * time.Second
	tmpfsReaperMaxBackoff = 30 * time.Second
	tmpfsReaperMaxPending = 256
)

var errOrphanPermanentRefusal = errors.New("orphan tmpfs cleanup permanently refused")

func linuxDefaultTmpfsStagingBaseDir(runDir, tempDir string, canAccess func(string) bool) string {
	if runDir != "" && canAccess != nil {
		runBase := filepath.Join(runDir, tmpfsStagingBaseDirName)
		if _, err := os.Lstat(runBase); err == nil {
			if canAccess(runBase) || canAccess(runDir) {
				return runBase
			}
		} else if errors.Is(err, os.ErrNotExist) {
			if fi, err := os.Stat(runDir); err == nil && fi.IsDir() && canAccess(runDir) {
				return runBase
			}
		}
	}
	return filepath.Join(tempDir, tmpfsStagingBaseDirName)
}

// validateStagingBaseDir stats baseDir via Lstat and validates its type, exact
// 0700 mode, and owner UID.
func validateStagingBaseDir(baseDir string, ops tmpfsMountOps) error {
	lstatFn := ops.lstat
	if lstatFn == nil {
		lstatFn = os.Lstat
	}
	fi, err := lstatFn(baseDir)
	if err != nil {
		return fmt.Errorf("stat tmpfs staging base dir %s: %w", baseDir, err)
	}
	return validateStagingBaseInfo(baseDir, fi, ops)
}

// validateStagingBaseInfo verifies that fi describes a non-symlink directory
// with exact mode 0700 (no setuid/setgid/sticky bits) owned by the current
// effective UID. Fails closed if owner UID metadata cannot be verified.
func validateStagingBaseInfo(baseDir string, fi os.FileInfo, ops tmpfsMountOps) error {
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("tmpfs staging base dir %s must not be a symlink", baseDir)
	}
	if !fi.IsDir() {
		return fmt.Errorf("tmpfs staging base dir %s is not a directory", baseDir)
	}
	fileUIDFn := ops.fileUID
	if fileUIDFn == nil {
		fileUIDFn = defaultFileInfoUID
	}
	uid, uidOK := fileUIDFn(fi)
	uidDesc := "unknown"
	if uidOK {
		uidDesc = strconv.FormatUint(uint64(uid), 10)
	}
	const modeMask = os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky
	if mode := fi.Mode() & modeMask; mode != 0o700 {
		return fmt.Errorf("tmpfs staging base dir %s (uid=%s) has unsafe mode %s (expected 0700)", baseDir, uidDesc, mode)
	}
	geteuidFn := ops.geteuid
	if geteuidFn == nil {
		geteuidFn = os.Geteuid
	}
	euid := geteuidFn()
	if euid < 0 {
		return fmt.Errorf("tmpfs staging base dir %s: unavailable effective uid (%d)", baseDir, euid)
	}
	if !uidOK {
		return fmt.Errorf("tmpfs staging base dir %s: unable to verify directory owner uid", baseDir)
	}
	if uid != uint32(euid) {
		return fmt.Errorf("tmpfs staging base dir %s is owned by uid %d, want euid %d", baseDir, uid, euid)
	}
	return nil
}

// removeEmptyDir removes dir atomically via rmdir(2) so a swapped regular file
// or symlink can never be unlinked.
func removeEmptyDir(dir string, ops tmpfsMountOps) error {
	rmdirFn := ops.rmdir
	if rmdirFn == nil {
		rmdirFn = platformRmdir
	}
	if err := rmdirFn(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("rmdir %s: %w", dir, err)
	}
	return nil
}

// createLockedTmpfsOwnerPID creates a temp marker file, acquires an exclusive
// non-blocking flock BEFORE writing the PID, and atomically renames it to
// .owner-pid while keeping the locked file descriptor open for the lifetime of
// the staging root.
func createLockedTmpfsOwnerPID(stagingRoot string, pid int, ops tmpfsMountOps) (*os.File, os.FileInfo, error) {
	tryLock := ops.tryLockFile
	if tryLock == nil {
		tryLock = platformTryLockFile
	}
	unlockClose := ops.unlockAndClose
	if unlockClose == nil {
		unlockClose = platformUnlockAndClose
	}

	tmpFile, err := os.CreateTemp(stagingRoot, ".owner-pid.tmp-*")
	if err != nil {
		return nil, nil, err
	}
	tmpPath := tmpFile.Name()

	locked, err := tryLock(tmpFile)
	if err != nil || !locked {
		_ = unlockClose(tmpFile)
		_ = os.Remove(tmpPath)
		if err != nil {
			return nil, nil, fmt.Errorf("lock owner pid marker %s: %w", tmpPath, err)
		}
		return nil, nil, fmt.Errorf("failed to acquire exclusive lock on %s", tmpPath)
	}

	if _, err := tmpFile.WriteString(strconv.Itoa(pid) + "\n"); err != nil {
		_ = unlockClose(tmpFile)
		_ = os.Remove(tmpPath)
		return nil, nil, err
	}

	lockedFI, err := tmpFile.Stat()
	if err != nil {
		_ = unlockClose(tmpFile)
		_ = os.Remove(tmpPath)
		return nil, nil, err
	}

	ownerPIDPath := filepath.Join(stagingRoot, tmpfsOwnerPIDFile)
	if err := os.Rename(tmpPath, ownerPIDPath); err != nil {
		_ = unlockClose(tmpFile)
		_ = os.Remove(tmpPath)
		return nil, nil, err
	}

	return tmpFile, lockedFI, nil
}

// unlinkVerifiedOwnerPID unlinks ownerPIDPath only if os.Lstat confirms it is
// still a regular file matching the locked inode (expectedFI).
func unlinkVerifiedOwnerPID(ownerPIDPath string, expectedFI os.FileInfo) error {
	curFI, err := os.Lstat(ownerPIDPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if !curFI.Mode().IsRegular() || (expectedFI != nil && !os.SameFile(expectedFI, curFI)) {
		return fmt.Errorf("%w: refusing to unlink replaced owner pid marker %s", errOrphanPermanentRefusal, ownerPIDPath)
	}
	if err := os.Remove(ownerPIDPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// cleanupOrEnqueueTmpfs runs immediate bounded retries on cleanup and, if those
// exhaust, hands the cleanup closure to reaper under the staging root label
// matching reaper.active (reusing the mount's pre-reserved capacity slot).
func cleanupOrEnqueueTmpfs(reaper *tmpfsReaper, mounts []*drivers.MountConfig, cleanup func() error, logger hclog.Logger) {
	cleanupOrEnqueueTmpfsWithSleep(reaper, mounts, cleanup, logger, nil)
}

func cleanupOrEnqueueTmpfsWithSleep(reaper *tmpfsReaper, mounts []*drivers.MountConfig, cleanup func() error, logger hclog.Logger, sleep func(time.Duration)) {
	if cleanup == nil {
		return
	}
	if err := cleanupWithRetry(cleanup, tmpfsCleanupRetryAttempts, tmpfsCleanupRetryBackoff, sleep); err != nil {
		stagingRoot := ""
		if len(mounts) > 0 && mounts[0] != nil {
			stagingRoot = filepath.Dir(mounts[0].HostPath)
		}
		if errors.Is(err, errOrphanPermanentRefusal) {
			if logger != nil {
				logger.Warn("tmpfs staging cleanup permanently refused after mounts unmounted", "staging_root", stagingRoot, "error", err)
			}
			return
		}
		if reaper != nil && reaper.enqueue(stagingRoot, cleanup) {
			if logger != nil {
				logger.Warn("failed to clean up tmpfs staging mounts; queued for background retry", "staging_root", stagingRoot, "error", err)
			}
		} else if logger != nil {
			logger.Warn("failed to clean up tmpfs staging mounts", "staging_root", stagingRoot, "error", err)
		}
	}
}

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
// staging lifecycle, rollback, and orphan reconciliation can be tested cross-platform.
type tmpfsMountOps struct {
	mount                func(source, target, fstype string, flags uintptr, data string) error
	unmount              func(target string, flags int) error
	rmdir                func(target string) error
	rmdirAt              func(parentFD int, name string) error
	lstat                func(path string) (os.FileInfo, error)
	evalSymlinks         func(path string) (string, error)
	isBusy               func(err error) bool
	isGone               func(err error) bool
	flagBind             uintptr
	flagNoSuid           uintptr
	flagNoDev            uintptr
	flagNoExec           uintptr
	flagRdOnly           uintptr
	flagPrivate          uintptr
	detachFlag           int
	sleep                func(time.Duration)
	getpid               func() int
	geteuid              func() int
	fileUID              func(os.FileInfo) (uint32, bool)
	openOwnerPIDReadOnly func(path string) (*os.File, error)
	tryLockFile          func(f *os.File) (bool, error)
	unlockAndClose       func(f *os.File) error
	readMountInfo        func() (string, error)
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
		if err == nil || errors.Is(err, errOrphanPermanentRefusal) {
			return err
		}
	}
	return err
}

func mountTmpfsSpecsWithOps(baseDir string, specs []tmpfsMountSpec, ops tmpfsMountOps) ([]*drivers.MountConfig, func() error, error) {
	return mountTmpfsSpecsWithReaper(baseDir, specs, ops, nil)
}

func mountTmpfsSpecsWithReaper(baseDir string, specs []tmpfsMountSpec, ops tmpfsMountOps, reaper *tmpfsReaper) ([]*drivers.MountConfig, func() error, error) {
	if len(specs) == 0 {
		return nil, func() error { return nil }, nil
	}

	if baseDir == "" {
		baseDir = defaultTmpfsStagingBaseDir()
	}
	if _, err := os.Lstat(baseDir); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(baseDir, 0o700); err != nil {
			return nil, nil, fmt.Errorf("failed to create tmpfs staging base directory: %w", err)
		}
	}
	if err := validateStagingBaseDir(baseDir, ops); err != nil {
		return nil, nil, err
	}

	var (
		stagingRoot string
		err         error
	)
	if reaper != nil {
		stagingRoot, err = reaper.createStagingDir(baseDir)
	} else {
		stagingRoot, err = os.MkdirTemp(baseDir, tmpfsStagingDirPrefix)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create tmpfs staging directory: %w", err)
	}

	pidFn := ops.getpid
	if pidFn == nil {
		pidFn = os.Getpid
	}
	unlockClose := ops.unlockAndClose
	if unlockClose == nil {
		unlockClose = platformUnlockAndClose
	}
	ownerPIDPath := filepath.Join(stagingRoot, tmpfsOwnerPIDFile)
	lockedOwnerFile, lockedOwnerFI, err := createLockedTmpfsOwnerPID(stagingRoot, pidFn(), ops)
	if err != nil {
		_ = removeEmptyDir(stagingRoot, ops)
		if reaper != nil {
			reaper.untrackActive(stagingRoot)
		}
		return nil, nil, fmt.Errorf("failed to write tmpfs owner pid file: %w", err)
	}

	var (
		mu           sync.Mutex
		staged       []stagedTmpfsDir
		rootMounted  bool
		ownerFile    = lockedOwnerFile
		ownerFI      = lockedOwnerFI
		ownerRemoved bool
		rootRemoved  bool
	)

	// cleanup unmounts and removes only still-outstanding staging mounts/dirs.
	// It never calls os.RemoveAll (rmdir(2) fails safely with EBUSY/ENOTEMPTY/ENOTDIR)
	// and can be retried after transient errors. The locked .owner-pid marker stays
	// open and locked until all tracked mounts are unmounted. The returned error is
	// tagged with errOrphanPermanentRefusal ONLY once every tracked mount is
	// unmounted and only permanent post-unmount filesystem refusals remain.
	cleanup := func() error {
		mu.Lock()

		var errs []error
		var remaining []stagedTmpfsDir
		anyChildMounted := false
		hasRetryableErr := false
		hasPermanentErr := false

		for i := len(staged) - 1; i >= 0; i-- {
			entry := staged[i]
			if entry.mounted {
				if err := unmountWithDetachFallback(entry.path, ops); err != nil {
					errs = append(errs, err)
					remaining = append(remaining, entry)
					anyChildMounted = true
					hasRetryableErr = true
					continue
				}
				entry.mounted = false
			}
			if err := removeEmptyDir(entry.path, ops); err != nil {
				errs = append(errs, fmt.Errorf("remove staging dir %s: %w", entry.path, err))
				if isPermanentDirRemovalErr(err) {
					hasPermanentErr = true
				} else {
					hasRetryableErr = true
				}
				remaining = append(remaining, entry)
			}
		}

		// Preserve original order among any remaining entries for future retries.
		for i, j := 0, len(remaining)-1; i < j; i, j = i+1, j-1 {
			remaining[i], remaining[j] = remaining[j], remaining[i]
		}
		staged = remaining

		releaseActive := false
		if !anyChildMounted {
			if rootMounted {
				if err := unmountWithDetachFallback(stagingRoot, ops); err != nil {
					errs = append(errs, err)
					hasRetryableErr = true
				} else {
					rootMounted = false
				}
			}
			if !rootMounted && len(staged) == 0 {
				if !ownerRemoved {
					if err := unlinkVerifiedOwnerPID(ownerPIDPath, ownerFI); err != nil {
						errs = append(errs, fmt.Errorf("remove tmpfs owner pid file %s: %w", ownerPIDPath, err))
						if errors.Is(err, errOrphanPermanentRefusal) {
							hasPermanentErr = true
						} else {
							hasRetryableErr = true
						}
					} else {
						ownerRemoved = true
						if ownerFile != nil {
							_ = unlockClose(ownerFile)
							ownerFile = nil
						}
					}
				}
				if ownerRemoved && !rootRemoved {
					if err := removeEmptyDir(stagingRoot, ops); err != nil {
						errs = append(errs, fmt.Errorf("remove staging root %s: %w", stagingRoot, err))
						if isPermanentDirRemovalErr(err) {
							hasPermanentErr = true
						} else {
							hasRetryableErr = true
						}
					} else {
						rootRemoved = true
						releaseActive = true
					}
				}
			}
		}

		permanentTerminal := !anyChildMounted && !rootMounted && !hasRetryableErr && hasPermanentErr
		if permanentTerminal {
			if ownerFile != nil {
				_ = unlockClose(ownerFile)
				ownerFile = nil
			}
			releaseActive = true
		}

		mu.Unlock()

		if releaseActive && reaper != nil {
			reaper.untrackActive(stagingRoot)
		}

		finalErr := errors.Join(errs...)
		if permanentTerminal && finalErr != nil && !errors.Is(finalErr, errOrphanPermanentRefusal) {
			finalErr = fmt.Errorf("%w: %w", errOrphanPermanentRefusal, finalErr)
		}
		return finalErr
	}

	fail := func(msg string, err error) ([]*drivers.MountConfig, func() error, error) {
		if cleanErr := cleanupWithRetry(cleanup, tmpfsCleanupRetryAttempts, tmpfsCleanupRetryBackoff, ops.sleep); cleanErr != nil {
			if reaper != nil && !errors.Is(cleanErr, errOrphanPermanentRefusal) {
				reaper.enqueue(stagingRoot, cleanup)
			}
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

type tmpfsReapItem struct {
	label     string
	cleanup   func() error
	backoff   time.Duration
	nextRetry time.Time
	attempts  int
}

type tmpfsOrphanRescan struct {
	baseDirs      []string
	ops           tmpfsMountOps
	pendingRmdirs map[string]os.FileInfo
	refusedRoots  map[string]struct{}
	backoff       time.Duration
	nextRetry     time.Time
	attempts      int
	scheduled     bool
	hasError      bool
}

// tmpfsReaper tracks active in-flight staging roots (preventing startup sweeps
// from touching live StartTask mounts), bounds total live active+pending
// cleanups via admission control, and retries failed live cleanups plus a
// dedicated orphan-rescan slot on a single background goroutine with capped
// exponential backoff until each retryable failure resolves or ctx cancels.
type tmpfsReaper struct {
	ctx        context.Context
	logger     hclog.Logger
	baseDir    string
	minBackoff time.Duration
	maxBackoff time.Duration
	maxPending int
	now        func() time.Time
	newTimer   func(time.Duration) (<-chan time.Time, func() bool)

	mu               sync.Mutex
	active           map[string]struct{}
	inQueue          map[string]struct{}
	unlabeledPending int
	pending          []*tmpfsReapItem
	orphanRescan     *tmpfsOrphanRescan
	running          bool
	wakeCh           chan struct{}
	wg               sync.WaitGroup
}

func newTmpfsReaper(ctx context.Context, logger hclog.Logger, baseDir string) *tmpfsReaper {
	return newTmpfsReaperWithConfig(ctx, logger, baseDir, tmpfsReaperMinBackoff, tmpfsReaperMaxBackoff, tmpfsReaperMaxPending)
}

func newTmpfsReaperWithBackoff(ctx context.Context, logger hclog.Logger, baseDir string, minBackoff, maxBackoff time.Duration) *tmpfsReaper {
	return newTmpfsReaperWithConfig(ctx, logger, baseDir, minBackoff, maxBackoff, tmpfsReaperMaxPending)
}

func newTmpfsReaperWithConfig(ctx context.Context, logger hclog.Logger, baseDir string, minBackoff, maxBackoff time.Duration, maxPending int) *tmpfsReaper {
	if ctx == nil {
		ctx = context.Background()
	}
	if minBackoff <= 0 {
		minBackoff = tmpfsReaperMinBackoff
	}
	if maxBackoff < minBackoff {
		maxBackoff = minBackoff
	}
	if maxPending <= 0 {
		maxPending = tmpfsReaperMaxPending
	}
	return &tmpfsReaper{
		ctx:        ctx,
		logger:     logger,
		baseDir:    baseDir,
		minBackoff: minBackoff,
		maxBackoff: maxBackoff,
		maxPending: maxPending,
		now:        time.Now,
		newTimer: func(d time.Duration) (<-chan time.Time, func() bool) {
			t := time.NewTimer(d)
			return t.C, t.Stop
		},
		active:  make(map[string]struct{}),
		inQueue: make(map[string]struct{}),
		wakeCh:  make(chan struct{}, 1),
	}
}

func (r *tmpfsReaper) reservedSlotsLocked() int {
	count := len(r.active) + r.unlabeledPending
	for label := range r.inQueue {
		if _, inActive := r.active[label]; !inActive {
			count++
		}
	}
	return count
}

func (r *tmpfsReaper) createStagingDir(baseDir string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.ctx.Err(); err != nil {
		return "", err
	}
	if used := r.reservedSlotsLocked(); used >= r.maxPending {
		return "", fmt.Errorf("tmpfs cleanup reaper at capacity (%d/%d active or pending staging cleanups)", used, r.maxPending)
	}
	dir, err := os.MkdirTemp(baseDir, tmpfsStagingDirPrefix)
	if err != nil {
		return "", err
	}
	r.active[dir] = struct{}{}
	return dir, nil
}

func (r *tmpfsReaper) trackActive(stagingRoot string) {
	if r == nil || stagingRoot == "" {
		return
	}
	r.mu.Lock()
	r.active[stagingRoot] = struct{}{}
	r.mu.Unlock()
}

func (r *tmpfsReaper) untrackActive(stagingRoot string) {
	if r == nil || stagingRoot == "" {
		return
	}
	r.mu.Lock()
	delete(r.active, stagingRoot)
	r.mu.Unlock()
}

func (r *tmpfsReaper) isActive(stagingRoot string) bool {
	if r == nil || stagingRoot == "" {
		return false
	}
	r.mu.Lock()
	_, ok := r.active[stagingRoot]
	r.mu.Unlock()
	return ok
}

func (r *tmpfsReaper) isRunning() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	running := r.running
	r.mu.Unlock()
	return running
}

func (r *tmpfsReaper) pendingCount() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	n := len(r.pending)
	r.mu.Unlock()
	return n
}

func (r *tmpfsReaper) orphanRescanScheduled() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	scheduled := r.orphanRescan != nil && r.orphanRescan.scheduled
	r.mu.Unlock()
	return scheduled
}

func dedupeCleanPaths(paths []string) []string {
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if p == "" {
			continue
		}
		clean := filepath.Clean(p)
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	return out
}

// scheduleOrphanRescan schedules the single dedicated bounded orphan-rescan
// slot on r without consuming live-task maxPending admission slots.
func (r *tmpfsReaper) scheduleOrphanRescan(
	baseDirs []string,
	ops tmpfsMountOps,
	pendingRmdirs map[string]os.FileInfo,
	refusedRoots map[string]struct{},
	hasError bool,
) bool {
	if r == nil {
		return false
	}
	cleaned := dedupeCleanPaths(baseDirs)
	if len(cleaned) == 0 {
		return false
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ctx.Err() != nil {
		return false
	}
	if r.orphanRescan == nil {
		r.orphanRescan = &tmpfsOrphanRescan{
			baseDirs:      cleaned,
			ops:           ops,
			pendingRmdirs: make(map[string]os.FileInfo, len(pendingRmdirs)),
			refusedRoots:  make(map[string]struct{}, len(refusedRoots)),
			backoff:       r.minBackoff,
			nextRetry:     r.now().Add(r.minBackoff),
			scheduled:     true,
			hasError:      hasError || len(pendingRmdirs) > 0,
		}
	} else {
		r.orphanRescan.baseDirs = dedupeCleanPaths(append(r.orphanRescan.baseDirs, cleaned...))
		r.orphanRescan.ops = ops
		if r.orphanRescan.pendingRmdirs == nil {
			r.orphanRescan.pendingRmdirs = make(map[string]os.FileInfo, len(pendingRmdirs))
		}
		if r.orphanRescan.refusedRoots == nil {
			r.orphanRescan.refusedRoots = make(map[string]struct{}, len(refusedRoots))
		}
		if hasError || len(pendingRmdirs) > 0 {
			r.orphanRescan.hasError = true
		}
		if !r.orphanRescan.scheduled {
			r.orphanRescan.scheduled = true
			r.orphanRescan.nextRetry = r.now().Add(r.orphanRescan.backoff)
		}
	}
	for k, v := range pendingRmdirs {
		r.orphanRescan.pendingRmdirs[k] = v
	}
	for k := range refusedRoots {
		r.orphanRescan.refusedRoots[k] = struct{}{}
	}
	if !r.orphanRescan.scheduled {
		return false
	}
	if !r.running {
		r.running = true
		r.wg.Add(1)
		go r.run()
	} else {
		select {
		case r.wakeCh <- struct{}{}:
		default:
		}
	}
	return true
}

func (r *tmpfsReaper) enqueue(label string, cleanup func() error) bool {
	if r == nil || cleanup == nil {
		return false
	}

	r.mu.Lock()
	if r.ctx.Err() != nil {
		r.mu.Unlock()
		return false
	}
	if label != "" {
		if _, exists := r.inQueue[label]; exists {
			r.mu.Unlock()
			return true
		}
		// Admitted mounts already hold a reserved slot in r.active so they
		// can always be enqueued if cleanup fails.
		if _, inActive := r.active[label]; !inActive {
			if r.reservedSlotsLocked() >= r.maxPending {
				r.mu.Unlock()
				return false
			}
		}
		r.inQueue[label] = struct{}{}
	} else {
		if r.reservedSlotsLocked() >= r.maxPending {
			r.mu.Unlock()
			return false
		}
		r.unlabeledPending++
	}
	r.pending = append(r.pending, &tmpfsReapItem{
		label:     label,
		cleanup:   cleanup,
		backoff:   r.minBackoff,
		nextRetry: r.now().Add(r.minBackoff),
	})
	if !r.running {
		r.running = true
		r.wg.Add(1)
		go r.run()
	} else {
		select {
		case r.wakeCh <- struct{}{}:
		default:
		}
	}
	r.mu.Unlock()
	return true
}

func (r *tmpfsReaper) wait() {
	if r == nil {
		return
	}
	// Lock barrier ensures any in-flight enqueue/startStartupSweep that saw
	// ctx.Err()==nil before cancellation has already called wg.Add(1).
	r.mu.Lock()
	r.mu.Unlock()
	r.wg.Wait()
}

func (r *tmpfsReaper) logShutdownPending() {
	if r.logger == nil {
		return
	}
	r.mu.Lock()
	n := len(r.pending)
	orphanPending := r.orphanRescan != nil && r.orphanRescan.scheduled && r.orphanRescan.hasError
	r.mu.Unlock()
	if n > 0 || orphanPending {
		r.logger.Warn("stopping tmpfs background reaper with pending cleanups",
			"pending_count", n,
			"orphan_rescan_pending", orphanPending,
		)
	}
}

func (r *tmpfsReaper) run() {
	defer r.wg.Done()
	for {
		r.mu.Lock()
		hasPending := len(r.pending) > 0
		hasOrphan := r.orphanRescan != nil && r.orphanRescan.scheduled
		if !hasPending && !hasOrphan {
			r.running = false
			r.mu.Unlock()
			return
		}
		now := r.now()
		var earliest time.Time
		if hasPending {
			earliest = r.pending[0].nextRetry
			for _, item := range r.pending[1:] {
				if item.nextRetry.Before(earliest) {
					earliest = item.nextRetry
				}
			}
		}
		if hasOrphan && (!hasPending || r.orphanRescan.nextRetry.Before(earliest)) {
			earliest = r.orphanRescan.nextRetry
		}
		r.mu.Unlock()

		if wait := earliest.Sub(now); wait > 0 {
			timerCh, stopTimer := r.newTimer(wait)
			select {
			case <-r.ctx.Done():
				stopTimer()
				r.logShutdownPending()
				r.mu.Lock()
				r.running = false
				r.mu.Unlock()
				return
			case <-r.wakeCh:
				stopTimer()
				continue
			case <-timerCh:
			}
		}

		if r.ctx.Err() != nil {
			r.logShutdownPending()
			r.mu.Lock()
			r.running = false
			r.mu.Unlock()
			return
		}

		now = r.now()
		var (
			due               []*tmpfsReapItem
			runOrphan         bool
			orphanBaseDirs    []string
			orphanOps         tmpfsMountOps
			orphanPendingSnap map[string]struct{}
			orphanPendingRms  map[string]os.FileInfo
			orphanRefused     map[string]struct{}
		)
		r.mu.Lock()
		kept := r.pending[:0]
		for _, item := range r.pending {
			if !item.nextRetry.After(now) {
				due = append(due, item)
			} else {
				kept = append(kept, item)
			}
		}
		r.pending = kept
		if r.orphanRescan != nil && r.orphanRescan.scheduled && !r.orphanRescan.nextRetry.After(now) {
			runOrphan = true
			r.orphanRescan.scheduled = false
			orphanBaseDirs = append([]string(nil), r.orphanRescan.baseDirs...)
			orphanOps = r.orphanRescan.ops
			orphanPendingSnap = make(map[string]struct{}, len(r.orphanRescan.pendingRmdirs))
			orphanPendingRms = make(map[string]os.FileInfo, len(r.orphanRescan.pendingRmdirs))
			for k, v := range r.orphanRescan.pendingRmdirs {
				orphanPendingSnap[k] = struct{}{}
				orphanPendingRms[k] = v
			}
			orphanRefused = make(map[string]struct{}, len(r.orphanRescan.refusedRoots))
			for k := range r.orphanRescan.refusedRoots {
				orphanRefused[k] = struct{}{}
			}
		}
		r.mu.Unlock()

		var requeue []*tmpfsReapItem
		for _, item := range due {
			if r.ctx.Err() != nil {
				requeue = append(requeue, item)
				continue
			}
			item.attempts++
			if err := item.cleanup(); err != nil {
				if errors.Is(err, errOrphanPermanentRefusal) {
					r.mu.Lock()
					if item.label != "" {
						delete(r.inQueue, item.label)
						delete(r.active, item.label)
					} else if r.unlabeledPending > 0 {
						r.unlabeledPending--
					}
					r.mu.Unlock()
					if r.logger != nil {
						r.logger.Warn("background tmpfs staging cleanup permanently refused after mounts unmounted; releasing slot",
							"staging_root", item.label,
							"attempts", item.attempts,
							"error", err,
						)
					}
					continue
				}
				nextBackoff := item.backoff * 2
				if nextBackoff > r.maxBackoff || nextBackoff <= 0 {
					nextBackoff = r.maxBackoff
				}
				item.backoff = nextBackoff
				item.nextRetry = r.now().Add(item.backoff)
				if r.logger != nil {
					r.logger.Warn("background tmpfs staging cleanup failed; will retry",
						"staging_root", item.label,
						"attempt", item.attempts,
						"next_retry_in", item.backoff,
						"error", err,
					)
				}
				requeue = append(requeue, item)
			} else {
				r.mu.Lock()
				if item.label != "" {
					delete(r.inQueue, item.label)
				} else if r.unlabeledPending > 0 {
					r.unlabeledPending--
				}
				r.mu.Unlock()
				if r.logger != nil {
					r.logger.Info("background tmpfs staging cleanup succeeded",
						"staging_root", item.label,
						"attempts", item.attempts,
					)
				}
			}
		}

		if len(requeue) > 0 {
			r.mu.Lock()
			r.pending = append(r.pending, requeue...)
			r.mu.Unlock()
		}

		if runOrphan && r.ctx.Err() == nil {
			busyFound, retryErr, permErr := reconcileOrphanedTmpfsBasesOnce(r.ctx, orphanBaseDirs, r, orphanOps, r.logger, orphanPendingRms, orphanRefused)
			r.mu.Lock()
			if r.orphanRescan != nil {
				// Merge rescan deltas back into live maps without clobbering
				// entries added concurrently by another scheduleOrphanRescan call.
				if r.orphanRescan.pendingRmdirs == nil {
					r.orphanRescan.pendingRmdirs = make(map[string]os.FileInfo, len(orphanPendingRms))
				}
				for k := range orphanPendingSnap {
					if _, stillPending := orphanPendingRms[k]; !stillPending {
						delete(r.orphanRescan.pendingRmdirs, k)
					}
				}
				for k, v := range orphanPendingRms {
					r.orphanRescan.pendingRmdirs[k] = v
				}
				if r.orphanRescan.refusedRoots == nil {
					r.orphanRescan.refusedRoots = make(map[string]struct{}, len(orphanRefused))
				}
				for k := range orphanRefused {
					r.orphanRescan.refusedRoots[k] = struct{}{}
				}

				r.orphanRescan.attempts++
				if (retryErr != nil || busyFound) && r.ctx.Err() == nil {
					nextBackoff := r.orphanRescan.backoff * 2
					if nextBackoff > r.maxBackoff || nextBackoff <= 0 {
						nextBackoff = r.maxBackoff
					}
					r.orphanRescan.backoff = nextBackoff
					r.orphanRescan.nextRetry = r.now().Add(nextBackoff)
					r.orphanRescan.scheduled = true
					r.orphanRescan.hasError = retryErr != nil || len(r.orphanRescan.pendingRmdirs) > 0
					if retryErr != nil && r.logger != nil {
						r.logger.Warn("orphaned tmpfs staging rescan failed; will retry",
							"attempt", r.orphanRescan.attempts,
							"next_retry_in", nextBackoff,
							"error", retryErr,
						)
					} else if busyFound && r.logger != nil {
						r.logger.Debug("orphaned tmpfs staging rescan saw locked sibling root; will recheck",
							"attempt", r.orphanRescan.attempts,
							"next_retry_in", nextBackoff,
						)
					}
				} else if !r.orphanRescan.scheduled {
					attempts := r.orphanRescan.attempts
					r.orphanRescan = nil
					if retryErr == nil && permErr == nil && !busyFound && r.ctx.Err() == nil && r.logger != nil {
						r.logger.Info("orphaned tmpfs staging rescan succeeded", "attempts", attempts)
					}
				}
			}
			r.mu.Unlock()
		}

		if r.ctx.Err() != nil {
			r.logShutdownPending()
			r.mu.Lock()
			r.running = false
			r.mu.Unlock()
			return
		}
	}
}

// unescapeMountInfoPath decodes Linux /proc/self/mountinfo octal escapes
// (such as \040, \011, \012, \134) produced by the kernel's mangle_path().
func unescapeMountInfoPath(raw string) string {
	if !strings.ContainsRune(raw, '\\') {
		return raw
	}
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); {
		if raw[i] == '\\' && i+3 < len(raw) &&
			raw[i+1] >= '0' && raw[i+1] <= '3' &&
			raw[i+2] >= '0' && raw[i+2] <= '7' &&
			raw[i+3] >= '0' && raw[i+3] <= '7' {
			val := (raw[i+1]-'0')*64 + (raw[i+2]-'0')*8 + (raw[i+3] - '0')
			b.WriteByte(val)
			i += 4
			continue
		}
		b.WriteByte(raw[i])
		i++
	}
	return b.String()
}

// parseMountInfoPoints extracts unescaped mount point paths (field 5) from
// Linux /proc/self/mountinfo content in appearance order. Linux show_mountinfo
// separates fields strictly with ASCII space (' ') and does not escape
// non-ASCII spaces (such as U+00A0) or '\r', so lines are split on ' ' only.
func parseMountInfoPoints(mountInfo string) []string {
	var points []string
	for _, line := range strings.Split(mountInfo, "\n") {
		if line == "" {
			continue
		}
		fields := strings.Split(line, " ")
		if len(fields) < 9 {
			continue
		}
		sep := -1
		for i := 6; i < len(fields); i++ {
			if fields[i] == "-" {
				sep = i
				break
			}
		}
		if sep < 0 || sep+2 >= len(fields) {
			continue
		}
		points = append(points, unescapeMountInfoPath(fields[4]))
	}
	return points
}

func posixPathDepth(cleanPath string) int {
	if cleanPath == "" || cleanPath == "/" {
		return 0
	}
	return strings.Count(cleanPath, "/")
}

// canonicalStagingRoot resolves symlinks on the parent base directory only,
// never following a symlink on the final stagingRoot component itself.
func canonicalStagingRoot(stagingRoot string) string {
	parent := filepath.Dir(stagingRoot)
	base := filepath.Base(stagingRoot)
	if absParent, err := filepath.Abs(parent); err == nil {
		parent = absParent
	}
	if resolvedParent, err := filepath.EvalSymlinks(parent); err == nil {
		return filepath.Join(resolvedParent, base)
	}
	return filepath.Join(parent, base)
}

// findMountsUnder selects all mount points at or strictly beneath stagingRoot.
// childMounts are returned deepest-first (with reverse mountinfo order for
// stacked mounts on the same target); rootMounts are returned topmost-first.
func findMountsUnder(mountPoints []string, stagingRoot string) (childMounts []string, rootMounts []string) {
	return findMountsUnderWithCanonical(mountPoints, stagingRoot, canonicalStagingRoot(stagingRoot))
}

func findMountsUnderWithCanonical(mountPoints []string, stagingRoot, canonicalRoot string) (childMounts []string, rootMounts []string) {
	cleanRoot := path.Clean(filepath.ToSlash(stagingRoot))
	if cleanRoot == "" || cleanRoot == "/" || cleanRoot == "." {
		return nil, nil
	}
	roots := []string{cleanRoot}
	if canonicalRoot != "" {
		resolvedClean := path.Clean(filepath.ToSlash(canonicalRoot))
		if resolvedClean != "" && resolvedClean != "/" && resolvedClean != "." && resolvedClean != cleanRoot {
			roots = append(roots, resolvedClean)
		}
	}

	type indexedMount struct {
		path  string
		depth int
		idx   int
	}
	var children []indexedMount
	var rootEntries []indexedMount

	for i, rawMP := range mountPoints {
		mp := path.Clean(rawMP)
		for _, r := range roots {
			if mp == r {
				rootEntries = append(rootEntries, indexedMount{path: mp, depth: posixPathDepth(mp), idx: i})
				break
			}
			if strings.HasPrefix(mp, r+"/") {
				children = append(children, indexedMount{path: mp, depth: posixPathDepth(mp), idx: i})
				break
			}
		}
	}

	sort.Slice(children, func(i, j int) bool {
		if children[i].depth != children[j].depth {
			return children[i].depth > children[j].depth
		}
		if children[i].path != children[j].path {
			return children[i].path > children[j].path
		}
		return children[i].idx > children[j].idx
	})
	sort.Slice(rootEntries, func(i, j int) bool {
		return rootEntries[i].idx > rootEntries[j].idx
	})

	if len(children) > 0 {
		childMounts = make([]string, len(children))
		for i, c := range children {
			childMounts[i] = c.path
		}
	}
	if len(rootEntries) > 0 {
		rootMounts = make([]string, len(rootEntries))
		for i, r := range rootEntries {
			rootMounts[i] = r.path
		}
	}
	return childMounts, rootMounts
}

type ownerPIDLockStatus int

const (
	ownerPIDLockAcquired ownerPIDLockStatus = iota
	ownerPIDLockBusy
	ownerPIDLockMissing
	ownerPIDLockInvalid
	ownerPIDLockError
)

func parseStrictOwnerPID(raw string) (int, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, fmt.Errorf("empty owner pid")
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] < '0' || trimmed[i] > '9' {
			return 0, fmt.Errorf("invalid owner pid %q", trimmed)
		}
	}
	pid, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil || pid <= 0 || pid > math.MaxInt32 {
		return 0, fmt.Errorf("owner pid %q out of valid range 1..%d", trimmed, math.MaxInt32)
	}
	return int(pid), nil
}

// acquireOrphanOwnerPIDLock opens .owner-pid without following symlinks and
// attempts a non-blocking exclusive flock. It distinguishes positively invalid
// markers (ownerPIDLockInvalid) from transient operational errors like EMFILE
// or I/O failures (ownerPIDLockError) so only retryable failures trigger rescan.
func acquireOrphanOwnerPIDLock(stagingRoot string, ops tmpfsMountOps) (int, *os.File, os.FileInfo, ownerPIDLockStatus, error) {
	ownerPath := filepath.Join(stagingRoot, tmpfsOwnerPIDFile)
	openRO := ops.openOwnerPIDReadOnly
	if openRO == nil {
		openRO = platformOpenOwnerPIDReadOnly
	}
	tryLock := ops.tryLockFile
	if tryLock == nil {
		tryLock = platformTryLockFile
	}
	unlockClose := ops.unlockAndClose
	if unlockClose == nil {
		unlockClose = platformUnlockAndClose
	}

	f, err := openRO(ownerPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil, nil, ownerPIDLockMissing, nil
		}
		if isSymlinkLoopErr(err) {
			return 0, nil, nil, ownerPIDLockInvalid, fmt.Errorf("owner pid marker %s is a symlink: %w", ownerPath, err)
		}
		return 0, nil, nil, ownerPIDLockError, fmt.Errorf("open owner pid marker %s: %w", ownerPath, err)
	}

	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return 0, nil, nil, ownerPIDLockError, fmt.Errorf("stat owner pid marker %s: %w", ownerPath, err)
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return 0, nil, nil, ownerPIDLockInvalid, fmt.Errorf("owner pid marker %s is not a regular file", ownerPath)
	}

	locked, err := tryLock(f)
	if err != nil {
		_ = f.Close()
		return 0, nil, nil, ownerPIDLockError, fmt.Errorf("lock owner pid marker %s: %w", ownerPath, err)
	}
	if !locked {
		_ = f.Close()
		return 0, nil, nil, ownerPIDLockBusy, nil
	}

	// Re-verify after acquiring lock that ownerPath still points to the same
	// inode (guards against unlink+recreate race while opening).
	curFI, err := os.Lstat(ownerPath)
	if err != nil {
		_ = unlockClose(f)
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil, nil, ownerPIDLockMissing, nil
		}
		return 0, nil, nil, ownerPIDLockError, fmt.Errorf("lstat owner pid marker %s: %w", ownerPath, err)
	}
	if !curFI.Mode().IsRegular() || !os.SameFile(fi, curFI) {
		_ = unlockClose(f)
		return 0, nil, nil, ownerPIDLockInvalid, fmt.Errorf("owner pid marker %s changed while acquiring lock", ownerPath)
	}

	// Read up to 65 bytes; reject markers larger than 64 bytes as corrupt/oversized.
	data, err := io.ReadAll(io.LimitReader(f, 65))
	if err != nil {
		_ = unlockClose(f)
		return 0, nil, nil, ownerPIDLockError, fmt.Errorf("read owner pid marker %s: %w", ownerPath, err)
	}
	if len(data) > 64 {
		_ = unlockClose(f)
		return 0, nil, nil, ownerPIDLockInvalid, fmt.Errorf("owner pid marker %s exceeds 64 bytes", ownerPath)
	}

	pid, err := parseStrictOwnerPID(string(data))
	if err != nil {
		_ = unlockClose(f)
		return 0, nil, nil, ownerPIDLockInvalid, fmt.Errorf("invalid owner pid in %s: %w", ownerPath, err)
	}

	return pid, f, fi, ownerPIDLockAcquired, nil
}

// removeEmptySubdirs recursively removes empty real subdirectories beneath an
// opened directory descriptor bottom-up using openat(O_DIRECTORY|O_NOFOLLOW)
// and unlinkat(AT_REMOVEDIR), skipping skipName at the top level. Because every
// lookup and removal is anchored to an open parent directory fd, a child dir
// swapped for a symlink between Lstat and recursion can never be traversed or
// have external directories removed.
func removeEmptySubdirs(dirFile *os.File, dirPath, skipName string, ops tmpfsMountOps) (retryableErr, permanentErr error) {
	entries, err := dirFile.ReadDir(-1)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return fmt.Errorf("read orphan staging dir %s: %w", dirPath, err), nil
	}

	parentFD := int(dirFile.Fd())
	var retryErrs, permErrs []error
	for _, de := range entries {
		name := de.Name()
		if skipName != "" && name == skipName {
			continue
		}
		entryPath := filepath.Join(dirPath, name)

		// Honor injected ops.lstat (if set by tests) while still enforcing
		// fd-anchored openat(O_DIRECTORY|O_NOFOLLOW) immediately afterwards.
		if ops.lstat != nil {
			fi, statErr := ops.lstat(entryPath)
			if statErr != nil {
				if errors.Is(statErr, os.ErrNotExist) {
					continue
				}
				retryErrs = append(retryErrs, fmt.Errorf("lstat orphan staging entry %s: %w", entryPath, statErr))
				continue
			}
			if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
				permErrs = append(permErrs, fmt.Errorf("%w: refusing to delete non-directory %s (mode %s)", errOrphanPermanentRefusal, entryPath, fi.Mode()))
				continue
			}
		}

		childFile, openErr := platformOpenDirAt(parentFD, name)
		if openErr != nil {
			if errors.Is(openErr, os.ErrNotExist) {
				continue
			}
			if isNotDirOrSymlinkErr(openErr) {
				permErrs = append(permErrs, fmt.Errorf("%w: refusing to traverse non-directory %s: %w", errOrphanPermanentRefusal, entryPath, openErr))
				continue
			}
			retryErrs = append(retryErrs, fmt.Errorf("open orphan staging subdir %s: %w", entryPath, openErr))
			continue
		}

		subRetry, subPerm := removeEmptySubdirs(childFile, entryPath, "", ops)
		_ = childFile.Close()
		if subRetry != nil {
			retryErrs = append(retryErrs, subRetry)
		}
		if subPerm != nil {
			permErrs = append(permErrs, subPerm)
		}
		if subRetry != nil || subPerm != nil {
			continue
		}

		rmdirAtFn := ops.rmdirAt
		if rmdirAtFn == nil {
			rmdirAtFn = platformRmdirAt
		}
		rmErr := rmdirAtFn(parentFD, name)
		if rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			if isPermanentDirRemovalErr(rmErr) {
				permErrs = append(permErrs, fmt.Errorf("%w: remove orphan staging dir %s: %w", errOrphanPermanentRefusal, entryPath, rmErr))
			} else {
				retryErrs = append(retryErrs, fmt.Errorf("remove orphan staging dir %s: %w", entryPath, rmErr))
			}
		}
	}

	return errors.Join(retryErrs...), errors.Join(permErrs...)
}

// reconcileOrphanedTmpfsBases independently validates and sweeps each distinct
// non-empty staging base directory. Retryable errors or externally locked
// sibling roots schedule the reaper's dedicated orphan-rescan slot without
// consuming live-task maxPending.
func reconcileOrphanedTmpfsBases(
	ctx context.Context,
	baseDirs []string,
	reaper *tmpfsReaper,
	ops tmpfsMountOps,
	logger hclog.Logger,
) error {
	cleaned := dedupeCleanPaths(baseDirs)
	if len(cleaned) == 0 {
		return nil
	}
	pendingRmdirs := make(map[string]os.FileInfo)
	refusedRoots := make(map[string]struct{})
	busyFound, retryErr, permErr := reconcileOrphanedTmpfsBasesOnce(ctx, cleaned, reaper, ops, logger, pendingRmdirs, refusedRoots)
	if (retryErr != nil || busyFound) && reaper != nil && (ctx == nil || ctx.Err() == nil) {
		if reaper.scheduleOrphanRescan(cleaned, ops, pendingRmdirs, refusedRoots, retryErr != nil) && logger != nil {
			if retryErr != nil {
				logger.Warn("orphaned tmpfs staging cleanup hit retryable errors; scheduled background rescan", "base_dirs", cleaned, "error", retryErr)
			} else {
				logger.Debug("orphaned tmpfs staging sweep saw locked sibling root; scheduled background recheck", "base_dirs", cleaned)
			}
		}
	}
	return errors.Join(retryErr, permErr)
}

// reconcileOrphanedTmpfsMounts inspects baseDir for leftover nomad-nix-tmpfs-*
// directories not in reaper's active set, acquires a non-blocking exclusive
// flock on .owner-pid (skipping any locked live/sibling-reaper roots as well
// as missing/corrupt markers), and for unheld valid orphans unmounts mounts
// from mountinfo deepest-first before verifying .owner-pid identity, unlinking
// it, closing the lock fd, and removing empty directories via rmdir(2).
func reconcileOrphanedTmpfsMounts(
	ctx context.Context,
	baseDir string,
	reaper *tmpfsReaper,
	ops tmpfsMountOps,
	logger hclog.Logger,
) error {
	if baseDir == "" {
		baseDir = defaultTmpfsStagingBaseDir()
	}
	return reconcileOrphanedTmpfsBases(ctx, []string{baseDir}, reaper, ops, logger)
}

func reconcileOrphanedTmpfsBasesOnce(
	ctx context.Context,
	baseDirs []string,
	reaper *tmpfsReaper,
	ops tmpfsMountOps,
	logger hclog.Logger,
	pendingRmdirs map[string]os.FileInfo,
	refusedRoots map[string]struct{},
) (busyFound bool, retryableErr, permanentErr error) {
	var retryErrs, permErrs []error
	for _, baseDir := range dedupeCleanPaths(baseDirs) {
		if ctx != nil && ctx.Err() != nil {
			return busyFound, ctx.Err(), errors.Join(permErrs...)
		}
		busy, rErr, pErr := reconcileOrphanedTmpfsBaseOnce(ctx, baseDir, reaper, ops, logger, pendingRmdirs, refusedRoots)
		if busy {
			busyFound = true
		}
		if rErr != nil {
			retryErrs = append(retryErrs, rErr)
		}
		if pErr != nil {
			permErrs = append(permErrs, pErr)
		}
	}
	return busyFound, errors.Join(retryErrs...), errors.Join(permErrs...)
}

func reconcileOrphanedTmpfsBaseOnce(
	ctx context.Context,
	baseDir string,
	reaper *tmpfsReaper,
	ops tmpfsMountOps,
	logger hclog.Logger,
	pendingRmdirs map[string]os.FileInfo,
	refusedRoots map[string]struct{},
) (busyFound bool, retryableErr, permanentErr error) {
	if ctx != nil && ctx.Err() != nil {
		return false, ctx.Err(), nil
	}

	lstatFn := ops.lstat
	if lstatFn == nil {
		lstatFn = os.Lstat
	}
	baseFI, err := lstatFn(baseDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			cleanBase := filepath.Clean(baseDir)
			for root := range pendingRmdirs {
				if filepath.Clean(filepath.Dir(root)) == cleanBase {
					delete(pendingRmdirs, root)
				}
			}
			return false, nil, nil
		}
		return false, fmt.Errorf("stat tmpfs staging base dir %s: %w", baseDir, err), nil
	}
	if err := validateStagingBaseInfo(baseDir, baseFI, ops); err != nil {
		return false, nil, fmt.Errorf("%w: %w", errOrphanPermanentRefusal, err)
	}

	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return false, fmt.Errorf("resolve absolute path for tmpfs staging base dir %s: %w", baseDir, err), nil
	}
	evalSymlinksFn := ops.evalSymlinks
	if evalSymlinksFn == nil {
		evalSymlinksFn = filepath.EvalSymlinks
	}
	resolved, evalErr := evalSymlinksFn(absBase)
	if evalErr != nil {
		return false, fmt.Errorf("canonicalize tmpfs staging base dir %s: %w", absBase, evalErr), nil
	}
	canonicalBase := filepath.Clean(resolved)

	canonFI, err := lstatFn(canonicalBase)
	if err != nil {
		return false, fmt.Errorf("stat canonical tmpfs staging base dir %s: %w", canonicalBase, err), nil
	}
	if !os.SameFile(baseFI, canonFI) {
		return false, fmt.Errorf("tmpfs staging base dir %s changed target during canonicalization (canonical %s)", baseDir, canonicalBase), nil
	}
	if err := validateStagingBaseInfo(canonicalBase, canonFI, ops); err != nil {
		return false, nil, fmt.Errorf("%w: %w", errOrphanPermanentRefusal, err)
	}

	baseDirFile, err := platformOpenDir(canonicalBase)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil, nil
		}
		if isNotDirOrSymlinkErr(err) {
			return false, nil, fmt.Errorf("%w: open tmpfs staging base dir %s: %w", errOrphanPermanentRefusal, canonicalBase, err)
		}
		return false, fmt.Errorf("open tmpfs staging base dir %s: %w", canonicalBase, err), nil
	}
	defer func() { _ = baseDirFile.Close() }()
	baseFDFI, err := baseDirFile.Stat()
	if err != nil {
		return false, fmt.Errorf("stat open tmpfs staging base dir %s: %w", canonicalBase, err), nil
	}
	if !os.SameFile(canonFI, baseFDFI) {
		return false, fmt.Errorf("tmpfs staging base dir %s changed identity while opening descriptor", canonicalBase), nil
	}

	var (
		entries        []os.DirEntry
		activeSnapshot map[string]struct{}
	)
	if reaper != nil {
		reaper.mu.Lock()
		entries, err = baseDirFile.ReadDir(-1)
		if err == nil && len(reaper.active) > 0 {
			activeSnapshot = make(map[string]struct{}, len(reaper.active)*2)
			for k := range reaper.active {
				activeSnapshot[filepath.Clean(k)] = struct{}{}
				activeSnapshot[filepath.Clean(canonicalStagingRoot(k))] = struct{}{}
			}
		}
		reaper.mu.Unlock()
	} else {
		entries, err = baseDirFile.ReadDir(-1)
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil, nil
		}
		return false, fmt.Errorf("read tmpfs staging base dir %s: %w", canonicalBase, err), nil
	}

	var retryErrs, permErrs []error
	handled := make(map[string]struct{})
	baseFD := int(baseDirFile.Fd())
	rmdirAtFn := ops.rmdirAt
	if rmdirAtFn == nil {
		rmdirAtFn = platformRmdirAt
	}

	// Retry any pending final rmdirs recorded by an earlier sweep in this baseDir
	// ONLY after verifying via baseFD-anchored openat(O_DIRECTORY|O_NOFOLLOW) +
	// os.SameFile that the directory inode matches the exact unmounted root
	// whose .owner-pid we unlinked, and remove via unlinkat(AT_REMOVEDIR).
	cleanBase := filepath.Clean(baseDir)
	for root, origFI := range pendingRmdirs {
		parentDir := filepath.Clean(filepath.Dir(root))
		if parentDir != canonicalBase && parentDir != cleanBase {
			continue
		}
		rootName := filepath.Base(root)
		handled[filepath.Clean(root)] = struct{}{}
		handled[filepath.Join(canonicalBase, rootName)] = struct{}{}
		childFD, openErr := platformOpenDirAt(baseFD, rootName)
		if openErr != nil {
			if errors.Is(openErr, os.ErrNotExist) {
				delete(pendingRmdirs, root)
				continue
			}
			if isNotDirOrSymlinkErr(openErr) {
				delete(pendingRmdirs, root)
				if refusedRoots != nil {
					refusedRoots[filepath.Join(canonicalBase, rootName)] = struct{}{}
				}
				pErr := fmt.Errorf("%w: staging root %s changed type before rmdir retry: %w", errOrphanPermanentRefusal, root, openErr)
				if logger != nil {
					logger.Warn("refusing pending rmdir on replaced staging root", "staging_root", root, "error", pErr)
				}
				permErrs = append(permErrs, pErr)
				continue
			}
			retryErrs = append(retryErrs, fmt.Errorf("open pending orphan root %s: %w", root, openErr))
			continue
		}
		curFI, statErr := childFD.Stat()
		_ = childFD.Close()
		if statErr != nil {
			retryErrs = append(retryErrs, fmt.Errorf("stat pending orphan root %s: %w", root, statErr))
			continue
		}
		if !os.SameFile(origFI, curFI) {
			delete(pendingRmdirs, root)
			if refusedRoots != nil {
				refusedRoots[filepath.Join(canonicalBase, rootName)] = struct{}{}
			}
			pErr := fmt.Errorf("%w: staging root %s changed identity before rmdir retry", errOrphanPermanentRefusal, root)
			if logger != nil {
				logger.Warn("refusing pending rmdir on replaced staging root", "staging_root", root, "error", pErr)
			}
			permErrs = append(permErrs, pErr)
			continue
		}
		if rmErr := rmdirAtFn(baseFD, rootName); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			if isPermanentDirRemovalErr(rmErr) {
				delete(pendingRmdirs, root)
				if refusedRoots != nil {
					refusedRoots[filepath.Join(canonicalBase, rootName)] = struct{}{}
				}
				permErrs = append(permErrs, fmt.Errorf("%w: remove orphan staging root %s: %w", errOrphanPermanentRefusal, root, rmErr))
			} else {
				retryErrs = append(retryErrs, fmt.Errorf("remove orphan staging root %s: %w", root, rmErr))
			}
			continue
		}
		delete(pendingRmdirs, root)
		if logger != nil {
			logger.Info("removed pending orphaned tmpfs staging root on retry", "staging_root", root)
		}
	}

	isActiveRoot := func(rawRoot, canonRoot string) bool {
		if _, ok := activeSnapshot[rawRoot]; ok {
			return true
		}
		if _, ok := activeSnapshot[canonRoot]; ok {
			return true
		}
		if reaper != nil && (reaper.isActive(rawRoot) || reaper.isActive(canonRoot)) {
			return true
		}
		return false
	}

	for _, entry := range entries {
		// DirEntry.IsDir does not follow symlinks; ignore non-directories and
		// any entries that do not match our staging directory prefix.
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), tmpfsStagingDirPrefix) {
			continue
		}
		rawRoot := filepath.Clean(filepath.Join(baseDir, entry.Name()))
		stagingRoot := filepath.Join(canonicalBase, entry.Name())
		if _, done := handled[stagingRoot]; done {
			continue
		}
		if _, refused := refusedRoots[stagingRoot]; refused {
			continue
		}
		if isActiveRoot(rawRoot, stagingRoot) {
			continue
		}
		if ctx != nil && ctx.Err() != nil {
			return busyFound, ctx.Err(), errors.Join(permErrs...)
		}
		busy, rErr, pErr := reconcileSingleOrphanRoot(baseDirFile, stagingRoot, ops, logger, pendingRmdirs)
		if busy {
			busyFound = true
		}
		if rErr != nil {
			retryErrs = append(retryErrs, rErr)
		}
		if pErr != nil {
			if rErr == nil && refusedRoots != nil {
				refusedRoots[stagingRoot] = struct{}{}
			}
			permErrs = append(permErrs, pErr)
		}
	}

	return busyFound, errors.Join(retryErrs...), errors.Join(permErrs...)
}

func reconcileSingleOrphanRoot(
	baseDirFile *os.File,
	stagingRoot string,
	ops tmpfsMountOps,
	logger hclog.Logger,
	pendingRmdirs map[string]os.FileInfo,
) (busy bool, retryableErr, permanentErr error) {
	lstatFn := ops.lstat
	if lstatFn == nil {
		lstatFn = os.Lstat
	}
	rootName := filepath.Base(stagingRoot)
	baseFD := int(baseDirFile.Fd())

	// Establish authoritative root identity via baseFD-anchored openat so a
	// base-dir symlink swap before reconcileSingleOrphanRoot cannot redirect
	// cleanup outside the verified base.
	initialFD, openErr := platformOpenDirAt(baseFD, rootName)
	if openErr != nil {
		if errors.Is(openErr, os.ErrNotExist) {
			return false, nil, nil
		}
		if isNotDirOrSymlinkErr(openErr) {
			pErr := fmt.Errorf("%w: staging root %s is not a directory: %w", errOrphanPermanentRefusal, stagingRoot, openErr)
			if logger != nil {
				logger.Warn("refusing to reconcile non-directory staging root", "staging_root", stagingRoot, "error", pErr)
			}
			return false, nil, pErr
		}
		return false, fmt.Errorf("open orphan staging root %s: %w", stagingRoot, openErr), nil
	}
	rootFI, err := initialFD.Stat()
	_ = initialFD.Close()
	if err != nil {
		return false, fmt.Errorf("stat orphan staging root %s: %w", stagingRoot, err), nil
	}

	pathRootFI, err := lstatFn(stagingRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// Distinguish benign concurrent removal from a base-dir swap by
			// checking whether rootName still exists beneath baseFD.
			checkFD, checkErr := platformOpenDirAt(baseFD, rootName)
			if checkErr == nil {
				_ = checkFD.Close()
				return false, nil, fmt.Errorf("%w: staging root %s path diverged from verified base", errOrphanPermanentRefusal, stagingRoot)
			}
			if errors.Is(checkErr, os.ErrNotExist) {
				return false, nil, nil
			}
			return false, fmt.Errorf("re-open orphan staging root %s: %w", stagingRoot, checkErr), nil
		}
		return false, fmt.Errorf("lstat orphan staging root %s: %w", stagingRoot, err), nil
	}
	if pathRootFI.Mode()&os.ModeSymlink != 0 || !pathRootFI.IsDir() || !os.SameFile(rootFI, pathRootFI) {
		pErr := fmt.Errorf("%w: staging root %s does not match verified base directory", errOrphanPermanentRefusal, stagingRoot)
		if logger != nil {
			logger.Warn("refusing to reconcile diverged staging root", "staging_root", stagingRoot, "mode", pathRootFI.Mode())
		}
		return false, nil, pErr
	}

	unlockClose := ops.unlockAndClose
	if unlockClose == nil {
		unlockClose = platformUnlockAndClose
	}

	pid, ownerFile, lockedFI, status, lockErr := acquireOrphanOwnerPIDLock(stagingRoot, ops)
	switch status {
	case ownerPIDLockBusy:
		return true, nil, nil
	case ownerPIDLockMissing:
		if logger != nil {
			logger.Debug("skipping tmpfs staging directory without owner pid", "staging_root", stagingRoot)
		}
		return false, nil, nil
	case ownerPIDLockInvalid:
		if logger != nil {
			logger.Warn("skipping tmpfs staging directory with invalid owner pid marker", "staging_root", stagingRoot, "error", lockErr)
		}
		return false, nil, fmt.Errorf("%w: %w", errOrphanPermanentRefusal, lockErr)
	case ownerPIDLockError:
		return false, lockErr, nil
	}

	// Ensure the exclusive flock fd is always released/closed on every exit path.
	defer func() {
		if ownerFile != nil {
			_ = unlockClose(ownerFile)
		}
	}()

	// Read /proc/self/mountinfo AFTER acquiring the orphan lock so no prior
	// owner can create new mounts between snapshot and lock release.
	if ops.readMountInfo == nil {
		return false, fmt.Errorf("mountinfo reader is not configured"), nil
	}
	rawMountInfo, err := ops.readMountInfo()
	if err != nil {
		return false, fmt.Errorf("read mountinfo: %w", err), nil
	}

	// Re-verify stagingRoot identity via os.Lstat after reading mountinfo and
	// before issuing any unmount/unlink/rmdir so a mid-sweep symlink swap
	// cannot redirect cleanup outside the original staging root.
	curRootFI, err := lstatFn(stagingRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil, nil
		}
		return false, fmt.Errorf("re-lstat orphan staging root %s: %w", stagingRoot, err), nil
	}
	if curRootFI.Mode()&os.ModeSymlink != 0 || !curRootFI.IsDir() || !os.SameFile(rootFI, curRootFI) {
		pErr := fmt.Errorf("%w: staging root %s was replaced during reconciliation", errOrphanPermanentRefusal, stagingRoot)
		if logger != nil {
			logger.Warn("refusing to reconcile replaced staging root", "staging_root", stagingRoot)
		}
		return false, nil, pErr
	}

	mountPoints := parseMountInfoPoints(rawMountInfo)
	childMounts, rootMounts := findMountsUnderWithCanonical(mountPoints, stagingRoot, "")

	var unmountErrs []error

	// Unmount child mounts deepest-first, then stagingRoot. Linux has no
	// umountat(2) syscall; linuxTmpfsMountOps passes UMOUNT_NOFOLLOW to block
	// final-component symlink redirection, and baseDir is validated to be a
	// non-symlink 0700 directory owned by euid (under /run or sticky /tmp).
	// Never attempt to unmount an ancestor of a child mount that failed to unmount.
	var failedMounts []string
	hasFailedDescendant := func(target string) bool {
		for _, failed := range failedMounts {
			if failed == target || strings.HasPrefix(failed, target+"/") {
				return true
			}
		}
		return false
	}
	for _, mp := range childMounts {
		if hasFailedDescendant(mp) {
			continue
		}
		if err := unmountWithDetachFallback(mp, ops); err != nil {
			unmountErrs = append(unmountErrs, err)
			failedMounts = append(failedMounts, mp)
		}
	}
	if len(failedMounts) > 0 {
		return false, errors.Join(unmountErrs...), nil
	}

	rootUnmountFailed := false
	for _, mp := range rootMounts {
		if err := unmountWithDetachFallback(mp, ops); err != nil {
			unmountErrs = append(unmountErrs, err)
			rootUnmountFailed = true
		}
	}
	if rootUnmountFailed {
		return false, errors.Join(unmountErrs...), nil
	}

	// Re-stat stagingRoot and .owner-pid after unmounting rootMounts (and before
	// reading or removing any child directories) so a swap during unmount cannot
	// redirect directory cleanup outside the staging tree, and capture
	// postUnmountFI as the authoritative directory identity for pendingRmdirs.
	postUnmountFI, err := lstatFn(stagingRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil, nil
		}
		return false, fmt.Errorf("post-unmount lstat orphan staging root %s: %w", stagingRoot, err), nil
	}
	if postUnmountFI.Mode()&os.ModeSymlink != 0 || !postUnmountFI.IsDir() || !os.SameFile(rootFI, postUnmountFI) {
		pErr := fmt.Errorf("%w: staging root %s replaced after unmount (mode %s)", errOrphanPermanentRefusal, stagingRoot, postUnmountFI.Mode())
		if logger != nil {
			logger.Warn("refusing post-unmount cleanup on replaced staging root", "staging_root", stagingRoot, "mode", postUnmountFI.Mode())
		}
		return false, nil, pErr
	}
	ownerPIDPath := filepath.Join(stagingRoot, tmpfsOwnerPIDFile)
	curOwnerFI, err := lstatFn(ownerPIDPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil, fmt.Errorf("%w: owner pid marker %s vanished after unmount", errOrphanPermanentRefusal, ownerPIDPath)
		}
		return false, fmt.Errorf("post-unmount lstat owner pid %s: %w", ownerPIDPath, err), nil
	}
	if !curOwnerFI.Mode().IsRegular() || !os.SameFile(lockedFI, curOwnerFI) {
		pErr := fmt.Errorf("%w: refusing to unlink replaced owner pid marker %s", errOrphanPermanentRefusal, ownerPIDPath)
		if logger != nil {
			logger.Warn("permanently refusing orphan cleanup after owner pid replacement", "staging_root", stagingRoot, "error", pErr)
		}
		return false, nil, pErr
	}

	// All mounts are unmounted. Anchor subdirectory enumeration and bottom-up
	// removal to a baseFD-relative opened directory fd on stagingRoot, verifying
	// it still matches postUnmountFI before descending.
	rootDirFile, err := platformOpenDirAt(baseFD, rootName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil, nil
		}
		if isNotDirOrSymlinkErr(err) {
			pErr := fmt.Errorf("%w: staging root %s is not a directory: %w", errOrphanPermanentRefusal, stagingRoot, err)
			if logger != nil {
				logger.Warn("permanently refusing orphan staging root open", "staging_root", stagingRoot, "error", pErr)
			}
			return false, nil, pErr
		}
		return false, fmt.Errorf("open orphan staging root %s: %w", stagingRoot, err), nil
	}
	rootDirFDFI, statErr := rootDirFile.Stat()
	if statErr != nil {
		_ = rootDirFile.Close()
		return false, fmt.Errorf("stat open orphan staging root %s: %w", stagingRoot, statErr), nil
	}
	if !os.SameFile(postUnmountFI, rootDirFDFI) {
		_ = rootDirFile.Close()
		pErr := fmt.Errorf("%w: staging root %s changed identity before opening dir fd", errOrphanPermanentRefusal, stagingRoot)
		if logger != nil {
			logger.Warn("permanently refusing orphan staging root cleanup after identity change", "staging_root", stagingRoot)
		}
		return false, nil, pErr
	}
	subRetryErr, subPermErr := removeEmptySubdirs(rootDirFile, stagingRoot, tmpfsOwnerPIDFile, ops)

	// Re-verify stagingRoot and .owner-pid identities immediately after
	// removeEmptySubdirs (BEFORE returning any child retry errors) so a root or
	// marker replacement during recursive cleanup takes terminal precedence and
	// is recorded in refusedRoots rather than retried on the replacement.
	finalRootFI, err := lstatFn(stagingRoot)
	if err != nil {
		_ = rootDirFile.Close()
		if errors.Is(err, os.ErrNotExist) {
			return false, nil, fmt.Errorf("%w: staging root %s vanished during recursive cleanup", errOrphanPermanentRefusal, stagingRoot)
		}
		return false, fmt.Errorf("re-lstat orphan staging root %s before marker unlink: %w", stagingRoot, err), nil
	}
	if finalRootFI.Mode()&os.ModeSymlink != 0 || !finalRootFI.IsDir() || !os.SameFile(postUnmountFI, finalRootFI) {
		_ = rootDirFile.Close()
		pErr := fmt.Errorf("%w: staging root %s was replaced during recursive cleanup", errOrphanPermanentRefusal, stagingRoot)
		if logger != nil {
			logger.Warn("permanently refusing orphan staging root removal after replacement", "staging_root", stagingRoot)
		}
		return false, nil, pErr
	}
	finalOwnerFI, err := lstatFn(ownerPIDPath)
	if err != nil {
		_ = rootDirFile.Close()
		if errors.Is(err, os.ErrNotExist) {
			return false, nil, fmt.Errorf("%w: owner pid marker %s vanished during recursive cleanup", errOrphanPermanentRefusal, ownerPIDPath)
		}
		return false, fmt.Errorf("re-lstat owner pid %s before unlink: %w", ownerPIDPath, err), nil
	}
	if !finalOwnerFI.Mode().IsRegular() || !os.SameFile(lockedFI, finalOwnerFI) {
		_ = rootDirFile.Close()
		pErr := fmt.Errorf("%w: refusing to unlink replaced owner pid marker %s", errOrphanPermanentRefusal, ownerPIDPath)
		if logger != nil {
			logger.Warn("permanently refusing orphan owner pid unlink", "staging_root", stagingRoot, "error", pErr)
		}
		return false, nil, pErr
	}

	if subRetryErr != nil || subPermErr != nil {
		_ = rootDirFile.Close()
		if subPermErr != nil && subRetryErr == nil && logger != nil {
			logger.Warn("permanently refusing orphan staging root cleanup", "staging_root", stagingRoot, "error", subPermErr)
		}
		return false, subRetryErr, subPermErr
	}

	if err := platformUnlinkAt(int(rootDirFile.Fd()), tmpfsOwnerPIDFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		_ = rootDirFile.Close()
		return false, fmt.Errorf("unlink owner pid marker %s: %w", ownerPIDPath, err), nil
	}
	_ = rootDirFile.Close()
	_ = unlockClose(ownerFile)
	ownerFile = nil

	// Revalidate stagingRoot identity relative to the already-opened parent base
	// descriptor immediately before final removal via unlinkat(AT_REMOVEDIR).
	// Any retryable error from this point onward records pendingRmdirs so the
	// markerless root is never stranded.
	preChildFD, openErr := platformOpenDirAt(baseFD, rootName)
	if openErr != nil {
		if errors.Is(openErr, os.ErrNotExist) {
			return false, nil, nil
		}
		if isNotDirOrSymlinkErr(openErr) {
			pErr := fmt.Errorf("%w: staging root %s changed type before final rmdir: %w", errOrphanPermanentRefusal, stagingRoot, openErr)
			if logger != nil {
				logger.Warn("permanently refusing final rmdir on replaced staging root", "staging_root", stagingRoot)
			}
			return false, nil, pErr
		}
		if pendingRmdirs != nil {
			pendingRmdirs[stagingRoot] = postUnmountFI
		}
		return false, fmt.Errorf("open orphan staging root %s before final rmdir: %w", stagingRoot, openErr), nil
	}
	preRmdirFI, statErr := preChildFD.Stat()
	_ = preChildFD.Close()
	if statErr != nil {
		if pendingRmdirs != nil {
			pendingRmdirs[stagingRoot] = postUnmountFI
		}
		return false, fmt.Errorf("stat orphan staging root %s before final rmdir: %w", stagingRoot, statErr), nil
	}
	if !os.SameFile(postUnmountFI, preRmdirFI) {
		pErr := fmt.Errorf("%w: staging root %s changed identity before final rmdir", errOrphanPermanentRefusal, stagingRoot)
		if logger != nil {
			logger.Warn("permanently refusing final rmdir on replaced staging root", "staging_root", stagingRoot)
		}
		return false, nil, pErr
	}

	rmdirAtFn := ops.rmdirAt
	if rmdirAtFn == nil {
		rmdirAtFn = platformRmdirAt
	}
	if rootRmErr := rmdirAtFn(baseFD, rootName); rootRmErr != nil && !errors.Is(rootRmErr, os.ErrNotExist) {
		if isPermanentDirRemovalErr(rootRmErr) {
			pErr := fmt.Errorf("%w: remove orphan staging root %s: %w", errOrphanPermanentRefusal, stagingRoot, rootRmErr)
			if logger != nil {
				logger.Warn("permanently refusing orphan staging root rmdir", "staging_root", stagingRoot, "error", pErr)
			}
			return false, nil, pErr
		}
		if pendingRmdirs != nil {
			pendingRmdirs[stagingRoot] = postUnmountFI
		}
		return false, fmt.Errorf("remove orphan staging root %s: %w", stagingRoot, rootRmErr), nil
	}

	if logger != nil {
		logger.Info("reconciled orphaned tmpfs staging directory",
			"staging_root", stagingRoot,
			"owner_pid", pid,
			"unmounted_children", len(childMounts),
			"unmounted_root", len(rootMounts),
		)
	}
	return false, nil, nil
}
