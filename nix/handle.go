// Copyright IBM Corp. 2015, 2026
// SPDX-License-Identifier: BUSL-1.1

package nix

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"time"

	hclog "github.com/hashicorp/go-hclog"
	"github.com/hashicorp/nomad/drivers/shared/executor"
	"github.com/hashicorp/nomad/plugins/drivers"
)

// executorClient abstracts the *plugin.Client lifecycle methods used by
// taskHandle and Driver so teardown behavior can be tested deterministically.
type executorClient interface {
	Exited() bool
	Kill()
}

type taskHandle struct {
	exec         executor.Executor
	pid          int
	pluginClient executorClient
	logger       hclog.Logger

	// stateLock syncs access to all fields below
	stateLock sync.RWMutex

	taskConfig  *drivers.TaskConfig
	procState   drivers.TaskState
	startedAt   time.Time
	completedAt time.Time
	exitResult  *drivers.ExitResult
}

func (h *taskHandle) TaskStatus() *drivers.TaskStatus {
	h.stateLock.RLock()
	defer h.stateLock.RUnlock()

	return &drivers.TaskStatus{
		ID:          h.taskConfig.ID,
		Name:        h.taskConfig.Name,
		State:       h.procState,
		StartedAt:   h.startedAt,
		CompletedAt: h.completedAt,
		ExitResult:  h.exitResult.Copy(),
		DriverAttributes: map[string]string{
			"pid": strconv.Itoa(h.pid),
		},
	}
}

func (h *taskHandle) IsRunning() bool {
	h.stateLock.RLock()
	defer h.stateLock.RUnlock()
	return h.procState == drivers.TaskStateRunning
}

func (h *taskHandle) run() {
	// Block until process exits. Leave h.exitResult nil while running and
	// replace it atomically with a newly allocated struct on completion so
	// concurrent TaskStatus() callers can never race on in-place mutations.
	ps, err := h.exec.Wait(context.Background())

	h.stateLock.Lock()
	defer h.stateLock.Unlock()

	if err != nil {
		h.exitResult = &drivers.ExitResult{Err: err}
		h.procState = drivers.TaskStateUnknown
		h.completedAt = time.Now()
		return
	}
	if ps == nil {
		h.exitResult = &drivers.ExitResult{Err: fmt.Errorf("executor Wait returned nil process state")}
		h.procState = drivers.TaskStateUnknown
		h.completedAt = time.Now()
		return
	}
	h.procState = drivers.TaskStateExited
	h.exitResult = &drivers.ExitResult{
		ExitCode:  ps.ExitCode,
		Signal:    ps.Signal,
		OOMKilled: ps.OOMKilled,
	}
	h.completedAt = ps.Time
}
