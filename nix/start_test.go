package nix

import (
	"encoding/json"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-plugin"
	"github.com/hashicorp/nomad/client/lib/cpustats"
	"github.com/hashicorp/nomad/drivers/shared/executor"
	"github.com/hashicorp/nomad/plugins/base"
	"github.com/hashicorp/nomad/plugins/drivers"
)

// TestNewExecutorConfig_RealExecutorLogOpen verifies that newExecutorConfig
// populates AllocDir + LogFile such that Nomad 2.x's real executor subprocess
// opens executor.out inside os.OpenRoot(AllocDir) and starts serving RPCs.
func TestNewExecutorConfig_RealExecutorLogOpen(t *testing.T) {
	allocDir := t.TempDir()
	taskCfg := &drivers.TaskConfig{
		ID:       "alloc-1/web/1",
		Name:     "web",
		AllocDir: allocDir,
	}
	if err := os.MkdirAll(taskCfg.TaskDir().Dir, 0o755); err != nil {
		t.Fatal(err)
	}

	compute := cpustats.Compute{NumCores: 4, TotalCompute: 8000}
	d := NewPlugin(hclog.NewNullLogger()).(*Driver)
	d.compute = compute
	defer d.signalShutdown()

	for _, fsIsolation := range []bool{false, true} {
		ec := d.newExecutorConfig(taskCfg, fsIsolation)
		if ec.AllocDir != allocDir {
			t.Fatalf("fsIsolation=%v: AllocDir=%q, want %q", fsIsolation, ec.AllocDir, allocDir)
		}
		if ec.FSIsolation != fsIsolation {
			t.Fatalf("fsIsolation=%v: FSIsolation=%v, want %v", fsIsolation, ec.FSIsolation, fsIsolation)
		}
		if ec.Compute != compute {
			t.Fatalf("fsIsolation=%v: Compute=%+v, want %+v", fsIsolation, ec.Compute, compute)
		}
	}

	// Launch the real Nomad executor subprocess (registered by importing
	// nomad/drivers/shared/executor) with the config produced by newExecutorConfig.
	ec := d.newExecutorConfig(taskCfg, false)
	rawCfg, err := json.Marshal(ec)
	if err != nil {
		t.Fatal(err)
	}

	logger := hclog.NewNullLogger()
	client := plugin.NewClient(&plugin.ClientConfig{
		HandshakeConfig:  base.Handshake,
		Plugins:          executor.GetPluginMap(logger, false, compute),
		Cmd:              exec.Command(os.Args[0], "executor", string(rawCfg)),
		AllowedProtocols: []plugin.Protocol{plugin.ProtocolGRPC},
		Logger:           logger,
		StartTimeout:     5 * time.Second,
	})
	t.Cleanup(client.Kill)

	rpcClient, err := client.Client()
	if err != nil {
		t.Fatalf("executor subprocess failed to start with newExecutorConfig: %v", err)
	}
	raw, err := rpcClient.Dispense("executor")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.(executor.Executor).Version(); err != nil {
		t.Fatalf("executor Version RPC failed: %v", err)
	}
	if _, err := os.Stat(ec.LogFile); err != nil {
		t.Fatalf("expected executor log file at %q: %v", ec.LogFile, err)
	}
}
