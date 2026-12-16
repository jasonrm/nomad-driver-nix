package nix

import (
	"context"
	"errors"
	"math/rand/v2"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	hclog "github.com/hashicorp/go-hclog"
	plugin "github.com/hashicorp/go-plugin"
	"github.com/hashicorp/nomad/client/lib/cpustats"
	"github.com/hashicorp/nomad/drivers/shared/executor"
	"github.com/hashicorp/nomad/plugins/drivers"
	pstructs "github.com/hashicorp/nomad/plugins/shared/structs"
)

type fakeExecutorClient struct {
	exited atomic.Bool
	kills  atomic.Int32
}

func (f *fakeExecutorClient) Exited() bool {
	return f.exited.Load()
}

func (f *fakeExecutorClient) Kill() {
	f.kills.Add(1)
	f.exited.Store(true)
}

type fakeLifecycleExecutor struct {
	executor.Executor // embeds interface for unused methods
	waitFn            func(ctx context.Context) (*executor.ProcessState, error)
	shutdownFn        func(signal string, grace time.Duration) error
}

func (f *fakeLifecycleExecutor) Wait(ctx context.Context) (*executor.ProcessState, error) {
	if f.waitFn != nil {
		return f.waitFn(ctx)
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (f *fakeLifecycleExecutor) Shutdown(signal string, grace time.Duration) error {
	if f.shutdownFn != nil {
		return f.shutdownFn(signal, grace)
	}
	return nil
}

func newTestDriver(t *testing.T) *Driver {
	t.Helper()
	d := NewPlugin(hclog.NewNullLogger()).(*Driver)
	t.Cleanup(d.signalShutdown)
	return d
}

// callWithTimeout invokes fn on a separate goroutine and fails the test if it
// blocks past timeout. It registers a cleanup that runs onCleanup (to unblock
// any prerequisite operation) and joins fn before earlier-registered hook
// restorations run.
func callWithTimeout(t *testing.T, timeout time.Duration, onCleanup func(), fn func() error) error {
	t.Helper()
	errCh := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		errCh <- fn()
	}()
	t.Cleanup(func() {
		if onCleanup != nil {
			onCleanup()
		}
		<-done
	})
	select {
	case err := <-errCh:
		return err
	case <-time.After(timeout):
		t.Fatalf("timed out after %v waiting for concurrent call to return", timeout)
		return nil
	}
}

// TestTaskStore_StateMachineProperty tests taskStore against an explicit
// reference state-machine model over deterministic seeded random transition
// sequences, proving no blind overwrites, no leaked reservations, and exact
// transition guards.
func TestTaskStore_StateMachineProperty(t *testing.T) {
	const (
		seed1    uint64 = 0x2026121600000001
		seed2    uint64 = 0x9e3779b97f4a7c15
		numCases        = 300
		maxOps          = 40
	)
	t.Logf("seed=(%#x,%#x)", seed1, seed2)
	rng := rand.New(rand.NewPCG(seed1, seed2))

	ids := []string{"t1", "t2"}

	for c := range numCases {
		ts := newTaskStore()
		modelState := map[string]taskEntryState{}
		modelToken := map[string]uint64{}
		modelHandle := map[string]*taskHandle{}
		staleHandle := &taskHandle{pid: 99999}
		const staleToken uint64 = 999999999

		ops := 1 + rng.IntN(maxOps)
		for step := range ops {
			id := ids[rng.IntN(len(ids))]
			curState := modelState[id] // 0 = absent
			curToken := modelToken[id]
			curHandle := modelHandle[id]

			switch rng.IntN(9) {
			case 0: // ReserveStart
				tok, err := ts.ReserveStart(id)
				if curState == 0 {
					if err != nil || tok == 0 {
						t.Fatalf("case=%d step=%d ReserveStart(%s) on absent failed: tok=%d err=%v", c, step, id, tok, err)
					}
					modelState[id] = taskEntryStarting
					modelToken[id] = tok
				} else if err == nil {
					t.Fatalf("case=%d step=%d ReserveStart(%s) succeeded in state %d", c, step, id, curState)
				}

			case 1: // ReserveRecover
				tok, alreadyActive, err := ts.ReserveRecover(id)
				switch curState {
				case 0:
					if err != nil || alreadyActive || tok == 0 {
						t.Fatalf("case=%d step=%d ReserveRecover(%s) on absent got (%d, %v, %v)", c, step, id, tok, alreadyActive, err)
					}
					modelState[id] = taskEntryRecovering
					modelToken[id] = tok
				case taskEntryActive:
					if err != nil || !alreadyActive || tok != 0 {
						t.Fatalf("case=%d step=%d ReserveRecover(%s) on active got (%d, %v, %v)", c, step, id, tok, alreadyActive, err)
					}
				default:
					if err == nil || alreadyActive {
						t.Fatalf("case=%d step=%d ReserveRecover(%s) in state %d got (%d, %v, %v)", c, step, id, curState, tok, alreadyActive, err)
					}
				}

			case 2: // Commit(Starting) (sometimes with stale token)
				h := &taskHandle{pid: step + 1}
				tok := curToken
				if rng.IntN(4) == 0 {
					tok = staleToken
				}
				err := ts.Commit(id, tok, taskEntryStarting, h)
				if curState == taskEntryStarting && tok == curToken {
					if err != nil {
						t.Fatalf("case=%d step=%d Commit(Starting) failed: %v", c, step, err)
					}
					modelState[id] = taskEntryActive
					modelHandle[id] = h
				} else if err == nil {
					t.Fatalf("case=%d step=%d Commit(Starting) succeeded in state %d with tok=%d (want %d)", c, step, curState, tok, curToken)
				}

			case 3: // Commit(Recovering) (sometimes with stale token)
				h := &taskHandle{pid: step + 1}
				tok := curToken
				if rng.IntN(4) == 0 {
					tok = staleToken
				}
				err := ts.Commit(id, tok, taskEntryRecovering, h)
				if curState == taskEntryRecovering && tok == curToken {
					if err != nil {
						t.Fatalf("case=%d step=%d Commit(Recovering) failed: %v", c, step, err)
					}
					modelState[id] = taskEntryActive
					modelHandle[id] = h
				} else if err == nil {
					t.Fatalf("case=%d step=%d Commit(Recovering) succeeded in state %d with tok=%d (want %d)", c, step, curState, tok, curToken)
				}

			case 4: // AbortReservation (random expected state, sometimes stale token)
				exp := taskEntryStarting
				if rng.IntN(2) == 1 {
					exp = taskEntryRecovering
				}
				tok := curToken
				if rng.IntN(3) == 0 {
					tok = staleToken
				}
				ts.AbortReservation(id, tok, exp)
				if curState == exp && tok == curToken {
					delete(modelState, id)
					delete(modelToken, id)
					delete(modelHandle, id)
				}

			case 5: // BeginDestroy
				gotH, err := ts.BeginDestroy(id)
				switch curState {
				case 0:
					if !errors.Is(err, drivers.ErrTaskNotFound) || gotH != nil {
						t.Fatalf("case=%d step=%d BeginDestroy on absent got (%v, %v)", c, step, gotH, err)
					}
				case taskEntryActive:
					if err != nil || gotH != curHandle {
						t.Fatalf("case=%d step=%d BeginDestroy on active got (%v, %v)", c, step, gotH, err)
					}
					modelState[id] = taskEntryDestroying
				default:
					if err == nil || gotH != nil {
						t.Fatalf("case=%d step=%d BeginDestroy in state %d got (%v, %v)", c, step, curState, gotH, err)
					}
				}

			case 6: // RollbackDestroy (sometimes with stale handle)
				target := curHandle
				if rng.IntN(3) == 0 {
					target = staleHandle
				}
				ts.RollbackDestroy(id, target)
				if curState == taskEntryDestroying && target == curHandle {
					modelState[id] = taskEntryActive
				}

			case 7: // FinishDestroy (sometimes with stale handle)
				target := curHandle
				if rng.IntN(3) == 0 {
					target = staleHandle
				}
				ts.FinishDestroy(id, target)
				if curState == taskEntryDestroying && target == curHandle {
					delete(modelState, id)
					delete(modelToken, id)
					delete(modelHandle, id)
				}

			case 8: // Get invariant check
				gotH, ok := ts.Get(id)
				wantOK := curState == taskEntryActive || curState == taskEntryDestroying
				if ok != wantOK || (wantOK && gotH != curHandle) {
					t.Fatalf("case=%d step=%d Get(%s) in state %d got (%v, %v), want (%v, %v)", c, step, id, curState, gotH, ok, curHandle, wantOK)
				}
			}
		}
	}
}

func TestStartTask_ConcurrentSameIDRejectedAndAbortedOnError(t *testing.T) {
	d := newTestDriver(t)
	d.config = Config{
		DefaultNixpkgs: "github:nixos/nixpkgs/nixos-25.11",
		DefaultModePID: isolationModePrivate,
		DefaultModeIPC: isolationModePrivate,
	}

	inBuild := make(chan struct{})
	releaseBuild := make(chan struct{})
	var nixCalls atomic.Int32
	origNixCmd := nixCommand
	nixCommand = func(args ...string) *exec.Cmd {
		// Pause ONLY the first invocation inside prepareNixPackages so a
		// regression that lets a duplicate StartTask slip through fails loudly
		// instead of deadlocking the test.
		if nixCalls.Add(1) == 1 {
			close(inBuild)
			<-releaseBuild
		}
		return exec.Command("sh", "-c", "exit 1")
	}
	t.Cleanup(func() { nixCommand = origNixCmd })

	allocDir := t.TempDir()
	cfg := &drivers.TaskConfig{
		ID:       "alloc-1/web/1",
		Name:     "web",
		AllocID:  "alloc-1",
		AllocDir: allocDir,
	}
	if err := os.MkdirAll(cfg.TaskDir().LocalDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.EncodeConcreteDriverConfig(&TaskConfig{Command: "sh"}); err != nil {
		t.Fatal(err)
	}

	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseBuild) }) }
	firstDone := make(chan struct{})
	firstErrCh := make(chan error, 1)
	t.Cleanup(func() {
		release()
		<-firstDone
	})
	go func() {
		defer close(firstDone)
		_, _, err := d.StartTask(cfg)
		firstErrCh <- err
	}()

	select {
	case <-inBuild:
	case err := <-firstErrCh:
		t.Fatalf("first StartTask exited before entering nix build: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first StartTask to enter nix build")
	}

	// Concurrent StartTask with same ID must be rejected immediately.
	if err := callWithTimeout(t, 2*time.Second, release, func() error {
		_, _, err := d.StartTask(cfg)
		return err
	}); err == nil || !strings.Contains(err.Error(), "already starting") {
		t.Fatalf("expected concurrent StartTask rejection, got %v", err)
	}

	// Concurrent RecoverTask with same ID must also be rejected while starting.
	recHandle := drivers.NewTaskHandle(taskHandleVersion)
	recHandle.Config = cfg
	if err := recHandle.SetDriverState(&TaskState{TaskConfig: cfg}); err != nil {
		t.Fatal(err)
	}
	if err := callWithTimeout(t, 2*time.Second, release, func() error {
		return d.RecoverTask(recHandle)
	}); err == nil || !strings.Contains(err.Error(), "currently starting") {
		t.Fatalf("expected concurrent RecoverTask rejection while starting, got %v", err)
	}

	// Release the first StartTask to fail; its reservation must be cleaned up.
	release()
	select {
	case err := <-firstErrCh:
		if err == nil {
			t.Fatal("expected first StartTask to fail when stub nix exits 1")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first StartTask to exit")
	}

	// Reservation must be released so a subsequent StartTask can enter (and
	// fail cleanly on validation without hitting "already starting").
	badCfg := &drivers.TaskConfig{ID: cfg.ID, Name: cfg.Name, AllocID: cfg.AllocID, AllocDir: allocDir}
	if err := badCfg.EncodeConcreteDriverConfig(&TaskConfig{
		Command: "sh",
		Bind:    map[string]string{"/host": "/task"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.StartTask(badCfg); err == nil || strings.Contains(err.Error(), "already starting") {
		t.Fatalf("expected reservation to be released after failure, got %v", err)
	}
}

func TestRecoverTask_SerializedIdempotentAndValidatesTaskID(t *testing.T) {
	d := newTestDriver(t)
	taskID := "alloc-2/worker/1"

	makeHandle := func(cfgID, stateID string) *drivers.TaskHandle {
		h := drivers.NewTaskHandle(taskHandleVersion)
		h.Config = &drivers.TaskConfig{ID: cfgID, Name: "worker", AllocID: "alloc-2"}
		if err := h.SetDriverState(&TaskState{
			TaskConfig: &drivers.TaskConfig{ID: stateID, Name: "worker", AllocID: "alloc-2"},
			Pid:        4321,
			StartedAt:  time.Now().Round(time.Millisecond),
			ReattachConfig: &pstructs.ReattachConfig{
				Protocol: "grpc", Network: "unix", Addr: "/tmp/fake.sock", Pid: 4321,
			},
		}); err != nil {
			t.Fatal(err)
		}
		return h
	}

	// Mismatched handle ID vs encoded TaskState ID must fail and release reservation.
	if err := d.RecoverTask(makeHandle(taskID, "other-task-id")); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("expected mismatched ID error, got %v", err)
	}

	inReattach := make(chan struct{})
	releaseReattach := make(chan struct{})
	var releaseReattachOnce sync.Once
	releaseReattachFn := func() { releaseReattachOnce.Do(func() { close(releaseReattach) }) }
	waitRelease := make(chan struct{})
	var releaseWaitOnce sync.Once
	releaseWaitFn := func() { releaseWaitOnce.Do(func() { close(waitRelease) }) }
	releaseAllFn := func() {
		releaseReattachFn()
		releaseWaitFn()
	}

	var reattachCalls atomic.Int32
	origReattach := reattachToExecutorFn
	reattachToExecutorFn = func(rc *plugin.ReattachConfig, logger hclog.Logger, compute cpustats.Compute) (executor.Executor, executorClient, error) {
		if reattachCalls.Add(1) == 1 {
			close(inReattach)
			<-releaseReattach
		}
		return &fakeLifecycleExecutor{
			waitFn: func(ctx context.Context) (*executor.ProcessState, error) {
				<-waitRelease
				return &executor.ProcessState{ExitCode: 0, Time: time.Now()}, nil
			},
		}, &fakeExecutorClient{}, nil
	}
	// Register cleanups in LIFO order so all blockers are released and both
	// caller goroutines and the recovered h.run() goroutine finish before
	// restoring the shared reattachToExecutorFn hook.
	t.Cleanup(func() { reattachToExecutorFn = origReattach })

	firstHandle := makeHandle(taskID, taskID)
	firstDone := make(chan struct{})
	firstErrCh := make(chan error, 1)
	t.Cleanup(func() {
		releaseAllFn()
		<-firstDone
		if h, ok := d.tasks.Get(taskID); ok {
			deadline := time.Now().Add(2 * time.Second)
			for h.IsRunning() && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if h.IsRunning() {
				t.Errorf("timed out waiting for recovered task handle h.run() to exit")
			}
		}
	})
	go func() {
		defer close(firstDone)
		firstErrCh <- d.RecoverTask(firstHandle)
	}()

	select {
	case <-inReattach:
	case err := <-firstErrCh:
		t.Fatalf("first RecoverTask exited before entering reattach: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for RecoverTask to enter reattach")
	}

	// Overlapping RecoverTask and StartTask must both be rejected immediately while recovering.
	dupHandle := makeHandle(taskID, taskID)
	if err := callWithTimeout(t, 2*time.Second, releaseAllFn, func() error {
		return d.RecoverTask(dupHandle)
	}); err == nil || !strings.Contains(err.Error(), "already recovering") {
		t.Fatalf("expected concurrent RecoverTask rejection, got %v", err)
	}
	if err := callWithTimeout(t, 2*time.Second, releaseAllFn, func() error {
		_, _, err := d.StartTask(&drivers.TaskConfig{ID: taskID, Name: "worker"})
		return err
	}); err == nil || !strings.Contains(err.Error(), "currently recovering") {
		t.Fatalf("expected concurrent StartTask rejection while recovering, got %v", err)
	}

	releaseReattachFn()
	select {
	case err := <-firstErrCh:
		if err != nil {
			t.Fatalf("first RecoverTask failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first RecoverTask to exit")
	}

	// Recovered running task must report ExitResult == nil (consistent with StartTask).
	status, err := d.InspectTask(taskID)
	if err != nil {
		t.Fatalf("InspectTask failed: %v", err)
	}
	if status.State != drivers.TaskStateRunning || status.ExitResult != nil {
		t.Fatalf("expected running recovered task with nil ExitResult, got state=%q exitResult=%+v", status.State, status.ExitResult)
	}

	// Second RecoverTask after commit must be idempotent (nil error, no second reattach).
	if err := d.RecoverTask(makeHandle(taskID, taskID)); err != nil {
		t.Fatalf("idempotent RecoverTask failed: %v", err)
	}
	// Active task must still reject a mismatched persisted TaskConfig ID.
	if err := d.RecoverTask(makeHandle(taskID, "mismatched-active-id")); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("expected mismatched ID error on already-active task, got %v", err)
	}
	if got := reattachCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 reattach call, got %d", got)
	}
}

func TestTaskStore_StaleDeferredAbortCannotDeleteNewerGeneration(t *testing.T) {
	ts := newTaskStore()
	id := "alloc-aba/web/1"

	// Generation 1: Start A reserves and commits.
	tokA, err := ts.ReserveStart(id)
	if err != nil {
		t.Fatal(err)
	}
	hA := &taskHandle{pid: 1001}
	if err := ts.Commit(id, tokA, taskEntryStarting, hA); err != nil {
		t.Fatal(err)
	}

	// Destroy A completes before A's deferred AbortReservation runs.
	gotH, err := ts.BeginDestroy(id)
	if err != nil || gotH != hA {
		t.Fatalf("BeginDestroy failed: (%v, %v)", gotH, err)
	}
	ts.FinishDestroy(id, hA)

	// Generation 2: Start B reserves the same task ID.
	tokB, err := ts.ReserveStart(id)
	if err != nil {
		t.Fatal(err)
	}
	if tokB == tokA {
		t.Fatalf("expected distinct reservation tokens, both were %d", tokA)
	}

	// Stale deferred AbortReservation from A must NOT delete B's reservation!
	ts.AbortReservation(id, tokA, taskEntryStarting)

	hB := &taskHandle{pid: 1002}
	if err := ts.Commit(id, tokB, taskEntryStarting, hB); err != nil {
		t.Fatalf("generation B Commit failed after stale A AbortReservation: %v", err)
	}
	if cur, ok := ts.Get(id); !ok || cur != hB {
		t.Fatalf("expected generation B handle %v, got (%v, %v)", hB, cur, ok)
	}
}

func TestDestroyTask_ShutdownFailureRetainsHandleAndSupportsRetry(t *testing.T) {
	t.Run("retains handle and avoids Kill when Shutdown fails on live executor", func(t *testing.T) {
		d := newTestDriver(t)
		taskID := "alloc-3/api/1"
		client := &fakeExecutorClient{}

		var failShutdown atomic.Bool
		failShutdown.Store(true)
		var shutdownCalls atomic.Int32
		execMock := &fakeLifecycleExecutor{
			shutdownFn: func(signal string, grace time.Duration) error {
				shutdownCalls.Add(1)
				if failShutdown.Load() {
					return errors.New("container destroy EBUSY")
				}
				return nil
			},
		}

		tok, err := d.tasks.ReserveStart(taskID)
		if err != nil {
			t.Fatal(err)
		}
		h := &taskHandle{
			exec:         execMock,
			pid:          5555,
			pluginClient: client,
			taskConfig:   &drivers.TaskConfig{ID: taskID, Name: "api"},
			procState:    drivers.TaskStateExited,
			logger:       hclog.NewNullLogger(),
		}
		if err := d.tasks.Commit(taskID, tok, taskEntryStarting, h); err != nil {
			t.Fatal(err)
		}

		// First DestroyTask fails Shutdown while executor is still alive:
		// must return error, NOT call Kill, and keep task handle in d.tasks.
		err = d.DestroyTask(taskID, true)
		if err == nil || !strings.Contains(err.Error(), "container destroy EBUSY") {
			t.Fatalf("expected Shutdown failure to be returned, got %v", err)
		}
		if client.kills.Load() != 0 {
			t.Fatalf("must not Kill executor when Shutdown failed while alive, got %d kills", client.kills.Load())
		}
		if _, ok := d.tasks.Get(taskID); !ok {
			t.Fatal("task handle was dropped from d.tasks despite Shutdown failure")
		}

		// Retry once Shutdown succeeds: must Kill executor and remove handle.
		failShutdown.Store(false)
		if err := d.DestroyTask(taskID, true); err != nil {
			t.Fatalf("retry DestroyTask failed: %v", err)
		}
		if client.kills.Load() != 1 {
			t.Fatalf("expected 1 Kill on successful Shutdown, got %d", client.kills.Load())
		}
		if _, ok := d.tasks.Get(taskID); ok {
			t.Fatal("task handle still present after successful DestroyTask")
		}
		if shutdownCalls.Load() != 2 {
			t.Fatalf("expected 2 Shutdown attempts, got %d", shutdownCalls.Load())
		}
	})

	t.Run("cleans up when executor exits concurrently during Shutdown", func(t *testing.T) {
		d := newTestDriver(t)
		taskID := "alloc-3/batch/1"
		client := &fakeExecutorClient{}
		execMock := &fakeLifecycleExecutor{
			shutdownFn: func(string, time.Duration) error {
				client.exited.Store(true)
				return errors.New("rpc transport closed")
			},
		}

		tok, err := d.tasks.ReserveStart(taskID)
		if err != nil {
			t.Fatal(err)
		}
		h := &taskHandle{
			exec:         execMock,
			pid:          5556,
			pluginClient: client,
			taskConfig:   &drivers.TaskConfig{ID: taskID, Name: "batch"},
			procState:    drivers.TaskStateExited,
			logger:       hclog.NewNullLogger(),
		}
		if err := d.tasks.Commit(taskID, tok, taskEntryStarting, h); err != nil {
			t.Fatal(err)
		}

		if err := d.DestroyTask(taskID, true); err != nil {
			t.Fatalf("expected nil error when executor exited during Shutdown, got %v", err)
		}
		if client.kills.Load() != 0 {
			t.Fatalf("expected 0 Kill calls on already-exited executor, got %d", client.kills.Load())
		}
		if _, ok := d.tasks.Get(taskID); ok {
			t.Fatal("expected handle deleted after executor exited")
		}
	})

	t.Run("non-force destroy of running task rolls back and concurrent destroy is serialized", func(t *testing.T) {
		d := newTestDriver(t)
		taskID := "alloc-3/svc/1"
		client := &fakeExecutorClient{}
		inShutdown := make(chan struct{})
		releaseShutdown := make(chan struct{})
		var blockShutdown atomic.Bool
		var shutdownCalls atomic.Int32
		execMock := &fakeLifecycleExecutor{
			shutdownFn: func(string, time.Duration) error {
				if !blockShutdown.Load() {
					return errors.New("unexpected Shutdown during non-force running-task check")
				}
				if shutdownCalls.Add(1) == 1 {
					close(inShutdown)
					<-releaseShutdown
				}
				return nil
			},
		}

		tok, err := d.tasks.ReserveStart(taskID)
		if err != nil {
			t.Fatal(err)
		}
		h := &taskHandle{
			exec:         execMock,
			pid:          5557,
			pluginClient: client,
			taskConfig:   &drivers.TaskConfig{ID: taskID, Name: "svc"},
			procState:    drivers.TaskStateRunning,
			logger:       hclog.NewNullLogger(),
		}
		if err := d.tasks.Commit(taskID, tok, taskEntryStarting, h); err != nil {
			t.Fatal(err)
		}

		// Non-force destroy of running task must fail and restore Active state.
		if err := d.DestroyTask(taskID, false); err == nil || !strings.Contains(err.Error(), "cannot destroy running task") {
			t.Fatalf("expected running-task error, got %v", err)
		}

		// Force destroy enters Shutdown; concurrent force destroy must be rejected.
		blockShutdown.Store(true)
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseShutdown) }) }
		goroutineDone := make(chan struct{})
		firstDone := make(chan error, 1)
		t.Cleanup(func() {
			release()
			<-goroutineDone
		})
		go func() {
			defer close(goroutineDone)
			firstDone <- d.DestroyTask(taskID, true)
		}()

		select {
		case <-inShutdown:
		case err := <-firstDone:
			t.Fatalf("forced DestroyTask exited before entering Shutdown (rollback failed?): %v", err)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for forced DestroyTask to enter Shutdown")
		}

		if err := callWithTimeout(t, 2*time.Second, release, func() error {
			return d.DestroyTask(taskID, true)
		}); err == nil || !strings.Contains(err.Error(), "already being destroyed") {
			t.Fatalf("expected concurrent DestroyTask rejection, got %v", err)
		}

		release()
		select {
		case err := <-firstDone:
			if err != nil {
				t.Fatalf("first DestroyTask failed: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for first DestroyTask to finish")
		}
	})

	t.Run("panic during Shutdown rolls back taskEntryDestroying so retry succeeds", func(t *testing.T) {
		d := newTestDriver(t)
		taskID := "alloc-3/panic/1"
		client := &fakeExecutorClient{}
		var panicOnce atomic.Bool
		panicOnce.Store(true)
		execMock := &fakeLifecycleExecutor{
			shutdownFn: func(string, time.Duration) error {
				if panicOnce.CompareAndSwap(true, false) {
					panic("simulated executor Shutdown panic")
				}
				return nil
			},
		}

		tok, err := d.tasks.ReserveStart(taskID)
		if err != nil {
			t.Fatal(err)
		}
		h := &taskHandle{
			exec:         execMock,
			pid:          5558,
			pluginClient: client,
			taskConfig:   &drivers.TaskConfig{ID: taskID, Name: "panic"},
			procState:    drivers.TaskStateExited,
			logger:       hclog.NewNullLogger(),
		}
		if err := d.tasks.Commit(taskID, tok, taskEntryStarting, h); err != nil {
			t.Fatal(err)
		}

		var recovered any
		func() {
			defer func() { recovered = recover() }()
			_ = d.DestroyTask(taskID, true)
		}()
		if recovered == nil {
			t.Fatal("expected Shutdown panic")
		}
		if _, ok := d.tasks.Get(taskID); !ok {
			t.Fatal("expected handle retained after Shutdown panic")
		}

		// Retry must succeed cleanly rather than being stuck in "already being destroyed".
		if err := d.DestroyTask(taskID, true); err != nil {
			t.Fatalf("retry DestroyTask after panic failed: %v", err)
		}
		if _, ok := d.tasks.Get(taskID); ok {
			t.Fatal("expected handle removed after retry DestroyTask")
		}
	})
}

func TestTaskHandle_TaskStatusReturnsIsolatedCopyAndIsRaceFree(t *testing.T) {
	for _, tc := range []struct {
		name      string
		ps        *executor.ProcessState
		waitErr   error
		wantState drivers.TaskState
		wantCode  int
	}{
		{
			name:      "normal exit",
			ps:        &executor.ProcessState{ExitCode: 42, Signal: 15, OOMKilled: true, Time: time.Now().Round(time.Millisecond)},
			wantState: drivers.TaskStateExited,
			wantCode:  42,
		},
		{
			name:      "wait error",
			waitErr:   errors.New("executor transport lost"),
			wantState: drivers.TaskStateUnknown,
		},
		{
			name:      "nil process state without error",
			ps:        nil,
			wantState: drivers.TaskStateUnknown,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			releaseWait := make(chan struct{})
			h := &taskHandle{
				exec: &fakeLifecycleExecutor{
					waitFn: func(ctx context.Context) (*executor.ProcessState, error) {
						<-releaseWait
						return tc.ps, tc.waitErr
					},
				},
				pid:        9001,
				taskConfig: &drivers.TaskConfig{ID: "alloc-4/app/1", Name: "app"},
				procState:  drivers.TaskStateRunning,
				startedAt:  time.Now().Round(time.Millisecond),
				logger:     hclog.NewNullLogger(),
			}

			// While running, ExitResult must be nil.
			initial := h.TaskStatus()
			if initial.State != drivers.TaskStateRunning || initial.ExitResult != nil {
				t.Fatalf("expected running with nil ExitResult, got %+v", initial)
			}

			runDone := make(chan struct{})
			go func() {
				defer close(runDone)
				h.run()
			}()

			// Hammer TaskStatus() concurrently while h.run() completes to catch
			// any data race on ExitResult pointer/fields under -race.
			stopReaders := make(chan struct{})
			var wg sync.WaitGroup
			for range 4 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for {
						select {
						case <-stopReaders:
							return
						default:
							st := h.TaskStatus()
							if st.ExitResult != nil {
								_ = st.ExitResult.ExitCode
								_ = st.ExitResult.Err
								// Mutate the caller's copy; must never affect h.exitResult.
								st.ExitResult.ExitCode = -999
								st.ExitResult.Err = errors.New("caller-mutated")
							}
						}
					}
				}()
			}

			close(releaseWait)
			<-runDone
			close(stopReaders)
			wg.Wait()

			final := h.TaskStatus()
			if final.State != tc.wantState {
				t.Fatalf("final State = %q, want %q", final.State, tc.wantState)
			}
			if final.ExitResult == nil {
				t.Fatal("expected non-nil final ExitResult")
			}
			if final.ExitResult.ExitCode != tc.wantCode {
				t.Fatalf("final ExitCode = %d, want %d (caller mutation leaked?)", final.ExitResult.ExitCode, tc.wantCode)
			}
			if tc.waitErr != nil && !errors.Is(final.ExitResult.Err, tc.waitErr) {
				t.Fatalf("final Err = %v, want %v", final.ExitResult.Err, tc.waitErr)
			}
			if tc.ps == nil && tc.waitErr == nil && final.ExitResult.Err == nil {
				t.Fatal("expected non-nil Err when Wait returns nil ProcessState")
			}

			// Direct post-exit mutation of returned copy must remain isolated.
			final.ExitResult.ExitCode = 12345
			final.ExitResult.Err = errors.New("mutated")
			again := h.TaskStatus()
			if again.ExitResult.ExitCode != tc.wantCode {
				t.Fatalf("second TaskStatus saw leaked mutation: got %d, want %d", again.ExitResult.ExitCode, tc.wantCode)
			}
		})
	}
}
