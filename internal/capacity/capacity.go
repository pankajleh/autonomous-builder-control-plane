// Package capacity answers GET /v1/capacity (docs/plans/capacity-read.md): how many run slots are taken, how many
// builds wait for one, how many admissions are queued for a passing cause, and how many slots there are, in all and for
// each product repository.
//
// The slots taken come from the kernel's lock table: a run holds its slot as an exclusive flock on a slot file, so the
// slots held are the slots in use, read without taking any lock (HeldSlots). The waiting builds come from the runs that
// have not ended: the runtime catalog's owner records name every run whose abcp run registered and has not retired its
// lease, and of those only the ones whose process lives and holds no slot are read, each from its ledger's whole lines
// without the ledger's lock. Ended runs, most of the catalog, are never opened. An answer, or a failure, is kept for
// CacheFor.
package capacity

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/domain"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/ledger"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/readmodel"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/serviceapi"
)

const (
	// CacheFor is the longest an answer, or a failed count, is kept before the runs are counted again.
	CacheFor = 5 * time.Second
	// CountTimeout bounds one count. A count runs apart from the request that started it, so a request that ends
	// cannot cut it short; a count that does not finish in time gives no answer. A catalog read in it may still wait up
	// to the catalog's lock timeout past it (runtimecatalog.LockTimeout), as that wait takes no context.
	CountTimeout = 10 * time.Second
	// ResolveTimeout bounds how long a count waits for a repository's slot folder to be found.
	ResolveTimeout = 3 * time.Second
	// stoppingSource is the ledger source of a run's own move to RECOVERY_REQUIRED when abcp run is stopped
	// (internal/run, Runner.Run): such a run is about to exit, not waiting.
	stoppingSource = "ralphex-adapter"
)

// ErrSlotsUnresolved says a product repository's run slot folder has not been found yet: there is no answer until it is.
var ErrSlotsUnresolved = errors.New("a product repository's run slots are not found yet")

// Owners lists the owners of the runs that have not ended, and reads one run's registration
// (runtimecatalog.Catalog).
type Owners interface {
	OwnerLeases() ([]runtimecatalog.OwnerRecord, error)
	ReadRun(string) (runtimecatalog.RunRegistrationV1, error)
}

// States reads one run's state from its ledger (NewStates).
type States interface {
	Snapshot(context.Context, string) (readmodel.Snapshot, error)
}

// Queued is an admission queued for a passing cause: its run, since when, and its repository's key ("" when unknown).
type Queued struct {
	RunID string
	Since time.Time
	Key   string
}

// Queue lists the admissions queued for a passing cause, and how many entries could not be read
// (runadmission.Controller.QueuedAdmissions).
type Queue func() ([]Queued, int, error)

// Slot is one run slot file as the lock table shows it: held or free, and by which process.
type Slot struct {
	Held bool
	PID  int
}

// Repository is a product repository the profiles build in: its key, the digest of its identity
// (runtimecatalog.RepositoryIdentityDigest, as a run's registration and GET /v1/runs name it), and its checkout.
type Repository struct {
	Key  string
	Path string
}

// Config is what a Reader counts from.
type Config struct {
	// SlotsPerRepository is abcp serve's --parallel-runs: each repository checkout has that many run slots.
	SlotsPerRepository int
	Repositories       []Repository
	// SlotFolder finds a checkout's run slot folder (run.RunSlotDirectory); it must end when its context does.
	SlotFolder func(context.Context, string) (string, error)
	// SlotPaths names a slot folder's first n slot files (run.RunSlotPaths).
	SlotPaths func(string, int) []string
	// Held reads the slot files (HeldSlots); nil is HeldSlots.
	Held   func([]string) ([]Slot, error)
	Owners Owners
	States States
	// Queue, when set, lists the admission queue (R7); without it nothing is queued.
	Queue Queue
	// Live reports whether an owner's process still runs; nil is runtimecatalog.VerifyLiveOwner.
	Live  func(runtimecatalog.ActiveOwnerLeaseV1) bool
	Clock func() time.Time
	// Builders, when abcp serve runs the builder pool, reads its numbers (builderpool.Server.Capacity), and Eligible
	// reports whether a run could take a builder slot now (its lane pooled, its task or actor named, dispatch on).
	Builders func() Builders
	Eligible func(runID string) bool
}

// Builders is the builder pool's numbers: the builders registered and draining, their slots, the slots held and free,
// the slots any build may use (Open), and the runs holding a builder slot.
type Builders struct {
	Registered, Draining, Slots, Running, Free, Open int
	Leased                                           map[string]bool
	// Asking are the runs that asked serve for a builder slot in the last seconds and were told none is free: only
	// they count as waiting for a builder, so a run that took a slot or was refused for good never does.
	Asking map[string]bool
}

// checkout is a repository checkout and, once found, its slot files.
type checkout struct {
	Repository
	paths     []string
	resolving *resolution
}

// resolution is a search for a checkout's slot folder that may outlive the count that started it: a later count waits
// for what is left of its time, and never starts a second one while it runs.
type resolution struct {
	done     chan resolved
	deadline time.Time
}

type resolved struct {
	folder string
	err    error
}

// Reader answers serviceapi.CapacityReader.
type Reader struct {
	perRepository  int
	checkouts      []*checkout
	slotFolder     func(context.Context, string) (string, error)
	slotPaths      func(string, int) []string
	held           func([]string) ([]Slot, error)
	owners         Owners
	states         States
	queue          Queue
	live           func(runtimecatalog.ActiveOwnerLeaseV1) bool
	clock          func() time.Time
	builders       func() Builders
	eligible       func(string) bool
	countTimeout   time.Duration
	resolveTimeout time.Duration
	// gate serialises counts, so concurrent requests share one count instead of each reading the runs.
	gate      chan struct{}
	answer    serviceapi.CapacityV1
	failure   error
	countedAt time.Time
	counted   bool
}

var _ serviceapi.CapacityReader = (*Reader)(nil)

// New answers a Reader over config. It reads nothing: a repository's slot folder is found at the first count, so abcp
// serve's start never waits for Git.
func New(config Config) (*Reader, error) {
	if config.SlotsPerRepository < 1 || config.SlotsPerRepository > serviceapi.MaxCapacityRepositorySlots ||
		len(config.Repositories) == 0 || len(config.Repositories) > serviceapi.MaxCapacityRepositories ||
		config.SlotFolder == nil || config.SlotPaths == nil || config.Owners == nil || config.States == nil {
		return nil, errors.New("capacity needs the slots of each repository, the repositories, their slot folders, the run owners and their states")
	}
	reader := &Reader{
		perRepository: config.SlotsPerRepository, slotFolder: config.SlotFolder, slotPaths: config.SlotPaths,
		held: config.Held, owners: config.Owners, states: config.States, queue: config.Queue, live: config.Live,
		clock: config.Clock, countTimeout: CountTimeout, resolveTimeout: ResolveTimeout, gate: make(chan struct{}, 1),
		builders: config.Builders, eligible: config.Eligible,
	}
	if (config.Builders == nil) != (config.Eligible == nil) {
		return nil, errors.New("capacity needs both the builder pool's numbers and its eligibility, or neither")
	}
	for _, repository := range config.Repositories {
		if !serviceapi.ValidCapacityRepositoryKey(repository.Key) || repository.Path == "" {
			return nil, errors.New("a repository needs its identity digest and its checkout")
		}
		reader.checkouts = append(reader.checkouts, &checkout{Repository: repository})
	}
	if reader.held == nil {
		reader.held = HeldSlots
	}
	if reader.live == nil {
		reader.live = func(lease runtimecatalog.ActiveOwnerLeaseV1) bool {
			return runtimecatalog.VerifyLiveOwner(lease) == nil
		}
	}
	if reader.clock == nil {
		reader.clock = time.Now
	}
	return reader, nil
}

// Capacity answers the counts, taken at most CacheFor ago. A count that fails, or does not finish in CountTimeout,
// gives no answer, and the next requests get the same failure until CacheFor has passed.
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
		return r.answer, r.failure
	}
	countCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.countTimeout)
	defer cancel()
	answer, err := r.count(countCtx, now)
	if err == nil {
		// A count whose context ended may have read only some runs: it is never an answer.
		err = countCtx.Err()
	}
	if err != nil {
		answer = serviceapi.CapacityV1{}
	}
	r.answer, r.failure, r.countedAt, r.counted = answer, err, now, true
	return answer, err
}

// resolveSlots finds the slot files of every checkout not found yet, waiting at most ResolveTimeout for a search that
// runs: a hung or failing Git leaves no answer (ErrSlotsUnresolved), and the next count tries again.
func (r *Reader) resolveSlots() error {
	for _, checkout := range r.checkouts {
		// A search an earlier count left running may have ended since.
		if checkout.paths == nil && checkout.resolving != nil {
			select {
			case result := <-checkout.resolving.done:
				checkout.resolving = nil
				if result.err == nil && result.folder != "" {
					checkout.paths = r.slotPaths(result.folder, r.perRepository)
				}
			default:
			}
		}
		if checkout.paths == nil && checkout.resolving == nil {
			// The search's time is the host's, whatever clock the counts are dated by.
			search := &resolution{done: make(chan resolved, 1), deadline: time.Now().Add(r.resolveTimeout)}
			checkout.resolving = search
			go func(slotFolder func(context.Context, string) (string, error), path string, timeout time.Duration) {
				ctx, cancel := context.WithTimeout(context.Background(), timeout)
				defer cancel()
				folder, err := slotFolder(ctx, path)
				search.done <- resolved{folder: folder, err: err}
			}(r.slotFolder, checkout.Path, r.resolveTimeout)
		}
	}
	unresolved := false
	for _, checkout := range r.checkouts {
		if checkout.paths != nil {
			continue
		}
		wait := time.NewTimer(max(time.Until(checkout.resolving.deadline), 0))
		select {
		case result := <-checkout.resolving.done:
			checkout.resolving = nil
			if result.err == nil && result.folder != "" {
				checkout.paths = r.slotPaths(result.folder, r.perRepository)
			}
		case <-wait.C:
		}
		wait.Stop()
		if checkout.paths == nil {
			unresolved = true
		}
	}
	if unresolved {
		return ErrSlotsUnresolved
	}
	return nil
}

// tally is one repository's counts, or all of them.
type tally struct {
	slots, running, waiting, queued, unknown int
	oldest                                   time.Time
	// waitingForBuilder counts the waiting runs a builder could take now, oldestForBuilder the first of them.
	waitingForBuilder int
	oldestForBuilder  time.Time
}

func (t *tally) waitedSince(since time.Time) {
	if !since.IsZero() && (t.oldest.IsZero() || since.Before(t.oldest)) {
		t.oldest = since
	}
}

// count takes the counts at now. The slot folders, the owner records, the lock table and the queue's folder must be
// readable, or there is no answer; a live run without a slot, or a queue entry, that cannot be read is counted as
// unknown.
func (r *Reader) count(ctx context.Context, now time.Time) (serviceapi.CapacityV1, error) {
	if err := r.resolveSlots(); err != nil {
		return serviceapi.CapacityV1{}, err
	}
	total := &tally{}
	repositories := map[string]*tally{}
	// each answers the tallies a fact counts in: all of them, and its repository's when it is one of the profiles'.
	each := func(key string) []*tally {
		if repository, ok := repositories[key]; ok {
			return []*tally{total, repository}
		}
		return []*tally{total}
	}
	var paths []string
	var keys []string
	folders := map[string]string{}
	for _, checkout := range r.checkouts {
		if repositories[checkout.Key] == nil {
			repositories[checkout.Key] = &tally{}
		}
		// Two checkouts with the same slot folder share their slots.
		if key, seen := folders[checkout.paths[0]]; seen {
			if key != checkout.Key {
				return serviceapi.CapacityV1{}, errors.New("two repositories share run slots")
			}
			continue
		}
		folders[checkout.paths[0]] = checkout.Key
		for _, tally := range each(checkout.Key) {
			tally.slots += len(checkout.paths)
		}
		paths = append(paths, checkout.paths...)
		for range checkout.paths {
			keys = append(keys, checkout.Key)
		}
	}
	owners, err := r.owners.OwnerLeases()
	if err != nil {
		return serviceapi.CapacityV1{}, err
	}
	var pool Builders
	if r.builders != nil {
		pool = r.builders()
	}
	slots, err := r.held(paths)
	if err != nil {
		return serviceapi.CapacityV1{}, err
	}
	if len(slots) != len(paths) {
		return serviceapi.CapacityV1{}, errors.New("the lock table answered another number of slots")
	}
	holders := map[int]bool{}
	for index, slot := range slots {
		if slot.Held {
			// Every slot held runs a build or sets one up: running and the free slots make up the slots.
			for _, tally := range each(keys[index]) {
				tally.running++
			}
			holders[slot.PID] = true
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
		// A run holding a slot is counted in running, whatever its ledger says, and is not read; a run holding a builder
		// slot is counted in the pool's running, and never waits.
		if holders[owner.Process.PID] || pool.Leased[owner.RunID] {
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
			// unknown, never as waiting, in its repository when its registration says which.
			key := ""
			if registration, err := r.owners.ReadRun(owner.RunID); err == nil {
				key = registration.RepositoryIdentityDigest
			}
			for _, tally := range each(key) {
				tally.unknown++
			}
			continue
		}
		phase, since := phaseOf(snapshot, owner.WrittenAt)
		// A waiting run a builder could take, which asked serve and was told none is free: a new build, a run resumed
		// after a decision or an interruption, or one whose builder was lost or moved waiting at its own RECOVERY_REQUIRED
		// to be dispatched again (builder pool PR 4). A fresh attempt of a local run asks for a local slot only, so it
		// never asks serve.
		forBuilder := phase == phaseWaiting && r.eligible != nil && pool.Asking[owner.RunID] && r.eligible(owner.RunID)
		for _, tally := range each(snapshot.Projection.RepositoryIdentityDigest) {
			switch phase {
			case phaseWaiting:
				tally.waiting++
				tally.waitedSince(since)
				if forBuilder {
					tally.waitingForBuilder++
					if !since.IsZero() && (tally.oldestForBuilder.IsZero() || since.Before(tally.oldestForBuilder)) {
						tally.oldestForBuilder = since
					}
				}
			case phaseUnknown:
				tally.unknown++
			}
		}
	}
	if r.queue != nil {
		queued, unreadable, err := r.queue()
		if err != nil {
			return serviceapi.CapacityV1{}, err
		}
		// A queue entry that cannot be read may be a queued admission: it is counted as unknown, not as queued.
		total.unknown += unreadable
		for _, entry := range queued {
			// The entry of a run that registered stays until the queue's next pass; the run is counted above.
			if live[entry.RunID] {
				continue
			}
			for _, tally := range each(entry.Key) {
				tally.queued++
				tally.waitedSince(entry.Since)
			}
		}
	}
	answer := serviceapi.CapacityV1{
		SchemaVersion: serviceapi.CapacitySchemaV1, At: now.UTC().Format(time.RFC3339),
		Slots:   serviceapi.CapacitySlotsV1{Local: total.slots},
		Running: total.running, WaitingForSlot: total.waiting, QueuedForCause: total.queued,
		OldestWaitSeconds: waitSeconds(now, total.oldest), Unknown: total.unknown,
		Repositories: make([]serviceapi.CapacityRepositoryV1, 0, len(repositories)),
	}
	if r.builders != nil {
		waiting, oldest := total.waitingForBuilder, waitSeconds(now, total.oldestForBuilder)
		answer.WaitingForBuilder, answer.OldestBuilderWaitSeconds = &waiting, &oldest
		answer.Slots.Builders = pool.Open
		answer.Builders = &serviceapi.CapacityBuildersV1{Registered: pool.Registered, Draining: pool.Draining, Slots: pool.Slots, Running: pool.Running, Free: pool.Free}
	}
	for key, tally := range repositories {
		repository := serviceapi.CapacityRepositoryV1{
			Key: key, Slots: tally.slots, Running: tally.running, WaitingForSlot: tally.waiting, QueuedForCause: tally.queued,
			OldestWaitSeconds: waitSeconds(now, tally.oldest), Unknown: tally.unknown,
		}
		if r.builders != nil {
			waiting := tally.waitingForBuilder
			repository.WaitingForBuilder = &waiting
		}
		answer.Repositories = append(answer.Repositories, repository)
	}
	sort.Slice(answer.Repositories, func(i, j int) bool { return answer.Repositories[i].Key < answer.Repositories[j].Key })
	return answer, nil
}

func waitSeconds(now, oldest time.Time) int64 {
	if oldest.IsZero() || !now.After(oldest) {
		return 0
	}
	return int64(now.Sub(oldest) / time.Second)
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
//   - a build whose builder machine was lost or moved, in the RECOVERY_REQUIRED it entered itself (builder pool PR 4,
//     source builder-recovery), until it is dispatched again;
//   - a build's fresh attempt in RETRYING.
//
// Without a slot in one of those, it waits. AUTHORITY_VALIDATED entered from RUN_CREATED without a slot is past it (an
// exact edit lets its slot go before acceptance); so is EXECUTION_STARTING or IMPLEMENTING without one (the builder
// exited and let it go). RECOVERY_REQUIRED that the run entered itself (ralphex-adapter) after its owner was installed
// is the run being stopped, about to exit. A wait is counted from when the run entered its state, or from when its owner was installed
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
