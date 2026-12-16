// Copyright IBM Corp. 2015, 2026
// SPDX-License-Identifier: BUSL-1.1

package nix

import (
	"fmt"

	hclog "github.com/hashicorp/go-hclog"
	plugin "github.com/hashicorp/go-plugin"
	"github.com/hashicorp/nomad/client/lib/cpustats"
	"github.com/hashicorp/nomad/drivers/shared/executor"
	"github.com/hashicorp/nomad/plugins/drivers"
	pstructs "github.com/hashicorp/nomad/plugins/shared/structs"
)

// reattachToExecutorFn is a test seam around executor.ReattachToExecutor.
var reattachToExecutorFn = func(rc *plugin.ReattachConfig, logger hclog.Logger, compute cpustats.Compute) (executor.Executor, executorClient, error) {
	return executor.ReattachToExecutor(rc, logger, compute)
}

func (d *Driver) RecoverTask(handle *drivers.TaskHandle) error {
	if handle == nil {
		return fmt.Errorf("handle cannot be nil")
	}
	if handle.Config == nil || handle.Config.ID == "" {
		return fmt.Errorf("handle config and task ID cannot be empty")
	}

	taskID := handle.Config.ID

	// Decode and validate persisted TaskState before checking/reserving taskStore
	// so even an already-active task rejects mismatched persisted IDs.
	var taskState TaskState
	if err := handle.GetDriverState(&taskState); err != nil {
		d.logger.Error("failed to decode task state from handle", "error", err, "task_id", taskID)
		return fmt.Errorf("failed to decode task state from handle: %v", err)
	}
	if taskState.TaskConfig == nil || taskState.TaskConfig.ID != taskID {
		return fmt.Errorf("decoded task state ID does not match handle ID %q", taskID)
	}

	token, alreadyActive, err := d.tasks.ReserveRecover(taskID)
	if err != nil {
		return err
	}
	if alreadyActive {
		d.logger.Trace("nothing to recover; task already exists",
			"task_id", taskID,
			"task_name", handle.Config.Name,
		)
		return nil
	}
	defer d.tasks.AbortReservation(taskID, token, taskEntryRecovering)

	plugRC, err := pstructs.ReattachConfigToGoPlugin(taskState.ReattachConfig)
	if err != nil {
		d.logger.Error("failed to build ReattachConfig from task state", "error", err, "task_id", taskID)
		return fmt.Errorf("failed to build ReattachConfig from task state: %v", err)
	}

	exec, pluginClient, err := reattachToExecutorFn(
		plugRC,
		d.logger.With("task_name", handle.Config.Name, "alloc_id", handle.Config.AllocID),
		d.compute,
	)
	if err != nil {
		// Nomad also recovers completed tasks whose executors are already gone.
		// It logs recovery failures for running tasks itself; keep this diagnostic
		// at debug level so successful prestart/batch tasks do not emit errors.
		d.logger.Debug("failed to reattach to executor", "error", err, "task_id", taskID)
		return fmt.Errorf("failed to reattach to executor: %v", err)
	}

	h := &taskHandle{
		exec:         exec,
		pid:          taskState.Pid,
		pluginClient: pluginClient,
		taskConfig:   taskState.TaskConfig,
		procState:    drivers.TaskStateRunning,
		startedAt:    taskState.StartedAt,
		logger:       d.logger,
	}

	// Token-guarded reservation guarantees Commit succeeds; do not call
	// pluginClient.Kill() here because reattached executors own live workloads.
	if err := d.tasks.Commit(taskID, token, taskEntryRecovering, h); err != nil {
		d.logger.Error("failed to commit recovered task handle", "task_id", taskID, "error", err)
		return err
	}

	go h.run()
	return nil
}

func (d *Driver) DestroyTask(taskID string, force bool) error {
	handle, err := d.tasks.BeginDestroy(taskID)
	if err != nil {
		return err
	}
	// Always roll back to taskEntryActive on early error or panic; FinishDestroy
	// removes the entry on success, making this deferred rollback a no-op.
	defer d.tasks.RollbackDestroy(taskID, handle)

	if handle.IsRunning() && !force {
		return fmt.Errorf("cannot destroy running task")
	}

	if handle.pluginClient != nil && !handle.pluginClient.Exited() {
		if err := handle.exec.Shutdown("", 0); err != nil {
			if !handle.pluginClient.Exited() {
				handle.logger.Error("destroying executor failed; retaining task handle for retry", "error", err, "task_id", taskID)
				return fmt.Errorf("destroying executor failed: %w", err)
			}
			handle.logger.Debug("executor exited while shutting down during destroy", "error", err, "task_id", taskID)
		} else {
			handle.pluginClient.Kill()
		}
	}

	d.tasks.FinishDestroy(taskID, handle)
	return nil
}
