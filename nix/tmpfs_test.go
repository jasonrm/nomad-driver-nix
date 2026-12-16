package nix

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	hclog "github.com/hashicorp/go-hclog"
	"github.com/hashicorp/nomad/helper/pluginutils/hclutils"
	"github.com/hashicorp/nomad/plugins/drivers"
)

var validTmpfsDataRe = regexp.MustCompile(`^mode=[0-7]{4}(,size=([1-9][0-9]*|([1-9][0-9]?|100)%))?$`)

func TestTaskConfig_ParseTmpfsHCL(t *testing.T) {
	parser := hclutils.NewConfigParser(taskConfigSpec)

	var tc TaskConfig
	parser.ParseHCL(t, `config {
		command = "sh"
		tmpfs {
			target = "/tmp"
		}
		tmpfs {
			target   = "/var/cache/app"
			size     = "64m"
			mode     = "0750"
			readonly = true
			noexec   = true
		}
	}`, &tc)

	want := []TmpfsConfig{
		{
			Target: "/tmp",
		},
		{
			Target:   "/var/cache/app",
			Size:     "64m",
			Mode:     "0750",
			ReadOnly: true,
			NoExec:   true,
		},
	}
	if !reflect.DeepEqual(tc.Tmpfs, want) {
		t.Fatalf("decoded tmpfs mismatch:\ngot:  %#v\nwant: %#v", tc.Tmpfs, want)
	}

	// tmpfs must remain allowed even when allow_bind is false.
	dc := &Config{
		AllowBind:      false,
		DefaultModePID: isolationModePrivate,
		DefaultModeIPC: isolationModePrivate,
	}
	if err := tc.validate(dc); err != nil {
		t.Fatalf("expected tmpfs to validate with allow_bind=false, got: %v", err)
	}
	if err := validateTmpfsConfigs(tc.Tmpfs, tc.Bind, tc.BindReadOnly); err != nil {
		t.Fatalf("expected tmpfs configs to validate directly, got: %v", err)
	}
}

func TestTaskConfig_ValidateIgnoresTmpfsOnNonLinux(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("non-Linux behavior test")
	}

	dc := &Config{AllowBind: false}
	tc := TaskConfig{
		Tmpfs: []TmpfsConfig{{Target: "not-absolute", Size: "invalid"}},
	}
	if err := tc.validate(dc); err != nil {
		t.Fatalf("expected non-Linux TaskConfig.validate to ignore Linux-only tmpfs config, got: %v", err)
	}
}

func TestValidateTmpfsConfigs_Boundaries(t *testing.T) {
	cases := []struct {
		name         string
		tmpfs        []TmpfsConfig
		bind         hclutils.MapStrStr
		bindReadOnly hclutils.MapStrStr
		wantErr      string
	}{
		{
			name:    "empty target",
			tmpfs:   []TmpfsConfig{{Target: ""}},
			wantErr: "target is required",
		},
		{
			name:    "relative target",
			tmpfs:   []TmpfsConfig{{Target: "tmp/scratch"}},
			wantErr: "must be an absolute path",
		},
		{
			name:    "root target",
			tmpfs:   []TmpfsConfig{{Target: "/"}},
			wantErr: `target cannot be "/"`,
		},
		{
			name:    "root target with slashes",
			tmpfs:   []TmpfsConfig{{Target: "///"}},
			wantErr: `target cannot be "/"`,
		},
		{
			name:    "reserved /alloc",
			tmpfs:   []TmpfsConfig{{Target: "/alloc"}},
			wantErr: `reserved container path`,
		},
		{
			name:    "reserved /local",
			tmpfs:   []TmpfsConfig{{Target: "/local/"}},
			wantErr: `reserved container path`,
		},
		{
			name:    "reserved /secrets",
			tmpfs:   []TmpfsConfig{{Target: "/secrets"}},
			wantErr: `reserved container path`,
		},
		{
			name:    "reserved /dev",
			tmpfs:   []TmpfsConfig{{Target: "/dev"}},
			wantErr: `reserved container path`,
		},
		{
			name:    "reserved /proc",
			tmpfs:   []TmpfsConfig{{Target: "/proc"}},
			wantErr: `reserved container path`,
		},
		{
			name:    "reserved /proc descendant",
			tmpfs:   []TmpfsConfig{{Target: "/proc/sys"}},
			wantErr: `reserved container path`,
		},
		{
			name:    "reserved /sys",
			tmpfs:   []TmpfsConfig{{Target: "/sys"}},
			wantErr: `reserved container path`,
		},
		{
			name:    "reserved /sys descendant",
			tmpfs:   []TmpfsConfig{{Target: "/sys/fs/cgroup"}},
			wantErr: `reserved container path`,
		},
		{
			name:  "/dev/shm is allowed",
			tmpfs: []TmpfsConfig{{Target: "/dev/shm", Size: "128m"}},
		},
		{
			name:  "/local/cache is allowed",
			tmpfs: []TmpfsConfig{{Target: "/local/cache"}},
		},
		{
			name:    "dotdot segment",
			tmpfs:   []TmpfsConfig{{Target: "/tmp/../etc"}},
			wantErr: `".."`,
		},
		{
			name:    "nul byte in target",
			tmpfs:   []TmpfsConfig{{Target: "/tmp/\x00bad"}},
			wantErr: "NUL",
		},
		{
			name: "duplicate target after cleaning",
			tmpfs: []TmpfsConfig{
				{Target: "/tmp"},
				{Target: "/tmp/"},
			},
			wantErr: `duplicate target "/tmp"`,
		},
		{
			name:    "conflicts with bind mount",
			bind:    hclutils.MapStrStr{"/host/data": "/data/"},
			tmpfs:   []TmpfsConfig{{Target: "/data"}},
			wantErr: `conflicts with bind mount`,
		},
		{
			name:         "conflicts with bind_read_only mount",
			bindReadOnly: hclutils.MapStrStr{"/host/cfg": "/etc/app"},
			tmpfs:        []TmpfsConfig{{Target: "/etc/app/"}},
			wantErr:      `conflicts with bind mount`,
		},
		{
			name: "nested tmpfs beneath readonly tmpfs",
			tmpfs: []TmpfsConfig{
				{Target: "/cache/app"},
				{Target: "/cache", ReadOnly: true},
			},
			wantErr: `cannot be mounted beneath readonly tmpfs "/cache"`,
		},
		{
			name:    "bind mount beneath readonly tmpfs",
			bind:    hclutils.MapStrStr{"/host/sub": "/cache/sub"},
			tmpfs:   []TmpfsConfig{{Target: "/cache", ReadOnly: true}},
			wantErr: `cannot be mounted beneath readonly tmpfs "/cache"`,
		},
		{
			name: "sibling with shared prefix next to readonly tmpfs is allowed",
			tmpfs: []TmpfsConfig{
				{Target: "/cache", ReadOnly: true},
				{Target: "/cache-2"},
			},
		},
		{
			name:    "mode option injection",
			tmpfs:   []TmpfsConfig{{Target: "/tmp", Mode: "1777,uid=0"}},
			wantErr: "invalid mode",
		},
		{
			name:    "mode non-octal digit",
			tmpfs:   []TmpfsConfig{{Target: "/tmp", Mode: "0789"}},
			wantErr: "invalid mode",
		},
		{
			name:    "mode exceeds 7777",
			tmpfs:   []TmpfsConfig{{Target: "/tmp", Mode: "10000"}},
			wantErr: "invalid mode",
		},
		{
			name:    "size zero",
			tmpfs:   []TmpfsConfig{{Target: "/tmp", Size: "0m"}},
			wantErr: "invalid size",
		},
		{
			name:    "size zero percent",
			tmpfs:   []TmpfsConfig{{Target: "/tmp", Size: "0%"}},
			wantErr: "invalid size",
		},
		{
			name:    "size over 100 percent",
			tmpfs:   []TmpfsConfig{{Target: "/tmp", Size: "101%"}},
			wantErr: "percentage",
		},
		{
			name:    "size option injection",
			tmpfs:   []TmpfsConfig{{Target: "/tmp", Size: "64m,uid=0"}},
			wantErr: "invalid size",
		},
		{
			name:    "size overflow",
			tmpfs:   []TmpfsConfig{{Target: "/tmp", Size: "999999999999t"}},
			wantErr: "overflows",
		},
		{
			name:    "size negative",
			tmpfs:   []TmpfsConfig{{Target: "/tmp", Size: "-64m"}},
			wantErr: "invalid size",
		},
		{
			name:    "size with whitespace",
			tmpfs:   []TmpfsConfig{{Target: "/tmp", Size: "64 m"}},
			wantErr: "invalid size",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateTmpfsConfigs(tc.tmpfs, tc.bind, tc.bindReadOnly)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected no error, got %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestMergeExecMounts(t *testing.T) {
	t.Run("parent tmpfs sorts before child bind, volume, and etc mounts and filters nil entries", func(t *testing.T) {
		base := []*drivers.MountConfig{
			nil,
			{HostPath: "/etc/passwd", TaskPath: "/etc/passwd", Readonly: true},
			{HostPath: "/host/sub", TaskPath: "/data/sub", Readonly: false},
			{HostPath: "/nix/store/abc-pkg", TaskPath: "/nix/store/abc-pkg", Readonly: true},
		}
		specs, err := prepareTmpfsSpecs([]TmpfsConfig{
			{Target: "/data"},
			{Target: "/etc"},
		}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := validateTmpfsAgainstMounts(base, specs); err != nil {
			t.Fatalf("validateTmpfsAgainstMounts failed: %v", err)
		}
		tmpfsMounts := []*drivers.MountConfig{
			{HostPath: "/stage/0", TaskPath: "/data"},
			{HostPath: "/stage/1", TaskPath: "/etc"},
		}

		merged := mergeExecMounts(base, tmpfsMounts)
		if len(merged) != 5 {
			t.Fatalf("expected 5 non-nil mounts, got %d: %+v", len(merged), merged)
		}

		idx := make(map[string]int, len(merged))
		for i, m := range merged {
			idx[m.TaskPath] = i
		}
		if idx["/data"] >= idx["/data/sub"] {
			t.Fatalf("expected /data before /data/sub, got order: %+v", merged)
		}
		if idx["/etc"] >= idx["/etc/passwd"] {
			t.Fatalf("expected /etc before /etc/passwd, got order: %+v", merged)
		}
	})

	t.Run("rejects exact conflict with existing container mount", func(t *testing.T) {
		base := []*drivers.MountConfig{
			{HostPath: "/vol/cache", TaskPath: "/var/cache/"},
		}
		specs, err := prepareTmpfsSpecs([]TmpfsConfig{{Target: "/var/cache"}}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := validateTmpfsAgainstMounts(base, specs); err == nil || !strings.Contains(err.Error(), "conflicts with existing container mount") {
			t.Fatalf("expected conflict error, got %v", err)
		}
	})

	t.Run("rejects existing container mount beneath readonly tmpfs", func(t *testing.T) {
		base := []*drivers.MountConfig{
			{HostPath: "/etc/resolv.conf", TaskPath: "/etc/resolv.conf", Readonly: true},
		}
		specs, err := prepareTmpfsSpecs([]TmpfsConfig{{Target: "/etc", ReadOnly: true}}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := validateTmpfsAgainstMounts(base, specs); err == nil || !strings.Contains(err.Error(), "cannot be mounted beneath readonly tmpfs") {
			t.Fatalf("expected readonly ancestor error, got %v", err)
		}
	})
}

// Property: parseTmpfsSize matches exact binary scaling, enforces percentage
// bounds 1..100, rejects overflows, and rejects adversarial/injected strings.
func TestProperty_ParseTmpfsSize(t *testing.T) {
	const seed int64 = 20261215
	rng := rand.New(rand.NewSource(seed))
	t.Logf("seed=%d", seed)

	units := []struct {
		suffixes []string
		mult     uint64
	}{
		{[]string{"", "b", "B"}, 1},
		{[]string{"k", "K", "ki", "Ki", "kb", "KB", "kib", "KiB"}, 1 << 10},
		{[]string{"m", "M", "mi", "Mi", "mb", "MB", "mib", "MiB"}, 1 << 20},
		{[]string{"g", "G", "gi", "Gi", "gb", "GB", "gib", "GiB"}, 1 << 30},
		{[]string{"t", "T", "ti", "Ti", "tb", "TB", "tib", "TiB"}, 1 << 40},
	}

	for i := 0; i < 500; i++ {
		u := units[rng.Intn(len(units))]
		suf := u.suffixes[rng.Intn(len(u.suffixes))]
		maxVal := uint64(math.MaxInt64) / u.mult

		// Valid range
		val := uint64(1) + uint64(rng.Int63n(int64(min(maxVal, 1<<20))))
		got, err := parseTmpfsSize(fmt.Sprintf("%d%s", val, suf))
		if err != nil {
			t.Fatalf("iter %d: unexpected error for %d%s: %v", i, val, suf, err)
		}
		want := fmt.Sprintf("%d", val*u.mult)
		if got != want {
			t.Fatalf("iter %d: %d%s -> got %q want %q", i, val, suf, got, want)
		}

		// Overflow boundary (for units > 1 byte)
		if u.mult > 1 {
			over := maxVal + 1 + uint64(rng.Intn(100))
			if _, err := parseTmpfsSize(fmt.Sprintf("%d%s", over, suf)); err == nil {
				t.Fatalf("iter %d: expected overflow error for %d%s", i, over, suf)
			}
		}
	}

	// Percentage domain: 1..100 valid, 0 and >100 invalid.
	for pct := 0; pct <= 150; pct++ {
		got, err := parseTmpfsSize(fmt.Sprintf("%d%%", pct))
		if pct >= 1 && pct <= 100 {
			if err != nil || got != fmt.Sprintf("%d%%", pct) {
				t.Fatalf("pct=%d: got (%q, %v)", pct, got, err)
			}
		} else if err == nil {
			t.Fatalf("pct=%d: expected error, got %q", pct, got)
		}
	}

	// Adversarial strings must always be rejected.
	adversarial := []string{
		"64m,mode=777", "10m\x00", " 64m", "64m ", "64.5m", "+64m", "-1m",
		"10%%", "10%m", "64mbx", "64MiBB", "NaN", "∞m", "６４m", "1e6",
	}
	for _, s := range adversarial {
		if got, err := parseTmpfsSize(s); err == nil {
			t.Fatalf("expected adversarial size %q to fail, got %q", s, got)
		}
	}
}

// Property: prepareTmpfsSpecs never produces injectable mount options, rejects
// descendants of readonly tmpfs parents, and always yields clean absolute
// targets with ancestors strictly before descendants, independent of permutation.
func TestProperty_PrepareTmpfsSpecs_GrammarAndOrdering(t *testing.T) {
	const seed int64 = 987654321
	rng := rand.New(rand.NewSource(seed))
	t.Logf("seed=%d", seed)

	basePaths := []string{
		"/tmp",
		"/tmp/sub",
		"/tmp/sub/deep",
		"/tmp-2",
		"/var/cache",
		"/var/cache/nginx",
		"/run/app",
		"/a",
		"/a/b",
		"/a/b/c",
	}
	validSizes := []string{"", "4096", "512k", "64m", "1GiB", "25%"}
	validModes := []string{"", "755", "0755", "1777", "01777", "0700", "0"}

	hasReadOnlyAncestor := func(configs []TmpfsConfig) bool {
		cleaned := make([]string, len(configs))
		for i, c := range configs {
			cleaned[i] = path.Clean(c.Target)
		}
		for i, c := range configs {
			if !c.ReadOnly {
				continue
			}
			for j := range configs {
				if i != j && strings.HasPrefix(cleaned[j], cleaned[i]+"/") {
					return true
				}
			}
		}
		return false
	}

	for trial := 0; trial < 300; trial++ {
		n := 1 + rng.Intn(len(basePaths))
		perm := rng.Perm(len(basePaths))[:n]
		configs := make([]TmpfsConfig, n)
		for i, idx := range perm {
			target := basePaths[idx]
			if rng.Intn(2) == 0 {
				target += "/"
			}
			if rng.Intn(3) == 0 {
				target = "/" + target
			}
			configs[i] = TmpfsConfig{
				Target:   target,
				Size:     validSizes[rng.Intn(len(validSizes))],
				Mode:     validModes[rng.Intn(len(validModes))],
				ReadOnly: rng.Intn(2) == 0,
				NoExec:   rng.Intn(2) == 0,
			}
		}

		specs, err := prepareTmpfsSpecs(configs, nil, nil)
		if hasReadOnlyAncestor(configs) {
			if err == nil {
				t.Fatalf("trial %d: expected readonly-ancestor rejection for %+v", trial, configs)
			}
			continue
		}
		if err != nil {
			t.Fatalf("trial %d: unexpected error: %v", trial, err)
		}
		if len(specs) != n {
			t.Fatalf("trial %d: got %d specs, want %d", trial, len(specs), n)
		}

		// Invariant 1: canonical grammar & clean absolute paths.
		for i, s := range specs {
			if !validTmpfsDataRe.MatchString(s.Data) {
				t.Fatalf("trial %d spec %d: data %q violates canonical grammar", trial, i, s.Data)
			}
			if !strings.HasPrefix(s.Target, "/") || s.Target == "/" || path.Clean(s.Target) != s.Target {
				t.Fatalf("trial %d spec %d: non-canonical target %q", trial, i, s.Target)
			}
		}

		// Invariant 2: every ancestor appears strictly before every descendant.
		for i := 0; i < len(specs); i++ {
			for j := i + 1; j < len(specs); j++ {
				if strings.HasPrefix(specs[i].Target, specs[j].Target+"/") {
					t.Fatalf("trial %d: descendant %q appeared before ancestor %q", trial, specs[i].Target, specs[j].Target)
				}
			}
		}

		// Invariant 3: permutation invariance.
		shuffled := make([]TmpfsConfig, len(configs))
		for i, p := range rng.Perm(len(configs)) {
			shuffled[i] = configs[p]
		}
		specs2, err := prepareTmpfsSpecs(shuffled, nil, nil)
		if err != nil {
			t.Fatalf("trial %d shuffled: unexpected error: %v", trial, err)
		}
		if !reflect.DeepEqual(specs, specs2) {
			t.Fatalf("trial %d: order depended on input permutation:\n%#v\nvs\n%#v", trial, specs, specs2)
		}
	}
}

func newTestStagingBase(t *testing.T) string {
	t.Helper()
	parent := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(parent); err == nil {
		parent = resolved
	}
	base := filepath.Join(parent, tmpfsStagingBaseDirName)
	if err := os.Mkdir(base, 0o700); err != nil {
		t.Fatal(err)
	}
	return base
}

// Stateful fault-injection test: private staging root boundary before any child
// tmpfs mount, flag calculation, reverse-order rollback on every failure point,
// EBUSY -> detach fallback, retryable cleanup after transient error, safe
// non-recursive rmdir (never walks into still-populated mount), and idempotence.
func TestMountTmpfsSpecsWithOps_LifecycleAndRollback(t *testing.T) {
	const (
		flagBind    uintptr = 1 << 0
		flagNoSuid  uintptr = 1 << 1
		flagNoDev   uintptr = 1 << 2
		flagNoExec  uintptr = 1 << 3
		flagRdOnly  uintptr = 1 << 4
		flagPrivate uintptr = 1 << 5
		detachFlag  int     = 2
	)
	errBusy := errors.New("device or resource busy")
	errGone := errors.New("not mounted")
	errPerm := errors.New("operation not permitted")

	type mountCall struct {
		source, target, fstype string
		flags                  uintptr
		data                   string
	}
	type unmountCall struct {
		target string
		flags  int
	}

	makeOps := func(
		mountCalls *[]mountCall,
		unmountCalls *[]unmountCall,
		mountHook func(call mountCall) error,
		unmountHook func(call unmountCall) error,
	) tmpfsMountOps {
		return tmpfsMountOps{
			mount: func(source, target, fstype string, flags uintptr, data string) error {
				c := mountCall{source, target, fstype, flags, data}
				*mountCalls = append(*mountCalls, c)
				if mountHook != nil {
					return mountHook(c)
				}
				return nil
			},
			unmount: func(target string, flags int) error {
				c := unmountCall{target, flags}
				*unmountCalls = append(*unmountCalls, c)
				if unmountHook != nil {
					return unmountHook(c)
				}
				return nil
			},
			isBusy:      func(err error) bool { return errors.Is(err, errBusy) },
			isGone:      func(err error) bool { return errors.Is(err, errGone) },
			flagBind:    flagBind,
			flagNoSuid:  flagNoSuid,
			flagNoDev:   flagNoDev,
			flagNoExec:  flagNoExec,
			flagRdOnly:  flagRdOnly,
			flagPrivate: flagPrivate,
			detachFlag:  detachFlag,
			sleep:       func(time.Duration) {},
		}
	}

	specs := []tmpfsMountSpec{
		{Target: "/tmp", Data: "mode=1777", ReadOnly: false, NoExec: false},
		{Target: "/var/cache", Data: "mode=0750,size=67108864", ReadOnly: false, NoExec: true},
		{Target: "/var/empty", Data: "mode=0555", ReadOnly: true, NoExec: true},
	}

	t.Run("private staging root first, flags, detach fallback on EBUSY, and idempotent cleanup", func(t *testing.T) {
		var mCalls []mountCall
		var uCalls []unmountCall
		ops := makeOps(&mCalls, &uCalls, nil, func(c unmountCall) error {
			// Simulate EBUSY on first unmount of child mount #1 to verify MNT_DETACH fallback.
			if strings.HasSuffix(c.target, "/1") && c.flags == 0 {
				return errBusy
			}
			return nil
		})

		base := newTestStagingBase(t)
		mounts, cleanup, err := mountTmpfsSpecsWithOps(base, specs, ops)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(mounts) != len(specs) {
			t.Fatalf("got %d mounts, want %d", len(mounts), len(specs))
		}

		stagingRoot := filepath.Dir(mounts[0].HostPath)

		// .owner-pid must be written inside stagingRoot before mounting.
		ownerData, err := os.ReadFile(filepath.Join(stagingRoot, tmpfsOwnerPIDFile))
		if err != nil {
			t.Fatalf("expected %s to exist inside staging root: %v", tmpfsOwnerPIDFile, err)
		}
		if strings.TrimSpace(string(ownerData)) != strconv.Itoa(os.Getpid()) {
			t.Fatalf("unexpected %s content: %q", tmpfsOwnerPIDFile, string(ownerData))
		}

		// Expect 2 staging-root setup calls (MS_BIND, then MS_PRIVATE) BEFORE
		// any child tmpfs mounts, followed by 1 mount call per tmpfs spec.
		if len(mCalls) != 2+len(specs) {
			t.Fatalf("got %d mount calls, want %d: %+v", len(mCalls), 2+len(specs), mCalls)
		}
		if mCalls[0].source != stagingRoot || mCalls[0].target != stagingRoot || mCalls[0].flags != flagBind {
			t.Fatalf("expected staging root MS_BIND first, got %+v", mCalls[0])
		}
		if mCalls[1].target != stagingRoot || mCalls[1].flags != flagPrivate {
			t.Fatalf("expected staging root MS_PRIVATE second, got %+v", mCalls[1])
		}

		wantFlags := []uintptr{
			flagNoSuid | flagNoDev,
			flagNoSuid | flagNoDev | flagNoExec,
			flagNoSuid | flagNoDev | flagNoExec | flagRdOnly,
		}
		for i, spec := range specs {
			mc := mCalls[2+i]
			if mc.source != "tmpfs" || mc.fstype != "tmpfs" || mc.data != spec.Data || mc.flags != wantFlags[i] {
				t.Fatalf("spec %d tmpfs mount mismatch: got %+v want flags=%b data=%q", i, mc, wantFlags[i], spec.Data)
			}
			if mounts[i].TaskPath != spec.Target || mounts[i].HostPath != mc.target || mounts[i].Readonly || mounts[i].PropagationMode != "private" {
				t.Fatalf("spec %d MountConfig mismatch: %+v", i, mounts[i])
			}
		}

		if err := cleanup(); err != nil {
			t.Fatalf("cleanup failed: %v", err)
		}
		// Expect reverse-order unmount: child 2 (0), child 1 (0 -> EBUSY), child 1 (detach), child 0 (0), stagingRoot (0).
		if len(uCalls) != 5 {
			t.Fatalf("expected 5 unmount calls, got %d: %+v", len(uCalls), uCalls)
		}
		if uCalls[0].target != mounts[2].HostPath || uCalls[0].flags != 0 ||
			uCalls[1].target != mounts[1].HostPath || uCalls[1].flags != 0 ||
			uCalls[2].target != mounts[1].HostPath || uCalls[2].flags != detachFlag ||
			uCalls[3].target != mounts[0].HostPath || uCalls[3].flags != 0 ||
			uCalls[4].target != stagingRoot || uCalls[4].flags != 0 {
			t.Fatalf("unexpected unmount sequence: %+v", uCalls)
		}
		if _, err := os.Stat(stagingRoot); !os.IsNotExist(err) {
			t.Fatalf("expected staging root to be removed, stat err=%v", err)
		}

		// Second cleanup call must be a no-op.
		if err := cleanup(); err != nil {
			t.Fatalf("second cleanup failed: %v", err)
		}
		if len(uCalls) != 5 {
			t.Fatalf("second cleanup issued extra unmount calls: %+v", uCalls)
		}
	})

	t.Run("partial mount failure rolls back mounted dirs and staging root", func(t *testing.T) {
		// 5 mount calls total: 0=root bind, 1=root private, 2=child0, 3=child1, 4=child2.
		for failCallIdx := 0; failCallIdx < 2+len(specs); failCallIdx++ {
			t.Run(fmt.Sprintf("fail_at_mount_call_%d", failCallIdx), func(t *testing.T) {
				var mCalls []mountCall
				var uCalls []unmountCall
				ops := makeOps(&mCalls, &uCalls, func(c mountCall) error {
					if len(mCalls)-1 == failCallIdx {
						return errors.New("injected mount failure")
					}
					return nil
				}, nil)

				base := newTestStagingBase(t)
				_, _, err := mountTmpfsSpecsWithOps(base, specs, ops)
				if err == nil {
					t.Fatalf("expected error at failCallIdx=%d", failCallIdx)
				}

				// failCallIdx 0: root bind failed -> 0 unmounts
				// failCallIdx 1: root private failed -> 1 unmount (root)
				// failCallIdx 2+k: child k failed -> k child unmounts + 1 root unmount
				wantUnmounts := 0
				if failCallIdx >= 1 {
					wantUnmounts = 1 + max(0, failCallIdx-2)
				}
				if len(uCalls) != wantUnmounts {
					t.Fatalf("failCallIdx=%d: got %d rollback unmounts, want %d (%+v)", failCallIdx, len(uCalls), wantUnmounts, uCalls)
				}

				entries, err := os.ReadDir(base)
				if err != nil {
					t.Fatal(err)
				}
				if len(entries) != 0 {
					t.Fatalf("expected staging dir to be removed on rollback, remaining: %v", entries)
				}
			})
		}
	})

	t.Run("transient unmount failure is retryable and completes cleanup", func(t *testing.T) {
		var mCalls []mountCall
		var uCalls []unmountCall
		failOnce := true
		ops := makeOps(&mCalls, &uCalls, nil, func(c unmountCall) error {
			if strings.HasSuffix(c.target, "/1") && failOnce {
				failOnce = false
				return errPerm
			}
			return nil
		})

		base := newTestStagingBase(t)
		mounts, cleanup, err := mountTmpfsSpecsWithOps(base, specs[:2], ops)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		stagingRoot := filepath.Dir(mounts[0].HostPath)

		// .owner-pid must be written inside stagingRoot before mounting.
		ownerData, err := os.ReadFile(filepath.Join(stagingRoot, tmpfsOwnerPIDFile))
		if err != nil {
			t.Fatalf("expected %s to exist inside staging root: %v", tmpfsOwnerPIDFile, err)
		}
		if strings.TrimSpace(string(ownerData)) != strconv.Itoa(os.Getpid()) {
			t.Fatalf("unexpected %s content: %q", tmpfsOwnerPIDFile, string(ownerData))
		}

		// First attempt fails on child 1, succeeds on child 0, preserves stagingRoot and .owner-pid.
		if err := cleanup(); err == nil {
			t.Fatal("expected first cleanup to return transient error")
		}
		if _, err := os.Stat(filepath.Join(stagingRoot, tmpfsOwnerPIDFile)); err != nil {
			t.Fatalf("expected %s to remain while mount cleanup is incomplete: %v", tmpfsOwnerPIDFile, err)
		}
		if _, err := os.Stat(mounts[1].HostPath); err != nil {
			t.Fatalf("expected failed mount dir to remain: %v", err)
		}
		if _, err := os.Stat(mounts[0].HostPath); !os.IsNotExist(err) {
			t.Fatalf("expected succeeded mount dir to be removed, stat err=%v", err)
		}

		// Retry only touches remaining child 1 + stagingRoot and completes cleanly.
		callsBeforeRetry := len(uCalls)
		if err := cleanup(); err != nil {
			t.Fatalf("retry cleanup failed: %v", err)
		}
		retryCalls := uCalls[callsBeforeRetry:]
		if len(retryCalls) != 2 || retryCalls[0].target != mounts[1].HostPath || retryCalls[1].target != stagingRoot {
			t.Fatalf("expected retry to unmount only child 1 and stagingRoot, got %+v", retryCalls)
		}
		if _, err := os.Stat(stagingRoot); !os.IsNotExist(err) {
			t.Fatalf("expected staging root to be removed after retry, stat err=%v", err)
		}
	})

	t.Run("cleanup uses non-recursive rmdir and never deletes files inside mount", func(t *testing.T) {
		var mCalls []mountCall
		var uCalls []unmountCall
		ops := makeOps(&mCalls, &uCalls, nil, func(c unmountCall) error {
			// Simulate EINVAL (isGone) even though files are still present in mountDir.
			return errGone
		})

		base := newTestStagingBase(t)
		mounts, cleanup, err := mountTmpfsSpecsWithOps(base, specs[:1], ops)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		sentinel := filepath.Join(mounts[0].HostPath, "task-data")
		if err := os.WriteFile(sentinel, []byte("precious"), 0o600); err != nil {
			t.Fatal(err)
		}

		if err := cleanup(); err == nil {
			t.Fatal("expected cleanup error when staging mount dir is non-empty")
		}
		data, err := os.ReadFile(sentinel)
		if err != nil || string(data) != "precious" {
			t.Fatalf("cleanup must never recursively delete files inside staging mount: data=%q err=%v", data, err)
		}
	})

	t.Run("setup failure with transient rollback unmount error recovers via retry", func(t *testing.T) {
		var mCalls []mountCall
		var uCalls []unmountCall
		unmountFailOnce := true
		ops := makeOps(&mCalls, &uCalls, func(c mountCall) error {
			// Succeed stagingRoot bind, MS_PRIVATE, and child 0; fail child 1.
			if len(mCalls)-1 == 3 {
				return errors.New("injected child1 mount failure")
			}
			return nil
		}, func(c unmountCall) error {
			// Transient failure on first rollback unmount of child 0.
			if strings.HasSuffix(c.target, "/0") && unmountFailOnce {
				unmountFailOnce = false
				return errPerm
			}
			return nil
		})

		base := newTestStagingBase(t)
		_, _, err := mountTmpfsSpecsWithOps(base, specs[:2], ops)
		if err == nil {
			t.Fatal("expected mount failure")
		}
		if strings.Contains(err.Error(), "cleanup failed") {
			t.Fatalf("expected rollback retry to recover cleanly, got: %v", err)
		}
		entries, err := os.ReadDir(base)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected staging dir to be fully removed after rollback retry, remaining: %v", entries)
		}
	})
}

func checkMountInfoPrivate(mountInfo, mountPoint string) error {
	for _, line := range strings.Split(mountInfo, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 7 || fields[4] != mountPoint {
			continue
		}
		for _, opt := range fields[6:] {
			if opt == "-" {
				return nil
			}
			if strings.HasPrefix(opt, "shared:") ||
				strings.HasPrefix(opt, "master:") ||
				strings.HasPrefix(opt, "propagate_from:") ||
				opt == "unbindable" {
				return fmt.Errorf("mount %q has non-private propagation %q: %s", mountPoint, opt, line)
			}
		}
		return fmt.Errorf("malformed mountinfo line for %q: %s", mountPoint, line)
	}
	return fmt.Errorf("mount %q not found in /proc/self/mountinfo", mountPoint)
}

func TestCheckMountInfoPrivate(t *testing.T) {
	mountInfo := strings.Join([]string{
		"101 25 0:50 / /tmp/stage-private rw,relatime - tmpfs tmpfs rw,mode=1777",
		"102 25 0:51 / /tmp/stage-shared rw,relatime shared:7 - tmpfs tmpfs rw",
		"103 25 0:52 / /tmp/stage-slave rw,relatime master:42 - tmpfs tmpfs rw",
		"104 25 0:53 / /tmp/stage-prop rw,relatime master:42 propagate_from:42 - tmpfs tmpfs rw",
		"105 25 0:54 / /tmp/stage-unbindable rw,relatime unbindable - tmpfs tmpfs rw",
	}, "\n")

	if err := checkMountInfoPrivate(mountInfo, "/tmp/stage-private"); err != nil {
		t.Fatalf("expected private mount to pass, got %v", err)
	}
	for _, mp := range []string{"/tmp/stage-shared", "/tmp/stage-slave", "/tmp/stage-prop", "/tmp/stage-unbindable", "/tmp/missing"} {
		if err := checkMountInfoPrivate(mountInfo, mp); err == nil {
			t.Fatalf("expected %q to fail private propagation check", mp)
		}
	}
}

// mangleMountInfoPath mimics Linux kernel seq_file mangle_path() escaping for
// /proc/self/mountinfo mount point fields.
func mangleMountInfoPath(p string) string {
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		switch p[i] {
		case ' ':
			b.WriteString(`\040`)
		case '\t':
			b.WriteString(`\011`)
		case '\n':
			b.WriteString(`\012`)
		case '\\':
			b.WriteString(`\134`)
		default:
			b.WriteByte(p[i])
		}
	}
	return b.String()
}

// Property: parseMountInfoPoints + findMountsUnder round-trip octal escapes
// (including spaces, tabs, newlines, backslashes, literal \040, UTF-8), enforce
// strict prefix isolation, order descendants strictly before ancestors, preserve
// stacked mount multiplicity, and are independent of mountinfo line permutation
// for distinct paths.
func TestProperty_MountInfoParseAndDeepestFirstOrder(t *testing.T) {
	const seed int64 = 20261216
	rng := rand.New(rand.NewSource(seed))
	t.Logf("seed=%d", seed)

	baseSegments := []string{
		"tmp",
		"my dir",
		"tab\tdir",
		`back\slash`,
		"lit\\040esc",
		"line\nbreak",
		"two  spaces",
		"données",
		"nbsp\u00a0dir",
		"cr\rdir",
	}
	childSegments := []string{
		"0", "1", "2", "10", "sub dir", "deep\tnest", `esc\seg`, "αβγ", "sp\u00a0child", "ret\rchild",
	}
	optionalFields := []string{"", "shared:7", "master:12 propagate_from:12", "unbindable"}

	makeLine := func(id int, mp string) string {
		opt := optionalFields[rng.Intn(len(optionalFields))]
		escaped := mangleMountInfoPath(mp)
		if opt == "" {
			return fmt.Sprintf("%d 25 0:%d / %s rw,relatime - tmpfs tmpfs rw,mode=1777", id, 50+id, escaped)
		}
		return fmt.Sprintf("%d 25 0:%d / %s rw,relatime %s - tmpfs tmpfs rw,mode=1777", id, 50+id, escaped, opt)
	}

	for trial := 0; trial < 200; trial++ {
		baseParts := []string{""}
		for k := 0; k < 1+rng.Intn(3); k++ {
			baseParts = append(baseParts, baseSegments[rng.Intn(len(baseSegments))])
		}
		baseParts = append(baseParts, "nomad-driver-nix-tmpfs", fmt.Sprintf("nomad-nix-tmpfs-%d", trial))
		stagingRoot := path.Clean(strings.Join(baseParts, "/"))

		wantChildren := make(map[string]int)
		wantRootCount := 0
		var lines []string
		var distinctLines []string
		nextID := 100

		// Optionally include stagingRoot itself (0, 1, or 2 stacked mounts).
		rootStacks := rng.Intn(3)
		for s := 0; s < rootStacks; s++ {
			line := makeLine(nextID, stagingRoot)
			nextID++
			lines = append(lines, line)
			if s == 0 {
				distinctLines = append(distinctLines, line)
			}
			wantRootCount++
		}

		// Generate random nested child mounts under stagingRoot (depths 1..4).
		numChildren := 1 + rng.Intn(8)
		seenChild := make(map[string]bool)
		for c := 0; c < numChildren; c++ {
			depth := 1 + rng.Intn(4)
			cur := stagingRoot
			for d := 0; d < depth; d++ {
				cur = path.Clean(cur + "/" + childSegments[rng.Intn(len(childSegments))])
				if rng.Intn(2) == 0 || d == depth-1 {
					line := makeLine(nextID, cur)
					nextID++
					lines = append(lines, line)
					wantChildren[cur]++
					if !seenChild[cur] {
						seenChild[cur] = true
						distinctLines = append(distinctLines, line)
					}
				}
			}
		}

		// Add adversarial non-matching mounts: shared prefix siblings, parent, unrelated, malformed.
		distractors := []string{
			"/",
			path.Dir(stagingRoot),
			stagingRoot + "-sibling",
			stagingRoot + "-sibling/0",
			stagingRoot + "2/nested",
			"/var/lib/nomad/alloc/123",
		}
		for _, d := range distractors {
			line := makeLine(nextID, d)
			nextID++
			lines = append(lines, line)
			distinctLines = append(distinctLines, line)
		}
		lines = append(lines, "", "malformed short line", "10 20 0:1 / /bad rw no-dash-here tmpfs tmpfs rw")

		// Shuffle all lines.
		rng.Shuffle(len(lines), func(i, j int) { lines[i], lines[j] = lines[j], lines[i] })

		points := parseMountInfoPoints(strings.Join(lines, "\n"))
		gotChildren, gotRoots := findMountsUnder(points, stagingRoot)

		// Invariant 1: Exact root count and values.
		if len(gotRoots) != wantRootCount {
			t.Fatalf("trial %d: got %d root mounts, want %d (root=%q got=%q)", trial, len(gotRoots), wantRootCount, stagingRoot, gotRoots)
		}
		for _, r := range gotRoots {
			if r != stagingRoot {
				t.Fatalf("trial %d: root mount %q != stagingRoot %q", trial, r, stagingRoot)
			}
		}

		// Invariant 2: Exact child multiset (round-trip + prefix isolation).
		gotChildCounts := make(map[string]int, len(gotChildren))
		for _, c := range gotChildren {
			gotChildCounts[c]++
		}
		if !reflect.DeepEqual(gotChildCounts, wantChildren) {
			t.Fatalf("trial %d: child mount multiset mismatch\ngot:  %v\nwant: %v\nroot: %q", trial, gotChildCounts, wantChildren, stagingRoot)
		}

		// Invariant 3: Strict deepest-first ordering (no ancestor ever precedes its descendant).
		for i := 0; i < len(gotChildren); i++ {
			for j := i + 1; j < len(gotChildren); j++ {
				if posixPathDepth(gotChildren[i]) < posixPathDepth(gotChildren[j]) {
					t.Fatalf("trial %d: shallower mount %q preceded deeper mount %q", trial, gotChildren[i], gotChildren[j])
				}
				if strings.HasPrefix(gotChildren[j], gotChildren[i]+"/") {
					t.Fatalf("trial %d: ancestor %q appeared before descendant %q", trial, gotChildren[i], gotChildren[j])
				}
			}
		}

		// Invariant 4: Permutation independence for distinct mount points.
		permA := append([]string(nil), distinctLines...)
		permB := append([]string(nil), distinctLines...)
		rng.Shuffle(len(permA), func(i, j int) { permA[i], permA[j] = permA[j], permA[i] })
		rng.Shuffle(len(permB), func(i, j int) { permB[i], permB[j] = permB[j], permB[i] })
		chA, rtA := findMountsUnder(parseMountInfoPoints(strings.Join(permA, "\n")), stagingRoot)
		chB, rtB := findMountsUnder(parseMountInfoPoints(strings.Join(permB, "\n")), stagingRoot)
		if !reflect.DeepEqual(chA, chB) || !reflect.DeepEqual(rtA, rtB) {
			t.Fatalf("trial %d: order depended on input permutation:\nA: %v / %v\nB: %v / %v", trial, chA, rtA, chB, rtB)
		}
	}
}

func TestUnescapeMountInfoPath_EdgeCases(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{in: `/tmp/plain`, want: `/tmp/plain`},
		{in: `/tmp/a\040b\011c\012d\134e`, want: "/tmp/a b\tc\nd\\e"},
		{in: `/tmp/\134040`, want: `/tmp/\040`},
		{in: `/tmp/trailing\`, want: `/tmp/trailing\`},
		{in: `/tmp/short\04`, want: `/tmp/short\04`},
		{in: `/tmp/overflow\400`, want: `/tmp/overflow\400`},
		{in: `/tmp/nonoctal\089`, want: `/tmp/nonoctal\089`},
	}
	for _, tc := range cases {
		if got := unescapeMountInfoPath(tc.in); got != tc.want {
			t.Errorf("unescapeMountInfoPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestParseMountInfoPoints_ASCIISpaceOnly(t *testing.T) {
	pNBSP := "/tmp/nomad-driver-nix-tmpfs/nomad-nix-tmpfs-1/a\u00a0b"
	pCR := "/tmp/nomad-driver-nix-tmpfs/nomad-nix-tmpfs-1/c\rd"
	pBoth := "/tmp/nomad-driver-nix-tmpfs/nomad-nix-tmpfs-1/x\u00a0y\rz"
	mountInfo := strings.Join([]string{
		"101 25 0:50 / " + pNBSP + " rw,relatime - tmpfs tmpfs rw",
		"102 25 0:51 / " + pCR + " rw,relatime - tmpfs tmpfs rw",
		"103 25 0:52 / " + pBoth + " rw,relatime shared:7 - tmpfs tmpfs rw",
	}, "\n")

	got := parseMountInfoPoints(mountInfo)
	want := []string{pNBSP, pCR, pBoth}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseMountInfoPoints split non-ASCII whitespace or CR:\ngot:  %q\nwant: %q", got, want)
	}
}

func TestReconcileOrphanedTmpfsMounts(t *testing.T) {
	const detachFlag = 2
	errBusy := errors.New("device or resource busy")
	errGone := errors.New("not mounted")
	errPerm := errors.New("operation not permitted")

	type unmountCall struct {
		target string
		flags  int
	}

	makeMountLine := func(id int, mp string) string {
		return fmt.Sprintf("%d 25 0:%d / %s rw,relatime - tmpfs tmpfs rw", id, id, mangleMountInfoPath(mp))
	}

	makeOps := func(
		mountInfo string,
		unmountCalls *[]unmountCall,
		unmountHook func(unmountCall) error,
	) tmpfsMountOps {
		return tmpfsMountOps{
			unmount: func(target string, flags int) error {
				c := unmountCall{target: target, flags: flags}
				*unmountCalls = append(*unmountCalls, c)
				if unmountHook != nil {
					return unmountHook(c)
				}
				return nil
			},
			isBusy:        func(err error) bool { return errors.Is(err, errBusy) },
			isGone:        func(err error) bool { return errors.Is(err, errGone) },
			detachFlag:    detachFlag,
			readMountInfo: func() (string, error) { return mountInfo, nil },
		}
	}

	t.Run("sweeps unheld orphan deepest-first with detach fallback, skips flock-locked and active roots, ignores unrelated entries", func(t *testing.T) {
		parent := t.TempDir()
		if resolved, err := filepath.EvalSymlinks(parent); err == nil {
			parent = resolved
		}
		base := filepath.Join(parent, "base with space")
		if err := os.MkdirAll(base, 0o700); err != nil {
			t.Fatal(err)
		}

		// 1. Dead/unheld orphan with nested mounted children, busy child, and unmounted empty child dir.
		deadRoot := filepath.Join(base, "nomad-nix-tmpfs-dead")
		deadChild0 := filepath.Join(deadRoot, "0")
		deadChild0Sub := filepath.Join(deadChild0, "sub")
		deadChild1 := filepath.Join(deadRoot, "1")
		deadChild2Unmounted := filepath.Join(deadRoot, "2")
		for _, dir := range []string{deadChild0Sub, deadChild1, deadChild2Unmounted} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(deadRoot, tmpfsOwnerPIDFile), []byte("424242\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// 2. Live owner holding an exclusive flock on .owner-pid: must remain completely untouched.
		liveRoot := filepath.Join(base, "nomad-nix-tmpfs-live")
		liveChild0 := filepath.Join(liveRoot, "0")
		if err := os.MkdirAll(liveChild0, 0o700); err != nil {
			t.Fatal(err)
		}
		liveLockFile, _, err := createLockedTmpfsOwnerPID(liveRoot, 11111, tmpfsMountOps{})
		if err != nil {
			t.Fatalf("createLockedTmpfsOwnerPID(liveRoot): %v", err)
		}
		t.Cleanup(func() { _ = platformUnlockAndClose(liveLockFile) })

		// 3. Active in-flight stagingRoot tracked on reaper: must remain untouched even without lock.
		activeRoot := filepath.Join(base, "nomad-nix-tmpfs-active")
		activeChild0 := filepath.Join(activeRoot, "0")
		if err := os.MkdirAll(activeChild0, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(activeRoot, tmpfsOwnerPIDFile), []byte("99999\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// 4. Non-matching entries in baseDir (unrelated dir, file, symlink with matching prefix).
		unrelatedDir := filepath.Join(base, "other-dir")
		if err := os.Mkdir(unrelatedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		unrelatedFile := filepath.Join(base, "nomad-nix-tmpfs-not-a-dir")
		if err := os.WriteFile(unrelatedFile, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		symlinkEntry := filepath.Join(base, "nomad-nix-tmpfs-symlink")
		if err := os.Symlink(unrelatedDir, symlinkEntry); err != nil {
			t.Fatal(err)
		}

		mountInfo := strings.Join([]string{
			makeMountLine(101, deadRoot),
			makeMountLine(102, deadChild0),
			makeMountLine(103, deadChild0Sub),
			makeMountLine(104, deadChild1),
			makeMountLine(201, liveRoot),
			makeMountLine(202, liveChild0),
			makeMountLine(301, activeRoot),
			makeMountLine(302, activeChild0),
		}, "\n")

		ctx, cancel := context.WithCancel(context.Background())
		reaper := newTmpfsReaper(ctx, hclog.NewNullLogger(), base)
		defer func() {
			cancel()
			reaper.wait()
		}()
		reaper.trackActive(activeRoot)

		var uCalls []unmountCall
		ops := makeOps(mountInfo, &uCalls, func(c unmountCall) error {
			if c.target == deadChild1 && c.flags == 0 {
				return errBusy
			}
			return nil
		})

		if err := reconcileOrphanedTmpfsMounts(context.Background(), base, reaper, ops, hclog.NewNullLogger()); err != nil {
			t.Fatalf("reconcileOrphanedTmpfsMounts failed: %v", err)
		}

		// Expect exact order: deadChild0Sub (depth+1), deadChild1 (0 -> EBUSY -> detach), deadChild0, deadRoot.
		wantCalls := []unmountCall{
			{target: deadChild0Sub, flags: 0},
			{target: deadChild1, flags: 0},
			{target: deadChild1, flags: detachFlag},
			{target: deadChild0, flags: 0},
			{target: deadRoot, flags: 0},
		}
		if !reflect.DeepEqual(uCalls, wantCalls) {
			t.Fatalf("unmount call sequence mismatch:\ngot:  %+v\nwant: %+v", uCalls, wantCalls)
		}

		if _, err := os.Stat(deadRoot); !os.IsNotExist(err) {
			t.Fatalf("expected deadRoot to be removed, stat err=%v", err)
		}
		for _, keep := range []string{liveRoot, liveChild0, activeRoot, activeChild0, unrelatedDir, unrelatedFile} {
			if _, err := os.Stat(keep); err != nil {
				t.Fatalf("expected %s to remain untouched: %v", keep, err)
			}
		}
		if _, err := os.Lstat(symlinkEntry); err != nil {
			t.Fatalf("expected symlink %s to remain untouched: %v", symlinkEntry, err)
		}
	})

	t.Run("failed child unmount preserves parent, owner-pid, and files while still unmounting sibling", func(t *testing.T) {
		base := newTestStagingBase(t)
		deadRoot := filepath.Join(base, "nomad-nix-tmpfs-partial")
		child0 := filepath.Join(deadRoot, "0")
		child0Sub := filepath.Join(child0, "sub")
		child1 := filepath.Join(deadRoot, "1")
		for _, dir := range []string{child0Sub, child1} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(deadRoot, tmpfsOwnerPIDFile), []byte("44444\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		precious := filepath.Join(child0Sub, "data.bin")
		if err := os.WriteFile(precious, []byte("do-not-delete"), 0o600); err != nil {
			t.Fatal(err)
		}

		mountInfo := strings.Join([]string{
			makeMountLine(101, deadRoot),
			makeMountLine(102, child0),
			makeMountLine(103, child0Sub),
			makeMountLine(104, child1),
		}, "\n")

		var uCalls []unmountCall
		ops := makeOps(mountInfo, &uCalls, func(c unmountCall) error {
			if c.target == child0Sub {
				return errPerm
			}
			return nil
		})

		err := reconcileOrphanedTmpfsMounts(context.Background(), base, nil, ops, hclog.NewNullLogger())
		if err == nil {
			t.Fatal("expected reconciliation error when child unmount fails")
		}

		// child0Sub failed -> ancestor child0 and deadRoot must NOT be unmounted, but sibling child1 IS unmounted.
		wantCalls := []unmountCall{
			{target: child0Sub, flags: 0},
			{target: child1, flags: 0},
		}
		if !reflect.DeepEqual(uCalls, wantCalls) {
			t.Fatalf("unexpected unmount calls:\ngot:  %+v\nwant: %+v", uCalls, wantCalls)
		}

		data, err := os.ReadFile(precious)
		if err != nil || string(data) != "do-not-delete" {
			t.Fatalf("expected file inside failed mount to be preserved: data=%q err=%v", data, err)
		}
		if _, err := os.Stat(filepath.Join(deadRoot, tmpfsOwnerPIDFile)); err != nil {
			t.Fatalf("expected %s to be preserved while mounts remain: %v", tmpfsOwnerPIDFile, err)
		}
	})

	t.Run("non-empty dir after isGone unmount never uses RemoveAll and preserves files and owner-pid", func(t *testing.T) {
		base := newTestStagingBase(t)
		deadRoot := filepath.Join(base, "nomad-nix-tmpfs-nonempty")
		child0 := filepath.Join(deadRoot, "0")
		if err := os.MkdirAll(child0, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(deadRoot, tmpfsOwnerPIDFile), []byte("55555\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		sentinel := filepath.Join(child0, "precious")
		if err := os.WriteFile(sentinel, []byte("keep-me"), 0o600); err != nil {
			t.Fatal(err)
		}

		mountInfo := strings.Join([]string{
			makeMountLine(101, deadRoot),
			makeMountLine(102, child0),
		}, "\n")

		var uCalls []unmountCall
		ops := makeOps(mountInfo, &uCalls, func(c unmountCall) error {
			return errGone
		})

		if err := reconcileOrphanedTmpfsMounts(context.Background(), base, nil, ops, hclog.NewNullLogger()); err == nil {
			t.Fatal("expected error when child directory is non-empty")
		}
		data, err := os.ReadFile(sentinel)
		if err != nil || string(data) != "keep-me" {
			t.Fatalf("expected sentinel file to be preserved: data=%q err=%v", data, err)
		}
		if _, err := os.Stat(filepath.Join(deadRoot, tmpfsOwnerPIDFile)); err != nil {
			t.Fatalf("expected %s to remain when staging root cleanup failed: %v", tmpfsOwnerPIDFile, err)
		}
	})

	t.Run("two reapers in same process after marker publication: Reaper B skips Reaper A locked root and sweeps unlocked same-PID stale root", func(t *testing.T) {
		base := newTestStagingBase(t)
		ctxB, cancelB := context.WithCancel(context.Background())
		reaperA := newTmpfsReaper(context.Background(), hclog.NewNullLogger(), base)
		reaperB := newTmpfsReaper(ctxB, hclog.NewNullLogger(), base)
		defer func() {
			cancelB()
			reaperB.wait()
		}()

		// Reaper A mounts a live staging root with real lifetime-held flock on .owner-pid (writing os.Getpid()).
		mountOps := tmpfsMountOps{
			mount:   func(string, string, string, uintptr, string) error { return nil },
			unmount: func(string, int) error { return nil },
			isBusy:  func(error) bool { return false },
			isGone:  func(error) bool { return false },
		}
		specs := []tmpfsMountSpec{{Target: "/tmp", Data: "mode=1777"}}
		mountsA, cleanupA, err := mountTmpfsSpecsWithReaper(base, specs, mountOps, reaperA)
		if err != nil {
			t.Fatalf("mountTmpfsSpecsWithReaper(reaperA): %v", err)
		}
		t.Cleanup(func() { _ = cleanupA() })
		rootA := filepath.Dir(mountsA[0].HostPath)

		// Stale root from a prior crashed incarnation that happened to share os.Getpid(), with no held flock.
		staleRoot := filepath.Join(base, "nomad-nix-tmpfs-stale-same-pid")
		staleChild0 := filepath.Join(staleRoot, "0")
		if err := os.MkdirAll(staleChild0, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(staleRoot, tmpfsOwnerPIDFile), []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		mountInfo := strings.Join([]string{
			makeMountLine(101, rootA),
			makeMountLine(102, mountsA[0].HostPath),
			makeMountLine(201, staleRoot),
			makeMountLine(202, staleChild0),
		}, "\n")

		// Reaper B has an empty active set in the SAME process.
		var uCalls []unmountCall
		sweepOps := makeOps(mountInfo, &uCalls, nil)
		if err := reconcileOrphanedTmpfsMounts(context.Background(), base, reaperB, sweepOps, hclog.NewNullLogger()); err != nil {
			t.Fatalf("reaperB sweep failed: %v", err)
		}

		wantCalls := []unmountCall{
			{target: staleChild0, flags: 0},
			{target: staleRoot, flags: 0},
		}
		if !reflect.DeepEqual(uCalls, wantCalls) {
			t.Fatalf("unmount calls mismatch:\ngot:  %+v\nwant: %+v", uCalls, wantCalls)
		}
		if _, err := os.Stat(staleRoot); !os.IsNotExist(err) {
			t.Fatalf("expected unlocked stale same-PID root to be swept, stat err=%v", err)
		}
		if _, err := os.Stat(rootA); err != nil {
			t.Fatalf("expected Reaper A's locked live root to remain untouched: %v", err)
		}
		if err := cleanupA(); err != nil {
			t.Fatalf("cleanupA failed after Reaper B sweep: %v", err)
		}
	})

	t.Run("missing, corrupt, oversized, out-of-range, or non-regular owner-pid skips dirs safely without deleting or unmounting", func(t *testing.T) {
		base := newTestStagingBase(t)

		// 1. Missing .owner-pid WITH mount -> skip without unmounting or deleting.
		mountedNoPID := filepath.Join(base, "nomad-nix-tmpfs-mounted-nopid")
		if err := os.Mkdir(mountedNoPID, 0o700); err != nil {
			t.Fatal(err)
		}
		// 2. Missing .owner-pid WITHOUT mount -> skip without deleting (could be another live process mid-init).
		emptyNoPID := filepath.Join(base, "nomad-nix-tmpfs-empty-nopid")
		if err := os.Mkdir(emptyNoPID, 0o700); err != nil {
			t.Fatal(err)
		}
		// 3. Corrupt .owner-pid WITH mount -> skip without unmounting or deleting.
		mountedCorrupt := filepath.Join(base, "nomad-nix-tmpfs-mounted-corrupt")
		if err := os.Mkdir(mountedCorrupt, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(mountedCorrupt, tmpfsOwnerPIDFile), []byte("garbage"), 0o600); err != nil {
			t.Fatal(err)
		}
		// 4. Empty .owner-pid WITHOUT mount -> skip without deleting.
		unmountedCorrupt := filepath.Join(base, "nomad-nix-tmpfs-unmounted-corrupt")
		if err := os.Mkdir(unmountedCorrupt, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(unmountedCorrupt, tmpfsOwnerPIDFile), []byte(""), 0o600); err != nil {
			t.Fatal(err)
		}
		// 5. Oversized marker (>64 bytes with valid numeric prefix + padding + trailing garbage) -> skip.
		oversizedDir := filepath.Join(base, "nomad-nix-tmpfs-oversized-pid")
		if err := os.Mkdir(oversizedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		oversizedContent := "12345" + strings.Repeat(" ", 60) + "garbage\n"
		if err := os.WriteFile(filepath.Join(oversizedDir, tmpfsOwnerPIDFile), []byte(oversizedContent), 0o600); err != nil {
			t.Fatal(err)
		}
		// 6. Out-of-range PID (math.MaxInt32 + 1) -> skip.
		overflowInt32Dir := filepath.Join(base, "nomad-nix-tmpfs-overflow-int32")
		if err := os.Mkdir(overflowInt32Dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(overflowInt32Dir, tmpfsOwnerPIDFile), []byte(strconv.FormatInt(int64(math.MaxInt32)+1, 10)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// 7. Out-of-range PID (math.MaxInt64) -> skip.
		overflowInt64Dir := filepath.Join(base, "nomad-nix-tmpfs-overflow-int64")
		if err := os.Mkdir(overflowInt64Dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(overflowInt64Dir, tmpfsOwnerPIDFile), []byte(strconv.FormatInt(math.MaxInt64, 10)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// 8. Symlink .owner-pid -> skip without following or deleting.
		symlinkPIDDir := filepath.Join(base, "nomad-nix-tmpfs-symlink-pid")
		if err := os.Mkdir(symlinkPIDDir, 0o700); err != nil {
			t.Fatal(err)
		}
		targetFile := filepath.Join(base, "outside-target")
		if err := os.WriteFile(targetFile, []byte("99999\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(targetFile, filepath.Join(symlinkPIDDir, tmpfsOwnerPIDFile)); err != nil {
			t.Fatal(err)
		}

		mountInfo := strings.Join([]string{
			makeMountLine(101, mountedNoPID),
			makeMountLine(102, mountedCorrupt),
			makeMountLine(103, oversizedDir),
			makeMountLine(104, overflowInt32Dir),
			makeMountLine(105, overflowInt64Dir),
		}, "\n")

		var uCalls []unmountCall
		ops := makeOps(mountInfo, &uCalls, nil)
		reaper := newTmpfsReaper(context.Background(), hclog.NewNullLogger(), base)

		err := reconcileOrphanedTmpfsMounts(context.Background(), base, reaper, ops, hclog.NewNullLogger())
		if !errors.Is(err, errOrphanPermanentRefusal) {
			t.Fatalf("expected errOrphanPermanentRefusal for corrupt/oversized/symlink markers, got: %v", err)
		}
		if reaper.orphanRescanScheduled() {
			t.Fatal("invalid markers must not schedule orphan rescan")
		}
		if len(uCalls) != 0 {
			t.Fatalf("must not unmount directories with missing/corrupt/oversized/out-of-range owner pid, got calls: %+v", uCalls)
		}
		for _, keep := range []string{
			mountedNoPID, emptyNoPID, mountedCorrupt, unmountedCorrupt,
			oversizedDir, overflowInt32Dir, overflowInt64Dir, symlinkPIDDir, targetFile,
		} {
			if _, err := os.Stat(keep); err != nil {
				t.Fatalf("expected %s to be preserved: %v", keep, err)
			}
		}
	})

	t.Run("two-reaper concurrency: Reaper B sweep does not delete Reaper A dir during pre-marker window", func(t *testing.T) {
		base := newTestStagingBase(t)
		ctxB, cancelB := context.WithCancel(context.Background())
		reaperA := newTmpfsReaper(context.Background(), hclog.NewNullLogger(), base)
		reaperB := newTmpfsReaper(ctxB, hclog.NewNullLogger(), base)
		defer func() {
			cancelB()
			reaperB.wait()
		}()

		// Reaper A has created its staging dir, before atomically publishing .owner-pid.
		rootA, err := reaperA.createStagingDir(base)
		if err != nil {
			t.Fatalf("reaperA.createStagingDir: %v", err)
		}

		// Reaper B (another live driver process with empty active set) sweeps concurrently.
		var uCalls []unmountCall
		ops := makeOps("", &uCalls, nil)
		if err := reconcileOrphanedTmpfsMounts(context.Background(), base, reaperB, ops, hclog.NewNullLogger()); err != nil {
			t.Fatalf("reaperB sweep failed: %v", err)
		}
		if len(uCalls) != 0 {
			t.Fatalf("unexpected unmount calls: %+v", uCalls)
		}
		if _, err := os.Stat(rootA); err != nil {
			t.Fatalf("reaperB deleted reaperA's freshly created dir %s during pre-marker window: %v", rootA, err)
		}

		// Reaper A can still atomically create + lock .owner-pid and observe no leftover temp files.
		lockF, _, err := createLockedTmpfsOwnerPID(rootA, 88888, tmpfsMountOps{})
		if err != nil {
			t.Fatalf("createLockedTmpfsOwnerPID failed after concurrent sweep: %v", err)
		}
		defer func() { _ = platformUnlockAndClose(lockF) }()
		entries, err := os.ReadDir(rootA)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != tmpfsOwnerPIDFile {
			t.Fatalf("expected only %s inside %s, got %v", tmpfsOwnerPIDFile, rootA, entries)
		}
	})

	t.Run("regular file at former child mountpoint is preserved via rmdir(2) when unmount returns isGone", func(t *testing.T) {
		base := newTestStagingBase(t)
		deadRoot := filepath.Join(base, "nomad-nix-tmpfs-file-at-mp")
		if err := os.Mkdir(deadRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(deadRoot, tmpfsOwnerPIDFile), []byte("55555\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		fileAtMountpoint := filepath.Join(deadRoot, "0")
		if err := os.WriteFile(fileAtMountpoint, []byte("precious-file"), 0o600); err != nil {
			t.Fatal(err)
		}

		mountInfo := strings.Join([]string{
			makeMountLine(101, deadRoot),
			makeMountLine(102, fileAtMountpoint),
		}, "\n")

		var uCalls []unmountCall
		ops := makeOps(mountInfo, &uCalls, func(c unmountCall) error {
			return errGone
		})

		err := reconcileOrphanedTmpfsMounts(context.Background(), base, nil, ops, hclog.NewNullLogger())
		if err == nil {
			t.Fatal("expected rmdir error for regular file at former mountpoint")
		}
		data, readErr := os.ReadFile(fileAtMountpoint)
		if readErr != nil || string(data) != "precious-file" {
			t.Fatalf("regular file at former mountpoint must be preserved: data=%q err=%v", data, readErr)
		}
		if _, err := os.Stat(filepath.Join(deadRoot, tmpfsOwnerPIDFile)); err != nil {
			t.Fatalf("expected %s to remain when child removal refused: %v", tmpfsOwnerPIDFile, err)
		}
	})

	t.Run("marker swapped for symlink during unmount is refused and preserved", func(t *testing.T) {
		base := newTestStagingBase(t)
		deadRoot := filepath.Join(base, "nomad-nix-tmpfs-swapped-marker")
		child0 := filepath.Join(deadRoot, "0")
		if err := os.MkdirAll(child0, 0o700); err != nil {
			t.Fatal(err)
		}
		markerPath := filepath.Join(deadRoot, tmpfsOwnerPIDFile)
		if err := os.WriteFile(markerPath, []byte("55555\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		outsideTarget := filepath.Join(base, "outside-precious")
		if err := os.WriteFile(outsideTarget, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}

		mountInfo := strings.Join([]string{
			makeMountLine(101, deadRoot),
			makeMountLine(102, child0),
		}, "\n")

		var uCalls []unmountCall
		ops := makeOps(mountInfo, &uCalls, func(c unmountCall) error {
			if c.target == child0 {
				// Simulate concurrent replacement of .owner-pid with a symlink while unmounting.
				if err := os.Remove(markerPath); err != nil {
					return err
				}
				if err := os.Symlink(outsideTarget, markerPath); err != nil {
					return err
				}
			}
			return nil
		})

		err := reconcileOrphanedTmpfsMounts(context.Background(), base, nil, ops, hclog.NewNullLogger())
		if err == nil || !strings.Contains(err.Error(), "refusing to unlink replaced owner pid marker") {
			t.Fatalf("expected replaced marker refusal error, got %v", err)
		}
		fi, lstatErr := os.Lstat(markerPath)
		if lstatErr != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("expected swapped symlink marker to remain un-unlinked: fi=%v err=%v", fi, lstatErr)
		}
		if _, err := os.Stat(outsideTarget); err != nil {
			t.Fatalf("expected outside target to remain untouched: %v", err)
		}
	})

	t.Run("reconcileOrphanedTmpfsBases sweeps both fallback temp base and preferred /run base", func(t *testing.T) {
		runParent := t.TempDir()
		if resolved, err := filepath.EvalSymlinks(runParent); err == nil {
			runParent = resolved
		}
		tmpParent := t.TempDir()
		if resolved, err := filepath.EvalSymlinks(tmpParent); err == nil {
			tmpParent = resolved
		}
		runBase := filepath.Join(runParent, "run-base")
		tmpBase := filepath.Join(tmpParent, "tmp-base")
		if err := os.MkdirAll(runBase, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(tmpBase, 0o700); err != nil {
			t.Fatal(err)
		}

		runOrphan := filepath.Join(runBase, "nomad-nix-tmpfs-in-run")
		runChild := filepath.Join(runOrphan, "0")
		if err := os.MkdirAll(runChild, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(runOrphan, tmpfsOwnerPIDFile), []byte("33333\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		tmpOrphan := filepath.Join(tmpBase, "nomad-nix-tmpfs-in-tmp")
		tmpChild := filepath.Join(tmpOrphan, "0")
		if err := os.MkdirAll(tmpChild, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tmpOrphan, tmpfsOwnerPIDFile), []byte("44444\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		mountInfo := strings.Join([]string{
			makeMountLine(101, runOrphan),
			makeMountLine(102, runChild),
			makeMountLine(201, tmpOrphan),
			makeMountLine(202, tmpChild),
		}, "\n")

		var uCalls []unmountCall
		ops := makeOps(mountInfo, &uCalls, nil)

		// Pass duplicates as well to confirm deduplication.
		if err := reconcileOrphanedTmpfsBases(context.Background(), []string{runBase, tmpBase, runBase}, nil, ops, hclog.NewNullLogger()); err != nil {
			t.Fatalf("reconcileOrphanedTmpfsBases failed: %v", err)
		}
		if _, err := os.Stat(runOrphan); !os.IsNotExist(err) {
			t.Fatalf("expected /run orphan to be swept, stat err=%v", err)
		}
		if _, err := os.Stat(tmpOrphan); !os.IsNotExist(err) {
			t.Fatalf("expected /tmp fallback orphan to be swept, stat err=%v", err)
		}
		if len(uCalls) != 4 {
			t.Fatalf("expected 4 unmount calls across both bases, got %d: %+v", len(uCalls), uCalls)
		}
	})

	t.Run("reads mountinfo after acquiring orphan lock so late mounts created before lock release are unmounted", func(t *testing.T) {
		base := newTestStagingBase(t)
		deadRoot := filepath.Join(base, "nomad-nix-tmpfs-late-mount")
		child0 := filepath.Join(deadRoot, "0")
		if err := os.MkdirAll(child0, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(deadRoot, tmpfsOwnerPIDFile), []byte("66666\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Simulate a mount table that initially has only deadRoot + child0 during directory scan;
		// right before tryLockFile succeeds, the dying prior owner adds child1.
		child1 := filepath.Join(deadRoot, "1")
		currentMountInfo := strings.Join([]string{
			makeMountLine(101, deadRoot),
			makeMountLine(102, child0),
		}, "\n")
		var lockAcquired bool
		var uCalls []unmountCall
		ops := tmpfsMountOps{
			unmount: func(target string, flags int) error {
				uCalls = append(uCalls, unmountCall{target: target, flags: flags})
				return nil
			},
			isBusy:     func(err error) bool { return errors.Is(err, errBusy) },
			isGone:     func(err error) bool { return errors.Is(err, errGone) },
			detachFlag: detachFlag,
			tryLockFile: func(f *os.File) (bool, error) {
				// Prior owner creates child1 mount just before releasing lock.
				if err := os.Mkdir(child1, 0o700); err != nil {
					return false, err
				}
				currentMountInfo += "\n" + makeMountLine(103, child1)
				ok, err := platformTryLockFile(f)
				if ok && err == nil {
					lockAcquired = true
				}
				return ok, err
			},
			readMountInfo: func() (string, error) {
				if !lockAcquired {
					t.Fatal("readMountInfo must not be called before orphan lock is acquired")
				}
				return currentMountInfo, nil
			},
		}

		if err := reconcileOrphanedTmpfsMounts(context.Background(), base, nil, ops, hclog.NewNullLogger()); err != nil {
			t.Fatalf("reconcileOrphanedTmpfsMounts failed: %v", err)
		}
		wantCalls := []unmountCall{
			{target: child1, flags: 0},
			{target: child0, flags: 0},
			{target: deadRoot, flags: 0},
		}
		if !reflect.DeepEqual(uCalls, wantCalls) {
			t.Fatalf("expected late child1 mount to be discovered and unmounted:\ngot:  %+v\nwant: %+v", uCalls, wantCalls)
		}
		if _, err := os.Stat(deadRoot); !os.IsNotExist(err) {
			t.Fatalf("expected deadRoot to be removed, stat err=%v", err)
		}
	})

	t.Run("readMountInfo error after acquiring lock preserves owner-pid and returns error", func(t *testing.T) {
		base := newTestStagingBase(t)
		deadRoot := filepath.Join(base, "nomad-nix-tmpfs-mountinfo-err")
		if err := os.Mkdir(deadRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		markerPath := filepath.Join(deadRoot, tmpfsOwnerPIDFile)
		if err := os.WriteFile(markerPath, []byte("77777\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		ops := tmpfsMountOps{
			readMountInfo: func() (string, error) {
				return "", errors.New("proc unavailable")
			},
		}
		if err := reconcileOrphanedTmpfsMounts(context.Background(), base, nil, ops, hclog.NewNullLogger()); err == nil {
			t.Fatal("expected readMountInfo error")
		}
		if _, err := os.Stat(markerPath); err != nil {
			t.Fatalf("expected %s to be preserved on mountinfo failure: %v", tmpfsOwnerPIDFile, err)
		}
	})

	t.Run("failed startup orphan cleanup schedules dedicated rescan independent of maxPending and succeeds on retry", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		base := newTestStagingBase(t)
		// Create 2 failing orphans while maxPending == 1 and live task already holds the 1/1 live slot!
		deadRootA := filepath.Join(base, "nomad-nix-tmpfs-retry-orphan-a")
		childA := filepath.Join(deadRootA, "0")
		deadRootB := filepath.Join(base, "nomad-nix-tmpfs-retry-orphan-b")
		childB := filepath.Join(deadRootB, "0")
		for _, dir := range []string{childA, childB} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(deadRootA, tmpfsOwnerPIDFile), []byte("88881\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(deadRootB, tmpfsOwnerPIDFile), []byte("88882\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		clock := newFakeReaperClock()
		reaper := newTmpfsReaperWithConfig(ctx, hclog.NewNullLogger(), base, 1*time.Second, 5*time.Second, 1)
		reaper.now = clock.now
		reaper.newTimer = clock.newTimer

		// Saturate live maxPending == 1 with an active live task mount!
		liveOps := tmpfsMountOps{
			mount:   func(string, string, string, uintptr, string) error { return nil },
			unmount: func(string, int) error { return nil },
			isBusy:  func(error) bool { return false },
			isGone:  func(error) bool { return false },
		}
		liveMounts, liveCleanup, err := mountTmpfsSpecsWithReaper(base, []tmpfsMountSpec{{Target: "/tmp", Data: "mode=1777"}}, liveOps, reaper)
		if err != nil {
			t.Fatalf("live mount failed: %v", err)
		}
		defer func() { _ = liveCleanup() }()
		liveRoot := filepath.Dir(liveMounts[0].HostPath)

		mountInfo := strings.Join([]string{
			makeMountLine(101, deadRootA),
			makeMountLine(102, childA),
			makeMountLine(201, deadRootB),
			makeMountLine(202, childB),
		}, "\n")

		var failFirst atomic.Bool
		failFirst.Store(true)
		var childAAttempts, childBAttempts atomic.Int32
		ops := tmpfsMountOps{
			unmount: func(target string, flags int) error {
				if target == childA {
					childAAttempts.Add(1)
					if failFirst.Load() {
						return errPerm
					}
				}
				if target == childB {
					childBAttempts.Add(1)
					if failFirst.Load() {
						return errPerm
					}
				}
				return nil
			},
			isBusy:        func(err error) bool { return errors.Is(err, errBusy) },
			isGone:        func(err error) bool { return errors.Is(err, errGone) },
			detachFlag:    detachFlag,
			readMountInfo: func() (string, error) { return mountInfo, nil },
		}

		if err := reconcileOrphanedTmpfsMounts(ctx, base, reaper, ops, hclog.NewNullLogger()); err == nil {
			t.Fatal("expected initial orphan sweep to report transient unmount failure")
		}
		// Live pending queue stays untouched (0), while dedicated orphan rescan slot is scheduled.
		if got := reaper.pendingCount(); got != 0 {
			t.Fatalf("orphan rescan must not consume live pending queue: got pending=%d", got)
		}
		if !reaper.orphanRescanScheduled() {
			t.Fatal("expected dedicated orphan rescan to be scheduled even with maxPending==1 saturated")
		}

		// Clear transient failure and fire rescan timer: both orphans clean up while liveRoot stays intact.
		failFirst.Store(false)
		if wait := clock.awaitAndFire(t); wait != 1*time.Second {
			t.Fatalf("expected 1s retry backoff, got %v", wait)
		}
		done := make(chan struct{})
		go func() {
			reaper.wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("reaper worker did not drain orphan rescan")
		}

		if reaper.orphanRescanScheduled() {
			t.Fatal("expected orphan rescan to clear after succeeding")
		}
		for _, dead := range []string{deadRootA, deadRootB} {
			if _, err := os.Stat(dead); !os.IsNotExist(err) {
				t.Fatalf("expected orphan root %s to be removed after rescan, stat err=%v", dead, err)
			}
		}
		if _, err := os.Stat(liveRoot); err != nil {
			t.Fatalf("expected live root to remain untouched: %v", err)
		}
		if childAAttempts.Load() != 2 || childBAttempts.Load() != 2 {
			t.Fatalf("expected 2 attempts per orphan child, got A=%d B=%d", childAAttempts.Load(), childBAttempts.Load())
		}
	})

	t.Run("permanent refusal does not schedule rescan, while sustained transient failures (>10) recover at capped backoff without consuming maxPending", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// 1. Permanent refusal (unexpected regular file in orphan root): must NOT schedule rescan.
		basePerm := newTestStagingBase(t)
		permRoot := filepath.Join(basePerm, "nomad-nix-tmpfs-perm-refusal")
		if err := os.Mkdir(permRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(permRoot, tmpfsOwnerPIDFile), []byte("91919\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(permRoot, "unexpected.txt"), []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		reaperPerm := newTmpfsReaperWithConfig(ctx, hclog.NewNullLogger(), basePerm, 1*time.Second, 5*time.Second, 1)
		opsPerm := makeOps("", new([]unmountCall), nil)
		err := reconcileOrphanedTmpfsMounts(ctx, basePerm, reaperPerm, opsPerm, hclog.NewNullLogger())
		if !errors.Is(err, errOrphanPermanentRefusal) {
			t.Fatalf("expected errOrphanPermanentRefusal, got %v", err)
		}
		if reaperPerm.orphanRescanScheduled() || reaperPerm.isRunning() {
			t.Fatal("permanent refusal must not schedule orphan rescan")
		}

		// 2. Sustained transient failures (>10: 6 readMountInfo failures + 6 unmount failures, recovering on attempt 13).
		baseLong := newTestStagingBase(t)
		longRoot := filepath.Join(baseLong, "nomad-nix-tmpfs-long-transient")
		longChild := filepath.Join(longRoot, "0")
		if err := os.MkdirAll(longChild, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(longRoot, tmpfsOwnerPIDFile), []byte("92929\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		clock := newFakeReaperClock()
		reaperLong := newTmpfsReaperWithConfig(ctx, hclog.NewNullLogger(), baseLong, 1*time.Second, 8*time.Second, 1)
		reaperLong.now = clock.now
		reaperLong.newTimer = clock.newTimer

		mountInfo := strings.Join([]string{makeMountLine(1, longRoot), makeMountLine(2, longChild)}, "\n")
		var readAttempts, childUnmountAttempts atomic.Int32
		opsLong := tmpfsMountOps{
			unmount: func(target string, flags int) error {
				if target == longChild && childUnmountAttempts.Add(1) <= 6 {
					return errPerm
				}
				return nil
			},
			isBusy:     func(err error) bool { return errors.Is(err, errBusy) },
			isGone:     func(err error) bool { return errors.Is(err, errGone) },
			detachFlag: detachFlag,
			readMountInfo: func() (string, error) {
				if readAttempts.Add(1) <= 6 {
					return "", errors.New("transient procfs read error")
				}
				return mountInfo, nil
			},
		}

		// Initial sweep fails (failure #1 of 12).
		if err := reconcileOrphanedTmpfsMounts(ctx, baseLong, reaperLong, opsLong, hclog.NewNullLogger()); err == nil {
			t.Fatal("expected initial transient readMountInfo error")
		}
		// Must not consume the live maxPending==1 admission slot!
		if reaperLong.pendingCount() != 0 {
			t.Fatalf("expected 0 live pending slots consumed, got %d", reaperLong.pendingCount())
		}
		liveMounts, liveCleanup, err := mountTmpfsSpecsWithReaper(baseLong, []tmpfsMountSpec{{Target: "/tmp", Data: "mode=1777"}}, tmpfsMountOps{
			mount:   func(string, string, string, uintptr, string) error { return nil },
			unmount: func(string, int) error { return nil },
			isBusy:  func(error) bool { return false },
			isGone:  func(error) bool { return false },
		}, reaperLong)
		if err != nil {
			t.Fatalf("live mount at maxPending==1 must not be starved by pending orphan rescan: %v", err)
		}
		if err := liveCleanup(); err != nil {
			t.Fatalf("liveCleanup failed: %v", err)
		}
		_ = liveMounts

		// Drive 12 background retries (failures #2..12 + recovery on attempt 13), verifying capped backoff.
		var gotWaits []time.Duration
		for i := 0; i < 12; i++ {
			gotWaits = append(gotWaits, clock.awaitAndFire(t))
		}
		wantWaits := []time.Duration{
			1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second,
			8 * time.Second, 8 * time.Second, 8 * time.Second, 8 * time.Second,
			8 * time.Second, 8 * time.Second, 8 * time.Second, 8 * time.Second,
		}
		if !reflect.DeepEqual(gotWaits, wantWaits) {
			t.Fatalf("capped backoff sequence mismatch:\ngot:  %v\nwant: %v", gotWaits, wantWaits)
		}
		reaperLong.wait()

		if reaperLong.orphanRescanScheduled() || reaperLong.isRunning() {
			t.Fatal("expected orphan rescan to finish cleanly after recovery on attempt 13")
		}
		if _, err := os.Stat(longRoot); !os.IsNotExist(err) {
			t.Fatalf("expected longRoot to be removed after attempt 13 recovery, stat err=%v", err)
		}
		if readAttempts.Load() != 13 || childUnmountAttempts.Load() != 7 {
			t.Fatalf("unexpected attempt counts: reads=%d childUnmounts=%d (want 13, 7)", readAttempts.Load(), childUnmountAttempts.Load())
		}

		// 3. Cancellation while orphan rescan is pending exits cleanly and stops timer without logging success.
		ctxCancel, cancelOrphan := context.WithCancel(context.Background())
		baseCancel := newTestStagingBase(t)
		cancelRoot := filepath.Join(baseCancel, "nomad-nix-tmpfs-cancel-orphan")
		if err := os.Mkdir(cancelRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cancelRoot, tmpfsOwnerPIDFile), []byte("93939\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var cancelLogs bytes.Buffer
		cancelLogger := hclog.New(&hclog.LoggerOptions{Level: hclog.Info, Output: &cancelLogs})
		cancelClock := newFakeReaperClock()
		reaperCancel := newTmpfsReaperWithConfig(ctxCancel, cancelLogger, baseCancel, 1*time.Second, 30*time.Second, 1)
		reaperCancel.now = cancelClock.now
		reaperCancel.newTimer = cancelClock.newTimer
		opsCancel := tmpfsMountOps{
			readMountInfo: func() (string, error) { return "", errors.New("still unavailable") },
		}
		if err := reconcileOrphanedTmpfsMounts(ctxCancel, baseCancel, reaperCancel, opsCancel, cancelLogger); err == nil {
			t.Fatal("expected initial error")
		}
		ft := cancelClock.awaitTimer(t)
		cancelOrphan()
		reaperCancel.wait()
		if !ft.stopped.Load() || reaperCancel.isRunning() {
			t.Fatalf("expected timer stopped and worker exited on cancel (stopped=%v running=%v)", ft.stopped.Load(), reaperCancel.isRunning())
		}
		if strings.Contains(cancelLogs.String(), "rescan succeeded") {
			t.Fatalf("must not log rescan succeeded on shutdown cancel:\n%s", cancelLogs.String())
		}
	})

	t.Run("mixed siblings: permanently refused root is skipped on sibling retry without re-touching replaced marker", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		base := newTestStagingBase(t)
		rootA := filepath.Join(base, "nomad-nix-tmpfs-sibling-a-refused")
		childA := filepath.Join(rootA, "0")
		rootB := filepath.Join(base, "nomad-nix-tmpfs-sibling-b-retry")
		childB := filepath.Join(rootB, "0")
		for _, dir := range []string{childA, childB} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		markerA := filepath.Join(rootA, tmpfsOwnerPIDFile)
		if err := os.WriteFile(markerA, []byte("51511\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(rootB, tmpfsOwnerPIDFile), []byte("51512\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		outsideTarget := filepath.Join(t.TempDir(), "outside-marker-target")
		if err := os.WriteFile(outsideTarget, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}

		clock := newFakeReaperClock()
		reaper := newTmpfsReaperWithConfig(ctx, hclog.NewNullLogger(), base, 1*time.Second, 5*time.Second, 1)
		reaper.now = clock.now
		reaper.newTimer = clock.newTimer

		mountInfo := strings.Join([]string{
			makeMountLine(101, rootA),
			makeMountLine(102, childA),
			makeMountLine(201, rootB),
			makeMountLine(202, childB),
		}, "\n")

		var childAAttempts, childBAttempts atomic.Int32
		ops := tmpfsMountOps{
			unmount: func(target string, flags int) error {
				if target == childA {
					if childAAttempts.Add(1) == 1 {
						// Replace markerA with a symlink during initial unmount -> permanent refusal.
						if err := os.Remove(markerA); err != nil {
							return err
						}
						if err := os.Symlink(outsideTarget, markerA); err != nil {
							return err
						}
					}
					return nil
				}
				if target == childB && childBAttempts.Add(1) == 1 {
					return errPerm
				}
				return nil
			},
			isBusy:        func(err error) bool { return errors.Is(err, errBusy) },
			isGone:        func(err error) bool { return errors.Is(err, errGone) },
			detachFlag:    detachFlag,
			readMountInfo: func() (string, error) { return mountInfo, nil },
		}

		if err := reconcileOrphanedTmpfsMounts(ctx, base, reaper, ops, hclog.NewNullLogger()); err == nil {
			t.Fatal("expected combined error from rootA refusal and rootB transient failure")
		}
		if !reaper.orphanRescanScheduled() {
			t.Fatal("expected rescan scheduled for transient rootB failure")
		}

		clock.awaitAndFire(t)
		reaper.wait()

		if _, err := os.Stat(rootB); !os.IsNotExist(err) {
			t.Fatalf("expected rootB to be cleaned up on retry, stat err=%v", err)
		}
		if fi, err := os.Lstat(markerA); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("expected rootA replaced symlink marker to remain untouched: fi=%v err=%v", fi, err)
		}
		if got := childAAttempts.Load(); got != 1 {
			t.Fatalf("expected permanently refused rootA not to be retried on rescan, got %d childA unmount calls", got)
		}
		if got := childBAttempts.Load(); got != 2 {
			t.Fatalf("expected rootB to retry once and succeed, got %d childB unmount calls", got)
		}
	})

	t.Run("mid-sweep symlink swap during readMountInfo aborts with zero unmounts outside original root", func(t *testing.T) {
		base := newTestStagingBase(t)
		deadRoot := filepath.Join(base, "nomad-nix-tmpfs-midsweep-swap")
		child0 := filepath.Join(deadRoot, "0")
		if err := os.MkdirAll(child0, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(deadRoot, tmpfsOwnerPIDFile), []byte("73737\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		outsideDir := filepath.Join(t.TempDir(), "outside-mounted")
		outsideChild := filepath.Join(outsideDir, "0")
		if err := os.MkdirAll(outsideChild, 0o700); err != nil {
			t.Fatal(err)
		}
		movedAside := filepath.Join(t.TempDir(), "moved-aside")

		var uCalls []unmountCall
		mountInfo := strings.Join([]string{
			makeMountLine(101, deadRoot),
			makeMountLine(102, child0),
			makeMountLine(201, outsideDir),
			makeMountLine(202, outsideChild),
		}, "\n")
		ops := tmpfsMountOps{
			unmount: func(target string, flags int) error {
				uCalls = append(uCalls, unmountCall{target: target, flags: flags})
				return nil
			},
			isBusy:     func(err error) bool { return errors.Is(err, errBusy) },
			isGone:     func(err error) bool { return errors.Is(err, errGone) },
			detachFlag: detachFlag,
			readMountInfo: func() (string, error) {
				// Swap deadRoot for a symlink to outsideDir mid-sweep (after lock acquired, before unmount).
				if err := os.Rename(deadRoot, movedAside); err != nil {
					return "", err
				}
				if err := os.Symlink(outsideDir, deadRoot); err != nil {
					return "", err
				}
				return mountInfo, nil
			},
		}

		err := reconcileOrphanedTmpfsMounts(context.Background(), base, nil, ops, hclog.NewNullLogger())
		if !errors.Is(err, errOrphanPermanentRefusal) {
			t.Fatalf("expected errOrphanPermanentRefusal on mid-sweep symlink swap, got %v", err)
		}
		if len(uCalls) != 0 {
			t.Fatalf("mid-sweep symlink swap must abort before any unmount, got calls: %+v", uCalls)
		}
		if _, err := os.Stat(outsideChild); err != nil {
			t.Fatalf("outside mounted directory must remain untouched: %v", err)
		}
	})

	t.Run("final unmount hook swapping stagingRoot to symlink preserves outside child dir", func(t *testing.T) {
		base := newTestStagingBase(t)
		deadRoot := filepath.Join(base, "nomad-nix-tmpfs-postunmount-swap")
		child0 := filepath.Join(deadRoot, "0")
		if err := os.MkdirAll(child0, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(deadRoot, tmpfsOwnerPIDFile), []byte("75757\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		outsideDir := filepath.Join(t.TempDir(), "outside-postunmount")
		outsideEmptyChild := filepath.Join(outsideDir, "0")
		if err := os.MkdirAll(outsideEmptyChild, 0o700); err != nil {
			t.Fatal(err)
		}
		movedAside := filepath.Join(t.TempDir(), "moved-aside-postunmount")

		mountInfo := strings.Join([]string{
			makeMountLine(101, deadRoot),
			makeMountLine(102, child0),
		}, "\n")
		var uCalls []unmountCall
		ops := makeOps(mountInfo, &uCalls, func(c unmountCall) error {
			if c.target == deadRoot {
				// Final root unmount hook swaps deadRoot for a symlink to outsideDir!
				if err := os.Rename(deadRoot, movedAside); err != nil {
					return err
				}
				if err := os.Symlink(outsideDir, deadRoot); err != nil {
					return err
				}
			}
			return nil
		})

		err := reconcileOrphanedTmpfsMounts(context.Background(), base, nil, ops, hclog.NewNullLogger())
		if !errors.Is(err, errOrphanPermanentRefusal) {
			t.Fatalf("expected errOrphanPermanentRefusal after post-unmount symlink swap, got %v", err)
		}
		if _, err := os.Stat(outsideEmptyChild); err != nil {
			t.Fatalf("outside empty child dir must remain untouched after post-unmount swap: %v", err)
		}
		if fi, err := os.Lstat(deadRoot); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symlink at deadRoot must not be unlinked: fi=%v err=%v", fi, err)
		}
	})

	t.Run("final unmount hook swapping stagingRoot for new directory with moved owner-pid refuses and preserves child dirs", func(t *testing.T) {
		base := newTestStagingBase(t)
		deadRoot := filepath.Join(base, "nomad-nix-tmpfs-dir-swap")
		child0 := filepath.Join(deadRoot, "0")
		if err := os.MkdirAll(child0, 0o700); err != nil {
			t.Fatal(err)
		}
		markerPath := filepath.Join(deadRoot, tmpfsOwnerPIDFile)
		if err := os.WriteFile(markerPath, []byte("75758\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		movedAside := filepath.Join(t.TempDir(), "moved-aside-dir-swap")

		mountInfo := strings.Join([]string{
			makeMountLine(101, deadRoot),
			makeMountLine(102, child0),
		}, "\n")
		var uCalls []unmountCall
		ops := makeOps(mountInfo, &uCalls, func(c unmountCall) error {
			if c.target == deadRoot {
				// Replace deadRoot with a brand-new directory inode and move the original
				// .owner-pid inode into it, along with an empty child directory.
				if err := os.Rename(deadRoot, movedAside); err != nil {
					return err
				}
				if err := os.Mkdir(deadRoot, 0o700); err != nil {
					return err
				}
				if err := os.Mkdir(filepath.Join(deadRoot, "0"), 0o700); err != nil {
					return err
				}
				if err := os.Rename(filepath.Join(movedAside, tmpfsOwnerPIDFile), markerPath); err != nil {
					return err
				}
			}
			return nil
		})

		err := reconcileOrphanedTmpfsMounts(context.Background(), base, nil, ops, hclog.NewNullLogger())
		if !errors.Is(err, errOrphanPermanentRefusal) {
			t.Fatalf("expected errOrphanPermanentRefusal when stagingRoot replaced by new dir inode, got %v", err)
		}
		if _, err := os.Stat(filepath.Join(deadRoot, "0")); err != nil {
			t.Fatalf("replacement directory child dir must remain untouched: %v", err)
		}
		if _, err := os.Stat(markerPath); err != nil {
			t.Fatalf("moved owner-pid in replacement directory must not be unlinked: %v", err)
		}
	})

	t.Run("relative baseDir matches absolute mountinfo entries and reconciles cleanly", func(t *testing.T) {
		parent := t.TempDir()
		absBase := filepath.Join(parent, tmpfsStagingBaseDirName)
		if err := os.Mkdir(absBase, 0o700); err != nil {
			t.Fatal(err)
		}
		deadRootAbs := filepath.Join(absBase, "nomad-nix-tmpfs-rel")
		childAbs := filepath.Join(deadRootAbs, "0")
		if err := os.MkdirAll(childAbs, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(deadRootAbs, tmpfsOwnerPIDFile), []byte("75759\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Use EvalSymlinks on parent so mountinfo has the real absolute kernel path.
		resolvedBase, err := filepath.EvalSymlinks(absBase)
		if err != nil {
			t.Fatal(err)
		}
		resolvedRoot := filepath.Join(resolvedBase, "nomad-nix-tmpfs-rel")
		resolvedChild := filepath.Join(resolvedRoot, "0")
		mountInfo := strings.Join([]string{
			makeMountLine(101, resolvedRoot),
			makeMountLine(102, resolvedChild),
		}, "\n")

		origWD, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(parent); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWD) })

		var uCalls []unmountCall
		ops := makeOps(mountInfo, &uCalls, nil)
		if err := reconcileOrphanedTmpfsMounts(context.Background(), filepath.Join(".", tmpfsStagingBaseDirName), nil, ops, hclog.NewNullLogger()); err != nil {
			t.Fatalf("relative baseDir reconciliation failed: %v", err)
		}
		wantCalls := []unmountCall{
			{target: resolvedChild, flags: 0},
			{target: resolvedRoot, flags: 0},
		}
		if !reflect.DeepEqual(uCalls, wantCalls) {
			t.Fatalf("expected absolute mountinfo paths unmounted from relative baseDir:\ngot:  %+v\nwant: %+v", uCalls, wantCalls)
		}
		if _, err := os.Stat(deadRootAbs); !os.IsNotExist(err) {
			t.Fatalf("expected deadRootAbs to be removed, stat err=%v", err)
		}
	})

	t.Run("corrupt marker sibling is opened only once while transiently failing sibling retries and succeeds", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		base := newTestStagingBase(t)
		corruptRoot := filepath.Join(base, "nomad-nix-tmpfs-corrupt-sibling")
		if err := os.Mkdir(corruptRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		corruptMarker := filepath.Join(corruptRoot, tmpfsOwnerPIDFile)
		if err := os.WriteFile(corruptMarker, []byte("not-a-pid\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		retryRoot := filepath.Join(base, "nomad-nix-tmpfs-retry-sibling")
		retryChild := filepath.Join(retryRoot, "0")
		if err := os.MkdirAll(retryChild, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(retryRoot, tmpfsOwnerPIDFile), []byte("76767\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		clock := newFakeReaperClock()
		reaper := newTmpfsReaperWithConfig(ctx, hclog.NewNullLogger(), base, 1*time.Second, 5*time.Second, 1)
		reaper.now = clock.now
		reaper.newTimer = clock.newTimer

		mountInfo := strings.Join([]string{
			makeMountLine(101, retryRoot),
			makeMountLine(102, retryChild),
		}, "\n")
		var corruptOpens, retryChildAttempts atomic.Int32
		ops := tmpfsMountOps{
			unmount: func(target string, flags int) error {
				if target == retryChild && retryChildAttempts.Add(1) == 1 {
					return errPerm
				}
				return nil
			},
			isBusy:     func(err error) bool { return errors.Is(err, errBusy) },
			isGone:     func(err error) bool { return errors.Is(err, errGone) },
			detachFlag: detachFlag,
			openOwnerPIDReadOnly: func(p string) (*os.File, error) {
				if strings.HasSuffix(p, "/"+filepath.Base(corruptRoot)+"/"+tmpfsOwnerPIDFile) {
					corruptOpens.Add(1)
				}
				return platformOpenOwnerPIDReadOnly(p)
			},
			readMountInfo: func() (string, error) { return mountInfo, nil },
		}

		if err := reconcileOrphanedTmpfsMounts(ctx, base, reaper, ops, hclog.NewNullLogger()); err == nil {
			t.Fatal("expected combined error from corrupt sibling and transient retry sibling")
		}
		if !reaper.orphanRescanScheduled() {
			t.Fatal("expected rescan scheduled for transient retry sibling")
		}

		clock.awaitAndFire(t)
		reaper.wait()

		if _, err := os.Stat(retryRoot); !os.IsNotExist(err) {
			t.Fatalf("expected retryRoot to be cleaned up on retry, stat err=%v", err)
		}
		if _, err := os.Stat(corruptRoot); err != nil {
			t.Fatalf("expected corruptRoot to remain untouched: %v", err)
		}
		if got := corruptOpens.Load(); got != 1 {
			t.Fatalf("expected corrupt marker to be opened exactly once across rescan, got %d", got)
		}
		if got := retryChildAttempts.Load(); got != 2 {
			t.Fatalf("expected 2 unmount attempts on retryChild, got %d", got)
		}
	})

	t.Run("one-shot transient base Lstat error triggers rescan and succeeds on retry", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		base := newTestStagingBase(t)
		deadRoot := filepath.Join(base, "nomad-nix-tmpfs-lstat-retry")
		child0 := filepath.Join(deadRoot, "0")
		if err := os.MkdirAll(child0, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(deadRoot, tmpfsOwnerPIDFile), []byte("74747\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		clock := newFakeReaperClock()
		reaper := newTmpfsReaperWithConfig(ctx, hclog.NewNullLogger(), base, 1*time.Second, 5*time.Second, 1)
		reaper.now = clock.now
		reaper.newTimer = clock.newTimer

		var lstatAttempts atomic.Int32
		mountInfo := strings.Join([]string{
			makeMountLine(101, deadRoot),
			makeMountLine(102, child0),
		}, "\n")
		ops := tmpfsMountOps{
			unmount: func(string, int) error { return nil },
			lstat: func(p string) (os.FileInfo, error) {
				if p == base && lstatAttempts.Add(1) == 1 {
					return nil, errors.New("transient EIO on base lstat")
				}
				return os.Lstat(p)
			},
			isBusy:        func(err error) bool { return errors.Is(err, errBusy) },
			isGone:        func(err error) bool { return errors.Is(err, errGone) },
			detachFlag:    detachFlag,
			readMountInfo: func() (string, error) { return mountInfo, nil },
		}

		if err := reconcileOrphanedTmpfsMounts(ctx, base, reaper, ops, hclog.NewNullLogger()); err == nil {
			t.Fatal("expected initial transient base lstat error")
		}
		if !reaper.orphanRescanScheduled() {
			t.Fatal("expected transient base lstat error to schedule rescan")
		}

		clock.awaitAndFire(t)
		reaper.wait()

		if _, err := os.Stat(deadRoot); !os.IsNotExist(err) {
			t.Fatalf("expected deadRoot to be cleaned up after base lstat retry, stat err=%v", err)
		}
		if got := lstatAttempts.Load(); got != 3 {
			t.Fatalf("expected 3 base lstat calls (1 failed + initial and post-canonicalization on retry), got %d", got)
		}
	})

	t.Run("transient EMFILE opening owner-pid triggers rescan and recovers on retry", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		base := newTestStagingBase(t)
		deadRoot := filepath.Join(base, "nomad-nix-tmpfs-emfile")
		child0 := filepath.Join(deadRoot, "0")
		if err := os.MkdirAll(child0, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(deadRoot, tmpfsOwnerPIDFile), []byte("61616\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		clock := newFakeReaperClock()
		reaper := newTmpfsReaperWithConfig(ctx, hclog.NewNullLogger(), base, 1*time.Second, 5*time.Second, 1)
		reaper.now = clock.now
		reaper.newTimer = clock.newTimer

		var openAttempts atomic.Int32
		var uCalls []unmountCall
		mountInfo := strings.Join([]string{
			makeMountLine(101, deadRoot),
			makeMountLine(102, child0),
		}, "\n")
		ops := tmpfsMountOps{
			unmount: func(target string, flags int) error {
				uCalls = append(uCalls, unmountCall{target: target, flags: flags})
				return nil
			},
			isBusy:     func(err error) bool { return errors.Is(err, errBusy) },
			isGone:     func(err error) bool { return errors.Is(err, errGone) },
			detachFlag: detachFlag,
			openOwnerPIDReadOnly: func(p string) (*os.File, error) {
				if openAttempts.Add(1) == 1 {
					return nil, errors.New("EMFILE: too many open files")
				}
				return platformOpenOwnerPIDReadOnly(p)
			},
			readMountInfo: func() (string, error) { return mountInfo, nil },
		}

		if err := reconcileOrphanedTmpfsMounts(ctx, base, reaper, ops, hclog.NewNullLogger()); err == nil {
			t.Fatal("expected transient EMFILE error on initial sweep")
		}
		if !reaper.orphanRescanScheduled() {
			t.Fatal("expected EMFILE to schedule orphan rescan rather than silently skipping")
		}
		clock.awaitAndFire(t)
		reaper.wait()

		if _, err := os.Stat(deadRoot); !os.IsNotExist(err) {
			t.Fatalf("expected deadRoot to be cleaned up after EMFILE retry, stat err=%v", err)
		}
		if openAttempts.Load() != 2 || len(uCalls) != 2 {
			t.Fatalf("expected 2 open attempts and 2 unmounts, got opens=%d unmounts=%d", openAttempts.Load(), len(uCalls))
		}
	})

	t.Run("transient final rmdir failure retries via pendingRmdirs with identity verification", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		base := newTestStagingBase(t)
		deadRoot := filepath.Join(base, "nomad-nix-tmpfs-final-rmdir")
		child0 := filepath.Join(deadRoot, "0")
		if err := os.MkdirAll(child0, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(deadRoot, tmpfsOwnerPIDFile), []byte("71717\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		clock := newFakeReaperClock()
		reaper := newTmpfsReaperWithConfig(ctx, hclog.NewNullLogger(), base, 1*time.Second, 5*time.Second, 1)
		reaper.now = clock.now
		reaper.newTimer = clock.newTimer

		var rootRmdirAttempts atomic.Int32
		mountInfo := strings.Join([]string{
			makeMountLine(101, deadRoot),
			makeMountLine(102, child0),
		}, "\n")
		ops := tmpfsMountOps{
			unmount: func(string, int) error { return nil },
			rmdirAt: func(parentFD int, name string) error {
				if name == filepath.Base(deadRoot) && rootRmdirAttempts.Add(1) == 1 {
					return errBusy
				}
				return platformRmdirAt(parentFD, name)
			},
			isBusy:        func(err error) bool { return errors.Is(err, errBusy) },
			isGone:        func(err error) bool { return errors.Is(err, errGone) },
			detachFlag:    detachFlag,
			readMountInfo: func() (string, error) { return mountInfo, nil },
		}

		if err := reconcileOrphanedTmpfsMounts(ctx, base, reaper, ops, hclog.NewNullLogger()); err == nil {
			t.Fatal("expected initial sweep to return transient final rmdir error")
		}
		// .owner-pid is already unlinked, yet deadRoot remains and rescan is scheduled via pendingRmdirs.
		if _, err := os.Stat(filepath.Join(deadRoot, tmpfsOwnerPIDFile)); !os.IsNotExist(err) {
			t.Fatalf("expected .owner-pid to be unlinked before final rmdir, stat err=%v", err)
		}
		if !reaper.orphanRescanScheduled() {
			t.Fatal("expected pending final rmdir to schedule rescan")
		}

		clock.awaitAndFire(t)
		reaper.wait()

		if _, err := os.Stat(deadRoot); !os.IsNotExist(err) {
			t.Fatalf("expected deadRoot to be removed on pendingRmdirs retry, stat err=%v", err)
		}
		if rootRmdirAttempts.Load() != 2 {
			t.Fatalf("expected 2 rmdir attempts on deadRoot, got %d", rootRmdirAttempts.Load())
		}
	})

	t.Run("root replaced by symlink before rescan causes zero unmounts outside original root", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		base := newTestStagingBase(t)
		deadRoot := filepath.Join(base, "nomad-nix-tmpfs-symlink-swap")
		child0 := filepath.Join(deadRoot, "0")
		if err := os.MkdirAll(child0, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(deadRoot, tmpfsOwnerPIDFile), []byte("72727\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		outsideDir := filepath.Join(t.TempDir(), "outside-target")
		if err := os.Mkdir(outsideDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outsideDir, tmpfsOwnerPIDFile), []byte("72727\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		clock := newFakeReaperClock()
		reaper := newTmpfsReaperWithConfig(ctx, hclog.NewNullLogger(), base, 1*time.Second, 5*time.Second, 1)
		reaper.now = clock.now
		reaper.newTimer = clock.newTimer

		// First sweep unlinks .owner-pid and fails final rmdir -> records deadRoot in pendingRmdirs.
		var rmdirFailOnce atomic.Bool
		rmdirFailOnce.Store(true)
		var uMu sync.Mutex
		var uCalls []unmountCall
		mountInfo := strings.Join([]string{
			makeMountLine(101, deadRoot),
			makeMountLine(102, child0),
			makeMountLine(201, outsideDir),
		}, "\n")
		ops := tmpfsMountOps{
			unmount: func(target string, flags int) error {
				uMu.Lock()
				uCalls = append(uCalls, unmountCall{target: target, flags: flags})
				uMu.Unlock()
				return nil
			},
			rmdirAt: func(parentFD int, name string) error {
				if name == filepath.Base(deadRoot) && rmdirFailOnce.CompareAndSwap(true, false) {
					return errBusy
				}
				return platformRmdirAt(parentFD, name)
			},
			isBusy:        func(err error) bool { return errors.Is(err, errBusy) },
			isGone:        func(err error) bool { return errors.Is(err, errGone) },
			detachFlag:    detachFlag,
			readMountInfo: func() (string, error) { return mountInfo, nil },
		}

		if err := reconcileOrphanedTmpfsMounts(ctx, base, reaper, ops, hclog.NewNullLogger()); err == nil {
			t.Fatal("expected initial rmdir failure")
		}
		callsAfterInitial := len(uCalls)

		// Before rescan fires, remove deadRoot and replace it with a symlink to outsideDir!
		if err := platformRmdir(deadRoot); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideDir, deadRoot); err != nil {
			t.Fatal(err)
		}

		// Fire rescan: identity/symlink check must refuse without unmounting or touching outsideDir!
		clock.awaitAndFire(t)
		reaper.wait()

		if len(uCalls) != callsAfterInitial {
			t.Fatalf("rescan must not issue any unmounts after root replaced by symlink: got %+v", uCalls[callsAfterInitial:])
		}
		if _, err := os.Stat(outsideDir); err != nil {
			t.Fatalf("outsideDir must remain untouched: %v", err)
		}
		if fi, err := os.Lstat(deadRoot); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symlink at deadRoot must not be unlinked: fi=%v err=%v", fi, err)
		}
		if reaper.orphanRescanScheduled() {
			t.Fatal("permanent symlink identity mismatch must stop rescan")
		}
	})

	t.Run("locked sibling root schedules rescan without error and sweeps after sibling crashes", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		base := newTestStagingBase(t)
		siblingRoot := filepath.Join(base, "nomad-nix-tmpfs-sibling-crash")
		siblingChild := filepath.Join(siblingRoot, "0")
		if err := os.MkdirAll(siblingChild, 0o700); err != nil {
			t.Fatal(err)
		}
		siblingLockFile, _, err := createLockedTmpfsOwnerPID(siblingRoot, 54321, tmpfsMountOps{})
		if err != nil {
			t.Fatalf("createLockedTmpfsOwnerPID: %v", err)
		}
		defer func() {
			if siblingLockFile != nil {
				_ = platformUnlockAndClose(siblingLockFile)
			}
		}()

		var logs bytes.Buffer
		logger := hclog.New(&hclog.LoggerOptions{Level: hclog.Warn, Output: &logs})
		clock := newFakeReaperClock()
		reaper := newTmpfsReaperWithConfig(ctx, logger, base, 1*time.Second, 8*time.Second, 1)
		reaper.now = clock.now
		reaper.newTimer = clock.newTimer

		mountInfo := strings.Join([]string{
			makeMountLine(101, siblingRoot),
			makeMountLine(102, siblingChild),
		}, "\n")
		var uMu sync.Mutex
		var uCalls []unmountCall
		ops := tmpfsMountOps{
			unmount: func(target string, flags int) error {
				uMu.Lock()
				uCalls = append(uCalls, unmountCall{target: target, flags: flags})
				uMu.Unlock()
				return nil
			},
			isBusy:        func(err error) bool { return errors.Is(err, errBusy) },
			isGone:        func(err error) bool { return errors.Is(err, errGone) },
			detachFlag:    detachFlag,
			readMountInfo: func() (string, error) { return mountInfo, nil },
		}

		// Initial sweep sees locked sibling: must return nil (no warning log) and schedule rescan.
		if err := reconcileOrphanedTmpfsMounts(ctx, base, reaper, ops, logger); err != nil {
			t.Fatalf("expected nil error for locked sibling root, got %v", err)
		}
		if logs.Len() != 0 {
			t.Fatalf("expected no warning logs for locked sibling root, got:\n%s", logs.String())
		}
		if !reaper.orphanRescanScheduled() {
			t.Fatal("expected rescan scheduled while externally locked sibling root exists")
		}

		// Rescan 1: sibling is still alive holding the lock -> zero unmounts, rescan remains scheduled at 2s backoff.
		if wait := clock.awaitAndFire(t); wait != 1*time.Second {
			t.Fatalf("rescan 1 wait=%v want 1s", wait)
		}
		ft2 := clock.awaitTimer(t)
		if ft2.d != 2*time.Second {
			t.Fatalf("rescan 2 wait=%v want 2s", ft2.d)
		}
		uMu.Lock()
		callsWhileAlive := len(uCalls)
		uMu.Unlock()
		if callsWhileAlive != 0 {
			t.Fatalf("must not unmount while sibling holds lock, got %d calls", callsWhileAlive)
		}

		// Sibling crashes (kernel releases flock), then rescan 2 fires -> sweeps orphan cleanly without driver restart!
		if err := platformUnlockAndClose(siblingLockFile); err != nil {
			t.Fatal(err)
		}
		siblingLockFile = nil
		clock.fire(ft2)
		reaper.wait()

		if reaper.orphanRescanScheduled() || reaper.isRunning() {
			t.Fatal("expected rescan to finish cleanly after sweeping crashed sibling")
		}
		if _, err := os.Stat(siblingRoot); !os.IsNotExist(err) {
			t.Fatalf("expected crashed sibling root to be removed, stat err=%v", err)
		}
		uMu.Lock()
		gotCalls := append([]unmountCall(nil), uCalls...)
		uMu.Unlock()
		wantCalls := []unmountCall{
			{target: siblingChild, flags: 0},
			{target: siblingRoot, flags: 0},
		}
		if !reflect.DeepEqual(gotCalls, wantCalls) {
			t.Fatalf("unmount calls mismatch:\ngot:  %+v\nwant: %+v", gotCalls, wantCalls)
		}
		if logs.Len() != 0 {
			t.Fatalf("expected zero warning logs during busy->crash->sweep lifecycle, got:\n%s", logs.String())
		}

		// Also verify shutdown while only a busy-sibling rescan is pending (hasError==false) emits zero warning logs.
		ctxShut, cancelShut := context.WithCancel(context.Background())
		shutRoot := filepath.Join(base, "nomad-nix-tmpfs-busy-shutdown")
		if err := os.Mkdir(shutRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		shutLock, _, err := createLockedTmpfsOwnerPID(shutRoot, 54322, tmpfsMountOps{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = platformUnlockAndClose(shutLock) }()
		var shutLogs bytes.Buffer
		shutLogger := hclog.New(&hclog.LoggerOptions{Level: hclog.Warn, Output: &shutLogs})
		shutClock := newFakeReaperClock()
		shutReaper := newTmpfsReaperWithConfig(ctxShut, shutLogger, base, 1*time.Second, 8*time.Second, 1)
		shutReaper.now = shutClock.now
		shutReaper.newTimer = shutClock.newTimer
		if err := reconcileOrphanedTmpfsMounts(ctxShut, base, shutReaper, ops, shutLogger); err != nil {
			t.Fatalf("busy shutdown sweep failed: %v", err)
		}
		shutClock.awaitTimer(t)
		cancelShut()
		shutReaper.wait()
		if shutLogs.Len() != 0 {
			t.Fatalf("expected zero warning logs on shutdown with busy-only rescan, got:\n%s", shutLogs.String())
		}
	})

	t.Run("only canonical root is matched in mountinfo when raw symlink alias has a distinct mount entry", func(t *testing.T) {
		realParent := t.TempDir()
		if resolved, err := filepath.EvalSymlinks(realParent); err == nil {
			realParent = resolved
		}
		realBase := filepath.Join(realParent, tmpfsStagingBaseDirName)
		if err := os.Mkdir(realBase, 0o700); err != nil {
			t.Fatal(err)
		}
		linkParent := filepath.Join(t.TempDir(), "raw-alias")
		if err := os.Symlink(realParent, linkParent); err != nil {
			t.Fatal(err)
		}
		rawBase := filepath.Join(linkParent, tmpfsStagingBaseDirName)

		rootName := "nomad-nix-tmpfs-canon-only"
		canonRoot := filepath.Join(realBase, rootName)
		canonChild := filepath.Join(canonRoot, "0")
		if err := os.MkdirAll(canonChild, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(canonRoot, tmpfsOwnerPIDFile), []byte("45454\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		rawRoot := filepath.Join(rawBase, rootName)
		rawChild := filepath.Join(rawRoot, "0")

		// Both raw alias and canonical path appear in mountinfo; only canonical path may be unmounted.
		mountInfo := strings.Join([]string{
			makeMountLine(101, canonRoot),
			makeMountLine(102, canonChild),
			makeMountLine(201, rawRoot),
			makeMountLine(202, rawChild),
		}, "\n")

		var uCalls []unmountCall
		ops := makeOps(mountInfo, &uCalls, nil)
		if err := reconcileOrphanedTmpfsMounts(context.Background(), rawBase, nil, ops, hclog.NewNullLogger()); err != nil {
			t.Fatalf("reconcileOrphanedTmpfsMounts failed: %v", err)
		}
		wantCalls := []unmountCall{
			{target: canonChild, flags: 0},
			{target: canonRoot, flags: 0},
		}
		if !reflect.DeepEqual(uCalls, wantCalls) {
			t.Fatalf("expected only canonical paths to be unmounted:\ngot:  %+v\nwant: %+v", uCalls, wantCalls)
		}
		if _, err := os.Stat(canonRoot); !os.IsNotExist(err) {
			t.Fatalf("expected canonRoot removed, stat err=%v", err)
		}
	})

	t.Run("mixed-error single root with unexpected file and transient child rmdir retries child removal while preserving file", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		base := newTestStagingBase(t)
		mixedRoot := filepath.Join(base, "nomad-nix-tmpfs-mixed-single")
		child0 := filepath.Join(mixedRoot, "0")
		if err := os.MkdirAll(child0, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(mixedRoot, tmpfsOwnerPIDFile), []byte("46464\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		unexpected := filepath.Join(mixedRoot, "unexpected.txt")
		if err := os.WriteFile(unexpected, []byte("preserve-me"), 0o600); err != nil {
			t.Fatal(err)
		}

		clock := newFakeReaperClock()
		reaper := newTmpfsReaperWithConfig(ctx, hclog.NewNullLogger(), base, 1*time.Second, 5*time.Second, 1)
		reaper.now = clock.now
		reaper.newTimer = clock.newTimer

		var child0RmdirAttempts atomic.Int32
		ops := tmpfsMountOps{
			unmount: func(string, int) error { return nil },
			rmdirAt: func(parentFD int, name string) error {
				if name == "0" && child0RmdirAttempts.Add(1) == 1 {
					return errBusy
				}
				return platformRmdirAt(parentFD, name)
			},
			isBusy:        func(err error) bool { return errors.Is(err, errBusy) },
			isGone:        func(err error) bool { return errors.Is(err, errGone) },
			detachFlag:    detachFlag,
			readMountInfo: func() (string, error) { return "", nil },
		}

		err := reconcileOrphanedTmpfsMounts(ctx, base, reaper, ops, hclog.NewNullLogger())
		if err == nil {
			t.Fatal("expected combined retryable+permanent error on initial sweep")
		}
		if !reaper.orphanRescanScheduled() {
			t.Fatal("expected retryable child0 rmdir error to schedule rescan even alongside unexpected file")
		}
		if _, err := os.Stat(child0); err != nil {
			t.Fatalf("expected child0 still present before retry: %v", err)
		}

		// Rescan retries mixedRoot (not prematurely added to refusedRoots), removes child0,
		// preserves unexpected.txt + .owner-pid, and now finishes cleanly without scheduling further retries.
		clock.awaitAndFire(t)
		reaper.wait()

		if reaper.orphanRescanScheduled() || reaper.isRunning() {
			t.Fatal("expected rescan to stop once transient error resolved and only permanent refusal remained")
		}
		if _, err := os.Stat(child0); !os.IsNotExist(err) {
			t.Fatalf("expected child0 removed on rescan retry, stat err=%v", err)
		}
		data, err := os.ReadFile(unexpected)
		if err != nil || string(data) != "preserve-me" {
			t.Fatalf("expected unexpected file preserved: data=%q err=%v", data, err)
		}
		if _, err := os.Stat(filepath.Join(mixedRoot, tmpfsOwnerPIDFile)); err != nil {
			t.Fatalf("expected .owner-pid preserved when root not removed: %v", err)
		}
		if got := child0RmdirAttempts.Load(); got != 2 {
			t.Fatalf("expected 2 child0 rmdir attempts, got %d", got)
		}
	})

	t.Run("nested mounted subdir transient EIO on rmdir recovers on rescan with empty mountinfo", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		base := newTestStagingBase(t)
		deadRoot := filepath.Join(base, "nomad-nix-tmpfs-nested-eio")
		dirA := filepath.Join(deadRoot, "a")
		dirAB := filepath.Join(dirA, "b")
		if err := os.MkdirAll(dirAB, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(deadRoot, tmpfsOwnerPIDFile), []byte("47474\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		clock := newFakeReaperClock()
		reaper := newTmpfsReaperWithConfig(ctx, hclog.NewNullLogger(), base, 1*time.Second, 5*time.Second, 1)
		reaper.now = clock.now
		reaper.newTimer = clock.newTimer

		var mountInfoCalls, rmdirABAttempts atomic.Int32
		initialMountInfo := strings.Join([]string{
			makeMountLine(101, deadRoot),
			makeMountLine(102, dirAB),
		}, "\n")
		ops := tmpfsMountOps{
			unmount: func(string, int) error { return nil },
			rmdirAt: func(parentFD int, name string) error {
				if name == "b" && rmdirABAttempts.Add(1) == 1 {
					return errors.New("transient EIO removing nested subdir")
				}
				return platformRmdirAt(parentFD, name)
			},
			isBusy:     func(error) bool { return false },
			isGone:     func(error) bool { return false },
			detachFlag: detachFlag,
			readMountInfo: func() (string, error) {
				// First sweep sees mounted deadRoot + dirAB; after unmounts succeed,
				// rescan sees an empty mountinfo (mounts are already gone!).
				if mountInfoCalls.Add(1) == 1 {
					return initialMountInfo, nil
				}
				return "", nil
			},
		}

		if err := reconcileOrphanedTmpfsMounts(ctx, base, reaper, ops, hclog.NewNullLogger()); err == nil {
			t.Fatal("expected transient EIO on nested rmdir(a/b)")
		}
		if !reaper.orphanRescanScheduled() {
			t.Fatal("expected rescan scheduled after transient EIO on nested subdir")
		}
		if _, err := os.Stat(dirAB); err != nil {
			t.Fatalf("expected a/b still present before retry: %v", err)
		}

		// Rescan runs with empty mountinfo and removes a/b, a, .owner-pid, and deadRoot bottom-up.
		clock.awaitAndFire(t)
		reaper.wait()

		if reaper.orphanRescanScheduled() || reaper.isRunning() {
			t.Fatal("expected rescan to complete cleanly")
		}
		if _, err := os.Stat(deadRoot); !os.IsNotExist(err) {
			t.Fatalf("expected deadRoot and nested subdirs removed on retry, stat err=%v", err)
		}
		if got := rmdirABAttempts.Load(); got != 2 {
			t.Fatalf("expected 2 rmdir attempts on a/b, got %d", got)
		}
	})

	t.Run("child directory swapped for symlink between Lstat and openat is refused without touching external child", func(t *testing.T) {
		base := newTestStagingBase(t)
		deadRoot := filepath.Join(base, "nomad-nix-tmpfs-child-swap")
		childA := filepath.Join(deadRoot, "a")
		if err := os.MkdirAll(childA, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(deadRoot, tmpfsOwnerPIDFile), []byte("48484\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		extDir := filepath.Join(t.TempDir(), "external-target")
		extChildB := filepath.Join(extDir, "b")
		if err := os.MkdirAll(extChildB, 0o700); err != nil {
			t.Fatal(err)
		}
		movedAside := filepath.Join(t.TempDir(), "moved-child-a")

		var swapped atomic.Bool
		ops := tmpfsMountOps{
			unmount: func(string, int) error { return nil },
			lstat: func(p string) (os.FileInfo, error) {
				fi, err := os.Lstat(p)
				if err != nil {
					return nil, err
				}
				// After Lstat confirms stagingRoot/a is a real directory, swap it for a
				// symlink to extDir before removeEmptySubdirs opens it via openat!
				if p == childA && swapped.CompareAndSwap(false, true) {
					if err := os.Rename(childA, movedAside); err != nil {
						return nil, err
					}
					if err := os.Symlink(extDir, childA); err != nil {
						return nil, err
					}
				}
				return fi, nil
			},
			isBusy:        func(error) bool { return false },
			isGone:        func(error) bool { return false },
			detachFlag:    detachFlag,
			readMountInfo: func() (string, error) { return "", nil },
		}

		err := reconcileOrphanedTmpfsMounts(context.Background(), base, nil, ops, hclog.NewNullLogger())
		if !errors.Is(err, errOrphanPermanentRefusal) {
			t.Fatalf("expected errOrphanPermanentRefusal when child swapped for symlink, got %v", err)
		}
		if !swapped.Load() {
			t.Fatal("expected lstat hook to trigger swap on stagingRoot/a")
		}
		if _, err := os.Stat(extChildB); err != nil {
			t.Fatalf("external empty child b must remain completely intact: %v", err)
		}
		if fi, err := os.Lstat(childA); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symlink at stagingRoot/a must not be unlinked: fi=%v err=%v", fi, err)
		}
	})

	t.Run("symlinked ancestor retargeted between Lstat and EvalSymlinks fails retryably without touching new target", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		parentA := t.TempDir()
		baseA := filepath.Join(parentA, tmpfsStagingBaseDirName)
		if err := os.Mkdir(baseA, 0o700); err != nil {
			t.Fatal(err)
		}
		rootA := filepath.Join(baseA, "nomad-nix-tmpfs-in-a")
		if err := os.Mkdir(rootA, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(rootA, tmpfsOwnerPIDFile), []byte("41414\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		parentB := t.TempDir()
		baseB := filepath.Join(parentB, tmpfsStagingBaseDirName)
		if err := os.Mkdir(baseB, 0o700); err != nil {
			t.Fatal(err)
		}
		rootB := filepath.Join(baseB, "nomad-nix-tmpfs-in-b")
		if err := os.Mkdir(rootB, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(rootB, tmpfsOwnerPIDFile), []byte("42424\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		linkHolder := t.TempDir()
		ancestorLink := filepath.Join(linkHolder, "ancestor-link")
		if err := os.Symlink(parentA, ancestorLink); err != nil {
			t.Fatal(err)
		}
		viaLinkBase := filepath.Join(ancestorLink, tmpfsStagingBaseDirName)

		clock := newFakeReaperClock()
		reaper := newTmpfsReaperWithConfig(ctx, hclog.NewNullLogger(), viaLinkBase, 1*time.Second, 5*time.Second, 1)
		reaper.now = clock.now
		reaper.newTimer = clock.newTimer

		var retargetOnce atomic.Bool
		retargetOnce.Store(true)
		var uCalls []unmountCall
		ops := tmpfsMountOps{
			unmount: func(target string, flags int) error {
				uCalls = append(uCalls, unmountCall{target: target, flags: flags})
				return nil
			},
			isBusy:     func(error) bool { return false },
			isGone:     func(error) bool { return false },
			detachFlag: detachFlag,
			evalSymlinks: func(p string) (string, error) {
				if retargetOnce.CompareAndSwap(true, false) {
					// Atomically retarget ancestorLink from parentA to parentB AFTER initial Lstat(viaLinkBase).
					tmpLink := filepath.Join(linkHolder, "ancestor-link.new")
					if err := os.Symlink(parentB, tmpLink); err != nil {
						return "", err
					}
					if err := os.Rename(tmpLink, ancestorLink); err != nil {
						return "", err
					}
				}
				return filepath.EvalSymlinks(p)
			},
			readMountInfo: func() (string, error) { return "", nil },
		}

		err := reconcileOrphanedTmpfsMounts(ctx, viaLinkBase, reaper, ops, hclog.NewNullLogger())
		if err == nil || !strings.Contains(err.Error(), "changed target during canonicalization") {
			t.Fatalf("expected retryable canonicalization mismatch error, got %v", err)
		}
		if errors.Is(err, errOrphanPermanentRefusal) {
			t.Fatalf("canonicalization mismatch must be retryable, not permanent refusal: %v", err)
		}
		// Neither rootA nor rootB may be touched on the mismatched sweep.
		if _, err := os.Stat(rootA); err != nil {
			t.Fatalf("rootA must remain untouched on aborted sweep: %v", err)
		}
		if _, err := os.Stat(rootB); err != nil {
			t.Fatalf("rootB must remain untouched on aborted sweep: %v", err)
		}
		if !reaper.orphanRescanScheduled() {
			t.Fatal("expected retryable canonicalization mismatch to schedule rescan")
		}

		// On rescan, viaLinkBase consistently resolves to baseB -> cleans rootB cleanly while rootA stays untouched.
		clock.awaitAndFire(t)
		reaper.wait()

		if _, err := os.Stat(rootB); !os.IsNotExist(err) {
			t.Fatalf("expected rootB cleaned on consistent rescan, stat err=%v", err)
		}
		if _, err := os.Stat(rootA); err != nil {
			t.Fatalf("expected unreferenced rootA untouched: %v", err)
		}
	})

	t.Run("missing base directory returns nil without calling mountinfo", func(t *testing.T) {
		missingBase := filepath.Join(t.TempDir(), "does-not-exist")
		calledMountInfo := false
		ops := tmpfsMountOps{
			readMountInfo: func() (string, error) {
				calledMountInfo = true
				return "", nil
			},
		}
		if err := reconcileOrphanedTmpfsMounts(context.Background(), missingBase, nil, ops, hclog.NewNullLogger()); err != nil {
			t.Fatalf("expected nil for missing baseDir, got %v", err)
		}
		if calledMountInfo {
			t.Fatal("expected readMountInfo not to be called when baseDir does not exist")
		}
	})
}

type fakeReaperTimer struct {
	d       time.Duration
	ch      chan time.Time
	stopped atomic.Bool
}

type fakeReaperClock struct {
	mu      sync.Mutex
	cur     time.Time
	created chan *fakeReaperTimer
}

func newFakeReaperClock() *fakeReaperClock {
	return &fakeReaperClock{
		cur:     time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC),
		created: make(chan *fakeReaperTimer, 32),
	}
}

func (c *fakeReaperClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cur
}

func (c *fakeReaperClock) newTimer(d time.Duration) (<-chan time.Time, func() bool) {
	ft := &fakeReaperTimer{
		d:  d,
		ch: make(chan time.Time, 1),
	}
	c.created <- ft
	return ft.ch, func() bool {
		return ft.stopped.CompareAndSwap(false, true)
	}
}

func (c *fakeReaperClock) awaitTimer(t *testing.T) *fakeReaperTimer {
	t.Helper()
	select {
	case ft := <-c.created:
		return ft
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for reaper timer")
		return nil
	}
}

func (c *fakeReaperClock) fire(ft *fakeReaperTimer) {
	c.mu.Lock()
	c.cur = c.cur.Add(ft.d)
	now := c.cur
	c.mu.Unlock()
	ft.ch <- now
}

func (c *fakeReaperClock) awaitAndFire(t *testing.T) time.Duration {
	t.Helper()
	ft := c.awaitTimer(t)
	c.fire(ft)
	return ft.d
}

func TestTmpfsReaper_BackoffLifecycleAndCancellation(t *testing.T) {
	const (
		flagBind    uintptr = 1 << 0
		flagNoSuid  uintptr = 1 << 1
		flagNoDev   uintptr = 1 << 2
		flagPrivate uintptr = 1 << 5
		detachFlag  int     = 2
	)
	errPerm := errors.New("temporary EPERM")

	newDeterministicReaper := func(ctx context.Context, base string, minBackoff, maxBackoff time.Duration, maxPending int) (*tmpfsReaper, *fakeReaperClock) {
		clock := newFakeReaperClock()
		r := newTmpfsReaperWithConfig(ctx, hclog.NewNullLogger(), base, minBackoff, maxBackoff, maxPending)
		r.now = clock.now
		r.newTimer = clock.newTimer
		return r, clock
	}

	t.Run("enqueued cleanup retries with exact capped exponential backoff until success and untracks active root", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		base := filepath.Join(t.TempDir(), "nomad-driver-nix-tmpfs")
		reaper, clock := newDeterministicReaper(ctx, base, 1*time.Second, 5*time.Second, tmpfsReaperMaxPending)

		// First 3 immediate retries fail, then 4 background retries fail, then 5th background retry succeeds.
		var unmountAttempts atomic.Int32
		ops := tmpfsMountOps{
			mount: func(source, target, fstype string, flags uintptr, data string) error { return nil },
			unmount: func(target string, flags int) error {
				if strings.HasSuffix(target, "/0") {
					if unmountAttempts.Add(1) <= 7 {
						return errPerm
					}
				}
				return nil
			},
			isBusy:      func(error) bool { return false },
			isGone:      func(error) bool { return false },
			flagBind:    flagBind,
			flagNoSuid:  flagNoSuid,
			flagNoDev:   flagNoDev,
			flagPrivate: flagPrivate,
			detachFlag:  detachFlag,
			sleep:       func(time.Duration) {},
		}

		specs := []tmpfsMountSpec{{Target: "/tmp", Data: "mode=1777"}}
		mounts, cleanup, err := mountTmpfsSpecsWithReaper(base, specs, ops, reaper)
		if err != nil {
			t.Fatalf("mountTmpfsSpecsWithReaper failed: %v", err)
		}
		stagingRoot := filepath.Dir(mounts[0].HostPath)

		// Verify baseDir created with exact 0700 and stagingRoot is tracked active.
		fi, err := os.Stat(base)
		if err != nil {
			t.Fatalf("stat baseDir: %v", err)
		}
		if fi.Mode().Perm() != 0o700 {
			t.Fatalf("baseDir mode=%o, want 0700", fi.Mode().Perm())
		}
		if !reaper.isActive(stagingRoot) {
			t.Fatal("expected stagingRoot to be tracked active")
		}

		// Immediate retry exhausts 3 attempts.
		if err := cleanupWithRetry(cleanup, tmpfsCleanupRetryAttempts, tmpfsCleanupRetryBackoff, func(time.Duration) {}); err == nil {
			t.Fatal("expected immediate cleanupWithRetry to fail")
		}
		if !reaper.isActive(stagingRoot) {
			t.Fatal("stagingRoot must stay active while cleanup is still pending")
		}

		// Hand off to background reaper; duplicate enqueue for same stagingRoot must not double-queue.
		if !reaper.enqueue(stagingRoot, cleanup) {
			t.Fatal("expected enqueue to succeed")
		}
		if !reaper.enqueue(stagingRoot, cleanup) {
			t.Fatal("expected duplicate enqueue to return true")
		}

		// Drive all 5 background retries deterministically and verify exact capped exponential backoff.
		var gotWaits []time.Duration
		for i := 0; i < 5; i++ {
			gotWaits = append(gotWaits, clock.awaitAndFire(t))
		}
		wantWaits := []time.Duration{
			1 * time.Second,
			2 * time.Second,
			4 * time.Second,
			5 * time.Second,
			5 * time.Second,
		}
		if !reflect.DeepEqual(gotWaits, wantWaits) {
			t.Fatalf("backoff sequence mismatch:\ngot:  %v\nwant: %v", gotWaits, wantWaits)
		}

		// Worker goroutine must exit cleanly once queue drains even before ctx cancel.
		done := make(chan struct{})
		go func() {
			reaper.wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("reaper worker did not exit after pending queue drained")
		}

		if reaper.isActive(stagingRoot) {
			t.Fatal("expected stagingRoot to be untracked after background cleanup succeeded")
		}
		if reaper.pendingCount() != 0 {
			t.Fatalf("expected 0 pending cleanups, got %d", reaper.pendingCount())
		}
		if reaper.isRunning() {
			t.Fatal("expected reaper worker not to be running after drain")
		}
		if _, err := os.Stat(stagingRoot); !os.IsNotExist(err) {
			t.Fatalf("expected stagingRoot to be removed after background cleanup, stat err=%v", err)
		}
		if got := unmountAttempts.Load(); got != 8 {
			t.Fatalf("expected 8 child unmount attempts (3 immediate + 5 background), got %d", got)
		}
	})

	t.Run("setup rollback exhaustion automatically enqueues onto reaper", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		base := newTestStagingBase(t)
		reaper, clock := newDeterministicReaper(ctx, base, 1*time.Second, 4*time.Second, tmpfsReaperMaxPending)

		var mountCount int
		var unmountAttempts atomic.Int32
		ops := tmpfsMountOps{
			mount: func(source, target, fstype string, flags uintptr, data string) error {
				mountCount++
				// Fail child 1 (4th mount call: bind root, private root, child 0, child 1).
				if mountCount == 4 {
					return errors.New("injected child 1 failure")
				}
				return nil
			},
			unmount: func(target string, flags int) error {
				if strings.HasSuffix(target, "/0") {
					// Fail all 3 immediate rollback retries, succeed on 1st background retry.
					if unmountAttempts.Add(1) <= 3 {
						return errPerm
					}
				}
				return nil
			},
			isBusy:      func(error) bool { return false },
			isGone:      func(error) bool { return false },
			flagBind:    flagBind,
			flagNoSuid:  flagNoSuid,
			flagNoDev:   flagNoDev,
			flagPrivate: flagPrivate,
			detachFlag:  detachFlag,
			sleep:       func(time.Duration) {},
		}

		specs := []tmpfsMountSpec{
			{Target: "/tmp", Data: "mode=1777"},
			{Target: "/var/cache", Data: "mode=0755"},
		}
		if _, _, err := mountTmpfsSpecsWithReaper(base, specs, ops, reaper); err == nil {
			t.Fatal("expected mountTmpfsSpecsWithReaper to fail on child 1")
		}

		if gotWait := clock.awaitAndFire(t); gotWait != 1*time.Second {
			t.Fatalf("expected initial rollback retry wait 1s, got %v", gotWait)
		}

		done := make(chan struct{})
		go func() {
			reaper.wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("reaper worker did not exit after rollback retry succeeded")
		}

		entries, err := os.ReadDir(base)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected reaper to clean up failed rollback staging dir, remaining: %v", entries)
		}
	})

	t.Run("admission control bounds pending cleanups, rejects excess mounts, and recovers when cleanups drain", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		base := filepath.Join(t.TempDir(), "nomad-driver-nix-tmpfs")
		reaper, clock := newDeterministicReaper(ctx, base, 1*time.Second, 4*time.Second, 2)

		var blockUnmount atomic.Bool
		blockUnmount.Store(true)
		var mountCalls atomic.Int32
		ops := tmpfsMountOps{
			mount: func(source, target, fstype string, flags uintptr, data string) error {
				mountCalls.Add(1)
				return nil
			},
			unmount: func(target string, flags int) error {
				if blockUnmount.Load() {
					return errPerm
				}
				return nil
			},
			isBusy:      func(error) bool { return false },
			isGone:      func(error) bool { return false },
			flagBind:    flagBind,
			flagNoSuid:  flagNoSuid,
			flagNoDev:   flagNoDev,
			flagPrivate: flagPrivate,
			detachFlag:  detachFlag,
			sleep:       func(time.Duration) {},
		}
		specs := []tmpfsMountSpec{{Target: "/tmp", Data: "mode=1777"}}

		// Admit 2 mounts and fail their immediate cleanups so both sit in reaper.pending (2/2).
		// Await each timer in lockstep: enqueue 0 starts the worker and parks on ft0;
		// enqueue 1 wakes the worker, stops ft0, and parks on ft1 with both items pending.
		var roots []string
		var activeTimer *fakeReaperTimer
		for i := 0; i < 2; i++ {
			mounts, cleanup, err := mountTmpfsSpecsWithReaper(base, specs, ops, reaper)
			if err != nil {
				t.Fatalf("mount %d failed: %v", i, err)
			}
			root := filepath.Dir(mounts[0].HostPath)
			roots = append(roots, root)
			if err := cleanupWithRetry(cleanup, 1, 0, func(time.Duration) {}); err == nil {
				t.Fatalf("expected mount %d cleanup to fail while blocked", i)
			}
			if !reaper.enqueue(root, cleanup) {
				t.Fatalf("admitted mount %d must always be accepted by enqueue", i)
			}
			activeTimer = clock.awaitTimer(t)
		}

		// 3rd mount must fail fast at capacity without calling mount(2) or creating a 3rd dir.
		callsBeforeReject := mountCalls.Load()
		if _, _, err := mountTmpfsSpecsWithReaper(base, specs, ops, reaper); err == nil || !strings.Contains(err.Error(), "at capacity") {
			t.Fatalf("expected capacity error for 3rd mount, got %v", err)
		}
		if mountCalls.Load() != callsBeforeReject {
			t.Fatalf("capacity rejection must not issue mount calls")
		}
		if entries, err := os.ReadDir(base); err != nil || len(entries) != 2 {
			t.Fatalf("expected exactly 2 staging dirs while at capacity, got %d (err=%v)", len(entries), err)
		}

		// Unblock unmounts and fire the timer: both queued cleanups share the same due time and drain together.
		blockUnmount.Store(false)
		clock.fire(activeTimer)

		done := make(chan struct{})
		go func() {
			reaper.wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("reaper worker did not drain queued cleanups after unblock")
		}

		for _, root := range roots {
			if _, err := os.Stat(root); !os.IsNotExist(err) {
				t.Fatalf("expected queued root %s to be cleaned up, stat err=%v", root, err)
			}
		}

		// After draining, new mounts are admitted again and clean up cleanly.
		mounts, cleanup, err := mountTmpfsSpecsWithReaper(base, specs, ops, reaper)
		if err != nil {
			t.Fatalf("expected mount after drain to succeed, got %v", err)
		}
		if err := cleanup(); err != nil {
			t.Fatalf("cleanup after recovery failed: %v", err)
		}
		if _, err := os.Stat(filepath.Dir(mounts[0].HostPath)); !os.IsNotExist(err) {
			t.Fatalf("expected recovered staging root to be removed, stat err=%v", err)
		}
	})

	t.Run("cleanupOrEnqueueTmpfs handoff reuses pre-reserved active slot at maxPending==1", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		base := filepath.Join(t.TempDir(), "nomad-driver-nix-tmpfs")
		reaper, clock := newDeterministicReaper(ctx, base, 1*time.Second, 5*time.Second, 1)

		var blockUnmount atomic.Bool
		blockUnmount.Store(true)
		ops := tmpfsMountOps{
			mount: func(string, string, string, uintptr, string) error { return nil },
			unmount: func(target string, flags int) error {
				if blockUnmount.Load() {
					return errPerm
				}
				return nil
			},
			isBusy:      func(error) bool { return false },
			isGone:      func(error) bool { return false },
			flagBind:    flagBind,
			flagNoSuid:  flagNoSuid,
			flagNoDev:   flagNoDev,
			flagPrivate: flagPrivate,
			detachFlag:  detachFlag,
			sleep:       func(time.Duration) {},
		}
		specs := []tmpfsMountSpec{{Target: "/tmp", Data: "mode=1777"}}
		mounts, cleanup, err := mountTmpfsSpecsWithReaper(base, specs, ops, reaper)
		if err != nil {
			t.Fatalf("mountTmpfsSpecsWithReaper failed: %v", err)
		}
		stagingRoot := filepath.Dir(mounts[0].HostPath)

		// At maxPending==1, reaper is already at capacity (1/1 reserved by stagingRoot in active).
		// cleanupOrEnqueueTmpfs must derive the exact matching stagingRoot label from mounts
		// and reuse that reserved slot instead of being rejected at capacity.
		cleanupOrEnqueueTmpfsWithSleep(reaper, mounts, cleanup, hclog.NewNullLogger(), func(time.Duration) {})
		if got := reaper.pendingCount(); got != 1 {
			t.Fatalf("expected cleanupOrEnqueueTmpfs to enqueue onto reaper at maxPending==1, got pending=%d", got)
		}
		if !reaper.isActive(stagingRoot) {
			t.Fatal("expected stagingRoot to remain active while queued")
		}

		// Unblock unmount and fire deterministic timer: cleanup completes and frees the 1/1 slot.
		blockUnmount.Store(false)
		if wait := clock.awaitAndFire(t); wait != 1*time.Second {
			t.Fatalf("expected 1s retry backoff, got %v", wait)
		}
		reaper.wait()

		if reaper.pendingCount() != 0 || reaper.isActive(stagingRoot) {
			t.Fatalf("expected slot freed after background retry (pending=%d active=%v)", reaper.pendingCount(), reaper.isActive(stagingRoot))
		}
		if _, err := os.Stat(stagingRoot); !os.IsNotExist(err) {
			t.Fatalf("expected stagingRoot removed, stat err=%v", err)
		}
	})

	t.Run("permanent post-unmount refusal on live cleanup releases maxPending==1 slot and unblocks next mount", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var logs bytes.Buffer
		logger := hclog.New(&hclog.LoggerOptions{Level: hclog.Warn, Output: &logs})
		base := filepath.Join(t.TempDir(), "nomad-driver-nix-tmpfs")
		clock := newFakeReaperClock()
		reaper := newTmpfsReaperWithConfig(ctx, logger, base, 1*time.Second, 5*time.Second, 1)
		reaper.now = clock.now
		reaper.newTimer = clock.newTimer

		outsideTarget := filepath.Join(t.TempDir(), "outside-live-target")
		if err := os.WriteFile(outsideTarget, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}

		var blockUnmount atomic.Bool
		blockUnmount.Store(true)
		var swapOnRootUnmount atomic.Bool
		var unlockCalls atomic.Int32
		ops := tmpfsMountOps{
			mount: func(string, string, string, uintptr, string) error { return nil },
			unmount: func(target string, flags int) error {
				if blockUnmount.Load() {
					return errPerm
				}
				if !strings.HasSuffix(target, "/0") && swapOnRootUnmount.CompareAndSwap(true, false) {
					marker := filepath.Join(target, tmpfsOwnerPIDFile)
					if err := os.Remove(marker); err != nil {
						return err
					}
					if err := os.Symlink(outsideTarget, marker); err != nil {
						return err
					}
				}
				return nil
			},
			unlockAndClose: func(f *os.File) error {
				unlockCalls.Add(1)
				return platformUnlockAndClose(f)
			},
			isBusy:      func(error) bool { return false },
			isGone:      func(error) bool { return false },
			flagBind:    flagBind,
			flagNoSuid:  flagNoSuid,
			flagNoDev:   flagNoDev,
			flagPrivate: flagPrivate,
			detachFlag:  detachFlag,
			sleep:       func(time.Duration) {},
		}
		specs := []tmpfsMountSpec{{Target: "/tmp", Data: "mode=1777"}}
		mounts1, cleanup1, err := mountTmpfsSpecsWithReaper(base, specs, ops, reaper)
		if err != nil {
			t.Fatalf("mount 1 failed: %v", err)
		}
		root1 := filepath.Dir(mounts1[0].HostPath)

		// Exhaust immediate cleanup and enqueue onto reaper at maxPending==1.
		cleanupOrEnqueueTmpfsWithSleep(reaper, mounts1, cleanup1, logger, func(time.Duration) {})
		if reaper.pendingCount() != 1 {
			t.Fatalf("expected pending=1, got %d", reaper.pendingCount())
		}

		// Allow unmounts to succeed, but swap .owner-pid to a symlink on root unmount -> permanent refusal.
		blockUnmount.Store(false)
		swapOnRootUnmount.Store(true)
		if wait := clock.awaitAndFire(t); wait != 1*time.Second {
			t.Fatalf("expected 1s retry wait, got %v", wait)
		}
		reaper.wait()

		// Reaper must log the refusal, close the lock fd, release the 1/1 slot, and stop retrying.
		if reaper.pendingCount() != 0 || reaper.isActive(root1) || reaper.isRunning() {
			t.Fatalf("expected slot released after permanent refusal (pending=%d active=%v running=%v)",
				reaper.pendingCount(), reaper.isActive(root1), reaper.isRunning())
		}
		if unlockCalls.Load() != 1 {
			t.Fatalf("expected locked ownerFile to be closed once on permanent refusal, got %d", unlockCalls.Load())
		}
		if !strings.Contains(logs.String(), "permanently refused after mounts unmounted") {
			t.Fatalf("expected permanent refusal warning in logs, got:\n%s", logs.String())
		}

		// Subsequent mount at maxPending==1 must now succeed cleanly!
		mounts2, cleanup2, err := mountTmpfsSpecsWithReaper(base, specs, ops, reaper)
		if err != nil {
			t.Fatalf("expected subsequent mount at maxPending==1 to succeed after slot release, got: %v", err)
		}
		if err := cleanup2(); err != nil {
			t.Fatalf("cleanup2 failed: %v", err)
		}
		if _, err := os.Stat(filepath.Dir(mounts2[0].HostPath)); !os.IsNotExist(err) {
			t.Fatalf("expected second staging root removed, stat err=%v", err)
		}
	})

	t.Run("child ENOTEMPTY combined with transient sibling and root unmount failure keeps retrying until all mounts are unmounted", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		base := filepath.Join(t.TempDir(), "nomad-driver-nix-tmpfs")
		reaper, clock := newDeterministicReaper(ctx, base, 1*time.Second, 5*time.Second, 1)

		var child1Unmounted, rootUnmounted atomic.Bool
		var child1Attempts, rootAttempts, unlockCalls atomic.Int32
		ops := tmpfsMountOps{
			mount: func(string, string, string, uintptr, string) error { return nil },
			unmount: func(target string, flags int) error {
				if strings.HasSuffix(target, "/1") {
					// Fail all 3 immediate retries + 1st background retry; succeed on 2nd background retry.
					if child1Attempts.Add(1) <= 4 {
						return errPerm
					}
					child1Unmounted.Store(true)
					return nil
				}
				if !strings.HasSuffix(target, "/0") && !strings.HasSuffix(target, "/1") {
					// Root unmount fails once on 2nd background retry, succeeds on 3rd background retry.
					if rootAttempts.Add(1) == 1 {
						return errPerm
					}
					rootUnmounted.Store(true)
					return nil
				}
				return nil
			},
			unlockAndClose: func(f *os.File) error {
				unlockCalls.Add(1)
				return platformUnlockAndClose(f)
			},
			isBusy:      func(error) bool { return false },
			isGone:      func(error) bool { return false },
			flagBind:    flagBind,
			flagNoSuid:  flagNoSuid,
			flagNoDev:   flagNoDev,
			flagPrivate: flagPrivate,
			detachFlag:  detachFlag,
			sleep:       func(time.Duration) {},
		}
		specs := []tmpfsMountSpec{
			{Target: "/tmp", Data: "mode=1777"},
			{Target: "/var/cache", Data: "mode=0755"},
		}
		mounts, cleanup, err := mountTmpfsSpecsWithReaper(base, specs, ops, reaper)
		if err != nil {
			t.Fatalf("mountTmpfsSpecsWithReaper failed: %v", err)
		}
		root := filepath.Dir(mounts[0].HostPath)
		// Place a file in child 0 so rmdir(child 0) persistently returns ENOTEMPTY!
		sentinel := filepath.Join(mounts[0].HostPath, "keep.txt")
		if err := os.WriteFile(sentinel, []byte("precious"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Immediate cleanup fails on child 1 (unmount) AND child 0 (ENOTEMPTY).
		// Must NOT return errOrphanPermanentRefusal while child 1 / root are still mounted!
		cleanupOrEnqueueTmpfsWithSleep(reaper, mounts, cleanup, hclog.NewNullLogger(), func(time.Duration) {})
		if reaper.pendingCount() != 1 || !reaper.isActive(root) {
			t.Fatalf("expected cleanup to remain queued while mounts are still attached (pending=%d active=%v)",
				reaper.pendingCount(), reaper.isActive(root))
		}
		if unlockCalls.Load() != 0 {
			t.Fatalf("owner lock fd must stay open while mounts remain attached, unlockCalls=%d", unlockCalls.Load())
		}

		// Background attempt 1: child 1 unmount still fails -> must keep retrying.
		if w := clock.awaitAndFire(t); w != 1*time.Second {
			t.Fatalf("attempt 1 wait=%v want 1s", w)
		}
		// Background attempt 2: child 1 unmounts, root unmount fails -> must keep retrying.
		if w := clock.awaitAndFire(t); w != 2*time.Second {
			t.Fatalf("attempt 2 wait=%v want 2s", w)
		}
		// Background attempt 3: root unmounts -> now all mounts are gone and only child 0 ENOTEMPTY remains -> terminal refusal releases slot.
		if w := clock.awaitAndFire(t); w != 4*time.Second {
			t.Fatalf("attempt 3 wait=%v want 4s", w)
		}
		reaper.wait()

		if !child1Unmounted.Load() || !rootUnmounted.Load() {
			t.Fatalf("expected both child 1 and root to be unmounted (child1=%v root=%v)", child1Unmounted.Load(), rootUnmounted.Load())
		}
		if reaper.pendingCount() != 0 || reaper.isActive(root) || reaper.isRunning() {
			t.Fatalf("expected slot released once all mounts unmounted (pending=%d active=%v running=%v)",
				reaper.pendingCount(), reaper.isActive(root), reaper.isRunning())
		}
		if unlockCalls.Load() != 1 {
			t.Fatalf("expected owner lock fd closed once after all mounts unmounted, got %d", unlockCalls.Load())
		}
		data, err := os.ReadFile(sentinel)
		if err != nil || string(data) != "precious" {
			t.Fatalf("expected child 0 sentinel preserved: data=%q err=%v", data, err)
		}
	})

	t.Run("immediate post-unmount refusal at maxPending==1 breaks retry immediately without background timer ticks", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		base := filepath.Join(t.TempDir(), "nomad-driver-nix-tmpfs")
		reaper, clock := newDeterministicReaper(ctx, base, 1*time.Second, 5*time.Second, 1)

		var sleepCalls atomic.Int32
		ops := tmpfsMountOps{
			mount:       func(string, string, string, uintptr, string) error { return nil },
			unmount:     func(string, int) error { return nil },
			isBusy:      func(error) bool { return false },
			isGone:      func(error) bool { return false },
			flagBind:    flagBind,
			flagNoSuid:  flagNoSuid,
			flagNoDev:   flagNoDev,
			flagPrivate: flagPrivate,
			detachFlag:  detachFlag,
			sleep:       func(time.Duration) { sleepCalls.Add(1) },
		}
		specs := []tmpfsMountSpec{{Target: "/tmp", Data: "mode=1777"}}
		mounts1, cleanup1, err := mountTmpfsSpecsWithReaper(base, specs, ops, reaper)
		if err != nil {
			t.Fatalf("mount 1 failed: %v", err)
		}
		root1 := filepath.Dir(mounts1[0].HostPath)
		if err := os.WriteFile(filepath.Join(mounts1[0].HostPath, "leftover"), []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Immediate cleanup unmounts everything, hits permanent ENOTEMPTY refusal on attempt 1,
		// breaks cleanupWithRetry without sleeping, and does NOT enqueue onto reaper.
		cleanupOrEnqueueTmpfsWithSleep(reaper, mounts1, cleanup1, hclog.NewNullLogger(), func(time.Duration) {
			sleepCalls.Add(1)
		})
		if sleepCalls.Load() != 0 {
			t.Fatalf("expected cleanupWithRetry to break immediately on permanent refusal (0 sleeps), got %d", sleepCalls.Load())
		}
		if reaper.pendingCount() != 0 || reaper.isActive(root1) || reaper.isRunning() {
			t.Fatalf("expected immediate slot release with no background worker (pending=%d active=%v running=%v)",
				reaper.pendingCount(), reaper.isActive(root1), reaper.isRunning())
		}
		select {
		case ft := <-clock.created:
			t.Fatalf("expected zero background timer ticks, got timer %v", ft.d)
		default:
		}

		// Capacity at maxPending==1 must be immediately reusable for mount 2!
		mounts2, cleanup2, err := mountTmpfsSpecsWithReaper(base, specs, ops, reaper)
		if err != nil {
			t.Fatalf("expected mount 2 at maxPending==1 to succeed immediately, got: %v", err)
		}
		if err := cleanup2(); err != nil {
			t.Fatalf("cleanup2 failed: %v", err)
		}
		if _, err := os.Stat(filepath.Dir(mounts2[0].HostPath)); !os.IsNotExist(err) {
			t.Fatalf("expected mount 2 root removed, stat err=%v", err)
		}
	})

	t.Run("cancels cleanly via deterministic timer synchronization while retries remain pending", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		reaper, clock := newDeterministicReaper(ctx, t.TempDir(), 30*time.Second, 60*time.Second, tmpfsReaperMaxPending)

		for i := 0; i < 5; i++ {
			label := fmt.Sprintf("/fake/staging-%d", i)
			if !reaper.enqueue(label, func() error { return errPerm }) {
				t.Fatalf("enqueue %d failed unexpectedly", i)
			}
		}
		if got := reaper.pendingCount(); got != 5 {
			t.Fatalf("expected 5 pending cleanups, got %d", got)
		}
		if !reaper.isRunning() {
			t.Fatal("expected reaper worker to be running while retries are pending")
		}

		// Deterministically wait until the worker is parked on its timer before cancelling.
		ft := clock.awaitTimer(t)
		cancel()

		done := make(chan struct{})
		go func() {
			reaper.wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("reaper did not exit promptly on context cancellation")
		}
		if !ft.stopped.Load() {
			t.Fatal("expected parked timer to be stopped on context cancellation")
		}
		if reaper.isRunning() {
			t.Fatal("expected reaper.running == false after wait() returned")
		}

		// Enqueue after cancellation must reject without restarting the worker.
		if reaper.enqueue("/fake/after-cancel", func() error { return nil }) {
			t.Fatal("expected enqueue after cancel to return false")
		}
		if reaper.isRunning() {
			t.Fatal("expected reaper.running to remain false after post-cancel enqueue")
		}
	})
}

func TestLinuxDefaultTmpfsStagingBaseDir(t *testing.T) {
	tempDir := t.TempDir()
	runDir := t.TempDir()

	// Writable /run -> prefers /run/nomad-driver-nix-tmpfs.
	got := linuxDefaultTmpfsStagingBaseDir(runDir, tempDir, func(string) bool { return true })
	wantRun := filepath.Join(runDir, tmpfsStagingBaseDirName)
	if got != wantRun {
		t.Fatalf("writable runDir: got %q want %q", got, wantRun)
	}

	// Unwritable /run -> falls back to tempDir/nomad-driver-nix-tmpfs.
	got = linuxDefaultTmpfsStagingBaseDir(runDir, tempDir, func(string) bool { return false })
	wantTmp := filepath.Join(tempDir, tmpfsStagingBaseDirName)
	if got != wantTmp {
		t.Fatalf("unwritable runDir: got %q want %q", got, wantTmp)
	}

	// Missing /run -> falls back to tempDir/nomad-driver-nix-tmpfs.
	got = linuxDefaultTmpfsStagingBaseDir(filepath.Join(t.TempDir(), "no-run"), tempDir, func(string) bool { return true })
	if got != wantTmp {
		t.Fatalf("missing runDir: got %q want %q", got, wantTmp)
	}
}

type modeOverrideFileInfo struct {
	os.FileInfo
	mode os.FileMode
}

func (f modeOverrideFileInfo) Mode() os.FileMode { return f.mode }

func TestValidateStagingBaseDir_RejectsUnsafeBaseDirs(t *testing.T) {
	specs := []tmpfsMountSpec{{Target: "/tmp", Data: "mode=1777"}}

	assertRejected := func(t *testing.T, baseDir string, ops tmpfsMountOps, wantSubstr string, extraSubstrs ...string) {
		t.Helper()
		var mountCalled, unmountCalled bool
		ops.mount = func(string, string, string, uintptr, string) error {
			mountCalled = true
			return nil
		}
		ops.unmount = func(string, int) error {
			unmountCalled = true
			return nil
		}
		ops.isBusy = func(error) bool { return false }
		ops.isGone = func(error) bool { return false }
		ops.readMountInfo = func() (string, error) { return "", nil }

		wantAll := append([]string{wantSubstr}, extraSubstrs...)
		checkErr := func(op string, err error) {
			t.Helper()
			if err == nil {
				t.Fatalf("%s(%q): expected error containing %q, got nil", op, baseDir, wantAll)
			}
			for _, sub := range wantAll {
				if !strings.Contains(err.Error(), sub) {
					t.Fatalf("%s(%q): expected error containing %q, got %v", op, baseDir, sub, err)
				}
			}
		}

		_, _, mountErr := mountTmpfsSpecsWithReaper(baseDir, specs, ops, nil)
		checkErr("mountTmpfsSpecsWithReaper", mountErr)
		reconcileErr := reconcileOrphanedTmpfsMounts(context.Background(), baseDir, nil, ops, hclog.NewNullLogger())
		checkErr("reconcileOrphanedTmpfsMounts", reconcileErr)
		if mountCalled || unmountCalled {
			t.Fatalf("unsafe base dir must abort before mount/unmount syscalls (mount=%v unmount=%v)", mountCalled, unmountCalled)
		}
	}

	t.Run("rejects pre-existing symlink baseDir", func(t *testing.T) {
		parent := t.TempDir()
		realDir := filepath.Join(parent, "real")
		if err := os.Mkdir(realDir, 0o700); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(parent, "nomad-driver-nix-tmpfs")
		if err := os.Symlink(realDir, link); err != nil {
			t.Fatal(err)
		}
		assertRejected(t, link, tmpfsMountOps{}, "must not be a symlink")
	})

	t.Run("rejects non-0700 and special-bit baseDir modes with path and uid context", func(t *testing.T) {
		for _, mode := range []os.FileMode{
			0o777, 0o770, 0o755, 0o750, 0o720,
			os.ModeSticky | 0o700,
		} {
			dir := filepath.Join(t.TempDir(), fmt.Sprintf("mode-%v", mode))
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			// Explicit Chmod overrides process umask so test mode bits stick.
			if err := os.Chmod(dir, mode); err != nil {
				t.Fatal(err)
			}
			assertRejected(t, dir, tmpfsMountOps{}, dir, "unsafe mode", "uid=")
		}

		// Nix Linux sandboxes (filter-syscalls) block chmod with S_ISUID/S_ISGID
		// with EPERM, and non-root kernels silently strip setuid on directories,
		// so inject setuid/setgid modes via ops.lstat while preserving the real
		// FileInfo metadata (including Sys/UID).
		const modeMask = os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky
		for _, mode := range []os.FileMode{
			os.ModeSetgid | 0o700,
			os.ModeSetuid | 0o700,
			os.ModeSetuid | os.ModeSetgid | os.ModeSticky | 0o700,
		} {
			dir := filepath.Join(t.TempDir(), fmt.Sprintf("mode-%v", mode))
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			overrideMode := mode
			ops := tmpfsMountOps{
				lstat: func(p string) (os.FileInfo, error) {
					fi, err := os.Lstat(p)
					if err != nil {
						return nil, err
					}
					if p == dir {
						return modeOverrideFileInfo{
							FileInfo: fi,
							mode:     (fi.Mode() &^ modeMask) | overrideMode,
						}, nil
					}
					return fi, nil
				},
			}
			assertRejected(t, dir, ops, dir, "unsafe mode", "uid=")
		}
	})

	t.Run("accepts only exact 0700 across all 12-bit Unix modes", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "exact-mode-matrix")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		baseFI, err := os.Lstat(dir)
		if err != nil {
			t.Fatal(err)
		}
		const modeMask = os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky
		preservedType := baseFI.Mode() &^ modeMask

		for m := 0; m <= 0o7777; m++ {
			goMode := os.FileMode(m & 0o777)
			if m&0o4000 != 0 {
				goMode |= os.ModeSetuid
			}
			if m&0o2000 != 0 {
				goMode |= os.ModeSetgid
			}
			if m&0o1000 != 0 {
				goMode |= os.ModeSticky
			}
			fi := modeOverrideFileInfo{
				FileInfo: baseFI,
				mode:     preservedType | goMode,
			}
			err := validateStagingBaseInfo(dir, fi, tmpfsMountOps{})
			if m == 0o700 {
				if err != nil {
					t.Fatalf("mode 0%04o: expected nil, got %v", m, err)
				}
				continue
			}
			if err == nil {
				t.Fatalf("mode 0%04o (%v): expected rejection, got nil", m, goMode)
			}
			for _, sub := range []string{dir, "unsafe mode", "uid="} {
				if !strings.Contains(err.Error(), sub) {
					t.Fatalf("mode 0%04o (%v): expected error containing %q, got %v", m, goMode, sub, err)
				}
			}
		}
	})

	t.Run("rejects wrong-UID baseDir", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "wrong-uid")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		ops := tmpfsMountOps{
			geteuid: func() int { return 0 },
			fileUID: func(os.FileInfo) (uint32, bool) { return 65534, true },
		}
		assertRejected(t, dir, ops, "owned by uid 65534, want euid 0")
	})

	t.Run("fails closed when UID metadata is unavailable", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "no-uid-meta")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		ops := tmpfsMountOps{
			geteuid: func() int { return 0 },
			fileUID: func(os.FileInfo) (uint32, bool) { return 0, false },
		}
		assertRejected(t, dir, ops, "unable to verify directory owner uid")
	})
}

func TestReconcileOrphanedTmpfsMounts_TransientBaseEvalSymlinksRecovery(t *testing.T) {
	cases := []struct {
		name      string
		injectErr error
		wantMatch string
	}{
		{
			name:      "transient EIO",
			injectErr: errors.New("injected transient EIO in EvalSymlinks"),
			wantMatch: "injected transient EIO in EvalSymlinks",
		},
		{
			name:      "transient ErrNotExist",
			injectErr: os.ErrNotExist,
			wantMatch: os.ErrNotExist.Error(),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			realParent := t.TempDir()
			realBase := filepath.Join(realParent, "nomad-driver-nix-tmpfs")
			if err := os.Mkdir(realBase, 0o700); err != nil {
				t.Fatal(err)
			}
			linkParent := filepath.Join(t.TempDir(), "tmp-link")
			if err := os.Symlink(realParent, linkParent); err != nil {
				t.Fatal(err)
			}
			viaSymlinkBase := filepath.Join(linkParent, "nomad-driver-nix-tmpfs")

			rootName := "nomad-nix-tmpfs-eval-err"
			stagingRoot := filepath.Join(viaSymlinkBase, rootName)
			if err := os.Mkdir(stagingRoot, 0o700); err != nil {
				t.Fatal(err)
			}
			ownerPath := filepath.Join(stagingRoot, tmpfsOwnerPIDFile)
			if err := os.WriteFile(ownerPath, []byte("999999\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			resolvedRealBase, err := filepath.EvalSymlinks(realBase)
			if err != nil {
				t.Fatal(err)
			}
			canonicalRoot := filepath.Join(resolvedRealBase, rootName)

			clock := newFakeReaperClock()
			reaper := newTmpfsReaperWithConfig(ctx, hclog.NewNullLogger(), viaSymlinkBase, 1*time.Second, 5*time.Second, 2)
			reaper.now = clock.now
			reaper.newTimer = clock.newTimer

			var evalAttempts atomic.Int32
			var unmounted []string
			var mu sync.Mutex
			ops := tmpfsMountOps{
				evalSymlinks: func(p string) (string, error) {
					if evalAttempts.Add(1) == 1 {
						return "", tc.injectErr
					}
					return filepath.EvalSymlinks(p)
				},
				readMountInfo: func() (string, error) {
					return fmt.Sprintf("100 1 0:50 / %s rw,relatime - ext4 /dev/sda1 rw\n", canonicalRoot), nil
				},
				unmount: func(target string, flags int) error {
					mu.Lock()
					unmounted = append(unmounted, target)
					mu.Unlock()
					return nil
				},
				isBusy: func(error) bool { return false },
				isGone: func(error) bool { return false },
			}

			err = reconcileOrphanedTmpfsBases(ctx, []string{viaSymlinkBase}, reaper, ops, hclog.NewNullLogger())
			if err == nil || !strings.Contains(err.Error(), tc.wantMatch) {
				t.Fatalf("expected transient EvalSymlinks error containing %q, got %v", tc.wantMatch, err)
			}
			// Marker and stagingRoot must be preserved until canonicalization succeeds.
			if _, statErr := os.Lstat(ownerPath); statErr != nil {
				t.Fatalf("expected owner marker preserved on transient EvalSymlinks failure: %v", statErr)
			}
			mu.Lock()
			gotUnmounts := len(unmounted)
			mu.Unlock()
			if gotUnmounts != 0 {
				t.Fatalf("expected zero unmounts before canonicalization succeeded, got %d", gotUnmounts)
			}

			if wait := clock.awaitAndFire(t); wait != 1*time.Second {
				t.Fatalf("expected 1s rescan backoff, got %v", wait)
			}
			reaper.wait()

			mu.Lock()
			gotTargets := append([]string(nil), unmounted...)
			mu.Unlock()
			if len(gotTargets) != 1 || gotTargets[0] != canonicalRoot {
				t.Fatalf("expected root-only bind mount %q unmounted on retry, got %v", canonicalRoot, gotTargets)
			}
			if _, statErr := os.Stat(stagingRoot); !os.IsNotExist(statErr) {
				t.Fatalf("expected stagingRoot removed after recovery, stat err=%v", statErr)
			}
		})
	}
}
