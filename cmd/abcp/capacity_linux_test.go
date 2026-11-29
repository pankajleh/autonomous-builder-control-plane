//go:build linux

package main

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/actioncontrol"
	runctl "github.com/pankajleh/autonomous-builder-control-plane/internal/run"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/serviceapi"
)

// holdLock creates path (0600, its folder 0700) and takes an exclusive flock on it, as a run takes its locks.
func holdLock(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { file.Close() })
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("lock %s: %v", path, err)
	}
}

// holdSnapshotSlots holds n of the service root's shared snapshot slots, as runs checking a transition hold them, while
// inner runs.
func holdSnapshotSlots(t *testing.T, coordinator *actioncontrol.RunnerSnapshotCoordinator, n int, inner func()) {
	t.Helper()
	if n == 0 {
		inner()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := coordinator.WithSnapshot(ctx, func() error { holdSnapshotSlots(t, coordinator, n-1, inner); return nil }); err != nil {
		t.Fatalf("hold a snapshot slot: %v", err)
	}
}

// GET /v1/capacity (docs/plans/capacity-read.md) takes no lock a run needs while it builds. A build holds every run slot,
// the repository's setup lease, its launch lock, its run-transition lock and its ledger's lock (mid-append), and the
// service root's snapshot slots are all taken: the count still answers at once, from the catalog's owner record and the
// ledger's whole lines, and counts the build as running. Once the build's owner is gone, nothing runs.
func TestTheCapacityReadTakesNoLockARunNeeds(t *testing.T) {
	if serviceapi.MaxCapacityLocalSlots != runctl.MaxParallelRuns {
		t.Fatalf("slots.local may be 1 to %d, --parallel-runs 1 to %d", serviceapi.MaxCapacityLocalSlots, runctl.MaxParallelRuns)
	}
	f := newResumeServiceFixture(t)
	_, kill := f.ownerOf(t)
	runID := f.governed.RunID()
	repository := f.governed.Repository().Path
	catalog, err := runtimecatalog.Open(f.serviceRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer catalog.Close()
	cursors, err := serviceapi.NewCursorSigner("capacity-test", []byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}

	for slot := 0; slot < runctl.MaxParallelRuns; slot++ {
		holdLock(t, filepath.Join(repository, ".git", "abcp-ralphex-slots", "slot-"+strconv.Itoa(slot)+".lock"))
	}
	setup, err := runctl.LockRepository(context.Background(), repository)
	if err != nil {
		t.Fatal(err)
	}
	defer setup.Close()
	holdLock(t, filepath.Join(f.serviceRoot, "admissions", "launches", runID+".lock"))
	transition, err := f.events.AcquireRunTransition(runID)
	if err != nil {
		t.Fatal(err)
	}
	defer transition.Close()
	holdLock(t, f.events.Path())
	coordinator, err := actioncontrol.NewRunnerSnapshotCoordinator(f.serviceRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer coordinator.Close()

	holdSnapshotSlots(t, coordinator, actioncontrol.GlobalSnapshotSlots, func() {
		reader, err := newCapacity(3, catalog, cursors, nil)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		started := time.Now()
		answer, err := reader.Capacity(ctx)
		if err != nil || answer.Running != 1 || answer.WaitingForSlot != 0 || answer.QueuedForCause != 0 || answer.Unknown != 0 ||
			answer.Slots != (serviceapi.CapacitySlotsV1{Local: 3}) || time.Since(started) > 500*time.Millisecond {
			t.Fatalf("capacity while the build holds its locks = %+v, %v after %s", answer, err, time.Since(started))
		}
		if serviceapi.ValidateCapacityV1(answer) != nil {
			t.Fatalf("answer does not check: %+v", answer)
		}
	})

	kill()
	reader, err := newCapacity(3, catalog, cursors, nil)
	if err != nil {
		t.Fatal(err)
	}
	if answer, err := reader.Capacity(context.Background()); err != nil || answer.Running != 0 || answer.WaitingForSlot != 0 || answer.Unknown != 0 {
		t.Fatalf("capacity once the owner is gone = %+v, %v", answer, err)
	}
}
