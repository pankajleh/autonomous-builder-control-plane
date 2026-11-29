// Package capacity answers GET /v1/capacity (docs/plans/capacity-read.md): how many builds run, how many wait for a
// slot, how many admissions are queued for a passing cause, and how many slots there are.
//
// It reads only the runs that have not ended: the runtime catalog's owner records name every run whose abcp run
// registered and has not retired its lease, and of those only the ones whose process still lives are read, each from
// its ledger's whole lines without the ledger's lock. Ended runs, most of the catalog, are never opened. An answer is
// kept for CacheFor.
package capacity

import (
	"context"
	"errors"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/domain"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/ledger"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/readmodel"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/serviceapi"
)

// CacheFor is the longest an answer is kept before the runs are counted again.
const CacheFor = 5 * time.Second

// Owners lists the owners of the runs that have not ended (runtimecatalog.Catalog.OwnerLeases).
type Owners interface {
	OwnerLeases() ([]runtimecatalog.ActiveOwnerLeaseV1, error)
}

// States reads one run's state from its ledger (NewStates).
type States interface {
	Snapshot(context.Context, string) (readmodel.Snapshot, error)
}

// Queued is an admission queued for a passing cause: its run and since when.
type Queued struct {
	RunID string
	Since time.Time
}

// Queue lists the admissions queued for a passing cause, and how many entries could not be read
// (runadmission.Controller.QueuedAdmissions).
type Queue func() ([]Queued, int, error)

// Config is what a Reader counts from.
type Config struct {
	// LocalSlots is abcp serve's --parallel-runs: how many runs of the product repository may execute at once.
	LocalSlots int
	Owners     Owners
	States     States
	// Queue, when set, lists the admission queue (R7); without it nothing is queued.
	Queue Queue
	// Live reports whether an owner's process still runs; nil is runtimecatalog.VerifyLiveOwner.
	Live  func(runtimecatalog.ActiveOwnerLeaseV1) bool
	Clock func() time.Time
}

// Reader answers serviceapi.CapacityReader.
type Reader struct {
	slots  int
	owners Owners
	states States
	queue  Queue
	live   func(runtimecatalog.ActiveOwnerLeaseV1) bool
	clock  func() time.Time
	// gate serialises counts, so concurrent requests share one count instead of each reading the runs.
	gate      chan struct{}
	answer    serviceapi.CapacityV1
	countedAt time.Time
	counted   bool
}

var _ serviceapi.CapacityReader = (*Reader)(nil)

// New answers a Reader over config.
func New(config Config) (*Reader, error) {
	if config.LocalSlots < 1 || config.LocalSlots > serviceapi.MaxCapacityLocalSlots || config.Owners == nil || config.States == nil {
		return nil, errors.New("capacity needs 1 to 8 local slots, the run owners and their states")
	}
	if config.Live == nil {
		config.Live = func(lease runtimecatalog.ActiveOwnerLeaseV1) bool {
			return runtimecatalog.VerifyLiveOwner(lease) == nil
		}
	}
	if config.Clock == nil {
		config.Clock = time.Now
	}
	return &Reader{
		slots: config.LocalSlots, owners: config.Owners, states: config.States, queue: config.Queue,
		live: config.Live, clock: config.Clock, gate: make(chan struct{}, 1),
	}, nil
}

// Capacity answers the counts, taken at most CacheFor ago. A count that fails is not kept: the next request counts
// again.
func (r *Reader) Capacity(ctx context.Context) (serviceapi.CapacityV1, error) {
	if r == nil || ctx == nil {
		return serviceapi.CapacityV1{}, errors.New("capacity reader is required")
	}
	select {
	case r.gate <- struct{}{}:
	case <-ctx.Done():
		return serviceapi.CapacityV1{}, ctx.Err()
	}
	defer func() { <-r.gate }()
	now := r.clock()
	if r.counted && !now.Before(r.countedAt) && now.Sub(r.countedAt) < CacheFor {
		return r.answer, nil
	}
	answer, err := r.count(ctx, now)
	if err != nil {
		return serviceapi.CapacityV1{}, err
	}
	r.answer, r.countedAt, r.counted = answer, now, true
	return answer, nil
}

// count takes the counts at now. The owner records and the queue's folder must be readable, or there is no answer; a
// run or a queue entry that cannot be read is counted as unknown.
func (r *Reader) count(ctx context.Context, now time.Time) (serviceapi.CapacityV1, error) {
	leases, err := r.owners.OwnerLeases()
	if err != nil {
		return serviceapi.CapacityV1{}, err
	}
	answer := serviceapi.CapacityV1{
		SchemaVersion: serviceapi.CapacitySchemaV1, At: now.UTC().Format(time.RFC3339),
		Slots: serviceapi.CapacitySlotsV1{Local: r.slots, Builders: 0},
	}
	var oldest time.Time
	waitedSince := func(since time.Time) {
		if !since.IsZero() && (oldest.IsZero() || since.Before(oldest)) {
			oldest = since
		}
	}
	live := make(map[string]bool, len(leases))
	for _, lease := range leases {
		// An owner whose process is gone was interrupted: its run neither runs nor waits until a resume starts it again
		// (then under a new, live owner).
		if !r.live(lease) {
			continue
		}
		live[lease.RunID] = true
		snapshot, err := r.states.Snapshot(ctx, lease.RunID)
		if err != nil {
			// Unreadable (a ledger with no event yet, for the moment after its run registers, reads so too): counted as
			// unknown, never as running or waiting.
			answer.Unknown++
			continue
		}
		switch phase, since := phaseOf(snapshot); phase {
		case phaseRunning:
			answer.Running++
		case phaseWaiting:
			answer.WaitingForSlot++
			waitedSince(since)
		case phaseUnknown:
			answer.Unknown++
		}
	}
	if r.queue != nil {
		queued, unreadable, err := r.queue()
		if err != nil {
			return serviceapi.CapacityV1{}, err
		}
		// A queue entry that cannot be read may be a queued admission: it is counted as unknown, not as queued.
		answer.Unknown += unreadable
		for _, entry := range queued {
			// The entry of a run that registered stays until the queue's next pass; the run is counted above.
			if live[entry.RunID] {
				continue
			}
			answer.QueuedForCause++
			waitedSince(entry.Since)
		}
	}
	if !oldest.IsZero() && now.After(oldest) {
		answer.OldestWaitSeconds = int64(now.Sub(oldest) / time.Second)
	}
	return answer, nil
}

type phase int

const (
	// phaseOther is a state a live run neither runs nor waits in: paused for a decision, finishing after its builder,
	// or ended and about to exit.
	phaseOther phase = iota
	phaseRunning
	phaseWaiting
	phaseUnknown
)

// phaseOf says whether a live run holds a slot, takes one next, or neither, and since when it waits. A run takes its
// slot in the state it is in when it asks for one (internal/run, Runner.Run's acquireLease):
//   - a new build in RUN_CREATED; it then sets up in AUTHORITY_VALIDATED with the slot held;
//   - a build resumed after a human decision in AUTHORITY_VALIDATED (entered from the decision, not from RUN_CREATED);
//   - a build resumed after an interruption in RECOVERY_REQUIRED;
//   - a build's fresh attempt in RETRYING.
//
// Each of the last three also sets up in that state once it has its slot, which the ledger cannot tell from waiting:
// it counts as waiting until its builder starts. A builder runs in EXECUTION_STARTING and IMPLEMENTING; the slot is let
// go when it exits. CAPACITY_WAIT is never entered.
func phaseOf(snapshot readmodel.Snapshot) (phase, time.Time) {
	state := domain.State(snapshot.Projection.CurrentState)
	from, since := entered(snapshot.Events, state)
	switch state {
	case domain.StateExecutionStarting, domain.StateImplementing:
		return phaseRunning, time.Time{}
	case domain.StateAuthorityValidated:
		if from == domain.StateRunCreated {
			return phaseRunning, time.Time{}
		}
		return phaseWaiting, since
	case domain.StateRunCreated, domain.StateRecoveryRequired, domain.StateRetrying:
		return phaseWaiting, since
	}
	if knownStates[state] {
		return phaseOther, time.Time{}
	}
	// A state this binary does not know is never guessed to be running or waiting.
	return phaseUnknown, time.Time{}
}

// entered answers the state a run's current state was entered from, and when: the last transition into it, or, for
// RUN_CREATED, the run's first event.
func entered(events []ledger.Event, state domain.State) (domain.State, time.Time) {
	if state == domain.StateRunCreated {
		if len(events) > 0 {
			return "", events[0].Timestamp
		}
		return "", time.Time{}
	}
	for index := len(events) - 1; index >= 0; index-- {
		if events[index].StateFrom != "" && events[index].StateTo == state {
			return events[index].StateFrom, events[index].Timestamp
		}
	}
	return "", time.Time{}
}

var knownStates = map[domain.State]bool{
	domain.StateRunCreated: true, domain.StateAuthorityValidated: true, domain.StateExecutionStarting: true,
	domain.StateImplementing: true, domain.StateImplementationCompleted: true, domain.StateBranchAcceptancePending: true,
	domain.StateBranchAccepted: true, domain.StateIntegrationPending: true, domain.StateIntegrating: true,
	domain.StateIntegrationConflict: true, domain.StateSemanticConflict: true, domain.StateIntegrationAccepted: true,
	domain.StateReadyForMerge: true, domain.StateMerged: true, domain.StateProductionAcceptancePending: true,
	domain.StateProductionAccepted: true, domain.StateCompleted: true, domain.StateRetrying: true,
	domain.StateCapacityWait: true, domain.StateRecoveryRequired: true, domain.StateHumanDecisionRequired: true,
	domain.StateSecretRequired: true, domain.StateExternalDependency: true, domain.StateValidationUnavailable: true,
	domain.StatePolicyBlocked: true, domain.StateFailed: true, domain.StateCancelled: true,
}
