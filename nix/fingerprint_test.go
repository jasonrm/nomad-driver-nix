package nix

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/nomad/plugins/drivers"
	pstructs "github.com/hashicorp/nomad/plugins/shared/structs"
)

func newTestFingerprintDriver(t *testing.T) (*Driver, *bytes.Buffer) {
	t.Helper()
	var logs bytes.Buffer
	logger := hclog.New(&hclog.LoggerOptions{
		Level:  hclog.Warn,
		Output: &logs,
	})
	d := NewPlugin(logger).(*Driver)
	t.Cleanup(d.signalShutdown)
	return d, &logs
}

func assertStringAttr(t *testing.T, attrs map[string]*pstructs.Attribute, key, want string) {
	t.Helper()
	attr, ok := attrs[key]
	if !ok {
		t.Fatalf("missing attribute %q", key)
	}
	got, ok := attr.GetString()
	if !ok || got != want {
		t.Fatalf("attribute %q = (%q, %v), want (%q, true)", key, got, ok, want)
	}
}

func assertBoolAttr(t *testing.T, attrs map[string]*pstructs.Attribute, key string, want bool) {
	t.Helper()
	attr, ok := attrs[key]
	if !ok {
		t.Fatalf("missing attribute %q", key)
	}
	got, ok := attr.GetBool()
	if !ok || got != want {
		t.Fatalf("attribute %q = (%v, %v), want (%v, true)", key, got, ok, want)
	}
}

// TestBuildFingerprint_LinuxNonRootNoClobber is a regression test ensuring
// non-root Linux leaves fingerprintSuccessful() false across repeated ticks
// rather than clobbering it back to true.
func TestBuildFingerprint_LinuxNonRootNoClobber(t *testing.T) {
	d, logs := newTestFingerprintDriver(t)
	if !d.fingerprintSuccessful() {
		t.Fatal("fresh driver should report fingerprintSuccessful() == true before first tick")
	}

	nonRootLinux := fingerprintEnv{
		goos:             "linux",
		getuid:           func() int { return 1000 },
		lookPath:         func(string) (string, error) { return "/usr/bin/nix", nil },
		nixVersion:       func(context.Context) (string, error) { return "nix (Nix) 2.24.10", nil },
		sandboxAvailable: func() bool { return false },
	}
	rootLinux := nonRootLinux
	rootLinux.getuid = func() int { return 0 }

	for tick := 1; tick <= 3; tick++ {
		fp := d.buildFingerprintWith(nonRootLinux)
		if fp.Health != drivers.HealthStateUndetected {
			t.Fatalf("tick %d: Health = %q, want %q", tick, fp.Health, drivers.HealthStateUndetected)
		}
		if fp.HealthDescription != "nix driver requires root on Linux for isolation" {
			t.Fatalf("tick %d: HealthDescription = %q", tick, fp.HealthDescription)
		}
		if _, exists := fp.Attributes["driver.nix.isolation"]; exists {
			t.Fatalf("tick %d: unexpected driver.nix.isolation attribute on non-root Linux", tick)
		}
		if d.fingerprintSuccessful() {
			t.Fatalf("tick %d: fingerprintSuccessful() = true on non-root Linux, want false", tick)
		}
	}
	if logs.Len() != 0 {
		t.Fatalf("expected no warn logs on non-root Linux ticks, got: %s", logs.String())
	}

	// Recover to healthy (false -> true), then transition back to non-root (true -> false).
	fp := d.buildFingerprintWith(rootLinux)
	if fp.Health != drivers.HealthStateHealthy || !d.fingerprintSuccessful() {
		t.Fatalf("recovery failed: Health=%q, fingerprintSuccessful()=%v", fp.Health, d.fingerprintSuccessful())
	}

	fp = d.buildFingerprintWith(nonRootLinux)
	if fp.Health != drivers.HealthStateUndetected || d.fingerprintSuccessful() {
		t.Fatalf("healthy->non-root transition failed: Health=%q, fingerprintSuccessful()=%v", fp.Health, d.fingerprintSuccessful())
	}
}

func TestBuildFingerprint_PlatformMatrix(t *testing.T) {
	const (
		nixPath = "/nix/var/nix/profiles/default/bin/nix"
		nixVer  = "nix (Nix) 2.24.10"
	)

	tests := []struct {
		name            string
		env             fingerprintEnv
		wantHealth      drivers.HealthState
		wantDesc        string
		wantSuccess     bool
		wantIsolation   string
		wantNixVersion  string
		wantNoAttrs     bool
		wantWarnSubstr  string
		wantNoWarnLogs  bool
	}{
		{
			name: "linux root",
			env: fingerprintEnv{
				goos:             "linux",
				getuid:           func() int { return 0 },
				lookPath:         func(string) (string, error) { return nixPath, nil },
				nixVersion:       func(context.Context) (string, error) { return nixVer, nil },
				sandboxAvailable: func() bool { return false },
			},
			wantHealth:     drivers.HealthStateHealthy,
			wantDesc:       drivers.DriverHealthy,
			wantSuccess:    true,
			wantIsolation:  "libcontainer",
			wantNixVersion: nixVer,
			wantNoWarnLogs: true,
		},
		{
			name: "linux non-root uid 1000",
			env: fingerprintEnv{
				goos:             "linux",
				getuid:           func() int { return 1000 },
				lookPath:         func(string) (string, error) { return nixPath, nil },
				nixVersion:       func(context.Context) (string, error) { return nixVer, nil },
				sandboxAvailable: func() bool { return false },
			},
			wantHealth:     drivers.HealthStateUndetected,
			wantDesc:       "nix driver requires root on Linux for isolation",
			wantSuccess:    false,
			wantNixVersion: nixVer,
			wantNoWarnLogs: true,
		},
		{
			name: "linux non-root nobody",
			env: fingerprintEnv{
				goos:             "linux",
				getuid:           func() int { return 65534 },
				lookPath:         func(string) (string, error) { return nixPath, nil },
				nixVersion:       func(context.Context) (string, error) { return nixVer, nil },
				sandboxAvailable: func() bool { return false },
			},
			wantHealth:     drivers.HealthStateUndetected,
			wantDesc:       "nix driver requires root on Linux for isolation",
			wantSuccess:    false,
			wantNixVersion: nixVer,
			wantNoWarnLogs: true,
		},
		{
			name: "darwin sandbox available",
			env: fingerprintEnv{
				goos:             "darwin",
				getuid:           func() int { return 501 },
				lookPath:         func(string) (string, error) { return nixPath, nil },
				nixVersion:       func(context.Context) (string, error) { return nixVer, nil },
				sandboxAvailable: func() bool { return true },
			},
			wantHealth:     drivers.HealthStateHealthy,
			wantDesc:       drivers.DriverHealthy,
			wantSuccess:    true,
			wantIsolation:  "sandbox",
			wantNixVersion: nixVer,
			wantNoWarnLogs: true,
		},
		{
			name: "darwin sandbox unavailable",
			env: fingerprintEnv{
				goos:             "darwin",
				getuid:           func() int { return 501 },
				lookPath:         func(string) (string, error) { return nixPath, nil },
				nixVersion:       func(context.Context) (string, error) { return nixVer, nil },
				sandboxAvailable: func() bool { return false },
			},
			wantHealth:     drivers.HealthStateHealthy,
			wantDesc:       drivers.DriverHealthy,
			wantSuccess:    true,
			wantIsolation:  "none",
			wantNixVersion: nixVer,
			wantNoWarnLogs: true,
		},
		{
			name: "unsupported os freebsd",
			env: fingerprintEnv{
				goos:             "freebsd",
				getuid:           func() int { return 0 },
				lookPath:         func(string) (string, error) { return nixPath, nil },
				nixVersion:       func(context.Context) (string, error) { return nixVer, nil },
				sandboxAvailable: func() bool { return false },
			},
			wantHealth:     drivers.HealthStateUndetected,
			wantDesc:       "nix driver unsupported on freebsd",
			wantSuccess:    false,
			wantNixVersion: nixVer,
			wantNoWarnLogs: true,
		},
		{
			name: "unsupported os windows",
			env: fingerprintEnv{
				goos:             "windows",
				getuid:           func() int { return -1 },
				lookPath:         func(string) (string, error) { return nixPath, nil },
				nixVersion:       func(context.Context) (string, error) { return nixVer, nil },
				sandboxAvailable: func() bool { return false },
			},
			wantHealth:     drivers.HealthStateUndetected,
			wantDesc:       "nix driver unsupported on windows",
			wantSuccess:    false,
			wantNixVersion: nixVer,
			wantNoWarnLogs: true,
		},
		{
			name: "missing nix",
			env: fingerprintEnv{
				goos:             "linux",
				getuid:           func() int { return 0 },
				lookPath:         func(string) (string, error) { return "", errors.New("not found") },
				nixVersion:       func(context.Context) (string, error) { return "", errors.New("should not be called") },
				sandboxAvailable: func() bool { return false },
			},
			wantHealth:     drivers.HealthStateUnhealthy,
			wantDesc:       "nix binary not found on PATH",
			wantSuccess:    false,
			wantNoAttrs:    true,
			wantWarnSubstr: "nix binary not found on PATH",
		},
		{
			name: "nixVersion error still healthy",
			env: fingerprintEnv{
				goos:             "linux",
				getuid:           func() int { return 0 },
				lookPath:         func(string) (string, error) { return nixPath, nil },
				nixVersion:       func(context.Context) (string, error) { return "", errors.New("exit status 1") },
				sandboxAvailable: func() bool { return false },
			},
			wantHealth:     drivers.HealthStateHealthy,
			wantDesc:       drivers.DriverHealthy,
			wantSuccess:    true,
			wantIsolation:  "libcontainer",
			wantWarnSubstr: "could not determine nix version",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d, logs := newTestFingerprintDriver(t)
			fp := d.buildFingerprintWith(tc.env)

			if fp.Health != tc.wantHealth {
				t.Fatalf("Health = %q, want %q", fp.Health, tc.wantHealth)
			}
			if fp.HealthDescription != tc.wantDesc {
				t.Fatalf("HealthDescription = %q, want %q", fp.HealthDescription, tc.wantDesc)
			}
			if d.fingerprintSuccessful() != tc.wantSuccess {
				t.Fatalf("fingerprintSuccessful() = %v, want %v", d.fingerprintSuccessful(), tc.wantSuccess)
			}

			if tc.wantNoAttrs {
				if len(fp.Attributes) != 0 {
					t.Fatalf("expected empty attributes, got %v", fp.Attributes)
				}
			} else {
				assertBoolAttr(t, fp.Attributes, "driver.nix", true)
				assertStringAttr(t, fp.Attributes, "driver.nix.version", PluginVersion)
				assertStringAttr(t, fp.Attributes, "driver.nix.build_sha", PluginBuildSHA)
				assertStringAttr(t, fp.Attributes, "driver.nix.os_type", tc.env.goos)
				assertStringAttr(t, fp.Attributes, "driver.nix.nix_path", nixPath)

				if tc.wantNixVersion != "" {
					assertStringAttr(t, fp.Attributes, "driver.nix.nix_version", tc.wantNixVersion)
				} else if _, exists := fp.Attributes["driver.nix.nix_version"]; exists {
					t.Fatalf("unexpected driver.nix.nix_version attribute: %v", fp.Attributes["driver.nix.nix_version"])
				}

				if tc.wantIsolation != "" {
					assertStringAttr(t, fp.Attributes, "driver.nix.isolation", tc.wantIsolation)
				} else if _, exists := fp.Attributes["driver.nix.isolation"]; exists {
					t.Fatalf("unexpected driver.nix.isolation attribute: %v", fp.Attributes["driver.nix.isolation"])
				}
			}

			logOut := logs.String()
			if tc.wantNoWarnLogs && logOut != "" {
				t.Fatalf("expected no warn logs, got: %s", logOut)
			}
			if tc.wantWarnSubstr != "" && !strings.Contains(logOut, tc.wantWarnSubstr) {
				t.Fatalf("expected warn log containing %q, got: %s", tc.wantWarnSubstr, logOut)
			}
		})
	}
}

func TestBuildFingerprint_MissingNixWarningTransitions(t *testing.T) {
	d, logs := newTestFingerprintDriver(t)

	missingNix := fingerprintEnv{
		goos:             "linux",
		getuid:           func() int { return 0 },
		lookPath:         func(string) (string, error) { return "", errors.New("not found") },
		nixVersion:       func(context.Context) (string, error) { return "nix (Nix) 2.24.10", nil },
		sandboxAvailable: func() bool { return false },
	}
	healthyLinux := missingNix
	healthyLinux.lookPath = func(string) (string, error) { return "/usr/bin/nix", nil }
	nonRootLinux := healthyLinux
	nonRootLinux.getuid = func() int { return 1000 }

	warnCount := func() int {
		return strings.Count(logs.String(), "nix binary not found on PATH")
	}

	// nil -> missing nix: logs once
	d.buildFingerprintWith(missingNix)
	if got := warnCount(); got != 1 {
		t.Fatalf("initial missing-nix warn count = %d, want 1", got)
	}
	if d.fingerprintSuccessful() {
		t.Fatal("fingerprintSuccessful() should be false after missing nix")
	}

	// false -> missing nix: suppressed
	d.buildFingerprintWith(missingNix)
	if got := warnCount(); got != 1 {
		t.Fatalf("repeated missing-nix warn count = %d, want 1", got)
	}

	// false -> healthy -> missing nix: re-arms and logs once more
	d.buildFingerprintWith(healthyLinux)
	if !d.fingerprintSuccessful() {
		t.Fatal("fingerprintSuccessful() should be true after healthy tick")
	}
	d.buildFingerprintWith(missingNix)
	if got := warnCount(); got != 2 {
		t.Fatalf("post-recovery missing-nix warn count = %d, want 2", got)
	}

	// healthy -> non-root Linux (false) -> missing nix: must NOT log
	d.buildFingerprintWith(healthyLinux)
	d.buildFingerprintWith(nonRootLinux)
	if d.fingerprintSuccessful() {
		t.Fatal("fingerprintSuccessful() should be false after non-root Linux")
	}
	d.buildFingerprintWith(missingNix)
	if got := warnCount(); got != 2 {
		t.Fatalf("missing-nix after non-root Linux warn count = %d, want 2", got)
	}
}

type fpStepKind int

const (
	stepMissingNix fpStepKind = iota
	stepLinuxNonRoot
	stepLinuxRoot
	stepDarwinSandbox
	stepDarwinNoSandbox
	stepUnsupportedOS
)

type fpStep struct {
	kind          fpStepKind
	goos          string
	uid           int
	sandbox       bool
	nixVersionErr bool
}

func (s fpStep) String() string {
	return fmt.Sprintf("{kind=%d os=%q uid=%d sandbox=%v verErr=%v}", s.kind, s.goos, s.uid, s.sandbox, s.nixVersionErr)
}

func (s fpStep) toEnv() fingerprintEnv {
	return fingerprintEnv{
		goos:   s.goos,
		getuid: func() int { return s.uid },
		lookPath: func(string) (string, error) {
			if s.kind == stepMissingNix {
				return "", errors.New("nix not on PATH")
			}
			return "/nix/var/nix/profiles/default/bin/nix", nil
		},
		nixVersion: func(context.Context) (string, error) {
			if s.nixVersionErr {
				return "", errors.New("nix --version failed")
			}
			return "nix (Nix) 2.24.10", nil
		},
		sandboxAvailable: func() bool { return s.sandbox },
	}
}

func (s fpStep) expectedHealth() drivers.HealthState {
	switch s.kind {
	case stepMissingNix:
		return drivers.HealthStateUnhealthy
	case stepLinuxNonRoot, stepUnsupportedOS:
		return drivers.HealthStateUndetected
	case stepLinuxRoot, stepDarwinSandbox, stepDarwinNoSandbox:
		return drivers.HealthStateHealthy
	default:
		panic(fmt.Sprintf("unknown step kind %d", s.kind))
	}
}

func genFPStep(rng *rand.Rand) fpStep {
	unsupportedOSes := []string{"freebsd", "windows", "openbsd", "plan9", ""}
	nonRootUIDs := []int{1, 501, 1000, 65534}
	verErr := rng.IntN(4) == 0

	switch fpStepKind(rng.IntN(6)) {
	case stepMissingNix:
		oses := []string{"linux", "darwin", "freebsd"}
		return fpStep{
			kind:          stepMissingNix,
			goos:          oses[rng.IntN(len(oses))],
			uid:           rng.IntN(2) * 1000,
			sandbox:       rng.IntN(2) == 0,
			nixVersionErr: verErr,
		}
	case stepLinuxNonRoot:
		return fpStep{
			kind:          stepLinuxNonRoot,
			goos:          "linux",
			uid:           nonRootUIDs[rng.IntN(len(nonRootUIDs))],
			nixVersionErr: verErr,
		}
	case stepLinuxRoot:
		return fpStep{
			kind:          stepLinuxRoot,
			goos:          "linux",
			uid:           0,
			nixVersionErr: verErr,
		}
	case stepDarwinSandbox:
		return fpStep{
			kind:          stepDarwinSandbox,
			goos:          "darwin",
			uid:           nonRootUIDs[rng.IntN(len(nonRootUIDs))],
			sandbox:       true,
			nixVersionErr: verErr,
		}
	case stepDarwinNoSandbox:
		return fpStep{
			kind:          stepDarwinNoSandbox,
			goos:          "darwin",
			uid:           nonRootUIDs[rng.IntN(len(nonRootUIDs))],
			sandbox:       false,
			nixVersionErr: verErr,
		}
	default:
		return fpStep{
			kind:          stepUnsupportedOS,
			goos:          unsupportedOSes[rng.IntN(len(unsupportedOSes))],
			uid:           0,
			nixVersionErr: verErr,
		}
	}
}

func checkFPSequence(steps []fpStep) error {
	var logs bytes.Buffer
	d := NewPlugin(hclog.New(&hclog.LoggerOptions{
		Level:  hclog.Warn,
		Output: &logs,
	})).(*Driver)
	defer d.signalShutdown()

	var prevState *bool // nil before first tick

	for tick, step := range steps {
		logs.Reset()
		fp := d.buildFingerprintWith(step.toEnv())

		wantHealth := step.expectedHealth()
		if fp.Health != wantHealth {
			return fmt.Errorf("tick %d (%s): Health=%q, want %q", tick, step, fp.Health, wantHealth)
		}

		wantHealthy := fp.Health == drivers.HealthStateHealthy
		if d.fingerprintSuccess == nil {
			return fmt.Errorf("tick %d (%s): fingerprintSuccess remained nil", tick, step)
		}
		if d.fingerprintSuccessful() != wantHealthy {
			return fmt.Errorf("tick %d (%s): fingerprintSuccessful()=%v, want %v (Health=%q)",
				tick, step, d.fingerprintSuccessful(), wantHealthy, fp.Health)
		}

		tickLogs := logs.String()
		gotMissingWarns := strings.Count(tickLogs, "nix binary not found on PATH")
		wantMissingWarns := 0
		if step.kind == stepMissingNix && (prevState == nil || *prevState) {
			wantMissingWarns = 1
		}
		if gotMissingWarns != wantMissingWarns {
			return fmt.Errorf("tick %d (%s): missing-nix warn count=%d, want %d (prevState=%v, logs=%q)",
				tick, step, gotMissingWarns, wantMissingWarns, prevState, tickLogs)
		}

		gotVerWarns := strings.Count(tickLogs, "could not determine nix version")
		wantVerWarns := 0
		if step.kind != stepMissingNix && step.nixVersionErr {
			wantVerWarns = 1
		}
		if gotVerWarns != wantVerWarns {
			return fmt.Errorf("tick %d (%s): nix-version warn count=%d, want %d (logs=%q)",
				tick, step, gotVerWarns, wantVerWarns, tickLogs)
		}

		next := wantHealthy
		prevState = &next
	}
	return nil
}

func shrinkFPSequence(steps []fpStep) ([]fpStep, error) {
	cur := append([]fpStep(nil), steps...)
	curErr := checkFPSequence(cur)
	for changed := true; changed && len(cur) > 1; {
		changed = false
		for i := range cur {
			cand := make([]fpStep, 0, len(cur)-1)
			cand = append(cand, cur[:i]...)
			cand = append(cand, cur[i+1:]...)
			if err := checkFPSequence(cand); err != nil {
				cur = cand
				curErr = err
				changed = true
				break
			}
		}
	}
	return cur, curErr
}

// TestBuildFingerprint_StateMachineProperty verifies over deterministic seeded
// random sequences of environment states that:
//  1. After every tick t, d.fingerprintSuccessful() == (fp.Health == drivers.HealthStateHealthy).
//  2. Missing-nix warning logs fire iff transitioning into missing-nix from nil or true.
//  3. nixVersion warning logs fire iff nix is found and nixVersion fails.
func TestBuildFingerprint_StateMachineProperty(t *testing.T) {
	const (
		seed1    uint64 = 0x5f3759df12345678
		seed2    uint64 = 0x9e3779b97f4a7c15
		numCases        = 250
		maxSteps        = 40
	)
	t.Logf("seed=(%#x,%#x)", seed1, seed2)
	rng := rand.New(rand.NewPCG(seed1, seed2))

	for c := range numCases {
		n := 1 + rng.IntN(maxSteps)
		steps := make([]fpStep, n)
		for i := range steps {
			steps[i] = genFPStep(rng)
		}
		if err := checkFPSequence(steps); err != nil {
			minSteps, minErr := shrinkFPSequence(steps)
			t.Fatalf("seed=(%#x,%#x) case=%d failed: %v\nshrunk (%d -> %d steps): %v\nshrunk error: %v",
				seed1, seed2, c, err, len(steps), len(minSteps), minSteps, minErr)
		}
	}
}

// TestHandleFingerprint_UnblocksAndClosesOnCancelWithoutReader verifies that
// handleFingerprintWith does not leak a goroutine on an unbuffered channel when
// the caller cancels ctx (or the driver shuts down) without draining ch.
func TestHandleFingerprint_UnblocksAndClosesOnCancelWithoutReader(t *testing.T) {
	t.Run("caller ctx cancel while blocked on send", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var logs bytes.Buffer
			logger := hclog.New(&hclog.LoggerOptions{
				Level:  hclog.Warn,
				Output: &logs,
			})
			driverCtx, driverCancel := context.WithCancel(context.Background())
			defer driverCancel()
			d := &Driver{
				ctx:            driverCtx,
				signalShutdown: driverCancel,
				logger:         logger,
			}

			env := fingerprintEnv{
				goos:             "darwin",
				getuid:           func() int { return 501 },
				lookPath:         func(string) (string, error) { return "/nix/var/nix/profiles/default/bin/nix", nil },
				nixVersion:       func(context.Context) (string, error) { return "2.24.10", nil },
				sandboxAvailable: func() bool { return true },
			}

			ctx, cancel := context.WithCancel(context.Background())
			ch := make(chan *drivers.Fingerprint)
			done := make(chan struct{})
			go func() {
				defer close(done)
				d.handleFingerprintWith(ctx, ch, 10*time.Millisecond, env)
			}()

			// Wait until handleFingerprintWith is durably blocked on `case ch <- fp:`.
			synctest.Wait()

			// Cancel without ever reading from unbuffered ch.
			cancel()
			synctest.Wait()

			select {
			case <-done:
			default:
				t.Fatal("handleFingerprintWith leaked goroutine on ctx cancel while blocked on send")
			}
			if _, ok := <-ch; ok {
				t.Fatal("expected ch to be closed after handleFingerprintWith exit")
			}
			if logs.Len() != 0 {
				t.Fatalf("unexpected warn logs: %s", logs.String())
			}
		})
	})

	t.Run("driver shutdown cancels in-flight nixVersion without warning or state clobber", func(t *testing.T) {
		d, logs := newTestFingerprintDriver(t)
		// Seed failure state so a missing ctx.Err() guard would clobber it to true.
		d.setFingerprintFailure()
		if d.fingerprintSuccessful() {
			t.Fatal("expected seeded fingerprintSuccessful() == false")
		}
		inVersion := make(chan struct{})
		versionCanceled := make(chan error, 1)
		env := fingerprintEnv{
			goos:     "linux",
			getuid:   func() int { return 0 },
			lookPath: func(string) (string, error) { return "/usr/bin/nix", nil },
			nixVersion: func(ctx context.Context) (string, error) {
				close(inVersion)
				<-ctx.Done()
				versionCanceled <- ctx.Err()
				return "", ctx.Err()
			},
			sandboxAvailable: func() bool { return false },
		}

		ch := make(chan *drivers.Fingerprint)
		done := make(chan struct{})
		go func() {
			defer close(done)
			d.handleFingerprintWith(context.Background(), ch, time.Hour, env)
		}()

		select {
		case <-inVersion:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for nixVersion to start")
		}

		// Driver shutdown must cancel the in-flight nixVersion context and close ch.
		d.signalShutdown()

		select {
		case err := <-versionCanceled:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled in nixVersion, got %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("in-flight nixVersion was not canceled on driver shutdown")
		}

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("handleFingerprintWith did not exit after driver shutdown")
		}
		if _, ok := <-ch; ok {
			t.Fatal("expected ch closed without delivering partial canceled fingerprint")
		}
		if d.fingerprintSuccessful() {
			t.Fatal("expected canceled shutdown probe not to clobber fingerprintSuccess back to true")
		}
		if logs.Len() != 0 {
			t.Fatalf("expected no spurious warn logs on shutdown cancel, got: %s", logs.String())
		}
	})

	t.Run("already-canceled driver ctx exits immediately without running probe or clobbering state", func(t *testing.T) {
		d, logs := newTestFingerprintDriver(t)
		d.setFingerprintFailure()
		d.signalShutdown()

		probeCalled := false
		env := fingerprintEnv{
			goos:     "linux",
			getuid:   func() int { return 0 },
			lookPath: func(string) (string, error) { probeCalled = true; return "/usr/bin/nix", nil },
			nixVersion: func(context.Context) (string, error) {
				probeCalled = true
				return "2.24.10", nil
			},
			sandboxAvailable: func() bool { return false },
		}

		ch := make(chan *drivers.Fingerprint, 1)
		done := make(chan struct{})
		go func() {
			defer close(done)
			d.handleFingerprintWith(context.Background(), ch, time.Hour, env)
		}()

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("handleFingerprintWith did not exit on already-canceled driver ctx")
		}
		if _, ok := <-ch; ok {
			t.Fatal("expected ch closed without emitting a fingerprint")
		}
		if probeCalled {
			t.Fatal("probe should not run when driver ctx is already canceled")
		}
		if d.fingerprintSuccessful() {
			t.Fatal("expected seeded fingerprintSuccess=false preserved after shutdown")
		}
		if logs.Len() != 0 {
			t.Fatalf("unexpected warn logs: %s", logs.String())
		}
	})

	t.Run("driver shutdown during lookPath skips nixVersion", func(t *testing.T) {
		d, logs := newTestFingerprintDriver(t)
		d.setFingerprintFailure()

		nixVersionCalled := false
		env := fingerprintEnv{
			goos:   "linux",
			getuid: func() int { return 0 },
			lookPath: func(string) (string, error) {
				d.signalShutdown()
				return "/usr/bin/nix", nil
			},
			nixVersion: func(context.Context) (string, error) {
				nixVersionCalled = true
				return "2.24.10", nil
			},
			sandboxAvailable: func() bool { return false },
		}

		ch := make(chan *drivers.Fingerprint, 1)
		done := make(chan struct{})
		go func() {
			defer close(done)
			d.handleFingerprintWith(context.Background(), ch, time.Hour, env)
		}()

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("handleFingerprintWith did not exit after shutdown during lookPath")
		}
		if _, ok := <-ch; ok {
			t.Fatal("expected ch closed without emitting a fingerprint")
		}
		if nixVersionCalled {
			t.Fatal("nixVersion must not be invoked when driver shuts down during lookPath")
		}
		if d.fingerprintSuccessful() {
			t.Fatal("expected seeded fingerprintSuccess=false preserved")
		}
		if logs.Len() != 0 {
			t.Fatalf("unexpected warn logs: %s", logs.String())
		}
	})
}
