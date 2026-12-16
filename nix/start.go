package nix

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/hashicorp/nomad/drivers/shared/capabilities"
	"github.com/hashicorp/nomad/drivers/shared/executor"
	"github.com/hashicorp/nomad/drivers/shared/hostnames"
	"github.com/hashicorp/nomad/drivers/shared/resolvconf"
	"github.com/hashicorp/nomad/plugins/drivers"
)

// envKeys returns the sorted list of variable names from a "KEY=VALUE" env
// list, dropping values so secrets aren't logged.
func envKeys(env []string) []string {
	keys := make([]string, 0, len(env))
	for _, kv := range env {
		if i := strings.IndexByte(kv, '='); i >= 0 {
			keys = append(keys, kv[:i])
		} else {
			keys = append(keys, kv)
		}
	}
	sort.Strings(keys)
	return keys
}

func (d *Driver) newExecutorConfig(cfg *drivers.TaskConfig, fsIsolation bool) *executor.ExecutorConfig {
	return &executor.ExecutorConfig{
		AllocDir:    cfg.AllocDir,
		LogFile:     filepath.Join(cfg.TaskDir().Dir, "executor.out"),
		LogLevel:    "debug",
		FSIsolation: fsIsolation,
		Compute:     d.compute,
	}
}

func (d *Driver) startTaskLinux(cfg *drivers.TaskConfig, driverConfig *TaskConfig, handle *drivers.TaskHandle, nixResult *NixPrepResult) (*drivers.TaskHandle, *drivers.DriverNetwork, error) {
	// On Linux the driver advertises FSIsolationChroot, so Nomad fills env
	// vars (NOMAD_TASK_DIR etc.) with chroot-relative paths. Honoring a
	// per-task sandbox=false would skip the chroot and leave those env vars
	// pointing at unreachable host paths. Warn and ignore.
	if !driverConfig.Sandbox && d.config.AllowPrivilegedForNamespace(cfg.Namespace) {
		d.logger.Warn("ignoring sandbox=false on Linux; chroot is required for correct task env paths",
			"task_name", handle.Config.Name, "alloc_id", handle.Config.AllocID)
	}
	executorConfig := d.newExecutorConfig(cfg, true)

	exec, pluginClient, err := executor.CreateExecutor(
		d.logger.With("task_name", handle.Config.Name, "alloc_id", handle.Config.AllocID),
		d.nomadConfig, executorConfig)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create executor: %v", err)
	}

	user := cfg.User
	if user == "" {
		user = "nobody"
	}

	// Add nix closure mounts
	for host, task := range nixResult.Mounts {
		cfg.Mounts = append(cfg.Mounts, &drivers.MountConfig{
			TaskPath:        task,
			HostPath:        host,
			Readonly:        true,
			PropagationMode: "private",
		})
	}

	// System files
	etcpaths := []string{
		"/etc/nsswitch.conf",
		"/etc/passwd",
	}

	dnsConfig := cfg.DNS
	if dnsConfig == nil {
		fallbackDNS, reason, err := defaultDNSConfig("/etc/resolv.conf")
		if err != nil {
			d.logger.Warn("failed to inspect host resolv.conf for fallback DNS", "error", err)
		} else if fallbackDNS != nil {
			dnsConfig = fallbackDNS
			d.logger.Info("using fallback DNS servers for Linux chroot",
				"reason", reason,
				"servers", strings.Join(fallbackDNS.Servers, ","),
			)
		}
	}
	if dnsConfig != nil {
		dnsMount, err := resolvconf.GenerateDNSMount(cfg.TaskDir().Dir, dnsConfig)
		if err != nil {
			pluginClient.Kill()
			return nil, nil, fmt.Errorf("failed to build mount for resolv.conf: %v", err)
		}
		cfg.Mounts = append(cfg.Mounts, dnsMount)
	} else {
		etcpaths = append(etcpaths, "/etc/resolv.conf")
	}

	hostsMount, err := hostnames.GenerateEtcHostsMount(cfg.TaskDir().Dir, cfg.NetworkIsolation, nil)
	if err != nil {
		pluginClient.Kill()
		return nil, nil, fmt.Errorf("failed to build mount for hosts file: %v", err)
	}
	if hostsMount != nil {
		cfg.Mounts = append(cfg.Mounts, hostsMount)
	} else {
		etcpaths = append(etcpaths, "/etc/hosts")
	}

	for _, f := range etcpaths {
		if _, ok := nixResult.Mounts[f]; !ok {
			cfg.Mounts = append(cfg.Mounts, &drivers.MountConfig{
				TaskPath:        f,
				HostPath:        f,
				Readonly:        true,
				PropagationMode: "private",
			})
		}
	}

	// Mount /usr/bin/env if available in the profile, since #!/usr/bin/env
	// is the standard shebang convention for portable scripts.
	envPath := filepath.Join(nixResult.BinPath, "env")
	if _, err := os.Stat(envPath); err == nil {
		cfg.Mounts = append(cfg.Mounts, &drivers.MountConfig{
			TaskPath:        "/usr/bin/env",
			HostPath:        envPath,
			Readonly:        true,
			PropagationMode: "private",
		})
	}

	d.logger.Info("adding mounts for Nix closure and system files", "mount_count", len(cfg.Mounts))

	// Bind mounts from task config
	for host, task := range driverConfig.Bind {
		cfg.Mounts = append(cfg.Mounts, &drivers.MountConfig{
			TaskPath:        task,
			HostPath:        host,
			Readonly:        false,
			PropagationMode: "private",
		})
	}
	for host, task := range driverConfig.BindReadOnly {
		cfg.Mounts = append(cfg.Mounts, &drivers.MountConfig{
			TaskPath:        task,
			HostPath:        host,
			Readonly:        true,
			PropagationMode: "private",
		})
	}

	cfg.Env["PATH"] = "/bin"

	// Resolve the command to an absolute path using the nix profile's bin
	// directory. The executor's lookupBin validates the command on the host
	// filesystem before the container's bind mounts are set up. Since nix
	// store paths are mounted at their original locations inside the
	// container (and exist on the host), using the absolute store path
	// satisfies both the pre-launch check and in-container execution.
	cmd := driverConfig.Command
	if !filepath.IsAbs(cmd) {
		absCmd := filepath.Join(nixResult.BinPath, cmd)
		if _, err := os.Stat(absCmd); err == nil {
			cmd = absCmd
		}
	}

	caps, err := capabilities.Calculate(
		capabilities.NomadDefaults(), d.config.AllowCaps, driverConfig.CapAdd, driverConfig.CapDrop,
	)
	if err != nil {
		pluginClient.Kill()
		return nil, nil, err
	}

	execMounts := cfg.Mounts
	if len(driverConfig.Tmpfs) > 0 {
		tmpfsSpecs, err := prepareTmpfsSpecs(driverConfig.Tmpfs, driverConfig.Bind, driverConfig.BindReadOnly)
		if err != nil {
			pluginClient.Kill()
			return nil, nil, fmt.Errorf("failed to prepare tmpfs mounts: %v", err)
		}
		if err := validateTmpfsAgainstMounts(cfg.Mounts, tmpfsSpecs); err != nil {
			pluginClient.Kill()
			return nil, nil, fmt.Errorf("failed to validate tmpfs mounts: %v", err)
		}
		tmpfsMounts, cleanupTmpfs, err := mountTmpfsMounts(tmpfsSpecs)
		if err != nil {
			pluginClient.Kill()
			return nil, nil, fmt.Errorf("failed to mount tmpfs: %v", err)
		}
		// Unmount the host staging directories as soon as exec.Launch has cloned
		// them into the container's private mount namespace (or on launch error).
		defer func() {
			if err := cleanupWithRetry(cleanupTmpfs, tmpfsCleanupRetryAttempts, tmpfsCleanupRetryBackoff, nil); err != nil {
				d.logger.Warn("failed to clean up tmpfs staging mounts", "error", err)
			}
		}()

		execMounts = mergeExecMounts(cfg.Mounts, tmpfsMounts)
		d.logger.Info("adding tmpfs mounts", "tmpfs_count", len(tmpfsMounts))
	}

	execCmd := &executor.ExecCommand{
		Cmd:              cmd,
		Args:             driverConfig.Args,
		Env:              cfg.EnvList(),
		User:             user,
		ResourceLimits:   true,
		NoPivotRoot:      d.config.NoPivotRoot,
		Resources:        cfg.Resources,
		TaskDir:          cfg.TaskDir().Dir,
		StdoutPath:       cfg.StdoutPath,
		StderrPath:       cfg.StderrPath,
		Mounts:           execMounts,
		Devices:          cfg.Devices,
		NetworkIsolation: cfg.NetworkIsolation,
		ModePID:          isolationMode(d.config.DefaultModePID, driverConfig.ModePID),
		ModeIPC:          isolationMode(d.config.DefaultModeIPC, driverConfig.ModeIPC),
		Capabilities:     caps,
	}

	d.logger.Info("launching",
		"cmd", execCmd.Cmd,
		"args", execCmd.Args,
		"user", execCmd.User,
		"task_dir", execCmd.TaskDir,
		"env_keys", envKeys(execCmd.Env),
	)

	ps, err := exec.Launch(execCmd)
	if err != nil {
		pluginClient.Kill()
		return nil, nil, fmt.Errorf("failed to launch command with executor: %v", err)
	}

	return d.finishStartTask(cfg, handle, exec, pluginClient, ps)
}

func (d *Driver) startTaskDarwin(cfg *drivers.TaskConfig, driverConfig *TaskConfig, handle *drivers.TaskHandle, nixResult *NixPrepResult) (*drivers.TaskHandle, *drivers.DriverNetwork, error) {
	executorConfig := d.newExecutorConfig(cfg, false)

	exec, pluginClient, err := executor.CreateExecutor(
		d.logger.With("task_name", handle.Config.Name, "alloc_id", handle.Config.AllocID),
		d.nomadConfig, executorConfig)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create executor: %v", err)
	}

	user := cfg.User
	if user == "" {
		user = ""
	}

	// Log warnings for Linux-only options
	if driverConfig.ModePID != "" {
		d.logger.Warn("pid_mode is ignored on macOS", "pid_mode", driverConfig.ModePID)
	}
	if driverConfig.ModeIPC != "" {
		d.logger.Warn("ipc_mode is ignored on macOS", "ipc_mode", driverConfig.ModeIPC)
	}
	if len(driverConfig.CapAdd) > 0 || len(driverConfig.CapDrop) > 0 {
		d.logger.Warn("cap_add/cap_drop are ignored on macOS")
	}
	if len(driverConfig.Tmpfs) > 0 {
		d.logger.Warn("tmpfs is ignored on macOS", "count", len(driverConfig.Tmpfs))
	}

	// Set PATH to the nix profile's bin directory only
	cfg.Env["PATH"] = nixResult.BinPath

	// Resolve the command to an absolute path using the nix profile's bin
	// directory, so the executor can find it without relying on PATH lookup.
	cmd := driverConfig.Command
	if !filepath.IsAbs(cmd) {
		absCmd := filepath.Join(nixResult.BinPath, cmd)
		if _, err := os.Stat(absCmd); err == nil {
			cmd = absCmd
		}
	}
	args := driverConfig.Args

	// If sandbox-exec is available and sandbox is enabled, wrap the command.
	// Sandbox can be disabled per-task with sandbox=false, but only if
	// allow_privileged is set in the agent/namespace config.
	useSandbox := driverConfig.Sandbox || !d.config.AllowPrivilegedForNamespace(cfg.Namespace)
	if useSandbox && sandboxAvailable() {
		taskDir := cfg.TaskDir().Dir
		sbplContent := generateSBPL(nixResult.ClosurePaths, taskDir, cfg.AllocDir, nixResult.BinPath)
		sbplPath := filepath.Join(taskDir, "sandbox.sb")
		if err := os.WriteFile(sbplPath, []byte(sbplContent), 0644); err != nil {
			pluginClient.Kill()
			return nil, nil, fmt.Errorf("failed to write sandbox profile: %v", err)
		}

		// Wrap: sandbox-exec -f <profile> <original-command> <args...>
		newArgs := []string{"-f", sbplPath, cmd}
		newArgs = append(newArgs, args...)
		cmd = "sandbox-exec"
		args = newArgs
		d.logger.Info("wrapping command with sandbox-exec", "profile", sbplPath)
	}

	execCmd := &executor.ExecCommand{
		Cmd:              cmd,
		Args:             args,
		Env:              cfg.EnvList(),
		User:             user,
		Resources:        cfg.Resources,
		TaskDir:          cfg.TaskDir().Dir,
		StdoutPath:       cfg.StdoutPath,
		StderrPath:       cfg.StderrPath,
		Mounts:           cfg.Mounts,
		Devices:          cfg.Devices,
		NetworkIsolation: cfg.NetworkIsolation,
	}

	d.logger.Info("launching",
		"cmd", execCmd.Cmd,
		"args", execCmd.Args,
		"user", execCmd.User,
		"task_dir", execCmd.TaskDir,
		"env_keys", envKeys(execCmd.Env),
	)

	ps, err := exec.Launch(execCmd)
	if err != nil {
		pluginClient.Kill()
		return nil, nil, fmt.Errorf("failed to launch command with executor: %v", err)
	}

	return d.finishStartTask(cfg, handle, exec, pluginClient, ps)
}
