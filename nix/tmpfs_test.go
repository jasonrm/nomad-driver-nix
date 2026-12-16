package nix

import (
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
	"strings"
	"testing"
	"time"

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

		base := t.TempDir()
		mounts, cleanup, err := mountTmpfsSpecsWithOps(base, specs, ops)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(mounts) != len(specs) {
			t.Fatalf("got %d mounts, want %d", len(mounts), len(specs))
		}

		stagingRoot := filepath.Dir(mounts[0].HostPath)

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

				base := t.TempDir()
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

		base := t.TempDir()
		mounts, cleanup, err := mountTmpfsSpecsWithOps(base, specs[:2], ops)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		stagingRoot := filepath.Dir(mounts[0].HostPath)

		// First attempt fails on child 1, succeeds on child 0, preserves stagingRoot.
		if err := cleanup(); err == nil {
			t.Fatal("expected first cleanup to return transient error")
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

		base := t.TempDir()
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

		base := t.TempDir()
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
