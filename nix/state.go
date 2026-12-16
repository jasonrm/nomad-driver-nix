// Copyright IBM Corp. 2015, 2026
// SPDX-License-Identifier: BUSL-1.1

package nix

import (
	"fmt"
	"sync"

	"github.com/hashicorp/nomad/plugins/drivers"
)

type taskEntryState int

const (
	taskEntryStarting taskEntryState = iota + 1
	taskEntryRecovering
	taskEntryActive
	taskEntryDestroying
)

type taskEntry struct {
	state  taskEntryState
	token  uint64
	handle *taskHandle
}

type taskStore struct {
	store     map[string]taskEntry
	nextToken uint64
	lock      sync.RWMutex
}

func newTaskStore() *taskStore {
	return &taskStore{store: map[string]taskEntry{}}
}

// ReserveStart atomically claims task ID for an in-flight StartTask and returns
// a unique reservation token so overlapping StartTask/RecoverTask calls cannot
// race, overwrite live handles, or have a stale deferred abort clear a newer
// generation's reservation.
func (ts *taskStore) ReserveStart(id string) (uint64, error) {
	if id == "" {
		return 0, fmt.Errorf("task ID cannot be empty")
	}
	ts.lock.Lock()
	defer ts.lock.Unlock()
	if entry, ok := ts.store[id]; ok {
		switch entry.state {
		case taskEntryStarting:
			return 0, fmt.Errorf("task with ID %q is already starting", id)
		case taskEntryRecovering:
			return 0, fmt.Errorf("task with ID %q is currently recovering", id)
		case taskEntryDestroying:
			return 0, fmt.Errorf("task with ID %q is currently destroying", id)
		default:
			return 0, fmt.Errorf("task with ID %q already started", id)
		}
	}
	ts.nextToken++
	tok := ts.nextToken
	ts.store[id] = taskEntry{state: taskEntryStarting, token: tok}
	return tok, nil
}

// ReserveRecover atomically claims task ID for an in-flight RecoverTask.
// Returns alreadyActive=true with nil error when an active handle is already
// attached (idempotent recovery), and an error when another transition is
// currently in flight.
func (ts *taskStore) ReserveRecover(id string) (token uint64, alreadyActive bool, err error) {
	if id == "" {
		return 0, false, fmt.Errorf("task ID cannot be empty")
	}
	ts.lock.Lock()
	defer ts.lock.Unlock()
	if entry, ok := ts.store[id]; ok {
		switch entry.state {
		case taskEntryActive:
			return 0, true, nil
		case taskEntryStarting:
			return 0, false, fmt.Errorf("task with ID %q is currently starting", id)
		case taskEntryRecovering:
			return 0, false, fmt.Errorf("task with ID %q is already recovering", id)
		case taskEntryDestroying:
			return 0, false, fmt.Errorf("task with ID %q is currently destroying", id)
		default:
			return 0, false, fmt.Errorf("task with ID %q is in unexpected state %d", id, entry.state)
		}
	}
	ts.nextToken++
	tok := ts.nextToken
	ts.store[id] = taskEntry{state: taskEntryRecovering, token: tok}
	return tok, false, nil
}

// Commit promotes a reserved entry matching (expectedState, token) to
// taskEntryActive without ever blindly overwriting another handle.
func (ts *taskStore) Commit(id string, token uint64, expectedState taskEntryState, handle *taskHandle) error {
	if handle == nil {
		return fmt.Errorf("cannot commit nil task handle for %q", id)
	}
	ts.lock.Lock()
	defer ts.lock.Unlock()
	entry, ok := ts.store[id]
	if !ok || entry.state != expectedState || entry.token != token {
		return fmt.Errorf("task with ID %q is not reserved in expected state", id)
	}
	ts.store[id] = taskEntry{state: taskEntryActive, token: token, handle: handle}
	return nil
}

// AbortReservation removes a pending reservation only if it still matches
// (expectedState, token). Once committed or replaced by a newer generation,
// AbortReservation is a no-op.
func (ts *taskStore) AbortReservation(id string, token uint64, expectedState taskEntryState) {
	ts.lock.Lock()
	defer ts.lock.Unlock()
	if entry, ok := ts.store[id]; ok && entry.state == expectedState && entry.token == token {
		delete(ts.store, id)
	}
}

// BeginDestroy transitions an active task handle into taskEntryDestroying so
// concurrent DestroyTask/StartTask/RecoverTask calls cannot race on teardown.
func (ts *taskStore) BeginDestroy(id string) (*taskHandle, error) {
	ts.lock.Lock()
	defer ts.lock.Unlock()
	entry, ok := ts.store[id]
	if !ok {
		return nil, drivers.ErrTaskNotFound
	}
	switch entry.state {
	case taskEntryActive:
		entry.state = taskEntryDestroying
		ts.store[id] = entry
		return entry.handle, nil
	case taskEntryStarting:
		return nil, fmt.Errorf("task with ID %q is currently starting", id)
	case taskEntryRecovering:
		return nil, fmt.Errorf("task with ID %q is currently recovering", id)
	case taskEntryDestroying:
		return nil, fmt.Errorf("task with ID %q is already being destroyed", id)
	default:
		return nil, fmt.Errorf("task with ID %q is in unexpected state %d", id, entry.state)
	}
}

// RollbackDestroy restores a taskEntryDestroying entry back to taskEntryActive
// when teardown fails, panics, or is rejected (e.g. non-force destroy of a
// running task). It is a no-op once FinishDestroy removes the entry.
func (ts *taskStore) RollbackDestroy(id string, handle *taskHandle) {
	ts.lock.Lock()
	defer ts.lock.Unlock()
	if entry, ok := ts.store[id]; ok && entry.state == taskEntryDestroying && entry.handle == handle {
		entry.state = taskEntryActive
		ts.store[id] = entry
	}
}

// FinishDestroy removes a taskEntryDestroying entry once teardown has succeeded.
func (ts *taskStore) FinishDestroy(id string, handle *taskHandle) {
	ts.lock.Lock()
	defer ts.lock.Unlock()
	if entry, ok := ts.store[id]; ok && entry.state == taskEntryDestroying && entry.handle == handle {
		delete(ts.store, id)
	}
}

// Get returns the taskHandle if one has been committed (active or destroying).
// Pending starting/recovering reservations have no handle and return (nil, false).
func (ts *taskStore) Get(id string) (*taskHandle, bool) {
	ts.lock.RLock()
	defer ts.lock.RUnlock()
	entry, ok := ts.store[id]
	if !ok || entry.handle == nil {
		return nil, false
	}
	return entry.handle, true
}
