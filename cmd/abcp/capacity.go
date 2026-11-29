package main

import (
	"github.com/pankajleh/autonomous-builder-control-plane/internal/capacity"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runadmission"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/serviceapi"
)

// newCapacity answers GET /v1/capacity (docs/plans/capacity-read.md) for abcp serve: its --parallel-runs, the catalog's
// owners of the runs that have not ended and their ledgers, and the admission queue.
func newCapacity(slots int, catalog *runtimecatalog.Catalog, cursors *serviceapi.CursorSigner, admissions *runadmission.Controller) (*capacity.Reader, error) {
	states, err := capacity.NewStates(catalog, cursors)
	if err != nil {
		return nil, err
	}
	return capacity.New(capacity.Config{LocalSlots: slots, Owners: catalog, States: states, Queue: capacityQueue(admissions)})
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
