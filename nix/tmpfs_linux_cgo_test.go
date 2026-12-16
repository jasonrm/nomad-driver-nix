//go:build linux && cgo

package nix

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	hclog "github.com/hashicorp/go-hclog"
	"github.com/hashicorp/nomad/client/lib/cpustats"
	"github.com/hashicorp/nomad/drivers/shared/executor"
	"github.com/hashicorp/nomad/plugins/drivers"
)

// TestTmpfsMounts_LibcontainerExecutor launches a real Nomad LibcontainerExecutor
// with tmpfs mounts + a child bind mount beneath a tmpfs parent, cleans up the
// host staging mounts while the task is still running, and verifies from inside
// the container that tmpfs type, flags (nosuid/nodev/noexec/ro), mode, size,
// and child bind mount all survive runc bind-mounting and host staging teardown.
func TestTmpfsMounts_LibcontainerExecutor(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("isolated executor tmpfs integration test requires root")
	}

	shPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skipf("sh not found: %v", err)
	}
	if resolved, err := filepath.EvalSymlinks(shPath); err == nil {
		shPath = resolved
	}

	allocDir := t.TempDir()
	taskDir := filepath.Join(allocDir, "task")
	if err := os.MkdirAll(filepath.Join(allocDir, "alloc", "container"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(taskDir, "local"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Host bind mount that will live INSIDE a tmpfs parent (/data/sub inside /data).
	bindSubDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(bindSubDir, "sentinel"), []byte("child-visible"), 0o644); err != nil {
		t.Fatal(err)
	}

	baseMounts := []*drivers.MountConfig{
		{HostPath: bindSubDir, TaskPath: "/data/sub", Readonly: true, PropagationMode: "private"},
	}
	for _, sysDir := range []string{"/bin", "/lib", "/lib64", "/usr", "/nix/store"} {
		if _, err := os.Stat(sysDir); err == nil {
			baseMounts = append(baseMounts, &drivers.MountConfig{
				HostPath:        sysDir,
				TaskPath:        sysDir,
				Readonly:        true,
				PropagationMode: "private",
			})
		}
	}

	specs, err := prepareTmpfsSpecs([]TmpfsConfig{
		{Target: "/tmp", Size: "4m", Mode: "1777"},
		{Target: "/var/ro", Size: "1m", Mode: "0555", ReadOnly: true, NoExec: true},
		{Target: "/data", Size: "2m"},
	}, nil, nil)
	if err != nil {
		t.Fatalf("prepareTmpfsSpecs: %v", err)
	}

	if err := validateTmpfsAgainstMounts(baseMounts, specs); err != nil {
		t.Fatalf("validateTmpfsAgainstMounts: %v", err)
	}

	tmpfsMounts, cleanupTmpfs, err := mountTmpfsMounts(specs)
	if err != nil {
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
			t.Skipf("environment lacks mount permissions: %v", err)
		}
		t.Fatalf("mountTmpfsMounts: %v", err)
	}
	defer func() {
		if err := cleanupTmpfs(); err != nil {
			t.Errorf("deferred cleanupTmpfs: %v", err)
		}
	}()

	execMounts := mergeExecMounts(baseMounts, tmpfsMounts)

	// Container script waits for /local/go (written AFTER host staging cleanup),
	// then probes mountinfo, rw write, ro failure, and child bind visibility.
	script := `
while [ ! -f /local/go ]; do sleep 0.05; done
echo "===MOUNTINFO==="
cat /proc/self/mountinfo
echo "===PROBES==="
echo ok > /tmp/write-test && echo "TMP_WRITE=ok"
if echo bad > /var/ro/write-test 2>/dev/null; then
  echo "RO_WRITE=unexpected_ok"
else
  echo "RO_WRITE=blocked"
fi
echo "CHILD_BIND=$(cat /data/sub/sentinel)"
`

	stdoutPath := filepath.Join(allocDir, "stdout")
	stderrPath := filepath.Join(allocDir, "stderr")
	isoExec := executor.NewExecutorWithIsolation(hclog.NewNullLogger(), cpustats.Compute{})
	defer func() {
		_ = isoExec.Shutdown("SIGKILL", 0)
	}()

	_, err = isoExec.Launch(&executor.ExecCommand{
		Cmd:            shPath,
		Args:           []string{"-c", script},
		Env:            []string{"PATH=/bin:/usr/bin"},
		TaskDir:        taskDir,
		StdoutPath:     stdoutPath,
		StderrPath:     stderrPath,
		ResourceLimits: false,
		Mounts:         execMounts,
		ModePID:        executor.IsolationModePrivate,
		ModeIPC:        executor.IsolationModePrivate,
	})
	if err != nil {
		t.Fatalf("executor Launch failed: %v", err)
	}

	// Clean up host staging mounts WHILE the task is still running.
	stagingRoot := filepath.Dir(tmpfsMounts[0].HostPath)
	if err := cleanupTmpfs(); err != nil {
		t.Fatalf("cleanupTmpfs after Launch: %v", err)
	}
	if _, err := os.Stat(stagingRoot); !os.IsNotExist(err) {
		t.Fatalf("staging root still present after cleanup: %v", err)
	}

	// Release container probes.
	if err := os.WriteFile(filepath.Join(taskDir, "local", "go"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ps, err := isoExec.Wait(ctx)
	if err != nil {
		t.Fatalf("executor Wait: %v", err)
	}
	stdout, _ := os.ReadFile(stdoutPath)
	stderr, _ := os.ReadFile(stderrPath)
	if ps.ExitCode != 0 {
		t.Fatalf("task exited %d\nstdout:\n%s\nstderr:\n%s", ps.ExitCode, stdout, stderr)
	}

	out := string(stdout)
	for _, want := range []string{"TMP_WRITE=ok", "RO_WRITE=blocked", "CHILD_BIND=child-visible"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in container output:\n%s", want, out)
		}
	}

	assertContainerMount := func(mountPoint string, wantOpts []string, forbidOpts []string) {
		t.Helper()
		for _, line := range strings.Split(out, "\n") {
			fields := strings.Fields(line)
			if len(fields) < 10 || fields[4] != mountPoint {
				continue
			}
			// Find "-" separator between optional fields and fstype/source/superopts.
			sep := -1
			for i, f := range fields {
				if f == "-" {
					sep = i
					break
				}
			}
			if sep < 0 || sep+3 >= len(fields) {
				continue
			}
			if fields[sep+1] != "tmpfs" {
				t.Fatalf("%s: expected fstype tmpfs, got %q (%s)", mountPoint, fields[sep+1], line)
			}
			allOpts := fields[5] + "," + fields[sep+3]
			optSet := make(map[string]struct{})
			for _, o := range strings.Split(allOpts, ",") {
				optSet[o] = struct{}{}
			}
			for _, w := range wantOpts {
				if _, ok := optSet[w]; !ok {
					t.Fatalf("%s: missing mount option %q in %q (%s)", mountPoint, w, allOpts, line)
				}
			}
			for _, f := range forbidOpts {
				if _, ok := optSet[f]; ok {
					t.Fatalf("%s: unexpected mount option %q in %q (%s)", mountPoint, f, allOpts, line)
				}
			}
			return
		}
		t.Fatalf("mount %q not found in container mountinfo:\n%s", mountPoint, out)
	}

	assertContainerMount("/tmp", []string{"rw", "nosuid", "nodev", "size=4096k"}, []string{"noexec", "ro"})
	assertContainerMount("/var/ro", []string{"ro", "nosuid", "nodev", "noexec", "mode=555", "size=1024k"}, []string{"rw"})
	assertContainerMount("/data", []string{"rw", "nosuid", "nodev", "size=2048k"}, []string{"noexec", "ro"})
}
