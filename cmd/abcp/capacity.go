package main

import (
	"context"
	"errors"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/capacity"
	runctl "github.com/pankajleh/autonomous-builder-control-plane/internal/run"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runadmission"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/serviceapi"
)

// newCapacity answers GET /v1/capacity (docs/plans/capacity-read.md) for abcp serve: the run slots of every product
// repository the profiles build in (--parallel-runs each) and who holds them, the catalog's owners of the runs that have
// not ended and their ledgers, and the admission queue.
func newCapacity(slots int, repositories []string, catalog *runtimecatalog.Catalog, cursors *serviceapi.CursorSigner, admissions *runadmission.Controller) (*capacity.Reader, error) {
	if len(repositories) == 0 {
		return nil, errors.New("no product repository")
	}
	var paths []string
	seen := map[string]bool{}
	for _, repository := range repositories {
		directory, err := runctl.RunSlotDirectory(context.Background(), repository)
		if err != nil {
			return nil, err
		}
		if !seen[directory] {
			seen[directory] = true
			paths = append(paths, runctl.RunSlotPaths(directory, slots)...)
		}
	}
	states, err := capacity.NewStates(catalog, cursors)
	if err != nil {
		return nil, err
	}
	return capacity.New(capacity.Config{
		LocalSlots: len(paths), Held: func() (int, map[int]bool, error) { return capacity.HeldSlots(paths) },
		Owners: catalog, States: states, Queue: capacityQueue(admissions),
	})
}

// capacityQueue lists the admissions queued for a passing cause.
func capacityQueue(admissions *runadmission.Controller) capacity.Queue {
	return func() ([]capacity.Queued, int, error) {
		entries, unreadable, err := admissions.QueuedAdmissions()
		if err != nil {
			return nil, 0, err
		}
		queued := make([]capacity.Queued, 0, len(entries))
		for _, entry := range entries {
			queued = append(queued, capacity.Queued{RunID: entry.RunID, Since: entry.QueuedSince})
		}
		return queued, unreadable, nil
	}
}
