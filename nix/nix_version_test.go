package nix

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestNixVersionHelperProcess(t *testing.T) {
	mode := os.Getenv("NIX_VERSION_HELPER_MODE")
	if mode == "" {
		return
	}
	switch mode {
	case "ok":
		fmt.Println("nix (Nix) 2.24.10")
		os.Exit(0)
	case "hang_with_child":
		pidFile := os.Getenv("NIX_VERSION_CHILD_PID_FILE")
		readyFile := os.Getenv("NIX_VERSION_READY_FILE")
		// Child installs its TERM trap BEFORE writing readyFile so readiness
		// guarantees SIGTERM-ignoring escalation is actually exercised.
		child := exec.Command("sh", "-c", `trap '' TERM; printf ready > "$NIX_VERSION_READY_FILE"; sleep 60`)
		child.Env = append(os.Environ(), "NIX_VERSION_READY_FILE="+readyFile)
		child.Stdout = os.Stdout
		child.Stderr = os.Stderr
		if err := child.Start(); err != nil {
			os.Exit(2)
		}
		if pidFile != "" {
			if err := os.WriteFile(pidFile, []byte(strconv.Itoa(child.Process.Pid)), 0o600); err != nil {
				os.Exit(2)
			}
		}
		time.Sleep(60 * time.Second)
		os.Exit(0)
	case "oversized_stdout":
		fmt.Print("nix (Nix) 2.24.10\n" + strings.Repeat("x", 2*1024*1024) + "\n")
		os.Exit(0)
	default:
		os.Exit(3)
	}
}

func withNixVersionHelper(t *testing.T, mode string, extraEnv ...string) {
	t.Helper()
	origCmd := nixCommand
	nixCommand = func(args ...string) *exec.Cmd {
		cmd := exec.Command(os.Args[0], "-test.run=^TestNixVersionHelperProcess$")
		cmd.Env = append(os.Environ(), "NIX_VERSION_HELPER_MODE="+mode)
		cmd.Env = append(cmd.Env, extraEnv...)
		return cmd
	}
	t.Cleanup(func() { nixCommand = origCmd })
}

func waitForFileNonEmpty(t *testing.T, path string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(data))) > 0 {
			return strings.TrimSpace(string(data))
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, path)
	return ""
}

func TestNixVersion_TimeoutAndCancelKillProcessGroup(t *testing.T) {
	t.Run("timeout kills SIGTERM-ignoring descendant", func(t *testing.T) {
		tmp := t.TempDir()
		pidFile := filepath.Join(tmp, "child.pid")
		readyFile := filepath.Join(tmp, "ready")

		// Register global restores BEFORE goroutine cleanup (LIFO order ensures
		// the goroutine has exited before any package-level vars are restored).
		origTimeout := nixVersionTimeout
		origGrace := nixCancelGracePeriod
		t.Cleanup(func() {
			nixVersionTimeout = origTimeout
			nixCancelGracePeriod = origGrace
		})
		withNixVersionHelper(t, "hang_with_child",
			"NIX_VERSION_CHILD_PID_FILE="+pidFile,
			"NIX_VERSION_READY_FILE="+readyFile,
		)
		nixVersionTimeout = 4 * time.Second
		nixCancelGracePeriod = 150 * time.Millisecond

		parentCtx, cancelParent := context.WithCancel(context.Background())
		done := make(chan struct{})
		errCh := make(chan error, 1)
		t.Cleanup(func() {
			cancelParent()
			<-done
		})
		go func() {
			defer close(done)
			_, err := nixVersion(parentCtx)
			errCh <- err
		}()

		// Confirm child started and installed its SIGTERM trap before timeout fires.
		waitForFileNonEmpty(t, readyFile, 3*time.Second)
		rawPID := waitForFileNonEmpty(t, pidFile, 3*time.Second)
		childPID, err := strconv.Atoi(rawPID)
		if err != nil || childPID <= 0 {
			t.Fatalf("invalid child PID %q: %v", rawPID, err)
		}

		select {
		case err := <-errCh:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected context.DeadlineExceeded, got %v", err)
			}
		case <-time.After(7 * time.Second):
			t.Fatal("nixVersion did not return after timeout")
		}

		waitForDescendantDead(t, childPID, 2*time.Second)
	})

	t.Run("caller cancel kills SIGTERM-ignoring descendant after ready", func(t *testing.T) {
		tmp := t.TempDir()
		pidFile := filepath.Join(tmp, "child.pid")
		readyFile := filepath.Join(tmp, "ready")

		origTimeout := nixVersionTimeout
		origGrace := nixCancelGracePeriod
		t.Cleanup(func() {
			nixVersionTimeout = origTimeout
			nixCancelGracePeriod = origGrace
		})
		withNixVersionHelper(t, "hang_with_child",
			"NIX_VERSION_CHILD_PID_FILE="+pidFile,
			"NIX_VERSION_READY_FILE="+readyFile,
		)
		nixVersionTimeout = 30 * time.Second
		nixCancelGracePeriod = 150 * time.Millisecond

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		errCh := make(chan error, 1)
		t.Cleanup(func() {
			cancel()
			<-done
		})
		go func() {
			defer close(done)
			_, err := nixVersion(ctx)
			errCh <- err
		}()

		waitForFileNonEmpty(t, readyFile, 5*time.Second)
		rawPID := waitForFileNonEmpty(t, pidFile, 5*time.Second)
		childPID, err := strconv.Atoi(rawPID)
		if err != nil || childPID <= 0 {
			t.Fatalf("invalid child PID %q: %v", rawPID, err)
		}

		cancel()

		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled, got %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("nixVersion did not return after ctx cancel")
		}

		waitForDescendantDead(t, childPID, 2*time.Second)
	})
}

func TestNixVersion_ParsesVersionAndBoundsOversizedStdout(t *testing.T) {
	t.Run("standard output", func(t *testing.T) {
		withNixVersionHelper(t, "ok")
		ver, err := nixVersion(context.Background())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ver != "2.24.10" {
			t.Fatalf("got %q, want %q", ver, "2.24.10")
		}
	})

	t.Run("oversized stdout drains without deadlock and preserves first-line version", func(t *testing.T) {
		withNixVersionHelper(t, "oversized_stdout")
		ver, err := nixVersion(context.Background())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ver != "2.24.10" {
			t.Fatalf("got %q, want %q", ver, "2.24.10")
		}
	})

	t.Run("cancel during command preparation never launches subprocess", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var createdCmd *exec.Cmd
		origCmd := nixCommand
		nixCommand = func(args ...string) *exec.Cmd {
			cancel()
			createdCmd = exec.Command("sh", "-c", "exit 0")
			return createdCmd
		}
		t.Cleanup(func() { nixCommand = origCmd })

		_, err := nixVersion(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if createdCmd == nil {
			t.Fatal("expected nixCommand factory to be invoked")
		}
		if createdCmd.Process != nil {
			t.Fatalf("expected cmd.Start to be skipped on cancellation, but Process was started (pid=%d)", createdCmd.Process.Pid)
		}
	})
}
