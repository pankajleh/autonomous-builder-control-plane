//go:build linux

package runtimecatalog

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/recovery"
)

// GET /v1/capacity (docs/plans/capacity-read.md): OwnerLeases names every run whose owner has not retired, ACTIVE or
// CLOSING, in run-ID order, with when its record was written, and leaves out the retired ones (the runs that ended) and
// the runs with no owner yet.
func TestOwnerLeasesListsTheOwnersThatHaveNotRetired(t *testing.T) {
	root := filepath.Join(t.TempDir(), "service")
	catalog, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer catalog.Close()
	if leases, err := catalog.OwnerLeases(); err != nil || len(leases) != 0 {
		t.Fatalf("an empty catalog's owners = %+v, %v", leases, err)
	}
	process, err := recovery.CaptureProcessIdentity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC()
	install := func(runID string) ActiveOwnerLeaseV1 {
		t.Helper()
		run := testRunRegistration(t, runID, at)
		if err := catalog.RegisterRun(run); err != nil {
			t.Fatal(err)
		}
		attempt, err := NewAttemptRegistrationV1(runID, "attempt-1", run.AuthorityDigest, at)
		if err != nil {
			t.Fatal(err)
		}
		if err := catalog.RegisterAttempt(attempt); err != nil {
			t.Fatal(err)
		}
		lease, err := catalog.InstallOwnerLease(runID, attempt.AttemptID, process)
		if err != nil {
			t.Fatal(err)
		}
		return lease
	}
	closeOwner := func(lease ActiveOwnerLeaseV1, retire bool) {
		t.Helper()
		guard, err := catalog.AcquireOwnerLeaseGuard(lease.RunID)
		if err != nil {
			t.Fatal(err)
		}
		defer guard.Close()
		if _, err := guard.MarkClosing(lease.LeaseID, 0); err != nil {
			t.Fatal(err)
		}
		if retire {
			if _, err := guard.Retire(lease.LeaseID); err != nil {
				t.Fatal(err)
			}
		}
	}
	installed := time.Now()
	running := install("run-c")
	closing := install("run-a")
	ended := install("run-b")
	closeOwner(closing, false)
	closeOwner(ended, true)
	if err := catalog.RegisterRun(testRunRegistration(t, "run-d", at)); err != nil {
		t.Fatal(err)
	}
	leases, err := catalog.OwnerLeases()
	if err != nil || len(leases) != 2 || leases[0].RunID != "run-a" || leases[0].State != OwnerLeaseClosing ||
		leases[1].RunID != "run-c" || leases[1].State != OwnerLeaseActive || leases[1].LeaseID != running.LeaseID {
		t.Fatalf("owners = %+v, %v", leases, err)
	}
	// An ACTIVE owner's record was last written when it was installed.
	if written := leases[1].WrittenAt; written.Before(installed.Add(-time.Second)) || written.After(time.Now()) || written.Location() != time.UTC {
		t.Fatalf("the running owner was written at %s, installed at %s", written, installed)
	}

	// A record that does not check fails the whole read closed, as it fails an owner's install.
	activeDirectory := filepath.Join(root, "active")
	if err := os.WriteFile(filepath.Join(activeDirectory, "run-e.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if leases, err := catalog.OwnerLeases(); !errors.Is(err, ErrIntegrity) || leases != nil {
		t.Fatalf("an unchecked record = %+v, %v", leases, err)
	}
}

// OwnerLeases waits for the catalog lock as every catalog read does, never longer than LockTimeout.
func TestOwnerLeasesWaitsForTheCatalogLockAtMostItsTimeout(t *testing.T) {
	root := filepath.Join(t.TempDir(), "service")
	catalog, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer catalog.Close()
	held, err := syscall.Open(filepath.Join(root, "catalog", ".lock"), syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(held)
	if err := syscall.Flock(held, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if _, err := catalog.OwnerLeases(); !errors.Is(err, ErrBusy) || time.Since(started) > LockTimeout+time.Second {
		t.Fatalf("a held catalog lock = %v after %s", err, time.Since(started))
	}
}
