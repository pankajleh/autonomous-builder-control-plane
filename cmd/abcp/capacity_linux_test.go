//go:build linux

package main

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/actioncontrol"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/recovery"
	runctl "github.com/pankajleh/autonomous-builder-control-plane/internal/run"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runadmission"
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

func capacityTestReader(t *testing.T, f resumeServiceFixture) (*runtimecatalog.Catalog, func() (serviceapi.CapacityV1, error)) {
	t.Helper()
	catalog, err := runtimecatalog.Open(f.serviceRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { catalog.Close() })
	cursors, err := serviceapi.NewCursorSigner("capacity-test", []byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	return catalog, func() (serviceapi.CapacityV1, error) {
		reader, err := newCapacity(3, []string{f.governed.Repository().Path}, catalog, cursors, nil)
		if err != nil {
			return serviceapi.CapacityV1{}, err
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		return reader.Capacity(ctx)
	}
}

// slotPaths answers the fixture repository's run slot files as abcp serve finds them.
func slotPaths(t *testing.T, f resumeServiceFixture) []string {
	t.Helper()
	directory, err := runctl.RunSlotDirectory(context.Background(), f.governed.Repository().Path)
	if err != nil {
		t.Fatal(err)
	}
	if directory != filepath.Join(f.governed.Repository().Path, ".git", "abcp-ralphex-slots") {
		t.Fatalf("slot folder = %s", directory)
	}
	return runctl.RunSlotPaths(directory, 3)
}

// GET /v1/capacity (docs/plans/capacity-read.md) takes no lock a run needs. Three builds hold the three run slots; the
// registered run, whose builder has exited, holds the repository's setup lease, its launch lock, its run-transition
// lock and its ledger's lock (mid-append), and the service root's snapshot slots are all taken. The count still answers
// at once: three slots running, the run's ledger read without its lock and counted neither running nor waiting.
func TestTheCapacityReadTakesNoLockARunNeeds(t *testing.T) {
	if serviceapi.MaxCapacityLocalSlots != runctl.MaxParallelRuns*runadmission.MaxProfiles {
		t.Fatalf("slots.local may be 1 to %d, --parallel-runs 1 to %d for each of %d profiles", serviceapi.MaxCapacityLocalSlots, runctl.MaxParallelRuns, runadmission.MaxProfiles)
	}
	f := newResumeServiceFixture(t)
	_, kill := f.ownerOf(t)
	runID := f.governed.RunID()
	for _, path := range slotPaths(t, f) {
		holdLock(t, path)
	}
	setup, err := runctl.LockRepository(context.Background(), f.governed.Repository().Path)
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
	_, count := capacityTestReader(t, f)

	holdSnapshotSlots(t, coordinator, actioncontrol.GlobalSnapshotSlots, func() {
		started := time.Now()
		answer, err := count()
		if err != nil || answer.Running != 3 || answer.WaitingForSlot != 0 || answer.QueuedForCause != 0 || answer.Unknown != 0 ||
			answer.Slots != (serviceapi.CapacitySlotsV1{Local: 3}) || time.Since(started) > 500*time.Millisecond {
			t.Fatalf("capacity while every lock is held = %+v, %v after %s", answer, err, time.Since(started))
		}
		if serviceapi.ValidateCapacityV1(answer) != nil {
			t.Fatalf("answer does not check: %+v", answer)
		}
	})
	kill()
}

// TestCapacitySlotHolderHelper is the process of a run holding its slot: it flocks the slot file it is given, says so
// and waits to be killed.
func TestCapacitySlotHolderHelper(t *testing.T) {
	path := os.Getenv("ABCP_CAPACITY_TEST_SLOT")
	if path == "" {
		t.Skip("the helper process of TestARunHoldingItsSlotIsRunningUntilItsOwnerIsGone")
	}
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		os.Exit(2)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		os.Exit(3)
	}
	os.Stdout.WriteString("held\n")
	time.Sleep(time.Minute)
	os.Exit(0)
}

// A run whose own process holds its slot runs, whatever its ledger says, and its ledger is not needed; once that
// process is gone, its slot is free and nothing runs or waits.
func TestARunHoldingItsSlotIsRunningUntilItsOwnerIsGone(t *testing.T) {
	f := newResumeServiceFixture(t)
	catalog, count := capacityTestReader(t, f)
	registered, owner, err := registerRuntimeOwner(f.serviceRoot, f.governed, f.events, f.evidence)
	if err != nil {
		t.Fatal(err)
	}
	if err := retireRuntimeOwner(registered, owner); err != nil {
		t.Fatal(err)
	}
	registered.Close()
	paths := slotPaths(t, f)
	if err := os.MkdirAll(filepath.Dir(paths[0]), 0o700); err != nil {
		t.Fatal(err)
	}
	helper := exec.Command(os.Args[0], "-test.run=^TestCapacitySlotHolderHelper$")
	helper.Env = append(os.Environ(), "ABCP_CAPACITY_TEST_SLOT="+paths[1])
	stdout, err := helper.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	killed := false
	kill := func() {
		if !killed {
			killed = true
			helper.Process.Kill()
			helper.Wait()
		}
	}
	t.Cleanup(kill)
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || line != "held\n" {
		t.Fatalf("the slot holder said %q, %v", line, err)
	}
	identity, err := recovery.CaptureProcessIdentity(helper.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.InstallOwnerLease(f.governed.RunID(), runctl.DerivedTransitionProvenance(f.governed).AttemptID, identity); err != nil {
		t.Fatal(err)
	}
	if answer, err := count(); err != nil || answer.Running != 1 || answer.WaitingForSlot != 0 || answer.Unknown != 0 {
		t.Fatalf("capacity while the run holds its slot = %+v, %v", answer, err)
	}
	kill()
	if answer, err := count(); err != nil || answer.Running != 0 || answer.WaitingForSlot != 0 || answer.Unknown != 0 {
		t.Fatalf("capacity once the run's process is gone = %+v, %v", answer, err)
	}
}
