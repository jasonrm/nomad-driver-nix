package nix

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	hclog "github.com/hashicorp/go-hclog"
)

// TestHelperNixProcess is a re-exec helper subprocess used to test real OS
// pipe draining, process-group cancellation, and concurrent profile builds
// without relying on an external nix binary or shell tools.
func TestHelperNixProcess(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}

	if os.Getenv("GO_HELPER_ROLE") == "child" {
		if os.Getenv("GO_HELPER_IGNORE_SIGTERM") == "1" {
			signal.Ignore(syscall.SIGTERM)
		}
		if os.Getenv("GO_HELPER_CHILD_CLOSE_PIPES") == "1" {
			_ = os.Stdout.Close()
			_ = os.Stderr.Close()
		}
		if pidFile := os.Getenv("GO_HELPER_CHILD_PID_FILE"); pidFile != "" {
			_ = os.WriteFile(pidFile+".tmp", []byte(strconv.Itoa(os.Getpid())), 0600)
			_ = os.Rename(pidFile+".tmp", pidFile)
		}
		time.Sleep(time.Hour)
		os.Exit(0)
	}

	args := helperArgsAfterSeparator(os.Args)
	mode := os.Getenv("GO_HELPER_MODE")

	// Handle `nix path-info --json --recursive <path>`.
	if containsArg(args, "path-info") {
		switch mode {
		case "cancel-requisites":
			runCancelableHelper(false, false, false, false)
			return
		case "cancel-requisites-closed-pipes":
			if parentPIDFile := os.Getenv("GO_HELPER_PARENT_PID_FILE"); parentPIDFile != "" {
				_ = os.WriteFile(parentPIDFile+".tmp", []byte(strconv.Itoa(os.Getpid())), 0600)
				_ = os.Rename(parentPIDFile+".tmp", parentPIDFile)
			}
			_ = os.Stdout.Close()
			_ = os.Stderr.Close()
			if readyFile := os.Getenv("GO_HELPER_READY_FILE"); readyFile != "" {
				_ = os.WriteFile(readyFile+".tmp", []byte("closed"), 0600)
				_ = os.Rename(readyFile+".tmp", readyFile)
			}
			time.Sleep(time.Hour)
			os.Exit(0)
		case "requisites-oversized-stderr-ok":
			_, _ = os.Stderr.Write(bytes.Repeat([]byte("R"), 2*1024*1024+128*1024))
			_, _ = os.Stderr.Write([]byte("\n"))
		case "requisites-oversized-stderr-fail":
			_, _ = os.Stderr.Write(bytes.Repeat([]byte("E"), 2*1024*1024+128*1024))
			_, _ = os.Stderr.Write([]byte("\n"))
			os.Exit(1)
		}
		if lockReady := os.Getenv("GO_HELPER_REQUISITES_SIGNAL_FILE"); lockReady != "" {
			_ = os.WriteFile(lockReady+".tmp", []byte("req"), 0600)
			_ = os.Rename(lockReady+".tmp", lockReady)
		}
		if waitFile := os.Getenv("GO_HELPER_REQUISITES_WAIT_FILE"); waitFile != "" {
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := os.Stat(waitFile); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		storePath := args[len(args)-1]
		out := map[string]nixPathInfo{
			storePath: {
				Path:    storePath,
				NarSize: 4096,
			},
		}
		enc, err := json.Marshal(out)
		if err != nil {
			fmt.Fprintf(os.Stderr, "marshal failed: %v\n", err)
			os.Exit(2)
		}
		_, _ = os.Stdout.Write(enc)
		os.Exit(0)
	}

	profileLink := argValue(args, "--profile")
	if profileLink == "" {
		fmt.Fprintln(os.Stderr, "missing --profile argument")
		os.Exit(2)
	}

	switch mode {
	case "oversized-stderr-ok":
		// Emit valid event before, >2 MiB non-JSON line, >2 MiB @nix line, and valid event after.
		fmt.Fprintln(os.Stderr, `@nix {"action":"start","type":105,"text":"building before-oversized"}`)
		huge := bytes.Repeat([]byte("A"), 2*1024*1024+128*1024)
		_, _ = os.Stderr.Write(huge)
		_, _ = os.Stderr.Write([]byte("\n"))
		_, _ = os.Stderr.Write([]byte("@nix "))
		_, _ = os.Stderr.Write(bytes.Repeat([]byte("B"), 2*1024*1024+64*1024))
		_, _ = os.Stderr.Write([]byte("\n"))
		fmt.Fprintln(os.Stderr, `@nix {"action":"msg","level":2,"msg":"after-oversized-ok"}`)

		storePath := os.Getenv("GO_HELPER_STORE_PATH")
		if err := createFakeProfileLinks(profileLink, storePath, os.Getenv("GO_HELPER_ABS_GEN_LINK") == "1"); err != nil {
			fmt.Fprintf(os.Stderr, "failed creating fake profile: %v\n", err)
			os.Exit(2)
		}
		os.Exit(0)

	case "oversized-stderr-fail":
		huge := bytes.Repeat([]byte("Z"), 2*1024*1024+256*1024)
		_, _ = os.Stderr.Write(huge)
		_, _ = os.Stderr.Write([]byte("\n"))
		fmt.Fprintln(os.Stderr, `@nix {"action":"msg","level":0,"msg":"error: post-oversized root cause"}`)
		os.Exit(1)

	case "cancel-pgid":
		runCancelableHelper(false, false, false, false)

	case "cancel-pgid-ignore-sigterm":
		runCancelableHelper(true, true, false, false)

	case "leader-exits-child-ignores-sigterm":
		// Leader exits on SIGTERM during escalation grace period while child ignores SIGTERM.
		runCancelableHelper(false, true, false, false)

	case "detached-child-ignores-sigterm-closed-pipes":
		// Leader responds to SIGTERM, while descendant ignores SIGTERM and closes
		// inherited stdout/stderr before signaling readiness.
		runCancelableHelper(false, true, true, false)

	case "setsid-child-holds-stderr":
		// Leader spawns a child in a new session (Setsid: true) holding stderr open.
		runCancelableHelper(false, false, false, true)

	case "spawn-detached-and-exit":
		// Leader spawns a SIGTERM-ignoring child in the SAME process group with
		// closed pipes, waits for child PID file, then exits immediately.
		child := exec.Command(os.Args[0], "-test.run=^TestHelperNixProcess$")
		child.Env = append(os.Environ(),
			"GO_WANT_HELPER_PROCESS=1",
			"GO_HELPER_ROLE=child",
			"GO_HELPER_IGNORE_SIGTERM=1",
			"GO_HELPER_CHILD_CLOSE_PIPES=1",
		)
		if err := child.Start(); err != nil {
			fmt.Fprintf(os.Stderr, "failed to start helper child: %v\n", err)
			os.Exit(2)
		}
		if childPIDFile := os.Getenv("GO_HELPER_CHILD_PID_FILE"); childPIDFile != "" {
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := os.Stat(childPIDFile); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		os.Exit(0)

	case "close-stderr-then-sleep":
		if parentPIDFile := os.Getenv("GO_HELPER_PARENT_PID_FILE"); parentPIDFile != "" {
			_ = os.WriteFile(parentPIDFile+".tmp", []byte(strconv.Itoa(os.Getpid())), 0600)
			_ = os.Rename(parentPIDFile+".tmp", parentPIDFile)
		}
		fmt.Fprintln(os.Stderr, `@nix {"action":"start","type":105,"text":"CLOSING_STDERR"}`)
		_ = os.Stderr.Close()
		if readyFile := os.Getenv("GO_HELPER_READY_FILE"); readyFile != "" {
			_ = os.WriteFile(readyFile+".tmp", []byte("closed"), 0600)
			_ = os.Rename(readyFile+".tmp", readyFile)
		}
		time.Sleep(time.Hour)
		os.Exit(0)

	case "continuing-writer-ignore-sigpipe":
		signal.Ignore(syscall.SIGPIPE)
		signal.Ignore(syscall.SIGTERM)
		if parentPIDFile := os.Getenv("GO_HELPER_PARENT_PID_FILE"); parentPIDFile != "" {
			_ = os.WriteFile(parentPIDFile+".tmp", []byte(strconv.Itoa(os.Getpid())), 0600)
			_ = os.Rename(parentPIDFile+".tmp", parentPIDFile)
		}
		fmt.Fprintln(os.Stderr, `@nix {"action":"start","type":105,"text":"WRITER_STARTED"}`)
		chunk := bytes.Repeat([]byte("W"), 16*1024)
		for {
			_, _ = os.Stderr.Write(chunk)
			_, _ = os.Stderr.Write([]byte("\n"))
			time.Sleep(5 * time.Millisecond)
		}

	case "fast-ok":
		storePath := os.Getenv("GO_HELPER_STORE_PATH")
		if storePath == "" {
			storeRoot := os.Getenv("GO_HELPER_STORE_ROOT")
			attemptBase := filepath.Base(filepath.Dir(profileLink))
			storePath = filepath.Join(storeRoot, "profile-"+attemptBase)
			if err := createFakeStoreDir(storePath); err != nil {
				fmt.Fprintf(os.Stderr, "failed creating fake store dir: %v\n", err)
				os.Exit(2)
			}
		}
		if err := createFakeProfileLinks(profileLink, storePath, false); err != nil {
			fmt.Fprintf(os.Stderr, "failed creating fake profile links: %v\n", err)
			os.Exit(2)
		}
		os.Exit(0)

	case "concurrent-build":
		runConcurrentBuildHelper(profileLink)

	default:
		fmt.Fprintf(os.Stderr, "unknown helper mode: %q\n", mode)
		os.Exit(2)
	}
}

func runCancelableHelper(parentIgnoreSIGTERM, childIgnoreSIGTERM, childClosePipes, childSetsid bool) {
	if parentIgnoreSIGTERM {
		signal.Ignore(syscall.SIGTERM)
	}

	// Spawn a child in the SAME process group unless childSetsid is true.
	child := exec.Command(os.Args[0], "-test.run=^TestHelperNixProcess$")
	child.Env = append(os.Environ(), "GO_WANT_HELPER_PROCESS=1", "GO_HELPER_ROLE=child")
	if childIgnoreSIGTERM {
		child.Env = append(child.Env, "GO_HELPER_IGNORE_SIGTERM=1")
	}
	if childClosePipes {
		child.Env = append(child.Env, "GO_HELPER_CHILD_CLOSE_PIPES=1")
	}
	if childSetsid {
		child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	}
	child.Stderr = os.Stderr
	if err := child.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "failed to start helper child: %v\n", err)
		os.Exit(2)
	}

	childPIDFile := os.Getenv("GO_HELPER_CHILD_PID_FILE")
	if childPIDFile != "" {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(childPIDFile); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	if parentPIDFile := os.Getenv("GO_HELPER_PARENT_PID_FILE"); parentPIDFile != "" {
		_ = os.WriteFile(parentPIDFile+".tmp", []byte(strconv.Itoa(os.Getpid())), 0600)
		_ = os.Rename(parentPIDFile+".tmp", parentPIDFile)
	}

	if readyFile := os.Getenv("GO_HELPER_READY_FILE"); readyFile != "" {
		_ = os.WriteFile(readyFile, []byte("ready"), 0600)
	}
	fmt.Fprintln(os.Stderr, `@nix {"action":"start","type":105,"text":"READY_FOR_CANCEL"}`)
	time.Sleep(time.Hour)
	os.Exit(0)
}

func runConcurrentBuildHelper(profileLink string) {
	stateDir := os.Getenv("GO_HELPER_STATE_DIR")
	storeRoot := os.Getenv("GO_HELPER_STORE_ROOT")
	taskDir := os.Getenv("GO_HELPER_TASK_DIR")
	attemptDir := filepath.Dir(profileLink)
	attemptBase := filepath.Base(attemptDir)

	// Record that this attempt is actively mid-build.
	if err := os.WriteFile(filepath.Join(stateDir, "started-"+attemptBase), []byte(attemptBase), 0600); err != nil {
		fmt.Fprintf(os.Stderr, "failed writing started marker: %v\n", err)
		os.Exit(2)
	}

	// Wait until at least 2 concurrent builds have entered the build phase simultaneously.
	deadline := time.Now().Add(5 * time.Second)
	rendezvousReached := false
	for time.Now().Before(deadline) {
		matches, _ := filepath.Glob(filepath.Join(stateDir, "started-*"))
		if len(matches) >= 2 {
			rendezvousReached = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !rendezvousReached {
		fmt.Fprintln(os.Stderr, "rendezvous barrier timed out waiting for concurrent builds")
		os.Exit(4)
	}

	// Elect exactly one attempt to commit first while the other(s) remain mid-build.
	isFirst := false
	firstFile, err := os.OpenFile(filepath.Join(stateDir, "first-winner"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		isFirst = true
		_, _ = firstFile.WriteString(attemptBase)
		_ = firstFile.Close()
	}

	if !isFirst {
		// Wait deterministically until the first attempt has BOTH committed
		// taskDir/current-profile AND pruned the seeded legacy generation link
		// (proving pruneOldProfileAttempts completed while we are mid-build).
		legacyLink := filepath.Join(taskDir, "current-profile-1-link")
		commitDeadline := time.Now().Add(5 * time.Second)
		firstPruned := false
		for time.Now().Before(commitDeadline) {
			_, curErr := os.Lstat(filepath.Join(taskDir, "current-profile"))
			_, legErr := os.Lstat(legacyLink)
			if curErr == nil && errors.Is(legErr, os.ErrNotExist) {
				firstPruned = true
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !firstPruned {
			fmt.Fprintln(os.Stderr, "timed out waiting for first attempt commit and prune")
			os.Exit(5)
		}
		// Verify our own in-progress attempt directory was NOT clobbered.
		if _, err := os.Stat(attemptDir); err != nil {
			fmt.Fprintf(os.Stderr, "attemptDir was clobbered mid-build: %v\n", err)
			os.Exit(3)
		}
	}

	storePath := filepath.Join(storeRoot, "profile-"+attemptBase)
	if err := createFakeStoreDir(storePath); err != nil {
		fmt.Fprintf(os.Stderr, "failed creating fake store dir: %v\n", err)
		os.Exit(2)
	}
	if err := createFakeProfileLinks(profileLink, storePath, false); err != nil {
		fmt.Fprintf(os.Stderr, "failed creating fake profile links: %v\n", err)
		os.Exit(2)
	}
	os.Exit(0)
}

func createFakeStoreDir(storePath string) error {
	for _, sub := range []string{"bin", filepath.Join("etc", "ssl", "certs")} {
		if err := os.MkdirAll(filepath.Join(storePath, sub), 0755); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(storePath, "etc", "ssl", "certs", "ca-bundle.crt"), []byte("cert\n"), 0644)
}

func createFakeProfileLinks(profileLink, storePath string, absGenLink bool) error {
	genLink := profileLink + "-1-link"
	if err := os.Symlink(storePath, genLink); err != nil {
		return err
	}
	target := filepath.Base(genLink)
	if absGenLink {
		target = genLink
	}
	return os.Symlink(target, profileLink)
}

func helperArgsAfterSeparator(argv []string) []string {
	for i, a := range argv {
		if a == "--" {
			return argv[i+1:]
		}
	}
	return nil
}

func containsArg(args []string, target string) bool {
	for _, a := range args {
		if a == target {
			return true
		}
	}
	return false
}

func argValue(args []string, flag string) string {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}

func withHelperNixCommand(t *testing.T, extraEnv ...string) {
	t.Helper()
	orig := nixCommand
	nixCommand = func(args ...string) *exec.Cmd {
		cmdArgs := append([]string{"-test.run=^TestHelperNixProcess$", "--"}, args...)
		cmd := exec.Command(os.Args[0], cmdArgs...)
		cmd.Env = append(append(os.Environ(), "GO_WANT_HELPER_PROCESS=1"), extraEnv...)
		return cmd
	}
	t.Cleanup(func() {
		nixCommand = orig
	})
}

func evalPath(t *testing.T, p string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", p, err)
	}
	return resolved
}

func waitForProcessDead(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("process %d is still alive after %v", pid, timeout)
}

// waitForDescendantDead checks that a descendant process has terminated.
// On Linux, a killed descendant may briefly remain in zombie ('Z') state in
// /proc/<pid>/stat before its subreaper reaps it; treat both ESRCH and 'Z' as dead.
func waitForDescendantDead(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		if runtime.GOOS == "linux" && isLinuxZombie(pid) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("descendant process %d is still alive after %v", pid, timeout)
}

func isLinuxZombie(pid int) bool {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	s := string(data)
	idx := strings.LastIndexByte(s, ')')
	if idx < 0 || idx+2 >= len(s) {
		return false
	}
	return s[idx+2] == 'Z'
}

func readPIDFile(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("failed reading pid file %s: %v", path, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid pid in %s: %q", path, string(data))
	}
	return pid
}

func TestNixBuildProfileOversizedStderrDrainsWithoutDeadlock(t *testing.T) {
	t.Run("success_after_oversized_lines", func(t *testing.T) {
		taskDir := t.TempDir()
		storePath := filepath.Join(t.TempDir(), "fake-store-profile")
		if err := createFakeStoreDir(storePath); err != nil {
			t.Fatalf("createFakeStoreDir: %v", err)
		}

		withHelperNixCommand(t,
			"GO_HELPER_MODE=oversized-stderr-ok",
			"GO_HELPER_STORE_PATH="+storePath,
		)

		var logBuf bytes.Buffer
		logger := hclog.New(&hclog.LoggerOptions{
			Name:   "test",
			Output: &logBuf,
			Level:  hclog.Warn,
		})

		var progressMsgs []string
		progress := func(msg string) {
			progressMsgs = append(progressMsgs, msg)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		link := filepath.Join(taskDir, "current-profile")
		gotProfile, err := nixBuildProfile(ctx, taskDir, []string{"nixpkgs#hello"}, link, nil, logger, progress)
		if err != nil {
			t.Fatalf("nixBuildProfile failed: %v", err)
		}
		if gotProfile != evalPath(t, storePath) {
			t.Fatalf("profile path = %q, want %q", gotProfile, evalPath(t, storePath))
		}

		if !strings.Contains(logBuf.String(), "stderr line exceeded limit and was truncated") {
			t.Fatalf("expected truncation warning in logs, got:\n%s", logBuf.String())
		}

		foundBefore, foundAfter := false, false
		for _, m := range progressMsgs {
			if m == "building before-oversized" {
				foundBefore = true
			}
			if m == "after-oversized-ok" {
				foundAfter = true
			}
		}
		if !foundBefore || !foundAfter {
			t.Fatalf("expected progress messages before and after oversized lines, got %v", progressMsgs)
		}
	})

	t.Run("error_after_oversized_line_is_captured", func(t *testing.T) {
		taskDir := t.TempDir()
		withHelperNixCommand(t, "GO_HELPER_MODE=oversized-stderr-fail")

		var logBuf bytes.Buffer
		logger := hclog.New(&hclog.LoggerOptions{
			Name:   "test",
			Output: &logBuf,
			Level:  hclog.Warn,
		})

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		link := filepath.Join(taskDir, "current-profile")
		_, err := nixBuildProfile(ctx, taskDir, []string{"nixpkgs#broken"}, link, nil, logger, nil)
		if err == nil {
			t.Fatal("expected error from failing helper, got nil")
		}
		if !strings.Contains(err.Error(), "post-oversized root cause") {
			t.Fatalf("expected post-oversized error message to be captured, got: %v", err)
		}
		if !strings.Contains(logBuf.String(), "stderr line exceeded limit and was truncated") {
			t.Fatalf("expected truncation warning in logs, got:\n%s", logBuf.String())
		}
	})
}

func TestPrepareNixPackagesCancelKillsProcessGroupAndPreservesPriorProfile(t *testing.T) {
	cases := []struct {
		name           string
		mode           string
		grace          time.Duration
		maxCancelDelay time.Duration
	}{
		{
			name:           "sigterm_responsive_group_completes_well_below_grace",
			mode:           "cancel-pgid",
			grace:          2 * time.Second,
			maxCancelDelay: 1 * time.Second,
		},
		{
			name:           "sigterm_ignoring_group_escalates_to_sigkill",
			mode:           "cancel-pgid-ignore-sigterm",
			grace:          150 * time.Millisecond,
			maxCancelDelay: 3 * time.Second,
		},
		{
			name:           "detached_sigterm_ignoring_descendant_closed_pipes",
			mode:           "detached-child-ignores-sigterm-closed-pipes",
			grace:          2 * time.Second,
			maxCancelDelay: 1 * time.Second,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			origGrace := nixCancelGracePeriod
			nixCancelGracePeriod = tc.grace
			t.Cleanup(func() { nixCancelGracePeriod = origGrace })

			var sigtermCount, sigkillCount atomic.Int64
			origKill := killProcessGroupFn
			killProcessGroupFn = func(pid int, sig syscall.Signal) error {
				switch sig {
				case syscall.SIGTERM:
					sigtermCount.Add(1)
				case syscall.SIGKILL:
					sigkillCount.Add(1)
				}
				return origKill(pid, sig)
			}
			t.Cleanup(func() { killProcessGroupFn = origKill })

			taskDir := t.TempDir()
			priorStore := filepath.Join(t.TempDir(), "prior-store-profile")
			if err := createFakeStoreDir(priorStore); err != nil {
				t.Fatalf("createFakeStoreDir: %v", err)
			}
			priorAttemptDir := filepath.Join(taskDir, nixProfileAttemptPrefix+"prior")
			if err := os.MkdirAll(priorAttemptDir, 0755); err != nil {
				t.Fatalf("mkdir priorAttemptDir: %v", err)
			}
			if err := createFakeProfileLinks(filepath.Join(priorAttemptDir, "current-profile"), priorStore, false); err != nil {
				t.Fatalf("createFakeProfileLinks prior: %v", err)
			}
			if err := atomicSymlink(priorStore, filepath.Join(taskDir, "current-profile")); err != nil {
				t.Fatalf("atomicSymlink prior: %v", err)
			}

			pidDir := t.TempDir()
			parentPIDFile := filepath.Join(pidDir, "parent.pid")
			childPIDFile := filepath.Join(pidDir, "child.pid")

			withHelperNixCommand(t,
				"GO_HELPER_MODE="+tc.mode,
				"GO_HELPER_PARENT_PID_FILE="+parentPIDFile,
				"GO_HELPER_CHILD_PID_FILE="+childPIDFile,
			)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			ready := make(chan struct{}, 1)
			progress := func(msg string) {
				if msg == "READY_FOR_CANCEL" {
					select {
					case ready <- struct{}{}:
					default:
					}
				}
			}

			done := make(chan struct{})
			errCh := make(chan error, 1)
			go func() {
				defer close(done)
				_, err := prepareNixPackages(ctx, taskDir, "", []string{"nixpkgs#slow"}, "nixpkgs", nil, hclog.NewNullLogger(), progress)
				errCh <- err
			}()
			t.Cleanup(func() {
				cancel()
				select {
				case <-done:
				case <-time.After(3 * time.Second):
				}
			})

			select {
			case <-ready:
			case err := <-errCh:
				t.Fatalf("prepareNixPackages exited before ready: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for helper process readiness")
			}

			parentPID := readPIDFile(t, parentPIDFile)
			childPID := readPIDFile(t, childPIDFile)

			startCancel := time.Now()
			cancel()

			select {
			case err := <-errCh:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("expected context.Canceled, got: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("prepareNixPackages did not return promptly after cancellation")
			}
			if elapsed := time.Since(startCancel); elapsed > tc.maxCancelDelay {
				t.Fatalf("cancellation took %v (exceeded max %v; grace=%v)", elapsed, tc.maxCancelDelay, tc.grace)
			}

			if sigtermCount.Load() == 0 {
				t.Fatal("expected SIGTERM to be sent to process group")
			}
			if sigkillCount.Load() == 0 {
				t.Fatal("expected final SIGKILL cleanup on process group before reaping")
			}

			// Verify both parent and child (including detached closed-pipe descendants) are dead.
			waitForProcessDead(t, parentPID, 2*time.Second)
			waitForDescendantDead(t, childPID, 2*time.Second)

			// Prior committed profile and prior attempt dir must be preserved, and
			// the failed attempt dir must have been cleaned up.
			target, err := os.Readlink(filepath.Join(taskDir, "current-profile"))
			if err != nil {
				t.Fatalf("prior current-profile missing: %v", err)
			}
			if target != priorStore {
				t.Fatalf("prior current-profile = %q, want %q", target, priorStore)
			}

			entries, err := os.ReadDir(taskDir)
			if err != nil {
				t.Fatalf("ReadDir taskDir: %v", err)
			}
			var attemptDirs []string
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), nixProfileAttemptPrefix) {
					attemptDirs = append(attemptDirs, e.Name())
				}
			}
			if len(attemptDirs) != 1 || attemptDirs[0] != nixProfileAttemptPrefix+"prior" {
				t.Fatalf("expected only prior attempt dir to remain, got %v", attemptDirs)
			}
		})
	}
}

func TestNixBuildProfileObserverFailureTerminatesAndPropagatesError(t *testing.T) {
	origGrace := nixCancelGracePeriod
	nixCancelGracePeriod = 150 * time.Millisecond
	t.Cleanup(func() { nixCancelGracePeriod = origGrace })

	injectedObsErr := errors.New("simulated kqueue EMFILE")
	origObserve := waitLeaderExitNoReapFn
	waitLeaderExitNoReapFn = func(int) error {
		return injectedObsErr
	}
	t.Cleanup(func() { waitLeaderExitNoReapFn = origObserve })

	taskDir := t.TempDir()
	pidDir := t.TempDir()
	parentPIDFile := filepath.Join(pidDir, "parent.pid")

	// Helper closes stderr immediately and sleeps; without observer-error handling
	// this would hang waiting for cmd.Wait() forever.
	withHelperNixCommand(t,
		"GO_HELPER_MODE=close-stderr-then-sleep",
		"GO_HELPER_PARENT_PID_FILE="+parentPIDFile,
	)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	start := time.Now()
	_, err := nixBuildProfile(ctx, taskDir, []string{"nixpkgs#sleeper"}, filepath.Join(taskDir, "current-profile"), nil, hclog.NewNullLogger(), nil)
	if err == nil {
		t.Fatal("expected observer error, got nil")
	}
	if !errors.Is(err, injectedObsErr) {
		t.Fatalf("expected injected observer error to be propagated, got: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("nixBuildProfile hung after observer failure: %v", elapsed)
	}

	if _, statErr := os.Stat(parentPIDFile); statErr == nil {
		waitForProcessDead(t, readPIDFile(t, parentPIDFile), 2*time.Second)
	}
}

func TestNixBuildProfileCancelAfterCompletionZeroPostReapKills(t *testing.T) {
	taskDir := t.TempDir()
	storePath := filepath.Join(t.TempDir(), "fast-store-profile")
	if err := createFakeStoreDir(storePath); err != nil {
		t.Fatalf("createFakeStoreDir: %v", err)
	}

	withHelperNixCommand(t,
		"GO_HELPER_MODE=fast-ok",
		"GO_HELPER_STORE_PATH="+storePath,
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var waitEntered atomic.Bool
	var killCount atomic.Int64
	var killsAfterWaitEntry atomic.Int64
	origKill := killProcessGroupFn
	killProcessGroupFn = func(pid int, sig syscall.Signal) error {
		killCount.Add(1)
		if waitEntered.Load() {
			killsAfterWaitEntry.Add(1)
		}
		return origKill(pid, sig)
	}
	t.Cleanup(func() { killProcessGroupFn = origKill })

	// Instrument the actual cmd.Wait() boundary: cancel ctx right at wait entry
	// and verify watcher has already finished and 0 Kill calls ever occur.
	origWait := waitNixCmdFn
	waitNixCmdFn = func(cmd *exec.Cmd) error {
		waitEntered.Store(true)
		cancel()
		return origWait(cmd)
	}
	t.Cleanup(func() { waitNixCmdFn = origWait })

	link := filepath.Join(taskDir, "current-profile")
	got, err := nixBuildProfile(ctx, taskDir, []string{"nixpkgs#hello"}, link, nil, hclog.NewNullLogger(), nil)
	if err != nil {
		t.Fatalf("nixBuildProfile failed: %v", err)
	}
	if got != evalPath(t, storePath) {
		t.Fatalf("got %q, want %q", got, evalPath(t, storePath))
	}

	if !waitEntered.Load() {
		t.Fatal("expected instrumented waitNixCmdFn to be entered")
	}
	if n := killCount.Load(); n != 0 {
		t.Fatalf("expected 0 Kill calls for completed command, got %d", n)
	}
	if n := killsAfterWaitEntry.Load(); n != 0 {
		t.Fatalf("expected 0 Kill calls after waitNixCmdFn entry, got %d", n)
	}
}

func TestNixBuildProfileLeaderExitsDuringGracePeriod(t *testing.T) {
	origGrace := nixCancelGracePeriod
	nixCancelGracePeriod = 150 * time.Millisecond
	t.Cleanup(func() { nixCancelGracePeriod = origGrace })

	var waitEntered atomic.Bool
	var sigtermCount atomic.Int64
	var sigkillCount atomic.Int64
	var killsAfterWaitEntry atomic.Int64
	origKill := killProcessGroupFn
	killProcessGroupFn = func(pid int, sig syscall.Signal) error {
		if waitEntered.Load() {
			killsAfterWaitEntry.Add(1)
		}
		switch sig {
		case syscall.SIGTERM:
			sigtermCount.Add(1)
		case syscall.SIGKILL:
			sigkillCount.Add(1)
		}
		return origKill(pid, sig)
	}
	t.Cleanup(func() { killProcessGroupFn = origKill })

	origWait := waitNixCmdFn
	waitNixCmdFn = func(cmd *exec.Cmd) error {
		waitEntered.Store(true)
		return origWait(cmd)
	}
	t.Cleanup(func() { waitNixCmdFn = origWait })

	taskDir := t.TempDir()
	pidDir := t.TempDir()
	parentPIDFile := filepath.Join(pidDir, "parent.pid")
	childPIDFile := filepath.Join(pidDir, "child.pid")

	withHelperNixCommand(t,
		"GO_HELPER_MODE=leader-exits-child-ignores-sigterm",
		"GO_HELPER_PARENT_PID_FILE="+parentPIDFile,
		"GO_HELPER_CHILD_PID_FILE="+childPIDFile,
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ready := make(chan struct{}, 1)
	progress := func(msg string) {
		if msg == "READY_FOR_CANCEL" {
			select {
			case ready <- struct{}{}:
			default:
			}
		}
	}

	errCh := make(chan error, 1)
	go func() {
		_, err := nixBuildProfile(ctx, taskDir, []string{"nixpkgs#slow"}, filepath.Join(taskDir, "current-profile"), nil, hclog.NewNullLogger(), progress)
		errCh <- err
	}()

	select {
	case <-ready:
	case err := <-errCh:
		t.Fatalf("exited before ready: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ready")
	}

	parentPID := readPIDFile(t, parentPIDFile)
	childPID := readPIDFile(t, childPIDFile)

	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("nixBuildProfile did not return promptly when leader exited during grace period")
	}

	waitForProcessDead(t, parentPID, 2*time.Second)
	waitForDescendantDead(t, childPID, 2*time.Second)

	if !waitEntered.Load() {
		t.Fatal("expected waitNixCmdFn to be entered")
	}
	if sigtermCount.Load() == 0 || sigkillCount.Load() == 0 {
		t.Fatalf("expected SIGTERM and SIGKILL escalation before waitNixCmdFn, got sigterm=%d sigkill=%d", sigtermCount.Load(), sigkillCount.Load())
	}
	if n := killsAfterWaitEntry.Load(); n != 0 {
		t.Fatalf("expected 0 Kill calls after waitNixCmdFn entry, got %d", n)
	}
}

func TestNixBuildProfileCancelAfterStderrClose(t *testing.T) {
	taskDir := t.TempDir()
	pidDir := t.TempDir()
	parentPIDFile := filepath.Join(pidDir, "parent.pid")
	readyFile := filepath.Join(pidDir, "stderr-closed")

	withHelperNixCommand(t,
		"GO_HELPER_MODE=close-stderr-then-sleep",
		"GO_HELPER_PARENT_PID_FILE="+parentPIDFile,
		"GO_HELPER_READY_FILE="+readyFile,
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		_, err := nixBuildProfile(ctx, taskDir, []string{"nixpkgs#sleeper"}, filepath.Join(taskDir, "current-profile"), nil, hclog.NewNullLogger(), nil)
		errCh <- err
	}()

	// Wait until the helper has closed stderr and is still sleeping.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(readyFile); err != nil {
		t.Fatal("timed out waiting for helper to close stderr")
	}

	parentPID := readPIDFile(t, parentPIDFile)
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled after stderr close, got: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("nixBuildProfile failed to cancel subprocess that closed stderr and kept sleeping")
	}

	waitForProcessDead(t, parentPID, 2*time.Second)
}

func TestNixRequisitesCancelAfterPipesClosed(t *testing.T) {
	pidDir := t.TempDir()
	parentPIDFile := filepath.Join(pidDir, "parent.pid")
	readyFile := filepath.Join(pidDir, "pipes-closed")

	withHelperNixCommand(t,
		"GO_HELPER_MODE=cancel-requisites-closed-pipes",
		"GO_HELPER_PARENT_PID_FILE="+parentPIDFile,
		"GO_HELPER_READY_FILE="+readyFile,
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		_, err := nixRequisites(ctx, "/nix/store/fake", nil)
		errCh <- err
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(readyFile); err != nil {
		t.Fatal("timed out waiting for nixRequisites helper to close pipes")
	}

	parentPID := readPIDFile(t, parentPIDFile)
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled after stdout+stderr close, got: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("nixRequisites failed to cancel subprocess that closed stdout+stderr and kept sleeping")
	}

	waitForProcessDead(t, parentPID, 2*time.Second)
}

func TestNixRequisitesOversizedStderrBounded(t *testing.T) {
	t.Run("success_drains_over_2MiB_stderr", func(t *testing.T) {
		withHelperNixCommand(t, "GO_HELPER_MODE=requisites-oversized-stderr-ok")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		res, err := nixRequisites(ctx, "/nix/store/fake-profile", nil)
		if err != nil {
			t.Fatalf("nixRequisites failed on oversized stderr: %v", err)
		}
		if len(res.Paths) != 1 || res.Paths[0] != "/nix/store/fake-profile" {
			t.Fatalf("unexpected requisites result: %+v", res)
		}
	})

	t.Run("failure_caps_stderr_memory_and_marks_truncated", func(t *testing.T) {
		withHelperNixCommand(t, "GO_HELPER_MODE=requisites-oversized-stderr-fail")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		_, err := nixRequisites(ctx, "/nix/store/fake-profile", nil)
		if err == nil {
			t.Fatal("expected error from failing nixRequisites helper, got nil")
		}
		if !strings.Contains(err.Error(), "… (truncated)") {
			t.Fatalf("expected truncated marker in nixRequisites error, got len=%d", len(err.Error()))
		}
		if len(err.Error()) > maxRequisitesStderrBytes+4096 {
			t.Fatalf("nixRequisites error exceeded bounded stderr cap: len=%d", len(err.Error()))
		}
	})
}

type failAfterFirstLineReader struct {
	rc       io.ReadCloser
	err      error
	sawLine  bool
	injected bool
}

func (f *failAfterFirstLineReader) Read(p []byte) (int, error) {
	if f.injected {
		return 0, f.err
	}
	n, err := f.rc.Read(p)
	if !f.sawLine && bytes.IndexByte(p[:n], '\n') >= 0 {
		f.sawLine = true
		f.injected = true
		return n, nil
	}
	if f.sawLine {
		f.injected = true
		return 0, f.err
	}
	return n, err
}

func (f *failAfterFirstLineReader) Close() error {
	return f.rc.Close()
}

func TestNixBuildProfileInjectedStderrReadErrorStopsContinuingWriter(t *testing.T) {
	origGrace := nixCancelGracePeriod
	nixCancelGracePeriod = 150 * time.Millisecond
	t.Cleanup(func() { nixCancelGracePeriod = origGrace })

	injectedErr := errors.New("simulated subprocess stderr read failure")
	origWrap := wrapNixStderrPipe
	wrapNixStderrPipe = func(r io.ReadCloser) io.ReadCloser {
		return &failAfterFirstLineReader{rc: r, err: injectedErr}
	}
	t.Cleanup(func() { wrapNixStderrPipe = origWrap })

	taskDir := t.TempDir()
	pidDir := t.TempDir()
	parentPIDFile := filepath.Join(pidDir, "parent.pid")

	withHelperNixCommand(t,
		"GO_HELPER_MODE=continuing-writer-ignore-sigpipe",
		"GO_HELPER_PARENT_PID_FILE="+parentPIDFile,
	)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	start := time.Now()
	_, err := nixBuildProfile(ctx, taskDir, []string{"nixpkgs#noisy"}, filepath.Join(taskDir, "current-profile"), nil, hclog.NewNullLogger(), nil)
	if err == nil {
		t.Fatal("expected error from injected stderr read failure, got nil")
	}
	if !errors.Is(err, injectedErr) {
		t.Fatalf("expected injected read error to be preserved, got: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("nixBuildProfile hung on continuing writer after read error: %v", elapsed)
	}

	parentPID := readPIDFile(t, parentPIDFile)
	waitForProcessDead(t, parentPID, 2*time.Second)
}

func TestNixRequisitesCancelKillsProcessGroup(t *testing.T) {
	pidDir := t.TempDir()
	parentPIDFile := filepath.Join(pidDir, "parent.pid")
	childPIDFile := filepath.Join(pidDir, "child.pid")
	readyFile := filepath.Join(pidDir, "ready")

	withHelperNixCommand(t,
		"GO_HELPER_MODE=cancel-requisites",
		"GO_HELPER_PARENT_PID_FILE="+parentPIDFile,
		"GO_HELPER_CHILD_PID_FILE="+childPIDFile,
		"GO_HELPER_READY_FILE="+readyFile,
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		_, err := nixRequisites(ctx, "/nix/store/fake", nil)
		errCh <- err
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(readyFile); err != nil {
		t.Fatal("timed out waiting for nixRequisites helper readiness")
	}

	parentPID := readPIDFile(t, parentPIDFile)
	childPID := readPIDFile(t, childPIDFile)

	startCancel := time.Now()
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("nixRequisites did not return promptly after cancellation (elapsed=%v, parent=%d kill0=%v, child=%d kill0=%v, pgid=%d kill0=%v)",
			time.Since(startCancel),
			parentPID, syscall.Kill(parentPID, 0),
			childPID, syscall.Kill(childPID, 0),
			-parentPID, syscall.Kill(-parentPID, 0),
		)
	}

	waitForProcessDead(t, parentPID, 2*time.Second)
	waitForDescendantDead(t, childPID, 2*time.Second)
}

func TestNixBuildProfileCancelUnblocksSetsidDescendantHoldingStderr(t *testing.T) {
	origGrace := nixCancelGracePeriod
	origPipeGrace := nixPostKillPipeDrainGrace
	nixCancelGracePeriod = 100 * time.Millisecond
	nixPostKillPipeDrainGrace = 100 * time.Millisecond
	t.Cleanup(func() {
		nixCancelGracePeriod = origGrace
		nixPostKillPipeDrainGrace = origPipeGrace
	})

	taskDir := t.TempDir()
	pidDir := t.TempDir()
	parentPIDFile := filepath.Join(pidDir, "parent.pid")
	childPIDFile := filepath.Join(pidDir, "child.pid")

	withHelperNixCommand(t,
		"GO_HELPER_MODE=setsid-child-holds-stderr",
		"GO_HELPER_PARENT_PID_FILE="+parentPIDFile,
		"GO_HELPER_CHILD_PID_FILE="+childPIDFile,
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ready := make(chan struct{}, 1)
	progress := func(msg string) {
		if msg == "READY_FOR_CANCEL" {
			select {
			case ready <- struct{}{}:
			default:
			}
		}
	}

	errCh := make(chan error, 1)
	go func() {
		_, err := nixBuildProfile(ctx, taskDir, []string{"nixpkgs#setsid"}, filepath.Join(taskDir, "current-profile"), nil, hclog.NewNullLogger(), progress)
		errCh <- err
	}()

	select {
	case <-ready:
	case err := <-errCh:
		t.Fatalf("exited before ready: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for setsid helper readiness")
	}

	parentPID := readPIDFile(t, parentPIDFile)
	childPID := readPIDFile(t, childPIDFile)
	t.Cleanup(func() {
		_ = syscall.Kill(childPID, syscall.SIGKILL)
		waitForDescendantDead(t, childPID, 2*time.Second)
	})

	startCancel := time.Now()
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled when setsid descendant holds stderr, got: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("nixBuildProfile hung waiting on pipe held open by setsid descendant")
	}
	if elapsed := time.Since(startCancel); elapsed > 2*time.Second {
		t.Fatalf("cancellation with setsid descendant took too long: %v", elapsed)
	}

	waitForProcessDead(t, parentPID, 2*time.Second)
}

func TestStartProcessGroupWatcherBothDoneAndCanceledKillsDescendant(t *testing.T) {
	// Run multiple iterations so Go's select hits both `case <-bothDone:` and
	// `case <-runCtx.Done():` when both channels are already ready before the
	// watcher starts, proving a surviving same-group descendant is killed before cmd.Wait().
	for iter := 0; iter < 8; iter++ {
		pidDir := t.TempDir()
		childPIDFile := filepath.Join(pidDir, "child.pid")

		cmd := exec.Command(os.Args[0], "-test.run=^TestHelperNixProcess$", "--", "--profile", filepath.Join(pidDir, "p"))
		cmd.Env = append(os.Environ(),
			"GO_WANT_HELPER_PROCESS=1",
			"GO_HELPER_MODE=spawn-detached-and-exit",
			"GO_HELPER_CHILD_PID_FILE="+childPIDFile,
		)
		configureNixSubprocessAttr(cmd)

		if err := cmd.Start(); err != nil {
			t.Fatalf("iter=%d cmd.Start: %v", iter, err)
		}
		pid := cmd.Process.Pid

		// Wait without reaping until the leader has exited and the child is alive.
		if err := waitLeaderExitNoReap(pid); err != nil {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			_ = cmd.Wait()
			t.Fatalf("iter=%d waitLeaderExitNoReap: %v", iter, err)
		}
		childPID := readPIDFile(t, childPIDFile)
		t.Cleanup(func() {
			_ = syscall.Kill(childPID, syscall.SIGKILL)
		})

		// Make BOTH pipeDone (and therefore bothDone) AND runCtx.Done() ready
		// BEFORE the watcher goroutine enters select.
		runCtx, cancelRun := context.WithCancel(context.Background())
		cancelRun()
		pipeDone := make(chan struct{})
		close(pipeDone)

		watchDone, bothDone, _ := startProcessGroupWatcher(runCtx, cancelRun, pid, pipeDone, nil)
		<-watchDone
		<-bothDone

		// Descendant MUST already be killed before cmd.Wait() reaps the leader.
		waitForDescendantDead(t, childPID, 2*time.Second)

		if err := cmd.Wait(); err != nil {
			t.Fatalf("iter=%d cmd.Wait: %v", iter, err)
		}
	}
}

func TestPrepareNixPackagesConcurrentRuns(t *testing.T) {
	taskDir := t.TempDir()
	localDir := filepath.Join(taskDir, "local")
	if err := os.MkdirAll(localDir, 0755); err != nil {
		t.Fatalf("mkdir localDir: %v", err)
	}
	stateDir := t.TempDir()
	storeRoot := t.TempDir()

	// Seed a legacy generation link and a stale unlocked attempt dir to verify pruning.
	legacyLink := filepath.Join(taskDir, "current-profile-1-link")
	if err := os.Symlink("/nix/store/legacy-old", legacyLink); err != nil {
		t.Fatalf("create legacy link: %v", err)
	}
	staleAttemptDir := filepath.Join(taskDir, nixProfileAttemptPrefix+"stale")
	if err := os.MkdirAll(staleAttemptDir, 0755); err != nil {
		t.Fatalf("mkdir staleAttemptDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(staleAttemptDir, nixAttemptLockFile), nil, 0600); err != nil {
		t.Fatalf("create stale lock file: %v", err)
	}

	withHelperNixCommand(t,
		"GO_HELPER_MODE=concurrent-build",
		"GO_HELPER_STATE_DIR="+stateDir,
		"GO_HELPER_STORE_ROOT="+storeRoot,
		"GO_HELPER_TASK_DIR="+taskDir,
	)

	const concurrency = 4
	var wg sync.WaitGroup
	results := make([]*NixPrepResult, concurrency)
	errs := make([]error, concurrency)

	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			res, err := prepareNixPackages(ctx, taskDir, localDir, []string{"nixpkgs#coreutils"}, "nixpkgs", nil, hclog.NewNullLogger(), nil)
			results[idx] = res
			errs[idx] = err
		}(i)
	}
	wg.Wait()

	validProfiles := make(map[string]struct{}, concurrency)
	for i := 0; i < concurrency; i++ {
		if errs[i] != nil {
			t.Fatalf("concurrent prepareNixPackages[%d] failed: %v", i, errs[i])
		}
		if results[i] == nil || results[i].ProfilePath == "" {
			t.Fatalf("concurrent prepareNixPackages[%d] returned empty result", i)
		}
		validProfiles[results[i].ProfilePath] = struct{}{}
	}

	// Legacy generation link must be removed.
	if _, err := os.Lstat(legacyLink); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected legacy link %s to be pruned, stat err=%v", legacyLink, err)
	}

	// taskDir/current-profile must be the static indirection symlink to local/nix-profile,
	// and both links must resolve to the same valid built profile.
	curRawTarget, err := os.Readlink(filepath.Join(taskDir, "current-profile"))
	if err != nil {
		t.Fatalf("Readlink current-profile: %v", err)
	}
	if curRawTarget != filepath.Join("local", "nix-profile") {
		t.Fatalf("current-profile target = %q, want %q", curRawTarget, filepath.Join("local", "nix-profile"))
	}
	finalProfile, err := resolveProfileLink(filepath.Join(taskDir, "current-profile"))
	if err != nil {
		t.Fatalf("resolveProfileLink current-profile: %v", err)
	}
	if _, ok := validProfiles[finalProfile]; !ok {
		t.Fatalf("final current-profile %q not in built profiles %v", finalProfile, validProfiles)
	}

	localProfile, err := resolveProfileLink(filepath.Join(localDir, "nix-profile"))
	if err != nil {
		t.Fatalf("resolveProfileLink local/nix-profile: %v", err)
	}
	if localProfile != finalProfile {
		t.Fatalf("local/nix-profile = %q != taskDir/current-profile = %q", localProfile, finalProfile)
	}

	// Exactly one attempt dir should remain, and its GC-root generation link must
	// match the committed finalProfile (proving Nix GC-root preservation + pruning).
	entries, err := os.ReadDir(taskDir)
	if err != nil {
		t.Fatalf("ReadDir taskDir: %v", err)
	}
	var remainingAttempts []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), nixProfileAttemptPrefix) {
			remainingAttempts = append(remainingAttempts, e.Name())
		}
	}
	if len(remainingAttempts) != 1 {
		t.Fatalf("expected exactly 1 remaining attempt dir after pruning, got %v", remainingAttempts)
	}

	gcRootProfile, err := resolveProfileLink(filepath.Join(taskDir, remainingAttempts[0], "current-profile"))
	if err != nil {
		t.Fatalf("resolveProfileLink on remaining attempt dir: %v", err)
	}
	if gcRootProfile != finalProfile {
		t.Fatalf("remaining GC-root attempt resolves to %q, want committed %q", gcRootProfile, finalProfile)
	}
}

func TestPrepareNixPackagesRepeatedSameStorePathPrunesDuplicates(t *testing.T) {
	taskDir := t.TempDir()
	localDir := filepath.Join(taskDir, "local")
	if err := os.MkdirAll(localDir, 0755); err != nil {
		t.Fatalf("mkdir localDir: %v", err)
	}
	sameStore := filepath.Join(t.TempDir(), "store-identical")
	if err := createFakeStoreDir(sameStore); err != nil {
		t.Fatalf("createFakeStoreDir: %v", err)
	}

	withHelperNixCommand(t, "GO_HELPER_MODE=fast-ok", "GO_HELPER_STORE_PATH="+sameStore)

	for i := 0; i < 3; i++ {
		if _, err := prepareNixPackages(context.Background(), taskDir, localDir, []string{"nixpkgs#hello"}, "nixpkgs", nil, hclog.NewNullLogger(), nil); err != nil {
			t.Fatalf("prepareNixPackages run %d: %v", i, err)
		}
	}

	entries, err := os.ReadDir(taskDir)
	if err != nil {
		t.Fatalf("ReadDir taskDir: %v", err)
	}
	var remaining []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), nixProfileAttemptPrefix) {
			remaining = append(remaining, e.Name())
		}
	}
	if len(remaining) != 1 {
		t.Fatalf("expected exactly 1 remaining attempt dir after repeated identical store builds, got %v", remaining)
	}

	wantStore := evalPath(t, sameStore)
	gotRoot, err := resolveProfileLink(filepath.Join(taskDir, remaining[0], "current-profile"))
	if err != nil {
		t.Fatalf("resolveProfileLink remaining attempt: %v", err)
	}
	if gotRoot != wantStore {
		t.Fatalf("remaining attempt resolves to %q, want %q", gotRoot, wantStore)
	}
}

func TestPrepareNixPackagesSingleSwitchConsistency(t *testing.T) {
	taskDir := t.TempDir()
	localDir := filepath.Join(taskDir, "local")
	if err := os.MkdirAll(localDir, 0755); err != nil {
		t.Fatalf("mkdir localDir: %v", err)
	}
	store1 := filepath.Join(t.TempDir(), "store-v1")
	store2 := filepath.Join(t.TempDir(), "store-v2")
	if err := createFakeStoreDir(store1); err != nil {
		t.Fatalf("createFakeStoreDir v1: %v", err)
	}
	if err := createFakeStoreDir(store2); err != nil {
		t.Fatalf("createFakeStoreDir v2: %v", err)
	}

	// Build 1 establishes local/nix-profile -> store1 and current-profile -> local/nix-profile.
	withHelperNixCommand(t, "GO_HELPER_MODE=fast-ok", "GO_HELPER_STORE_PATH="+store1)
	if _, err := prepareNixPackages(context.Background(), taskDir, localDir, []string{"nixpkgs#v1"}, "nixpkgs", nil, hclog.NewNullLogger(), nil); err != nil {
		t.Fatalf("prepareNixPackages v1: %v", err)
	}

	curInfo1, err := os.Lstat(filepath.Join(taskDir, "current-profile"))
	if err != nil {
		t.Fatalf("Lstat current-profile after v1: %v", err)
	}
	stat1 := curInfo1.Sys().(*syscall.Stat_t)

	// Build 2 should flip ONLY local/nix-profile in a single rename(2); current-profile
	// symlink inode stays unchanged and both paths immediately resolve to store2.
	withHelperNixCommand(t, "GO_HELPER_MODE=fast-ok", "GO_HELPER_STORE_PATH="+store2)
	if _, err := prepareNixPackages(context.Background(), taskDir, localDir, []string{"nixpkgs#v2"}, "nixpkgs", nil, hclog.NewNullLogger(), nil); err != nil {
		t.Fatalf("prepareNixPackages v2: %v", err)
	}

	curInfo2, err := os.Lstat(filepath.Join(taskDir, "current-profile"))
	if err != nil {
		t.Fatalf("Lstat current-profile after v2: %v", err)
	}
	stat2 := curInfo2.Sys().(*syscall.Stat_t)
	if stat1.Ino != stat2.Ino {
		t.Fatalf("expected current-profile indirection symlink to remain untouched (single switch), inode changed %d -> %d", stat1.Ino, stat2.Ino)
	}

	wantStore2 := evalPath(t, store2)
	gotCur, err := resolveProfileLink(filepath.Join(taskDir, "current-profile"))
	if err != nil {
		t.Fatalf("resolveProfileLink current-profile: %v", err)
	}
	gotLocal, err := resolveProfileLink(filepath.Join(localDir, "nix-profile"))
	if err != nil {
		t.Fatalf("resolveProfileLink local/nix-profile: %v", err)
	}
	if gotCur != wantStore2 || gotLocal != wantStore2 {
		t.Fatalf("mismatch after single switch: current=%q local=%q want=%q", gotCur, gotLocal, wantStore2)
	}
}

func TestPrepareNixPackagesFailedCurrentProfilePreservesNewGCRoot(t *testing.T) {
	taskDir := t.TempDir()
	localDir := filepath.Join(taskDir, "local")
	if err := os.MkdirAll(localDir, 0755); err != nil {
		t.Fatalf("mkdir localDir: %v", err)
	}
	storeA := filepath.Join(t.TempDir(), "store-a")
	storeB := filepath.Join(t.TempDir(), "store-b")
	storeC := filepath.Join(t.TempDir(), "store-c")
	for _, s := range []string{storeA, storeB, storeC} {
		if err := createFakeStoreDir(s); err != nil {
			t.Fatalf("createFakeStoreDir %s: %v", s, err)
		}
	}

	// Seed a legacy link to verify partial publication failure preserves legacy links.
	legacyLink := filepath.Join(taskDir, "current-profile-1-link")
	if err := os.Symlink("/nix/store/legacy-preserved", legacyLink); err != nil {
		t.Fatalf("create legacy link: %v", err)
	}

	// Block taskDir/current-profile with a non-empty directory so atomicSymlink
	// fails on step 2 AFTER local/nix-profile has already been flipped.
	blockerDir := filepath.Join(taskDir, "current-profile")
	if err := os.MkdirAll(blockerDir, 0755); err != nil {
		t.Fatalf("mkdir blockerDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(blockerDir, "keep"), []byte("x"), 0600); err != nil {
		t.Fatalf("write blocker file: %v", err)
	}

	countAttempts := func(wantStore string) (total int, matching int) {
		entries, err := os.ReadDir(taskDir)
		if err != nil {
			t.Fatalf("ReadDir taskDir: %v", err)
		}
		for _, e := range entries {
			if !strings.HasPrefix(e.Name(), nixProfileAttemptPrefix) {
				continue
			}
			total++
			if resolved, err := resolveProfileLink(filepath.Join(taskDir, e.Name(), "current-profile")); err == nil && resolved == wantStore {
				matching++
			}
		}
		return total, matching
	}

	// Repeat 3x with the identical store path: duplicate attempt dirs must be pruned.
	withHelperNixCommand(t, "GO_HELPER_MODE=fast-ok", "GO_HELPER_STORE_PATH="+storeA)
	for i := 0; i < 3; i++ {
		if _, err := prepareNixPackages(context.Background(), taskDir, localDir, []string{"nixpkgs#hello"}, "nixpkgs", nil, hclog.NewNullLogger(), nil); err == nil {
			t.Fatalf("identical run %d: expected error when current-profile is blocked", i)
		}
	}

	wantStoreA := evalPath(t, storeA)
	if gotLocal, err := resolveProfileLink(filepath.Join(localDir, "nix-profile")); err != nil || gotLocal != wantStoreA {
		t.Fatalf("local/nix-profile = %q (err=%v), want %q", gotLocal, err, wantStoreA)
	}
	if total, matching := countAttempts(wantStoreA); total != 1 || matching != 1 {
		t.Fatalf("after 3x identical partial failures: total=%d matching=%d, want 1/1", total, matching)
	}

	// Repeat across distinct store paths: superseded roots must be pruned while
	// retaining the single root for the latest published local/nix-profile.
	for _, store := range []string{storeB, storeC} {
		withHelperNixCommand(t, "GO_HELPER_MODE=fast-ok", "GO_HELPER_STORE_PATH="+store)
		if _, err := prepareNixPackages(context.Background(), taskDir, localDir, []string{"nixpkgs#hello"}, "nixpkgs", nil, hclog.NewNullLogger(), nil); err == nil {
			t.Fatalf("distinct run (%s): expected error when current-profile is blocked", store)
		}
	}

	wantStoreC := evalPath(t, storeC)
	if gotLocal, err := resolveProfileLink(filepath.Join(localDir, "nix-profile")); err != nil || gotLocal != wantStoreC {
		t.Fatalf("local/nix-profile = %q (err=%v), want %q", gotLocal, err, wantStoreC)
	}
	if total, matching := countAttempts(wantStoreC); total != 1 || matching != 1 {
		t.Fatalf("after distinct partial failures: total=%d matching=%d, want 1/1", total, matching)
	}

	// Legacy link must remain untouched on partial failure.
	if _, err := os.Lstat(legacyLink); err != nil {
		t.Fatalf("expected legacy link to be preserved on partial failure, stat err=%v", err)
	}
}

func TestPruneOldProfileAttemptsFailSafeOnInspectionError(t *testing.T) {
	setupDir := func(t *testing.T) (taskDir, localLink, priorAttempt, keepAttempt, dupAttempt string) {
		t.Helper()
		taskDir = t.TempDir()
		localDir := filepath.Join(taskDir, "local")
		if err := os.MkdirAll(localDir, 0755); err != nil {
			t.Fatalf("mkdir localDir: %v", err)
		}
		storePrior := filepath.Join(t.TempDir(), "store-prior")
		storeNew := filepath.Join(t.TempDir(), "store-new")
		for _, s := range []string{storePrior, storeNew} {
			if err := createFakeStoreDir(s); err != nil {
				t.Fatalf("createFakeStoreDir %s: %v", s, err)
			}
		}

		priorAttempt = nixProfileAttemptPrefix + "prior"
		keepAttempt = nixProfileAttemptPrefix + "keep"
		dupAttempt = nixProfileAttemptPrefix + "dup"
		for _, spec := range []struct {
			name  string
			store string
		}{
			{priorAttempt, storePrior},
			{keepAttempt, storeNew},
			{dupAttempt, storeNew},
		} {
			dir := filepath.Join(taskDir, spec.name)
			if err := os.MkdirAll(dir, 0755); err != nil {
				t.Fatalf("mkdir %s: %v", spec.name, err)
			}
			if err := os.WriteFile(filepath.Join(dir, nixAttemptLockFile), nil, 0600); err != nil {
				t.Fatalf("write lock %s: %v", spec.name, err)
			}
			if err := createFakeProfileLinks(filepath.Join(dir, "current-profile"), spec.store, false); err != nil {
				t.Fatalf("createFakeProfileLinks %s: %v", spec.name, err)
			}
		}

		localLink = filepath.Join(localDir, "nix-profile")
		if err := atomicSymlink(storeNew, localLink); err != nil {
			t.Fatalf("atomicSymlink local: %v", err)
		}
		// current-profile still points to the distinct prior store path.
		if err := atomicSymlink(storePrior, filepath.Join(taskDir, "current-profile")); err != nil {
			t.Fatalf("atomicSymlink current-profile: %v", err)
		}
		return taskDir, localLink, priorAttempt, keepAttempt, dupAttempt
	}

	t.Run("published_symlink_inspection_error_aborts_pruning", func(t *testing.T) {
		taskDir, localLink, priorAttempt, keepAttempt, dupAttempt := setupDir(t)
		curProfileLink := filepath.Join(taskDir, "current-profile")
		legacyLink := filepath.Join(taskDir, "current-profile-1-link")
		if err := os.Symlink("/nix/store/legacy-root", legacyLink); err != nil {
			t.Fatalf("create legacyLink: %v", err)
		}

		origResolve := resolveProfileLinkFn
		resolveProfileLinkFn = func(link string) (string, error) {
			if link == curProfileLink {
				return "", syscall.EIO
			}
			return origResolve(link)
		}
		t.Cleanup(func() { resolveProfileLinkFn = origResolve })

		pruneOldProfileAttempts(taskDir, localLink, keepAttempt, false, hclog.NewNullLogger())

		// Pruning must bail out: prior attempt dir, dup, and legacy link all remain untouched.
		if _, err := os.Stat(filepath.Join(taskDir, priorAttempt)); err != nil {
			t.Fatalf("expected prior attempt dir preserved on published link EIO: %v", err)
		}
		if _, err := os.Stat(filepath.Join(taskDir, dupAttempt)); err != nil {
			t.Fatalf("expected dup attempt dir untouched when pruning bails out: %v", err)
		}
		if _, err := os.Lstat(legacyLink); err != nil {
			t.Fatalf("expected legacy link preserved when pruning bails out: %v", err)
		}

		// Once inspection succeeds, duplicate and legacy link are pruned while distinct active prior root is retained.
		resolveProfileLinkFn = origResolve
		pruneOldProfileAttempts(taskDir, localLink, keepAttempt, false, hclog.NewNullLogger())

		if _, err := os.Stat(filepath.Join(taskDir, priorAttempt)); err != nil {
			t.Fatalf("expected distinct active prior attempt dir retained after successful prune: %v", err)
		}
		if _, err := os.Stat(filepath.Join(taskDir, dupAttempt)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected duplicate attempt dir to be pruned once resolution succeeds, stat err=%v", err)
		}
		if _, err := os.Lstat(legacyLink); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected legacy link to be pruned once resolution succeeds, stat err=%v", err)
		}
	})

	t.Run("attempt_profile_inspection_error_preserves_dir_while_active_root_unmatched", func(t *testing.T) {
		taskDir, localLink, priorAttempt, keepAttempt, dupAttempt := setupDir(t)
		priorAttemptLink := filepath.Join(taskDir, priorAttempt, "current-profile")

		origResolve := resolveProfileLinkFn
		resolveProfileLinkFn = func(link string) (string, error) {
			if link == priorAttemptLink {
				return "", syscall.EIO
			}
			return origResolve(link)
		}
		t.Cleanup(func() { resolveProfileLinkFn = origResolve })

		pruneOldProfileAttempts(taskDir, localLink, keepAttempt, true, hclog.NewNullLogger())

		// Prior attempt dir could not be inspected while current-profile's active
		// store path is still unmatched, so it MUST be preserved; dup (matched to
		// storeNew which is already covered by keepAttempt) IS pruned.
		if _, err := os.Stat(filepath.Join(taskDir, priorAttempt)); err != nil {
			t.Fatalf("expected uninspectable prior attempt dir preserved while active root unmatched: %v", err)
		}
		if _, err := os.Stat(filepath.Join(taskDir, dupAttempt)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected covered duplicate attempt dir pruned, stat err=%v", err)
		}
	})

	t.Run("attempt_missing_current_profile_preserved_while_active_root_unmatched", func(t *testing.T) {
		taskDir, localLink, priorAttempt, keepAttempt, dupAttempt := setupDir(t)
		// Remove priorAttempt/current-profile while leaving current-profile-1-link -> storePrior intact.
		if err := os.Remove(filepath.Join(taskDir, priorAttempt, "current-profile")); err != nil {
			t.Fatalf("remove priorAttempt/current-profile: %v", err)
		}

		pruneOldProfileAttempts(taskDir, localLink, keepAttempt, true, hclog.NewNullLogger())

		// Because storePrior is still unmatched, priorAttempt (whose current-profile
		// returned os.ErrNotExist) must be preserved so its current-profile-1-link
		// GC root is not deleted; dupAttempt (covered by keepAttempt) IS pruned.
		if _, err := os.Stat(filepath.Join(taskDir, priorAttempt)); err != nil {
			t.Fatalf("expected prior attempt dir with missing current-profile preserved while active root unmatched: %v", err)
		}
		if _, err := os.Stat(filepath.Join(taskDir, dupAttempt)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected covered duplicate attempt dir pruned, stat err=%v", err)
		}
	})
}

func TestPrepareNixPackagesFailedLocalDirPublicationPreservesPriorProfile(t *testing.T) {
	taskDir := t.TempDir()
	priorStore := filepath.Join(t.TempDir(), "prior-store")
	if err := createFakeStoreDir(priorStore); err != nil {
		t.Fatalf("createFakeStoreDir prior: %v", err)
	}
	newStore := filepath.Join(t.TempDir(), "new-store")
	if err := createFakeStoreDir(newStore); err != nil {
		t.Fatalf("createFakeStoreDir new: %v", err)
	}

	// Seed prior committed profile and GC-root attempt dir.
	priorAttemptDir := filepath.Join(taskDir, nixProfileAttemptPrefix+"prior")
	if err := os.MkdirAll(priorAttemptDir, 0755); err != nil {
		t.Fatalf("mkdir priorAttemptDir: %v", err)
	}
	if err := createFakeProfileLinks(filepath.Join(priorAttemptDir, "current-profile"), priorStore, false); err != nil {
		t.Fatalf("createFakeProfileLinks prior: %v", err)
	}
	if err := atomicSymlink(priorStore, filepath.Join(taskDir, "current-profile")); err != nil {
		t.Fatalf("atomicSymlink prior: %v", err)
	}

	// Pass a non-directory path as localDir so local/nix-profile publication fails.
	badLocalDir := filepath.Join(taskDir, "not-a-dir")
	if err := os.WriteFile(badLocalDir, []byte("blocker"), 0600); err != nil {
		t.Fatalf("write badLocalDir: %v", err)
	}

	withHelperNixCommand(t,
		"GO_HELPER_MODE=fast-ok",
		"GO_HELPER_STORE_PATH="+newStore,
	)

	_, err := prepareNixPackages(context.Background(), taskDir, badLocalDir, []string{"nixpkgs#hello"}, "nixpkgs", nil, hclog.NewNullLogger(), nil)
	if err == nil {
		t.Fatal("expected error when localDir publication fails, got nil")
	}

	// Prior current-profile and prior attempt dir must remain intact; failed attempt must be cleaned up.
	gotTarget, err := os.Readlink(filepath.Join(taskDir, "current-profile"))
	if err != nil {
		t.Fatalf("Readlink current-profile: %v", err)
	}
	if gotTarget != priorStore {
		t.Fatalf("current-profile = %q, want prior %q", gotTarget, priorStore)
	}

	entries, err := os.ReadDir(taskDir)
	if err != nil {
		t.Fatalf("ReadDir taskDir: %v", err)
	}
	var attempts []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), nixProfileAttemptPrefix) {
			attempts = append(attempts, e.Name())
		}
	}
	if len(attempts) != 1 || attempts[0] != nixProfileAttemptPrefix+"prior" {
		t.Fatalf("expected only prior attempt dir to remain, got %v", attempts)
	}
}

func TestPrepareNixPackagesAttemptCreationSerializedAgainstPruner(t *testing.T) {
	taskDir := t.TempDir()
	localDir := filepath.Join(taskDir, "local")
	if err := os.MkdirAll(localDir, 0755); err != nil {
		t.Fatalf("mkdir localDir: %v", err)
	}
	storeRoot := t.TempDir()

	withHelperNixCommand(t,
		"GO_HELPER_MODE=fast-ok",
		"GO_HELPER_STORE_ROOT="+storeRoot,
	)

	// Run a tight pruner loop holding .nix-profile.lock concurrently with multiple
	// prepareNixPackages calls. Because attempt dir creation + .lock acquisition is
	// serialized under .nix-profile.lock, the pruner must never delete a newly
	// created in-flight attempt directory before its owner locks it.
	stopPrune := make(chan struct{})
	var pruneWG sync.WaitGroup
	pruneWG.Add(1)
	go func() {
		defer pruneWG.Done()
		for {
			select {
			case <-stopPrune:
				return
			default:
			}
			lock, err := acquireCommitLock(context.Background(), taskDir)
			if err == nil {
				pruneOldProfileAttempts(taskDir, filepath.Join(localDir, "nix-profile"), "", false, hclog.NewNullLogger())
				_ = lock.Close()
			}
			time.Sleep(time.Millisecond)
		}
	}()

	const workers = 4
	var wg sync.WaitGroup
	errs := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_, errs[idx] = prepareNixPackages(ctx, taskDir, localDir, []string{"nixpkgs#hello"}, "nixpkgs", nil, hclog.NewNullLogger(), nil)
		}(i)
	}
	wg.Wait()
	close(stopPrune)
	pruneWG.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d failed under concurrent pruner: %v", i, err)
		}
	}
}

func TestPrepareNixPackagesCancelWhileBlockedOnCommitLockPreservesPrior(t *testing.T) {
	taskDir := t.TempDir()
	localDir := filepath.Join(taskDir, "local")
	if err := os.MkdirAll(localDir, 0755); err != nil {
		t.Fatalf("mkdir localDir: %v", err)
	}
	priorStore := filepath.Join(t.TempDir(), "prior-store")
	if err := createFakeStoreDir(priorStore); err != nil {
		t.Fatalf("createFakeStoreDir prior: %v", err)
	}
	newStore := filepath.Join(t.TempDir(), "new-store")
	if err := createFakeStoreDir(newStore); err != nil {
		t.Fatalf("createFakeStoreDir new: %v", err)
	}

	priorAttemptDir := filepath.Join(taskDir, nixProfileAttemptPrefix+"prior")
	if err := os.MkdirAll(priorAttemptDir, 0755); err != nil {
		t.Fatalf("mkdir priorAttemptDir: %v", err)
	}
	if err := createFakeProfileLinks(filepath.Join(priorAttemptDir, "current-profile"), priorStore, false); err != nil {
		t.Fatalf("createFakeProfileLinks prior: %v", err)
	}
	if err := atomicSymlink(priorStore, filepath.Join(taskDir, "current-profile")); err != nil {
		t.Fatalf("atomicSymlink prior current-profile: %v", err)
	}
	if err := atomicSymlink(priorStore, filepath.Join(localDir, "nix-profile")); err != nil {
		t.Fatalf("atomicSymlink prior local/nix-profile: %v", err)
	}

	syncDir := t.TempDir()
	reqSignal := filepath.Join(syncDir, "req-started")
	reqContinue := filepath.Join(syncDir, "req-continue")

	withHelperNixCommand(t,
		"GO_HELPER_MODE=fast-ok",
		"GO_HELPER_STORE_PATH="+newStore,
		"GO_HELPER_REQUISITES_SIGNAL_FILE="+reqSignal,
		"GO_HELPER_REQUISITES_WAIT_FILE="+reqContinue,
	)

	contended := make(chan struct{}, 1)
	origContended := onCommitLockContended
	onCommitLockContended = func() {
		select {
		case contended <- struct{}{}:
		default:
		}
	}
	t.Cleanup(func() { onCommitLockContended = origContended })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		_, err := prepareNixPackages(ctx, taskDir, localDir, []string{"nixpkgs#hello"}, "nixpkgs", nil, hclog.NewNullLogger(), nil)
		errCh <- err
	}()

	// Wait until prepareNixPackages has created its attempt dir and entered nixRequisites.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(reqSignal); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(reqSignal); err != nil {
		t.Fatal("timed out waiting for requisites phase")
	}

	// Acquire .nix-profile.lock BEFORE letting nixRequisites finish so
	// prepareNixPackages blocks on acquireCommitLock during commit.
	heldLock, err := acquireCommitLock(context.Background(), taskDir)
	if err != nil {
		t.Fatalf("acquireCommitLock: %v", err)
	}
	defer heldLock.Close()

	if err := os.WriteFile(reqContinue, []byte("go"), 0600); err != nil {
		t.Fatalf("write reqContinue: %v", err)
	}

	// Wait deterministically until acquireCommitLock actually observes EWOULDBLOCK.
	select {
	case <-contended:
	case err := <-errCh:
		t.Fatalf("prepareNixPackages exited before contending on commit lock: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for commit lock contention")
	}
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled while waiting for commit lock, got: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("prepareNixPackages did not cancel promptly while blocked on .nix-profile.lock")
	}

	// Release held lock and verify prior current-profile, local/nix-profile, and
	// prior attempt dir are untouched while the canceled attempt dir was removed.
	_ = heldLock.Close()

	if got, err := os.Readlink(filepath.Join(taskDir, "current-profile")); err != nil || got != priorStore {
		t.Fatalf("current-profile = %q (err=%v), want prior %q", got, err, priorStore)
	}
	if got, err := os.Readlink(filepath.Join(localDir, "nix-profile")); err != nil || got != priorStore {
		t.Fatalf("local/nix-profile = %q (err=%v), want prior %q", got, err, priorStore)
	}
	entries, err := os.ReadDir(taskDir)
	if err != nil {
		t.Fatalf("ReadDir taskDir: %v", err)
	}
	var attempts []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), nixProfileAttemptPrefix) {
			attempts = append(attempts, e.Name())
		}
	}
	if len(attempts) != 1 || attempts[0] != nixProfileAttemptPrefix+"prior" {
		t.Fatalf("expected only prior attempt dir to remain, got %v", attempts)
	}
}

func TestResolveProfileLink(t *testing.T) {
	storeDir := filepath.Join(t.TempDir(), "nix-store-abc")
	if err := os.MkdirAll(storeDir, 0755); err != nil {
		t.Fatalf("mkdir storeDir: %v", err)
	}
	wantStoreDir := evalPath(t, storeDir)

	t.Run("two_hop_relative_then_absolute", func(t *testing.T) {
		dir := t.TempDir()
		link := filepath.Join(dir, "current-profile")
		if err := createFakeProfileLinks(link, storeDir, false); err != nil {
			t.Fatal(err)
		}
		got, err := resolveProfileLink(link)
		if err != nil {
			t.Fatalf("resolveProfileLink: %v", err)
		}
		if got != wantStoreDir {
			t.Fatalf("got %q, want %q", got, wantStoreDir)
		}
	})

	t.Run("two_hop_absolute_then_absolute", func(t *testing.T) {
		dir := t.TempDir()
		link := filepath.Join(dir, "current-profile")
		if err := createFakeProfileLinks(link, storeDir, true); err != nil {
			t.Fatal(err)
		}
		got, err := resolveProfileLink(link)
		if err != nil {
			t.Fatalf("resolveProfileLink: %v", err)
		}
		if got != wantStoreDir {
			t.Fatalf("got %q, want %q", got, wantStoreDir)
		}
	})

	t.Run("single_hop_direct", func(t *testing.T) {
		dir := t.TempDir()
		link := filepath.Join(dir, "current-profile")
		if err := os.Symlink(storeDir, link); err != nil {
			t.Fatal(err)
		}
		got, err := resolveProfileLink(link)
		if err != nil {
			t.Fatalf("resolveProfileLink: %v", err)
		}
		if got != wantStoreDir {
			t.Fatalf("got %q, want %q", got, wantStoreDir)
		}
	})

	t.Run("relative_final_target", func(t *testing.T) {
		base := t.TempDir()
		sub := filepath.Join(base, "attempt")
		targetDir := filepath.Join(base, "store-rel")
		if err := os.MkdirAll(sub, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(targetDir, 0755); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(sub, "current-profile")
		if err := os.Symlink("../store-rel", link); err != nil {
			t.Fatal(err)
		}
		got, err := resolveProfileLink(link)
		if err != nil {
			t.Fatalf("resolveProfileLink: %v", err)
		}
		if got != evalPath(t, targetDir) {
			t.Fatalf("got %q, want %q", got, evalPath(t, targetDir))
		}
	})

	t.Run("directory_symlink_with_dotdot", func(t *testing.T) {
		storeRoot := t.TempDir()
		subdir := filepath.Join(storeRoot, "subdir")
		profileDir := filepath.Join(storeRoot, "profile")
		if err := os.MkdirAll(subdir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(profileDir, 0755); err != nil {
			t.Fatal(err)
		}
		taskDir := t.TempDir()
		if err := os.Symlink(subdir, filepath.Join(taskDir, "alias")); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(taskDir, "current-profile")
		if err := os.Symlink("alias/../profile", link); err != nil {
			t.Fatal(err)
		}
		got, err := resolveProfileLink(link)
		if err != nil {
			t.Fatalf("resolveProfileLink: %v", err)
		}
		if got != evalPath(t, profileDir) {
			t.Fatalf("got %q, want %q", got, evalPath(t, profileDir))
		}
	})

	t.Run("non_symlink_returns_error", func(t *testing.T) {
		dir := t.TempDir()
		if _, err := resolveProfileLink(dir); err == nil {
			t.Fatal("expected error for non-symlink directory, got nil")
		}
	})

	t.Run("dangling_symlink_returns_error", func(t *testing.T) {
		dir := t.TempDir()
		link := filepath.Join(dir, "current-profile")
		if err := createFakeProfileLinks(link, filepath.Join(dir, "does-not-exist"), false); err != nil {
			t.Fatal(err)
		}
		if _, err := resolveProfileLink(link); err == nil {
			t.Fatal("expected error for dangling symlink, got nil")
		}
	})

	t.Run("symlink_cycle_returns_error", func(t *testing.T) {
		dir := t.TempDir()
		a := filepath.Join(dir, "a")
		b := filepath.Join(dir, "b")
		if err := os.Symlink(b, a); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(a, b); err != nil {
			t.Fatal(err)
		}
		if _, err := resolveProfileLink(a); err == nil {
			t.Fatal("expected error for symlink loop, got nil")
		}
	})
}

type chunkedCountingReader struct {
	data      []byte
	pos       int
	chunkSize int
	errAt     int
	err       error
}

func (r *chunkedCountingReader) Read(p []byte) (int, error) {
	if r.err != nil && r.pos >= r.errAt {
		return 0, r.err
	}
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	n := len(r.data) - r.pos
	if r.chunkSize > 0 && n > r.chunkSize {
		n = r.chunkSize
	}
	if r.err != nil && r.pos+n > r.errAt {
		n = r.errAt - r.pos
	}
	if n > len(p) {
		n = len(p)
	}
	copy(p, r.data[r.pos:r.pos+n])
	r.pos += n
	return n, nil
}

func TestParseNixStderrPropagatesReadError(t *testing.T) {
	injectedErr := errors.New("simulated pipe EIO")
	payload := []byte("@nix {\"action\":\"msg\",\"level\":0,\"msg\":\"error: before eio\"}\npartial-line")
	r := &chunkedCountingReader{
		data:      payload,
		chunkSize: 13,
		errAt:     len(payload) - 4,
		err:       injectedErr,
	}

	errorMsgs, _, err := parseNixStderr(r, hclog.NewNullLogger(), nil)
	if !errors.Is(err, injectedErr) {
		t.Fatalf("expected error %v, got %v", injectedErr, err)
	}
	if len(errorMsgs) != 1 || errorMsgs[0] != "before eio" {
		t.Fatalf("expected error before EIO to be captured, got %v", errorMsgs)
	}
}

// TestParseNixStderrProperty exercises parseNixStderrWithLimit across seeded
// random mixes of valid @nix JSON events, >1 MiB / oversized lines, ANSI codes,
// multi-line indented messages, malformed JSON, non-JSON lines, CRLF endings,
// and EOF without trailing newline, asserting:
//  1. Complete draining to EOF (zero bytes left unread -> cannot pipe-deadlock)
//  2. Strictly bounded captured error/non-JSON state and summary length
//  3. Exact truncation detection on boundary lengths
//  4. Zero panics with both nil and non-nil progress callbacks
func TestParseNixStderrProperty(t *testing.T) {
	const seed int64 = 0x5EED20261216
	t.Logf("property test seed=%#x", seed)
	rng := rand.New(rand.NewSource(seed))

	// First verify an explicit real-limit (>1 MiB) generated stream drains completely.
	t.Run("over_1MiB_stream_drains_completely", func(t *testing.T) {
		var buf bytes.Buffer
		buf.WriteString(`@nix {"action":"start","type":105,"text":"\u001b[32mbuilding drv\u001b[0m"}` + "\n")
		buf.Write(bytes.Repeat([]byte("x"), maxNixStderrLineBytes+250_000))
		buf.WriteString("\r\n")
		buf.WriteString(`@nix {"action":"msg","level":0,"msg":"\u001b[31merror: boom\u001b[0m"}` + "\n")
		buf.WriteString(`@nix {"action":"msg","level":2,"msg":"this derivation will be built:"}` + "\n")
		buf.WriteString(`@nix {"action":"msg","level":2,"msg":"  /nix/store/aaa-foo.drv"}` + "\n")
		buf.WriteString(`@nix {"action":"msg","level":0,"msg":"error: eof-no-newline"}`)

		cr := &chunkedCountingReader{data: buf.Bytes(), chunkSize: 16384}
		var logBuf bytes.Buffer
		logger := hclog.New(&hclog.LoggerOptions{Output: &logBuf, Level: hclog.Warn})
		var progressEvents []string
		errMsgs, nonJSON, err := parseNixStderr(cr, logger, func(m string) {
			progressEvents = append(progressEvents, m)
		})
		if err != nil {
			t.Fatalf("unexpected read err: %v", err)
		}
		if cr.pos != len(cr.data) {
			t.Fatalf("stream not drained completely: read %d of %d bytes", cr.pos, len(cr.data))
		}
		if len(errMsgs) != 2 || errMsgs[0] != "boom" || errMsgs[1] != "eof-no-newline" {
			t.Fatalf("errMsgs = %v, want [boom eof-no-newline]", errMsgs)
		}
		var nonJSONBytes int
		for _, s := range nonJSON {
			nonJSONBytes += len(s)
		}
		if nonJSONBytes != maxCapturedErrorBytes {
			t.Fatalf("expected oversized non-JSON capture bounded at %d bytes, got %d", maxCapturedErrorBytes, nonJSONBytes)
		}
		if !strings.Contains(logBuf.String(), "stderr line exceeded limit and was truncated") {
			t.Fatalf("expected truncation log, got %s", logBuf.String())
		}
		foundGrouped := false
		for _, e := range progressEvents {
			if e == "this derivation will be built: /nix/store/aaa-foo.drv" {
				foundGrouped = true
			}
		}
		if !foundGrouped {
			t.Fatalf("expected grouped indented msg in progressEvents=%v", progressEvents)
		}
	})

	// Seeded property fuzzing over 120 randomized streams with varied line caps
	// and read chunk sizes (including tiny chunks that split \r\n across reads).
	chunkSizes := []int{1, 7, 64, 512, 4096, 65536}
	lineLimits := []int{128, 1024, 4096, 65536}

	for iter := 0; iter < 120; iter++ {
		limit := lineLimits[rng.Intn(len(lineLimits))]
		chunkSize := chunkSizes[rng.Intn(len(chunkSizes))]
		numLines := 1 + rng.Intn(60)
		trailingNewline := rng.Intn(2) == 0

		var buf bytes.Buffer
		expectTruncated := false

		for i := 0; i < numLines; i++ {
			var line string
			switch rng.Intn(11) {
			case 0: // level-0 error with ANSI + whitespace
				line = fmt.Sprintf(`@nix {"action":"msg","level":0,"msg":"\u001b[31;1merror: \u001b[0mfailed   item %d\nnext"}`, i)
			case 1: // header msg
				line = fmt.Sprintf(`@nix {"action":"msg","level":%d,"msg":"header %d (üñîçødé)"}`, 1+rng.Intn(5), i)
			case 2: // indented continuation msg
				prefix := "  "
				if rng.Intn(2) == 0 {
					prefix = "\t"
				}
				line = fmt.Sprintf(`@nix {"action":"msg","level":2,"msg":"%s/nix/store/%08x-pkg.drv"}`, prefix, rng.Uint32())
			case 3: // start activity
				actTypes := []int{actCopyPath, actFileTransfer, actCopyPaths, actBuilds, actBuild, actSubstitute, actPostBuildHook, actFetchTree, 999}
				at := actTypes[rng.Intn(len(actTypes))]
				line = fmt.Sprintf(`@nix {"action":"start","type":%d,"text":"\u001b[34mact-%d\u001b[0m","fields":["/nix/store/a","https://cache"]}`, at, i)
			case 4: // result activity
				resTypes := []int{resBuildLogLine, resSetPhase, 999}
				rt := resTypes[rng.Intn(len(resTypes))]
				line = fmt.Sprintf(`@nix {"action":"result","type":%d,"fields":["log-line-%d"]}`, rt, i)
			case 5: // stop activity
				line = fmt.Sprintf(`@nix {"action":"stop","id":%d}`, i)
			case 6: // oversized non-JSON line (> limit)
				extra := 1 + rng.Intn(limit*3)
				line = strings.Repeat("N", limit+extra)
			case 7: // oversized @nix JSON line (> limit)
				extra := 1 + rng.Intn(limit*2)
				line = `@nix {"action":"msg","level":2,"msg":"` + strings.Repeat("J", limit+extra) + `"}`
			case 8: // exact boundary line (limit-1, limit, or limit+1)
				delta := rng.Intn(3) - 1
				n := limit + delta
				if n < 0 {
					n = 0
				}
				line = strings.Repeat("E", n)
			case 9: // malformed @nix JSON
				line = "@nix {not-valid-json"
			case 10: // plain non-JSON or empty line
				if rng.Intn(3) == 0 {
					line = ""
				} else {
					line = fmt.Sprintf("plain stderr line %d with unicode π", i)
				}
			}

			if len(line) > limit {
				expectTruncated = true
			}
			buf.WriteString(line)
			if i < numLines-1 || trailingNewline {
				if rng.Intn(3) == 0 {
					buf.WriteString("\r\n")
				} else {
					buf.WriteByte('\n')
				}
			}
		}

		cr := &chunkedCountingReader{data: buf.Bytes(), chunkSize: chunkSize}
		var logBuf bytes.Buffer
		logger := hclog.New(&hclog.LoggerOptions{Output: &logBuf, Level: hclog.Warn})

		var progress ProgressFunc
		var progressCount int
		if iter%2 == 0 {
			progress = func(string) { progressCount++ }
		}

		errMsgs, nonJSON, err := parseNixStderrWithLimit(cr, limit, logger, progress)
		if err != nil {
			t.Fatalf("iter=%d (seed=%#x, limit=%d, chunk=%d): unexpected error: %v", iter, seed, limit, chunkSize, err)
		}
		if cr.pos != len(cr.data) {
			t.Fatalf("iter=%d (seed=%#x): unread bytes remain (%d/%d)", iter, seed, cr.pos, len(cr.data))
		}

		var errBytes, nonJSONBytes int
		for _, m := range errMsgs {
			errBytes += len(m)
		}
		for _, m := range nonJSON {
			nonJSONBytes += len(m)
		}
		if errBytes > maxCapturedErrorBytes {
			t.Fatalf("iter=%d (seed=%#x): errorMsgs exceeded bound: %d > %d", iter, seed, errBytes, maxCapturedErrorBytes)
		}
		if nonJSONBytes > maxCapturedErrorBytes {
			t.Fatalf("iter=%d (seed=%#x): nonJSONLines exceeded bound: %d > %d", iter, seed, nonJSONBytes, maxCapturedErrorBytes)
		}

		summary := summarizeNixErrors(errMsgs, nonJSON)
		if len(summary) > 2000+len("… (truncated)") {
			t.Fatalf("iter=%d (seed=%#x): summary exceeded cap: %d", iter, seed, len(summary))
		}

		sawTruncated := strings.Contains(logBuf.String(), "stderr line exceeded limit and was truncated")
		if sawTruncated != expectTruncated {
			t.Fatalf("iter=%d (seed=%#x, limit=%d, chunk=%d): sawTruncated=%v, expectTruncated=%v",
				iter, seed, limit, chunkSize, sawTruncated, expectTruncated)
		}
	}
}

func TestParseNixStderrBoundedMemoryPaddedAndWhitespaceContinuations(t *testing.T) {
	t.Run("whitespace_only_indented_continuations_are_skipped", func(t *testing.T) {
		var buf bytes.Buffer
		buf.WriteString(`@nix {"action":"msg","level":2,"msg":"header line"}` + "\n")
		for i := 0; i < 50_000; i++ {
			buf.WriteString(`@nix {"action":"msg","level":2,"msg":"   \t   "}` + "\n")
		}
		buf.WriteString(`@nix {"action":"msg","level":2,"msg":"  /nix/store/real-path.drv"}` + "\n")

		var events []string
		_, _, err := parseNixStderr(&buf, hclog.NewNullLogger(), func(msg string) {
			events = append(events, msg)
		})
		if err != nil {
			t.Fatalf("parseNixStderr: %v", err)
		}
		if len(events) != 1 || events[0] != "header line /nix/store/real-path.drv" {
			t.Fatalf("events = %q, want [\"header line /nix/store/real-path.drv\"]", events)
		}
	})

	t.Run("empty_and_whitespace_level0_errors_skipped", func(t *testing.T) {
		var buf bytes.Buffer
		for i := 0; i < 10_000; i++ {
			switch i % 3 {
			case 0:
				buf.WriteString(`@nix {"action":"msg","level":0,"msg":""}` + "\n")
			case 1:
				buf.WriteString(`@nix {"action":"msg","level":0,"msg":"   \t  "}` + "\n")
			default:
				buf.WriteString(`@nix {"action":"msg","level":0,"msg":"error:    "}` + "\n")
			}
		}
		buf.WriteString(`@nix {"action":"msg","level":0,"msg":"error: real-root-cause"}` + "\n")

		errMsgs, _, err := parseNixStderr(&buf, hclog.NewNullLogger(), nil)
		if err != nil {
			t.Fatalf("parseNixStderr: %v", err)
		}
		if len(errMsgs) != 1 || errMsgs[0] != "real-root-cause" {
			t.Fatalf("errMsgs = %q (len=%d), want [\"real-root-cause\"]", errMsgs, len(errMsgs))
		}
	})

	t.Run("separator_bytes_charged_against_maxPendingMsgBytes", func(t *testing.T) {
		const count = 40_000
		var buf bytes.Buffer
		buf.WriteString(`@nix {"action":"msg","level":2,"msg":"hdr"}` + "\n")
		for i := 0; i < count; i++ {
			fmt.Fprintf(&buf, "@nix {\"action\":\"msg\",\"level\":2,\"msg\":\" t%05d\"}\n", i)
		}

		var events []string
		_, _, err := parseNixStderr(&buf, hclog.NewNullLogger(), func(msg string) {
			events = append(events, msg)
		})
		if err != nil {
			t.Fatalf("parseNixStderr: %v", err)
		}
		if len(events) < 2 {
			t.Fatalf("expected multiple flushed progress events, got %d", len(events))
		}
		var tokens []string
		for i, ev := range events {
			if len(ev) > maxPendingMsgBytes {
				t.Fatalf("event[%d] length %d exceeded maxPendingMsgBytes %d", i, len(ev), maxPendingMsgBytes)
			}
			tokens = append(tokens, strings.Fields(ev)...)
		}
		if len(tokens) != count+1 {
			t.Fatalf("expected %d total tokens (hdr + %d continuations), got %d", count+1, count, len(tokens))
		}
		if tokens[0] != "hdr" {
			t.Fatalf("first token = %q, want \"hdr\"", tokens[0])
		}
		for i := 0; i < count; i++ {
			want := fmt.Sprintf("t%05d", i)
			if tokens[i+1] != want {
				t.Fatalf("token[%d] = %q, want %q", i+1, tokens[i+1], want)
			}
		}
	})

	t.Run("oversized_header_followed_by_indented_continuation", func(t *testing.T) {
		hugeHeader := strings.Repeat("H", maxPendingMsgBytes+1024)
		var buf bytes.Buffer
		fmt.Fprintf(&buf, "@nix {\"action\":\"msg\",\"level\":2,\"msg\":%q}\n", hugeHeader)
		buf.WriteString(`@nix {"action":"msg","level":2,"msg":"  /nix/store/after-huge-header.drv"}` + "\n")
		// A "start" event clears inGroup so a subsequent orphan indented line is ignored.
		buf.WriteString(`@nix {"action":"start","type":105,"text":"building"}` + "\n")
		buf.WriteString(`@nix {"action":"msg","level":2,"msg":"  /nix/store/orphan-after-start.drv"}` + "\n")

		var events []string
		_, _, err := parseNixStderr(&buf, hclog.NewNullLogger(), func(msg string) {
			events = append(events, msg)
		})
		if err != nil {
			t.Fatalf("parseNixStderr: %v", err)
		}
		if len(events) != 3 {
			t.Fatalf("expected 3 events (huge header, continuation, start), got %d: %q", len(events), events)
		}
		if events[0] != hugeHeader {
			t.Fatalf("event[0] len=%d, want %d", len(events[0]), len(hugeHeader))
		}
		if events[1] != "/nix/store/after-huge-header.drv" {
			t.Fatalf("event[1] = %q, want continuation after huge header", events[1])
		}
		if events[2] != "building" {
			t.Fatalf("event[2] = %q, want \"building\"", events[2])
		}
	})

	t.Run("header_oversized_continuation_followed_by_ordinary_continuation", func(t *testing.T) {
		hugeCont := strings.Repeat("C", maxPendingMsgBytes+512)
		var buf bytes.Buffer
		buf.WriteString(`@nix {"action":"msg","level":2,"msg":"header"}` + "\n")
		fmt.Fprintf(&buf, "@nix {\"action\":\"msg\",\"level\":2,\"msg\":%q}\n", "  "+hugeCont)
		buf.WriteString(`@nix {"action":"msg","level":2,"msg":"  /nix/store/ordinary-after-huge.drv"}` + "\n")

		var events []string
		_, _, err := parseNixStderr(&buf, hclog.NewNullLogger(), func(msg string) {
			events = append(events, msg)
		})
		if err != nil {
			t.Fatalf("parseNixStderr: %v", err)
		}
		if len(events) != 3 {
			t.Fatalf("expected 3 events (header, huge cont, ordinary cont), got %d", len(events))
		}
		if events[0] != "header" {
			t.Fatalf("event[0] = %q, want \"header\"", events[0])
		}
		if events[1] != hugeCont {
			t.Fatalf("event[1] len=%d, want %d", len(events[1]), len(hugeCont))
		}
		if events[2] != "/nix/store/ordinary-after-huge.drv" {
			t.Fatalf("event[2] = %q, want ordinary continuation", events[2])
		}
	})

	t.Run("heavily_padded_1MiB_lines_do_not_pin_backing_buffers", func(t *testing.T) {
		// Stream 24 heavily-padded ~1 MiB lines (~24 MiB total) on the fly so the
		// input itself is never held in memory, and verify retained nonJSONLines +
		// errorMsgs do not pin the 1 MiB line backing buffers after GC.
		const numLines = 24
		pad := strings.Repeat(" ", 490*1024)
		pr, pw := io.Pipe()
		go func() {
			defer pw.Close()
			for i := 0; i < numLines; i++ {
				_, _ = fmt.Fprintf(pw, "%stok-%02d%s\n", pad, i, pad)
				_, _ = fmt.Fprintf(pw, "@nix {\"action\":\"msg\",\"level\":0,\"msg\":\"%serror: err-%02d%s\"}\n", pad, i, pad)
			}
		}()

		runtime.GC()
		var before runtime.MemStats
		runtime.ReadMemStats(&before)

		errMsgs, nonJSON, err := parseNixStderr(pr, hclog.NewNullLogger(), nil)
		if err != nil {
			t.Fatalf("parseNixStderr: %v", err)
		}
		if len(errMsgs) != numLines || len(nonJSON) != numLines {
			t.Fatalf("captured errMsgs=%d nonJSON=%d, want %d each", len(errMsgs), len(nonJSON), numLines)
		}

		runtime.GC()
		var after runtime.MemStats
		runtime.ReadMemStats(&after)
		runtime.KeepAlive(errMsgs)
		runtime.KeepAlive(nonJSON)

		// Without strings.Clone, 48 retained slices into ~1 MiB backing strings would
		// pin ~48 MiB on the heap. With cloning, heap delta is well under 8 MiB.
		if after.HeapAlloc > before.HeapAlloc && after.HeapAlloc-before.HeapAlloc > 8*1024*1024 {
			t.Fatalf("retained substrings appear to pin large backing buffers: heap grew by %d bytes", after.HeapAlloc-before.HeapAlloc)
		}
	})
}
