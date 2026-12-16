//go:build linux

package nix

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// Linux ST_* flags reported in syscall.Statfs_t.Flags (from <sys/statvfs.h>).
const (
	linuxSTRdOnly = 0x1
	linuxSTNoSuid = 0x2
	linuxSTNoDev  = 0x4
	linuxSTNoExec = 0x8
)

func TestLinuxTmpfsMountOps_ConstantsAndPredicates(t *testing.T) {
	ops := linuxTmpfsMountOps()
	if !ops.isBusy(syscall.EBUSY) {
		t.Fatal("expected EBUSY to match isBusy")
	}
	if ops.isBusy(syscall.EPERM) {
		t.Fatal("expected EPERM not to match isBusy")
	}
	if !ops.isGone(syscall.EINVAL) || !ops.isGone(syscall.ENOENT) {
		t.Fatal("expected EINVAL and ENOENT to match isGone")
	}
	if ops.isGone(syscall.EBUSY) {
		t.Fatal("expected EBUSY not to match isGone")
	}
	if ops.rmdir == nil || ops.tryLockFile == nil || ops.unlockAndClose == nil {
		t.Fatal("expected rmdir and flock helpers to be configured")
	}
	mountInfo, err := ops.readMountInfo()
	if err != nil || mountInfo == "" {
		t.Fatalf("expected non-empty /proc/self/mountinfo, err=%v", err)
	}
}

func TestMountTmpfsMounts_RealLinux(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("real tmpfs mount test requires root")
	}

	specs, err := prepareTmpfsSpecs([]TmpfsConfig{
		{Target: "/tmp", Size: "4m", Mode: "1777"},
		{Target: "/var/ro", Size: "1m", Mode: "0555", ReadOnly: true, NoExec: true},
	}, nil, nil)
	if err != nil {
		t.Fatalf("prepareTmpfsSpecs: %v", err)
	}

	mounts, cleanup, err := mountTmpfsMounts(specs)
	if err != nil {
		t.Fatalf("mountTmpfsMounts: %v", err)
	}
	defer func() {
		if err := cleanup(); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	}()

	if len(mounts) != 2 {
		t.Fatalf("got %d mounts, want 2", len(mounts))
	}

	const tmpfsMagic = 0x01021994
	want := []struct {
		target      string
		sizeBytes   uint64
		mode        os.FileMode
		wantFlags   uint64
		forbidFlags uint64
	}{
		{
			target:      "/tmp",
			sizeBytes:   4 << 20,
			mode:        os.ModeSticky | 0o777,
			wantFlags:   linuxSTNoSuid | linuxSTNoDev,
			forbidFlags: linuxSTNoExec | linuxSTRdOnly,
		},
		{
			target:      "/var/ro",
			sizeBytes:   1 << 20,
			mode:        0o555,
			wantFlags:   linuxSTNoSuid | linuxSTNoDev | linuxSTNoExec | linuxSTRdOnly,
			forbidFlags: 0,
		},
	}

	stagingRoot := filepath.Dir(mounts[0].HostPath)
	if filepath.Dir(stagingRoot) != defaultTmpfsStagingBaseDir() {
		t.Fatalf("stagingRoot %q not inside driver staging base dir %q", stagingRoot, defaultTmpfsStagingBaseDir())
	}
	ownerPIDBytes, err := os.ReadFile(filepath.Join(stagingRoot, tmpfsOwnerPIDFile))
	if err != nil {
		t.Fatalf("read %s: %v", tmpfsOwnerPIDFile, err)
	}
	if strings.TrimSpace(string(ownerPIDBytes)) != strconv.Itoa(os.Getpid()) {
		t.Fatalf("unexpected %s content: %q", tmpfsOwnerPIDFile, string(ownerPIDBytes))
	}
	mountInfoBytes, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		t.Fatalf("read /proc/self/mountinfo: %v", err)
	}
	mountInfo := string(mountInfoBytes)
	assertMountPrivate(t, mountInfo, stagingRoot)

	for i, w := range want {
		m := mounts[i]
		if m.TaskPath != w.target {
			t.Fatalf("mount %d: got target %q want %q", i, m.TaskPath, w.target)
		}
		assertMountPrivate(t, mountInfo, m.HostPath)

		var st syscall.Statfs_t
		if err := syscall.Statfs(m.HostPath, &st); err != nil {
			t.Fatalf("statfs %s: %v", m.HostPath, err)
		}
		if st.Type != tmpfsMagic {
			t.Fatalf("%s: got fs magic %#x, want tmpfs (%#x)", m.HostPath, st.Type, tmpfsMagic)
		}
		if gotSize := st.Blocks * uint64(st.Bsize); gotSize != w.sizeBytes {
			t.Fatalf("%s: got size %d want %d", m.HostPath, gotSize, w.sizeBytes)
		}
		gotFlags := uint64(st.Flags)
		if gotFlags&w.wantFlags != w.wantFlags {
			t.Fatalf("%s: statfs flags %#x missing required %#x", m.HostPath, gotFlags, w.wantFlags)
		}
		if w.forbidFlags != 0 && gotFlags&w.forbidFlags != 0 {
			t.Fatalf("%s: statfs flags %#x has unexpected %#x", m.HostPath, gotFlags, w.forbidFlags)
		}

		fi, err := os.Stat(m.HostPath)
		if err != nil {
			t.Fatalf("stat %s: %v", m.HostPath, err)
		}
		gotMode := fi.Mode() & (os.ModePerm | os.ModeSticky | os.ModeSetuid | os.ModeSetgid)
		if gotMode != w.mode {
			t.Fatalf("%s: got mode %v want %v", m.HostPath, gotMode, w.mode)
		}
	}

	// Verify readonly mount rejects writes.
	if err := os.WriteFile(filepath.Join(mounts[1].HostPath, "probe"), []byte("x"), 0o644); err == nil {
		t.Fatalf("expected write to readonly tmpfs %s to fail", mounts[1].HostPath)
	}

	if err := cleanup(); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if _, err := os.Stat(stagingRoot); !os.IsNotExist(err) {
		t.Fatalf("expected staging root %s to be removed, stat err=%v", stagingRoot, err)
	}
}

func assertMountPrivate(t *testing.T, mountInfo, mountPoint string) {
	t.Helper()
	if err := checkMountInfoPrivate(mountInfo, mountPoint); err != nil {
		t.Fatal(err)
	}
}
