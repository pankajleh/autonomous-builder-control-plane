package main

import (
	"sync"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderpool"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/capacity"
	runctl "github.com/pankajleh/autonomous-builder-control-plane/internal/run"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runadmission"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/serviceapi"
)

// newCapacity answers GET /v1/capacity (docs/plans/capacity-read.md) for abcp serve: the run slots of every product
// repository the profiles build in (--parallel-runs each) and who holds them, the catalog's owners of the runs that have
// not ended and their ledgers, and the admission queue. It runs no Git: each repository's slot folder is found at the
// first count, within capacity.ResolveTimeout, so serve's start never waits on it.
// With the builder pool (pool not nil), the count also reads its builders and leases and counts the new builds a
// builder could take now.
func newCapacity(slots int, repositories []runadmission.ProductRepository, catalog *runtimecatalog.Catalog, cursors *serviceapi.CursorSigner, admissions *runadmission.Controller,
	pool *builderpool.Server) (*capacity.Reader, error) {
	states, err := capacity.NewStates(catalog, cursors)
	if err != nil {
		return nil, err
	}
	checkouts := make([]capacity.Repository, 0, len(repositories))
	for _, repository := range repositories {
		checkouts = append(checkouts, capacity.Repository{Key: repository.IdentityDigest, Path: repository.Path})
	}
	config := capacity.Config{
		SlotsPerRepository: slots, Repositories: checkouts, SlotFolder: runctl.RunSlotDirectory, SlotPaths: runctl.RunSlotPaths,
		Owners: catalog, States: states, Queue: capacityQueue(admissions),
	}
	if pool != nil {
		config.Builders = func() capacity.Builders {
			numbers := pool.Capacity()
			return capacity.Builders{Registered: numbers.Registered, Draining: numbers.Draining, Slots: numbers.Slots, Running: numbers.Running,
				Free: numbers.Free, Open: numbers.OpenSlots, Leased: numbers.Leased, Asking: numbers.Asking}
		}
		config.Eligible = builderEligible(admissions.RunDispatchFacts, func(candidate runctl.BuilderCandidate) bool {
			return pool.Dispatches(poolCandidate(candidate))
		})
	}
	return capacity.New(config)
}

// maxEligibleKept bounds the runs whose eligibility is kept.
const maxEligibleKept = 4096

// builderEligible answers whether a run could take a builder slot: one abcp run would dispatch (its admission read
// once: it never changes for a run, nor does the pool file while serve runs) whose lane or open model, delegated actor
// and product task the pool takes.
func builderEligible(facts func(string) (runctl.BuilderCandidate, error), dispatches func(runctl.BuilderCandidate) bool) func(string) bool {
	var mu sync.Mutex
	kept := map[string]bool{}
	return func(runID string) bool {
		mu.Lock()
		eligible, known := kept[runID]
		mu.Unlock()
		if known {
			return eligible
		}
		// By abcp run's own rules (runctl.BuilderCandidateOf): a run that could never take a builder is never counted.
		candidate, err := facts(runID)
		if err != nil && !runctl.NotDispatchable(err) {
			// Its files did not read this time: not counted, and asked again at the next count.
			return false
		}
		eligible = err == nil && dispatches(candidate)
		mu.Lock()
		if len(kept) >= maxEligibleKept {
			kept = map[string]bool{}
		}
		kept[runID] = eligible
		mu.Unlock()
		return eligible
	}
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
			queued = append(queued, capacity.Queued{RunID: entry.RunID, Since: entry.QueuedSince, Key: entry.RepositoryIdentityDigest})
		}
		return queued, unreadable, nil
	}
}
