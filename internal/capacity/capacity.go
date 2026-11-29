// Package capacity answers GET /v1/capacity (docs/plans/capacity-read.md): how many run slots are taken, how many
// builds wait for one, how many admissions are queued for a passing cause, and how many slots there are.
//
// The slots taken come from the kernel's lock table: a run holds its slot as an exclusive flock on a slot file, so the
// slots held are the slots in use, read without taking any lock (HeldSlots). The waiting builds come from the runs that
// have not ended: the runtime catalog's owner records name every run whose abcp run registered and has not retired its
// lease, and of those only the ones whose process lives and holds no slot are read, each from its ledger's whole lines
// without the ledger's lock. Ended runs, most of the catalog, are never opened. An answer is kept for CacheFor.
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

const (
	// CacheFor is the longest an answer is kept before the runs are counted again.
	CacheFor = 5 * time.Second
	// CountTimeout bounds one count. A count runs apart from the request that started it, so a request that ends
	// cannot cut it short; a count that does not finish in time gives no answer, and none is kept.
	CountTimeout = 10 * time.Second
	// stoppingSource is the ledger source of a run's own move to RECOVERY_REQUIRED when abcp run is stopped
	// (internal/run, Runner.Run): such a run is about to exit, not waiting.
	stoppingSource = "ralphex-adapter"
)

// Owners lists the owners of the runs that have not ended (runtimecatalog.Catalog.OwnerLeases).
type Owners interface {
	OwnerLeases() ([]runtimecatalog.OwnerRecord, error)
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

// Held answers how many local run slots are held now and by which processes (HeldSlots).
type Held func() (int, map[int]bool, error)

// Config is what a Reader counts from.
type Config struct {
	// LocalSlots is every run slot of this host: abcp serve's --parallel-runs for each product repository.
	LocalSlots int
	Held       Held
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
	slots        int
	held         Held
	owners       Owners
	states       States
	queue        Queue
	live         func(runtimecatalog.ActiveOwnerLeaseV1) bool
	clock        func() time.Time
	countTimeout time.Duration
	// gate serialises counts, so concurrent requests share one count instead of each reading the runs.
	gate      chan struct{}
	answer    serviceapi.CapacityV1
	countedAt time.Time
	counted   bool
}

var _ serviceapi.CapacityReader = (*Reader)(nil)

// New answers a Reader over config.
func New(config Config) (*Reader, error) {
	if config.LocalSlots < 1 || config.LocalSlots > serviceapi.MaxCapacityLocalSlots || config.Held == nil || config.Owners == nil || config.States == nil {
		return nil, errors.New("capacity needs the local slots, who holds them, the run owners and their states")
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
		slots: config.LocalSlots, held: config.Held, owners: config.Owners, states: config.States, queue: config.Queue,
		live: config.Live, clock: config.Clock, countTimeout: CountTimeout, gate: make(chan struct{}, 1),
	}, nil
}

// Capacity answers the counts, taken at most CacheFor ago. A count that fails, or does not finish in CountTimeout, is
// not kept: the next request counts again.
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
	countCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.countTimeout)
	defer cancel()
	answer, err := r.count(countCtx, now)
	if err == nil {
		// A count whose context ended may have read only some runs: it is never an answer.
		err = countCtx.Err()
	}
	if err != nil {
		return serviceapi.CapacityV1{}, err
	}
	r.answer, r.countedAt, r.counted = answer, now, true
	return answer, nil
}

// count takes the counts at now. The owner records, the lock table and the queue's folder must be readable, or there
// is no answer; a live run without a slot, or a queue entry, that cannot be read is counted as unknown.
func (r *Reader) count(ctx context.Context, now time.Time) (serviceapi.CapacityV1, error) {
	owners, err := r.owners.OwnerLeases()
	if err != nil {
		return serviceapi.CapacityV1{}, err
	}
	held, holders, err := r.held()
	if err != nil {
		return serviceapi.CapacityV1{}, err
	}
	if held < 0 || held > r.slots {
		return serviceapi.CapacityV1{}, errors.New("more run slots held than there are")
	}
	answer := serviceapi.CapacityV1{
		SchemaVersion: serviceapi.CapacitySchemaV1, At: now.UTC().Format(time.RFC3339),
		Slots: serviceapi.CapacitySlotsV1{Local: r.slots, Builders: 0},
		// Every slot held runs a build or sets one up: running and the free slots make up slots.local.
		Running: held,
	}
	var oldest time.Time
	waitedSince := func(since time.Time) {
		if !since.IsZero() && (oldest.IsZero() || since.Before(oldest)) {
			oldest = since
		}
	}
	live := make(map[string]bool, len(owners))
	for _, owner := range owners {
		// An owner whose process is gone was interrupted: its run neither runs nor waits until a resume starts it again
		// (then under a new, live owner).
		if !r.live(owner.ActiveOwnerLeaseV1) {
			continue
		}
		live[owner.RunID] = true
		// A run holding a slot is counted in running, whatever its ledger says, and is not read.
		if holders[owner.Process.PID] {
			continue
		}
		if err := ctx.Err(); err != nil {
			return serviceapi.CapacityV1{}, err
		}
		snapshot, err := r.states.Snapshot(ctx, owner.RunID)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return serviceapi.CapacityV1{}, ctxErr
			}
			// Unreadable (a ledger with no event yet, for the moment after its run registers, reads so too): counted as
			// unknown, never as waiting.
			answer.Unknown++
			continue
		}
		switch phase, since := phaseOf(snapshot, owner.WrittenAt); phase {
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
	// phaseOther is a live run without a slot that does not wait for one: past its builder, paused for a decision,
	// finishing, or ended and about to exit.
	phaseOther phase = iota
	phaseWaiting
	phaseUnknown
)

// phaseOf says whether a live run that holds no slot waits for one, and since when, from its ledger and from when its
// owner's record was written (ownerWritten). A run asks for its slot in the state it is in at that moment
// (internal/run, Runner.Run's acquireLease):
//   - a new build in RUN_CREATED, then it moves to AUTHORITY_VALIDATED with the slot held;
//   - a build resumed after a human decision in AUTHORITY_VALIDATED (entered from the decision, not from RUN_CREATED);
//   - a build resumed after an interruption in RECOVERY_REQUIRED;
//   - a build's fresh attempt in RETRYING.
//
// Without a slot in one of those, it waits. AUTHORITY_VALIDATED entered from RUN_CREATED without a slot is past it (an
// exact edit lets its slot go before acceptance); so is EXECUTION_STARTING or IMPLEMENTING without one (the builder
// exited and let it go). RECOVERY_REQUIRED that the run entered itself after its owner was installed is the run being
// stopped, about to exit. A wait is counted from when the run entered its state, or from when its owner was installed
// if that is later: a run resumed after a long stop waits from its resume, not from its stop. CAPACITY_WAIT is never
// entered.
func phaseOf(snapshot readmodel.Snapshot, ownerWritten time.Time) (phase, time.Time) {
	state := domain.State(snapshot.Projection.CurrentState)
	from, at, source := entered(snapshot.Events, state)
	since := at
	if ownerWritten.After(since) {
		since = ownerWritten
	}
	switch state {
	case domain.StateRunCreated, domain.StateRetrying:
		return phaseWaiting, since
	case domain.StateAuthorityValidated:
		if from == domain.StateRunCreated {
			return phaseOther, time.Time{}
		}
		return phaseWaiting, since
	case domain.StateRecoveryRequired:
		if source == stoppingSource && !at.Before(ownerWritten) {
			return phaseOther, time.Time{}
		}
		return phaseWaiting, since
	}
	if knownStates[state] {
		return phaseOther, time.Time{}
	}
	// A state this binary does not know is never guessed to be waiting.
	return phaseUnknown, time.Time{}
}

// entered answers the state a run's current state was entered from, when, and by which source: the last transition
// into it, or, for RUN_CREATED, the run's first event.
func entered(events []ledger.Event, state domain.State) (domain.State, time.Time, string) {
	if state == domain.StateRunCreated {
		if len(events) > 0 {
			return "", events[0].Timestamp, events[0].Source
		}
		return "", time.Time{}, ""
	}
	for index := len(events) - 1; index >= 0; index-- {
		if events[index].StateFrom != "" && events[index].StateTo == state {
			return events[index].StateFrom, events[index].Timestamp, events[index].Source
		}
	}
	return "", time.Time{}, ""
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
