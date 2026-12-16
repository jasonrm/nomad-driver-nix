package nix

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	hclog "github.com/hashicorp/go-hclog"
)

func TestRemoveEmptySubdirs_AncestorSwapUsesUnlinkatEvenWithRmdirSet(t *testing.T) {
	base := newTestStagingBase(t)
	stagingRoot := filepath.Join(base, "nomad-nix-tmpfs-ancestor-swap")
	dirA := filepath.Join(stagingRoot, "a")
	dirAB := filepath.Join(dirA, "b")
	if err := os.MkdirAll(dirAB, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stagingRoot, tmpfsOwnerPIDFile), []byte("88888\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	extA := filepath.Join(t.TempDir(), "external-a")
	extB := filepath.Join(extA, "b")
	if err := os.MkdirAll(extB, 0o700); err != nil {
		t.Fatal(err)
	}
	movedOriginalA := filepath.Join(t.TempDir(), "moved-original-a")

	var swapped atomic.Bool
	ops := tmpfsMountOps{
		// Matches production linuxTmpfsMountOps() where rmdir is non-nil:
		// orphan subdir & root removal must always use fd-anchored unlinkat(AT_REMOVEDIR).
		rmdir: func(dir string) error {
			t.Errorf("orphan reconciliation must not call path-based ops.rmdir on %s", dir)
			return platformRmdir(dir)
		},
		lstat: func(p string) (os.FileInfo, error) {
			fi, err := os.Lstat(p)
			if err == nil && filepath.Base(p) == "b" && swapped.CompareAndSwap(false, true) {
				if renameErr := os.Rename(dirA, movedOriginalA); renameErr != nil {
					t.Fatalf("rename dirA: %v", renameErr)
				}
				if linkErr := os.Symlink(extA, dirA); linkErr != nil {
					t.Fatalf("symlink dirA -> extA: %v", linkErr)
				}
			}
			return fi, err
		},
		unmount:       func(string, int) error { return nil },
		isBusy:        func(error) bool { return false },
		isGone:        func(error) bool { return false },
		readMountInfo: func() (string, error) { return "", nil },
	}

	err := reconcileOrphanedTmpfsMounts(context.Background(), base, nil, ops, hclog.NewNullLogger())
	if !swapped.Load() {
		t.Fatal("expected ancestor swap hook to fire")
	}
	if !errors.Is(err, errOrphanPermanentRefusal) {
		t.Fatalf("expected permanent refusal on swapped symlink a, got %v", err)
	}
	if _, statErr := os.Stat(extB); statErr != nil {
		t.Fatalf("external directory %s was unexpectedly removed: %v", extB, statErr)
	}
	if _, statErr := os.Stat(filepath.Join(movedOriginalA, "b")); !os.IsNotExist(statErr) {
		t.Fatalf("expected original b removed via fd-anchored unlinkat, stat err=%v", statErr)
	}
	if fi, statErr := os.Lstat(dirA); statErr != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected swapped symlink %s preserved, fi=%v err=%v", dirA, fi, statErr)
	}
}

func TestReconcileSingleOrphanRoot_BaseSwapBeforeFinalRootRmdirUsesParentFD(t *testing.T) {
	base := newTestStagingBase(t)
	rootName := "nomad-nix-tmpfs-base-swap-final"
	stagingRoot := filepath.Join(base, rootName)
	if err := os.MkdirAll(stagingRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stagingRoot, tmpfsOwnerPIDFile), []byte("71717\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	extBase := filepath.Join(t.TempDir(), "external-base")
	extRoot := filepath.Join(extBase, rootName)
	if err := os.MkdirAll(extRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	movedBase := filepath.Join(t.TempDir(), "moved-base")

	var ownerLstats atomic.Int32
	var swapped atomic.Bool
	ops := tmpfsMountOps{
		// Production Linux sets ops.rmdir = platformRmdir; final root removal must
		// still use baseFD-anchored platformRmdirAt and never call ops.rmdir.
		rmdir: func(dir string) error {
			t.Errorf("final orphan root removal must not call path-based ops.rmdir on %s", dir)
			return platformRmdir(dir)
		},
		lstat: func(p string) (os.FileInfo, error) {
			fi, err := os.Lstat(p)
			// Swap the entire base directory to a symlink pointing at extBase right
			// after the pre-unlink finalOwnerFI check (2nd lstat of .owner-pid).
			if err == nil && filepath.Base(p) == tmpfsOwnerPIDFile && ownerLstats.Add(1) == 2 && swapped.CompareAndSwap(false, true) {
				if renameErr := os.Rename(base, movedBase); renameErr != nil {
					t.Fatalf("rename base: %v", renameErr)
				}
				if linkErr := os.Symlink(extBase, base); linkErr != nil {
					t.Fatalf("symlink base -> extBase: %v", linkErr)
				}
			}
			return fi, err
		},
		unmount:       func(string, int) error { return nil },
		isBusy:        func(error) bool { return false },
		isGone:        func(error) bool { return false },
		readMountInfo: func() (string, error) { return "", nil },
	}

	if err := reconcileOrphanedTmpfsMounts(context.Background(), base, nil, ops, hclog.NewNullLogger()); err != nil {
		t.Fatalf("expected baseFD-anchored final removal to succeed on original base, got %v", err)
	}
	if !swapped.Load() {
		t.Fatal("base swap hook never fired")
	}
	if _, statErr := os.Stat(movedBase); statErr != nil {
		t.Fatalf("expected movedBase to exist after swap: %v", statErr)
	}
	// External same-named directory must remain untouched!
	if _, statErr := os.Stat(extRoot); statErr != nil {
		t.Fatalf("external directory %s was unexpectedly removed: %v", extRoot, statErr)
	}
	// Original stagingRoot inside movedBase was safely removed via unlinkat(baseFD, rootName, AT_REMOVEDIR).
	if _, statErr := os.Stat(filepath.Join(movedBase, rootName)); !os.IsNotExist(statErr) {
		t.Fatalf("expected original root removed via parent fd, stat err=%v", statErr)
	}
}

func TestReconcileSingleOrphanRoot_BaseSwappedBeforeInitialRootLookupPreservesExternal(t *testing.T) {
	base := newTestStagingBase(t)
	rootName := "nomad-nix-tmpfs-base-swap-initial"
	stagingRoot := filepath.Join(base, rootName)
	if err := os.MkdirAll(filepath.Join(stagingRoot, "0"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stagingRoot, tmpfsOwnerPIDFile), []byte("72727\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	extBase := filepath.Join(t.TempDir(), "external-base")
	extRoot := filepath.Join(extBase, rootName)
	extChild := filepath.Join(extRoot, "0")
	if err := os.MkdirAll(extChild, 0o700); err != nil {
		t.Fatal(err)
	}
	extMarker := filepath.Join(extRoot, tmpfsOwnerPIDFile)
	if err := os.WriteFile(extMarker, []byte("73737\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	movedBase := filepath.Join(t.TempDir(), "moved-base-initial")

	var swapped atomic.Bool
	ops := tmpfsMountOps{
		lstat: func(p string) (os.FileInfo, error) {
			// Swap canonicalBase to a symlink pointing at extBase right before
			// reconcileSingleOrphanRoot's initial pathRootFI lstat!
			if filepath.Base(p) == rootName && swapped.CompareAndSwap(false, true) {
				if renameErr := os.Rename(base, movedBase); renameErr != nil {
					t.Fatalf("rename base: %v", renameErr)
				}
				if linkErr := os.Symlink(extBase, base); linkErr != nil {
					t.Fatalf("symlink base -> extBase: %v", linkErr)
				}
			}
			return os.Lstat(p)
		},
		unmount:       func(string, int) error { return nil },
		isBusy:        func(error) bool { return false },
		isGone:        func(error) bool { return false },
		readMountInfo: func() (string, error) { return "", nil },
	}

	err := reconcileOrphanedTmpfsMounts(context.Background(), base, nil, ops, hclog.NewNullLogger())
	if !swapped.Load() {
		t.Fatal("initial base swap hook never fired")
	}
	if !errors.Is(err, errOrphanPermanentRefusal) {
		t.Fatalf("expected permanent refusal when base swapped before initial root lookup, got %v", err)
	}
	// External child and marker must remain completely untouched.
	if _, statErr := os.Stat(extChild); statErr != nil {
		t.Fatalf("external child %s was unexpectedly removed: %v", extChild, statErr)
	}
	if _, statErr := os.Stat(extMarker); statErr != nil {
		t.Fatalf("external marker %s was unexpectedly removed: %v", extMarker, statErr)
	}
}

func TestReconcileSingleOrphanRoot_BaseSwappedBeforeDirectCallPreservesExternal(t *testing.T) {
	base := newTestStagingBase(t)
	rootName := "nomad-nix-tmpfs-direct-base-swap"
	stagingRoot := filepath.Join(base, rootName)
	if err := os.MkdirAll(filepath.Join(stagingRoot, "0"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stagingRoot, tmpfsOwnerPIDFile), []byte("74747\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	extBase := filepath.Join(t.TempDir(), "external-base-direct")
	extRoot := filepath.Join(extBase, rootName)
	extChild := filepath.Join(extRoot, "0")
	if err := os.MkdirAll(extChild, 0o700); err != nil {
		t.Fatal(err)
	}
	extMarker := filepath.Join(extRoot, tmpfsOwnerPIDFile)
	if err := os.WriteFile(extMarker, []byte("75757\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	movedBase := filepath.Join(t.TempDir(), "moved-base-direct")

	// Open the verified base descriptor BEFORE swapping base to a symlink,
	// then call reconcileSingleOrphanRoot directly so the swap precedes
	// platformOpenDirAt(baseFD, rootName).
	baseDirFile, err := platformOpenDir(base)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = baseDirFile.Close() }()

	if err := os.Rename(base, movedBase); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(extBase, base); err != nil {
		t.Fatal(err)
	}

	ops := tmpfsMountOps{
		unmount:       func(string, int) error { return nil },
		isBusy:        func(error) bool { return false },
		isGone:        func(error) bool { return false },
		readMountInfo: func() (string, error) { return "", nil },
	}
	_, rErr, pErr := reconcileSingleOrphanRoot(baseDirFile, stagingRoot, ops, hclog.NewNullLogger(), nil)
	if rErr != nil {
		t.Fatalf("expected permanent refusal without retryable error, got rErr=%v", rErr)
	}
	if !errors.Is(pErr, errOrphanPermanentRefusal) {
		t.Fatalf("expected permanent refusal on pre-call base swap, got pErr=%v", pErr)
	}
	if _, statErr := os.Stat(extChild); statErr != nil {
		t.Fatalf("external child %s was unexpectedly removed: %v", extChild, statErr)
	}
	if _, statErr := os.Stat(extMarker); statErr != nil {
		t.Fatalf("external marker %s was unexpectedly removed: %v", extMarker, statErr)
	}
}

func TestReconcileSingleOrphanRoot_RootSwappedDuringSubdirCleanupWithTransientErrorRefusesAndPreserves(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	base := newTestStagingBase(t)
	stagingRoot := filepath.Join(base, "nomad-nix-tmpfs-root-swap-transient")
	child0 := filepath.Join(stagingRoot, "0")
	if err := os.MkdirAll(child0, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stagingRoot, tmpfsOwnerPIDFile), []byte("77777\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	movedOriginalRoot := filepath.Join(t.TempDir(), "moved-original-root")
	var swapped atomic.Bool
	var replacementFI os.FileInfo
	var rmdirChild0Once atomic.Bool

	clock := newFakeReaperClock()
	reaper := newTmpfsReaperWithConfig(ctx, hclog.NewNullLogger(), base, 1*time.Second, 5*time.Second, 1)
	reaper.now = clock.now
	reaper.newTimer = clock.newTimer

	ops := tmpfsMountOps{
		lstat: func(p string) (os.FileInfo, error) {
			fi, err := os.Lstat(p)
			// Swap stagingRoot for a replacement dir WITH a valid unlocked .owner-pid during subdir cleanup.
			if err == nil && filepath.Base(p) == "0" && swapped.CompareAndSwap(false, true) {
				if renameErr := os.Rename(stagingRoot, movedOriginalRoot); renameErr != nil {
					t.Fatalf("rename stagingRoot: %v", renameErr)
				}
				if mkdirErr := os.Mkdir(stagingRoot, 0o700); mkdirErr != nil {
					t.Fatalf("mkdir replacement stagingRoot: %v", mkdirErr)
				}
				if writeErr := os.WriteFile(filepath.Join(stagingRoot, tmpfsOwnerPIDFile), []byte("88888\n"), 0o600); writeErr != nil {
					t.Fatalf("write replacement marker: %v", writeErr)
				}
				var statErr error
				replacementFI, statErr = os.Lstat(stagingRoot)
				if statErr != nil {
					t.Fatalf("lstat replacement stagingRoot: %v", statErr)
				}
			}
			return fi, err
		},
		rmdirAt: func(parentFD int, name string) error {
			// Inject transient EIO on child 0 while root has been swapped.
			if name == "0" && rmdirChild0Once.CompareAndSwap(false, true) {
				return errors.New("injected transient EIO removing child 0")
			}
			return platformRmdirAt(parentFD, name)
		},
		unmount:       func(string, int) error { return nil },
		isBusy:        func(error) bool { return false },
		isGone:        func(error) bool { return false },
		readMountInfo: func() (string, error) { return "", nil },
	}

	err := reconcileOrphanedTmpfsMounts(ctx, base, reaper, ops, hclog.NewNullLogger())
	if !swapped.Load() {
		t.Fatal("root swap hook never fired")
	}
	if !rmdirChild0Once.Load() {
		t.Fatal("transient child 0 rmdirAt fault injection never fired")
	}
	if !errors.Is(err, errOrphanPermanentRefusal) {
		t.Fatalf("expected terminal permanent refusal taking precedence over child EIO, got %v", err)
	}
	if reaper.orphanRescanScheduled() {
		t.Fatal("expected replacement refusal to take terminal precedence and not schedule rescan against replacement")
	}
	curFI, statErr := os.Lstat(stagingRoot)
	if statErr != nil {
		t.Fatalf("replacement directory %s was unexpectedly deleted: %v", stagingRoot, statErr)
	}
	if !os.SameFile(replacementFI, curFI) {
		t.Fatalf("expected replacement directory inode preserved")
	}
	if _, statErr := os.Stat(filepath.Join(stagingRoot, tmpfsOwnerPIDFile)); statErr != nil {
		t.Fatalf("expected replacement marker preserved: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(movedOriginalRoot, tmpfsOwnerPIDFile)); statErr != nil {
		t.Fatalf("expected original marker preserved after refusal: %v", statErr)
	}
}
