package capacity

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/domain"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/ledger"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/readmodel"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/recovery"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/serviceapi"
)

var (
	start       = time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	product     = runtimecatalog.RepositoryIdentityDigest("example/product")
	development = runtimecatalog.RepositoryIdentityDigest("example/development")
	elsewhere   = runtimecatalog.RepositoryIdentityDigest("example/elsewhere")
)

// fakeRun is one registered run: its repository, its ledger, its owner's process and when its owner record was
// written, the slot that process holds (an index into its repository's slots, or -1), and whether it lives, its
// ledger reads and its registration reads.
type fakeRun struct {
	key              string
	events           []ledger.Event
	written          time.Time
	slot             int
	dead             bool
	unreadable       bool
	unregisteredRead bool
	pid              int
}

func run(key string, events []ledger.Event, written time.Time) *fakeRun {
	return &fakeRun{key: key, events: events, written: written, slot: -1}
}

func (r *fakeRun) holding(slot int) *fakeRun { r.slot = slot; return r }

// fakeRuns is the catalog's owners, the lock table and the ledgers, over checkouts whose slot folder is their path. It
// counts the reads, and may answer each ledger read through onRead.
type fakeRuns struct {
	runs      map[string]*fakeRun
	others    map[string]bool // slot files held by processes that are not a run's owner
	ownersErr error
	heldErr   error
	listed    int
	heldReads int
	read      []string
	onRead    func(ctx context.Context, reads int) error
}

func newFakeRuns(runs map[string]*fakeRun) *fakeRuns {
	ids := make([]string, 0, len(runs))
	for id := range runs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for index, id := range ids {
		runs[id].pid = 1000 + index
	}
	return &fakeRuns{runs: runs, others: map[string]bool{}}
}

func (f *fakeRuns) OwnerLeases() ([]runtimecatalog.OwnerRecord, error) {
	f.listed++
	if f.ownersErr != nil {
		return nil, f.ownersErr
	}
	var owners []runtimecatalog.OwnerRecord
	for id, run := range f.runs {
		lease := runtimecatalog.ActiveOwnerLeaseV1{RunID: id, Process: recovery.ProcessIdentity{PID: run.pid}}
		owners = append(owners, runtimecatalog.OwnerRecord{ActiveOwnerLeaseV1: lease, WrittenAt: run.written})
	}
	return owners, nil
}

func (f *fakeRuns) ReadRun(runID string) (runtimecatalog.RunRegistrationV1, error) {
	if run := f.runs[runID]; run != nil && !run.unregisteredRead {
		return runtimecatalog.RunRegistrationV1{RunID: runID, RepositoryIdentityDigest: run.key}, nil
	}
	return runtimecatalog.RunRegistrationV1{}, runtimecatalog.ErrIntegrity
}

// slotPath names a checkout's slot files; the fake slot folder of a checkout is its path, which is its key.
func slotPath(folder string, index int) string { return fmt.Sprintf("%s/slot-%d.lock", folder, index) }

func slotPaths(folder string, slots int) []string {
	paths := make([]string, 0, slots)
	for index := 0; index < slots; index++ {
		paths = append(paths, slotPath(folder, index))
	}
	return paths
}

func (f *fakeRuns) held(paths []string) ([]Slot, error) {
	f.heldReads++
	if f.heldErr != nil {
		return nil, f.heldErr
	}
	slots := make([]Slot, len(paths))
	for index, path := range paths {
		if f.others[path] {
			slots[index] = Slot{Held: true}
		}
		for _, run := range f.runs {
			if run.slot >= 0 && !run.dead && slotPath(run.key, run.slot) == path {
				slots[index] = Slot{Held: true, PID: run.pid}
			}
		}
	}
	return slots, nil
}

func (f *fakeRuns) Snapshot(ctx context.Context, runID string) (readmodel.Snapshot, error) {
	f.read = append(f.read, runID)
	if f.onRead != nil {
		if err := f.onRead(ctx, len(f.read)); err != nil {
			return readmodel.Snapshot{}, err
		}
	}
	run := f.runs[runID]
	if run.unreadable {
		return readmodel.Snapshot{}, serviceapi.ErrProjectionIntegrity
	}
	state := ""
	for _, event := range run.events {
		if event.StateTo != "" {
			state = string(event.StateTo)
		} else if state == "" {
			state = event.EventType
		}
	}
	projection := readmodel.RunProjectionV1{RunID: runID, RepositoryIdentityDigest: run.key, CurrentState: state}
	return readmodel.Snapshot{Projection: projection, Events: run.events}, nil
}

func (f *fakeRuns) live(lease runtimecatalog.ActiveOwnerLeaseV1) bool {
	return !f.runs[lease.RunID].dead
}

// history is a run's ledger: RUN_CREATED at the first time, then one transition per state at each next time, by
// source.
func history(at []time.Time, source string, states ...domain.State) []ledger.Event {
	events := []ledger.Event{{EventType: string(domain.StateRunCreated), Source: "governed-runner", Timestamp: at[0]}}
	from := domain.StateRunCreated
	for index, to := range states {
		events = append(events, ledger.Event{EventType: "STATE_TRANSITION", StateFrom: from, StateTo: to, Source: source, Timestamp: at[index+1]})
		from = to
	}
	return events
}

func minutesAgo(now time.Time, minutes ...int) []time.Time {
	at := make([]time.Time, 0, len(minutes))
	for _, minute := range minutes {
		at = append(at, now.Add(-time.Duration(minute)*time.Minute))
	}
	return at
}

// findFolder is a slot folder search that answers each checkout's path at once.
func findFolder(_ context.Context, path string) (string, error) { return path, nil }

func newTestReader(t *testing.T, keys []string, runs *fakeRuns, queue Queue, now *time.Time) *Reader {
	t.Helper()
	repositories := make([]Repository, 0, len(keys))
	for _, key := range keys {
		repositories = append(repositories, Repository{Key: key, Path: key})
	}
	reader, err := New(Config{
		SlotsPerRepository: 3, Repositories: repositories, SlotFolder: findFolder, SlotPaths: slotPaths, Held: runs.held,
		Owners: runs, States: runs, Queue: queue, Live: runs.live, Clock: func() time.Time { return *now },
	})
	if err != nil {
		t.Fatal(err)
	}
	return reader
}

// totalsAsOneRepository is an answer's one repository's counts, which are its totals.
func totalsAsOneRepository(key string, answer serviceapi.CapacityV1) []serviceapi.CapacityRepositoryV1 {
	return []serviceapi.CapacityRepositoryV1{{
		Key: key, Slots: answer.Slots.Local, Running: answer.Running, WaitingForSlot: answer.WaitingForSlot,
		QueuedForCause: answer.QueuedForCause, OldestWaitSeconds: answer.OldestWaitSeconds, Unknown: answer.Unknown,
	}}
}

func sameRepositories(a, b []serviceapi.CapacityRepositoryV1) bool {
	if len(a) != len(b) {
		return false
	}
	for index := range a {
		if a[index] != b[index] {
			return false
		}
	}
	return true
}

// The first review's case: three slots and a burst of three new builds, each holding its slot while still in
// RUN_CREATED (waiting for the setup lease or checking its authority) or setting up. All three slots run; a fourth
// build waits.
func TestABurstOfNewBuildsHoldingTheirSlotsRuns(t *testing.T) {
	now := start
	runs := newFakeRuns(map[string]*fakeRun{
		"burst-1": run(product, history(minutesAgo(now, 3), ""), now.Add(-3*time.Minute)).holding(0),
		"burst-2": run(product, history(minutesAgo(now, 3), ""), now.Add(-3*time.Minute)).holding(1),
		"burst-3": run(product, history(minutesAgo(now, 3, 1), "authority-validator", domain.StateAuthorityValidated), now.Add(-3*time.Minute)).holding(2),
		"fourth":  run(product, history(minutesAgo(now, 2), ""), now.Add(-2*time.Minute)),
	})
	answer, err := newTestReader(t, []string{product}, runs, nil, &now).Capacity(context.Background())
	if err != nil || answer.Slots.Local != 3 || answer.Running != 3 || answer.WaitingForSlot != 1 || answer.OldestWaitSeconds != 120 ||
		!sameRepositories(answer.Repositories, totalsAsOneRepository(product, answer)) || serviceapi.ValidateCapacityV1(answer) != nil {
		t.Fatalf("capacity = %+v, %v", answer, err)
	}
	if len(runs.read) != 1 || runs.read[0] != "fourth" {
		t.Fatalf("only the run without a slot is read: %v", runs.read)
	}
}

// The counts: the slots held run; a new build, a resumed one and a fresh attempt without a slot wait; a dead owner's run,
// a run past its slot (its builder exited, or an exact edit), a run being stopped, a finished, a paused and an ended
// one are neither; an unreadable ledger and a state this binary does not know are unknown, unless the run holds a slot;
// a queued admission is queued, unless its run registered.
func TestCapacityCountsSlotsHeldWaitingQueuedAndUnknown(t *testing.T) {
	now := start
	ago := func(minutes int) time.Time { return now.Add(-time.Duration(minutes) * time.Minute) }
	unreadableHolder := run(product, nil, ago(5)).holding(1)
	unreadableHolder.unreadable = true
	unreadable := run(product, nil, ago(1))
	unreadable.unreadable = true
	interrupted := run(product, history(minutesAgo(now, 70, 69, 68, 67), "ralphex-adapter", domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing), ago(70))
	interrupted.dead = true
	deadWaiting := run(product, history(minutesAgo(now, 300), ""), ago(300))
	deadWaiting.dead = true
	runs := newFakeRuns(map[string]*fakeRun{
		"implementing":      run(product, history(minutesAgo(now, 40, 39, 38, 37), "ralphex-adapter", domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing), ago(40)).holding(0),
		"holder-unreadable": unreadableHolder,
		"new":               run(product, history(minutesAgo(now, 12), ""), ago(12)),
		"resumed-decision":  run(product, history(minutesAgo(now, 90, 89, 88, 87, 60, 2), "resume-controller", domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing, domain.StateHumanDecisionRequired, domain.StateAuthorityValidated), ago(3)),
		"resumed-interrupt": run(product, history(minutesAgo(now, 50, 49, 48, 47, 20), "resume-controller", domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing, domain.StateRecoveryRequired), ago(21)),
		"fresh-attempt":     run(product, history(minutesAgo(now, 30, 29, 28, 27, 4), "ralphex-adapter", domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing, domain.StateRetrying), ago(30)),
		"builder-exited":    run(product, history(minutesAgo(now, 30, 29, 28, 27), "ralphex-adapter", domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing), ago(30)),
		"exact-edit":        run(product, history(minutesAgo(now, 2, 1), "authority-validator", domain.StateAuthorityValidated), ago(2)),
		"stopping":          run(product, history(minutesAgo(now, 30, 29, 28, 27, 0), "ralphex-adapter", domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing, domain.StateRecoveryRequired), ago(30)),
		"interrupted":       interrupted,
		"dead-waiting":      deadWaiting,
		"accepting":         run(product, history(minutesAgo(now, 9, 8, 7, 6, 5, 4), "ralphex-adapter", domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing, domain.StateImplementationCompleted, domain.StateBranchAcceptancePending), ago(9)),
		"paused":            run(product, history(minutesAgo(now, 9, 8, 7, 6, 5), "ralphex-adapter", domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing, domain.StateHumanDecisionRequired), ago(9)),
		"failed":            run(product, history(minutesAgo(now, 9, 8), "authority-validator", domain.StateFailed), ago(9)),
		"future-state":      run(product, []ledger.Event{{EventType: "SOMETHING_NEW", Timestamp: now}}, ago(1)),
		"unreadable":        unreadable,
	})
	queue := func() ([]Queued, int, error) {
		return []Queued{{RunID: "queued", Since: now.Add(-25 * time.Minute), Key: product}, {RunID: "new", Since: now.Add(-13 * time.Minute), Key: product}}, 1, nil
	}
	reader := newTestReader(t, []string{product}, runs, queue, &now)
	answer, err := reader.Capacity(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := serviceapi.CapacityV1{
		SchemaVersion: 1, At: "2026-11-29T10:00:00Z", Slots: serviceapi.CapacitySlotsV1{Local: 3, Builders: 0},
		Running: 2, WaitingForSlot: 4, QueuedForCause: 1, OldestWaitSeconds: 25 * 60, Unknown: 3,
	}
	// The queue entry that cannot be read names no repository: unknown in the totals only.
	wantProduct := []serviceapi.CapacityRepositoryV1{{Key: product, Slots: 3, Running: 2, WaitingForSlot: 4, QueuedForCause: 1, OldestWaitSeconds: 25 * 60, Unknown: 2}}
	if !sameRepositories(answer.Repositories, wantProduct) {
		t.Fatalf("repositories = %+v\nwant           %+v", answer.Repositories, wantProduct)
	}
	answer.Repositories = nil
	if !reflect.DeepEqual(answer, want) {
		t.Fatalf("capacity = %+v\nwant       %+v", answer, want)
	}
	for _, runID := range runs.read {
		switch runID {
		case "implementing", "holder-unreadable", "interrupted", "dead-waiting":
			t.Fatalf("a slot holder's or a dead owner's ledger was read: %v", runs.read)
		}
	}
	if len(runs.read) != 12 {
		t.Fatalf("read %d ledgers, want the 12 live runs' without a slot: %v", len(runs.read), runs.read)
	}

	// Without the queued admission, the oldest wait is the resumed build's: 20 minutes in RECOVERY_REQUIRED.
	now = now.Add(CacheFor)
	reader.queue = nil
	if answer, err := reader.Capacity(context.Background()); err != nil || answer.OldestWaitSeconds != 20*60+5 || answer.QueuedForCause != 0 || answer.Unknown != 2 {
		t.Fatalf("without the queue = %+v, %v", answer, err)
	}
}

// The live host has two repositories, the product's and a development one, each with its own slots: the totals add
// them up, and each repository's numbers are its own, sorted by key. A run registered for a repository no profile
// builds in, a queue entry whose repository is not known, and an unreadable run whose registration cannot be read
// either count in the totals only.
func TestEachRepositoryHasItsOwnNumbers(t *testing.T) {
	now := start
	ago := func(minutes int) time.Time { return now.Add(-time.Duration(minutes) * time.Minute) }
	unreadableDevelopment := run(development, nil, ago(1))
	unreadableDevelopment.unreadable = true
	unreadableUnregistered := run(product, nil, ago(1))
	unreadableUnregistered.unreadable, unreadableUnregistered.unregisteredRead = true, true
	runs := newFakeRuns(map[string]*fakeRun{
		"product-1":    run(product, history(minutesAgo(now, 9, 8, 7, 6), "ralphex-adapter", domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing), ago(9)).holding(0),
		"product-2":    run(product, history(minutesAgo(now, 5), ""), ago(5)).holding(1),
		"product-3":    run(product, history(minutesAgo(now, 4), ""), ago(4)).holding(2),
		"product-wait": run(product, history(minutesAgo(now, 3), ""), ago(3)),
		"develop-1":    run(development, history(minutesAgo(now, 40), ""), ago(40)).holding(2),
		"develop-wait": run(development, history(minutesAgo(now, 1), ""), ago(1)),
		"develop-bad":  unreadableDevelopment,
		"elsewhere":    run(elsewhere, history(minutesAgo(now, 60), ""), ago(60)),
		"unregistered": unreadableUnregistered,
	})
	queue := func() ([]Queued, int, error) {
		return []Queued{{RunID: "queued-product", Since: ago(7), Key: product}, {RunID: "queued-unknown", Since: ago(2)}}, 0, nil
	}
	answer, err := newTestReader(t, []string{product, development}, runs, queue, &now).Capacity(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if answer.Slots.Local != 6 || answer.Running != 4 || answer.WaitingForSlot != 3 || answer.QueuedForCause != 2 ||
		answer.OldestWaitSeconds != 60*60 || answer.Unknown != 2 {
		t.Fatalf("totals = %+v", answer)
	}
	want := []serviceapi.CapacityRepositoryV1{
		{Key: product, Slots: 3, Running: 3, WaitingForSlot: 1, QueuedForCause: 1, OldestWaitSeconds: 7 * 60},
		{Key: development, Slots: 3, Running: 1, WaitingForSlot: 1, OldestWaitSeconds: 60, Unknown: 1},
	}
	sort.Slice(want, func(i, j int) bool { return want[i].Key < want[j].Key })
	if !sameRepositories(answer.Repositories, want) {
		t.Fatalf("repositories = %+v\nwant           %+v", answer.Repositories, want)
	}
	if err := serviceapi.ValidateCapacityV1(answer); err != nil {
		t.Fatal(err)
	}

	// Two repositories cannot share one slot folder.
	shared, err := New(Config{
		SlotsPerRepository: 3, Repositories: []Repository{{Key: product, Path: "/same"}, {Key: development, Path: "/same"}},
		SlotFolder: findFolder, SlotPaths: slotPaths, Held: runs.held, Owners: runs, States: runs, Live: runs.live, Clock: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := shared.Capacity(context.Background()); err == nil {
		t.Fatal("two repositories sharing slots were answered")
	}
}

// A build resumed after a long stop waits from its resume, not from its stop: its ledger's RECOVERY_REQUIRED is three
// hours old, its new owner two minutes. A run its own builder adapter moved to RECOVERY_REQUIRED after its owner was
// installed is being stopped, and does not wait.
func TestAResumeAfterALongStopWaitsFromItsResume(t *testing.T) {
	now := start
	runs := newFakeRuns(map[string]*fakeRun{
		"resumed":  run(product, history(minutesAgo(now, 200, 199, 198, 197, 180), "ralphex-adapter", domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing, domain.StateRecoveryRequired), now.Add(-2*time.Minute)),
		"stopping": run(product, history(minutesAgo(now, 60, 59, 58, 57, 0), "ralphex-adapter", domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing, domain.StateRecoveryRequired), now.Add(-time.Hour)),
	})
	answer, err := newTestReader(t, []string{product}, runs, nil, &now).Capacity(context.Background())
	if err != nil || answer.WaitingForSlot != 1 || answer.OldestWaitSeconds != 120 {
		t.Fatalf("capacity = %+v, %v", answer, err)
	}
}

// Nothing running or waiting answers zeros, oldest_wait_seconds 0 included.
func TestCapacityWithNothingRunning(t *testing.T) {
	now := start
	runs := newFakeRuns(map[string]*fakeRun{"failed": run(product, history(minutesAgo(now, 9, 8), "authority-validator", domain.StateFailed), now)})
	answer, err := newTestReader(t, []string{product}, runs, nil, &now).Capacity(context.Background())
	want := serviceapi.CapacityV1{
		SchemaVersion: 1, At: "2026-11-29T10:00:00Z", Slots: serviceapi.CapacitySlotsV1{Local: 3},
		Repositories: []serviceapi.CapacityRepositoryV1{{Key: product, Slots: 3}},
	}
	if err != nil || !sameRepositories(answer.Repositories, want.Repositories) {
		t.Fatalf("capacity = %+v, %v", answer, err)
	}
	answer.Repositories, want.Repositories = nil, nil
	if !reflect.DeepEqual(answer, want) {
		t.Fatalf("capacity = %+v", answer)
	}
}

// The first review's probe: the request that asks is cancelled after the second of three ledger reads. The count goes
// on apart from it, counts all three, and its answer is kept and given to the next request.
func TestACancelledRequestNeitherCutsNorSpoilsTheCount(t *testing.T) {
	now := start
	runs := newFakeRuns(map[string]*fakeRun{
		"a": run(product, history(minutesAgo(now, 3), ""), now),
		"b": run(product, history(minutesAgo(now, 2), ""), now),
		"c": run(product, history(minutesAgo(now, 1), ""), now),
	})
	request, cancel := context.WithCancel(context.Background())
	runs.onRead = func(ctx context.Context, reads int) error {
		if reads == 2 {
			cancel()
		}
		return ctx.Err()
	}
	reader := newTestReader(t, []string{product}, runs, nil, &now)
	answer, err := reader.Capacity(request)
	if err != nil || answer.WaitingForSlot != 3 || answer.Unknown != 0 {
		t.Fatalf("a request cancelled during its count = %+v, %v", answer, err)
	}
	runs.onRead = nil
	if kept, err := reader.Capacity(context.Background()); err != nil || kept.WaitingForSlot != 3 || kept.At != answer.At || runs.listed != 1 {
		t.Fatalf("the next request = %+v, %v (%d counts)", kept, err, runs.listed)
	}
}

// A count that does not finish in its own time gives no answer: never the runs read so far and the rest counted
// unknown.
func TestACountThatRunsOutOfTimeGivesNoAnswer(t *testing.T) {
	if CountTimeout != 10*time.Second {
		t.Fatalf("CountTimeout = %s", CountTimeout)
	}
	now := start
	runs := newFakeRuns(map[string]*fakeRun{
		"a": run(product, history(minutesAgo(now, 3), ""), now),
		"b": run(product, history(minutesAgo(now, 2), ""), now),
		"c": run(product, history(minutesAgo(now, 1), ""), now),
	})
	runs.onRead = func(ctx context.Context, reads int) error {
		if reads == 2 {
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	reader := newTestReader(t, []string{product}, runs, nil, &now)
	reader.countTimeout = 50 * time.Millisecond
	if answer, err := reader.Capacity(context.Background()); !errors.Is(err, context.DeadlineExceeded) || answer.Repositories != nil || answer.SchemaVersion != 0 {
		t.Fatalf("a count out of time = %+v, %v", answer, err)
	}
	runs.onRead = nil
	now = now.Add(CacheFor)
	if answer, err := reader.Capacity(context.Background()); err != nil || answer.WaitingForSlot != 3 || answer.Unknown != 0 || runs.listed != 2 {
		t.Fatalf("the next count = %+v, %v (%d counts)", answer, err, runs.listed)
	}
}

// A failed count is kept for CacheFor too: a slow or failing catalog is asked once every 5 seconds, not by every
// request; at 5 seconds it is asked again.
func TestAFailedCountIsKeptForFiveSeconds(t *testing.T) {
	now := start
	runs := newFakeRuns(map[string]*fakeRun{"new": run(product, history(minutesAgo(now, 1), ""), now)})
	runs.ownersErr = runtimecatalog.ErrBusy
	reader := newTestReader(t, []string{product}, runs, nil, &now)
	for _, at := range []time.Duration{0, time.Second, CacheFor - time.Nanosecond} {
		now = start.Add(at)
		if _, err := reader.Capacity(context.Background()); !errors.Is(err, runtimecatalog.ErrBusy) || runs.listed != 1 {
			t.Fatalf("at %s: %v (%d counts)", at, err, runs.listed)
		}
	}
	runs.ownersErr = nil
	now = start.Add(CacheFor)
	if answer, err := reader.Capacity(context.Background()); err != nil || answer.WaitingForSlot != 1 || runs.listed != 2 {
		t.Fatalf("at 5 s = %+v, %v (%d counts)", answer, err, runs.listed)
	}
}

// A repository's slot folder is found at the first count, never before (New runs nothing). A search that hangs leaves
// no answer (ErrSlotsUnresolved) after ResolveTimeout, and no second search starts while it runs; one that fails is
// tried again at the next count; once found, the count answers.
func TestSlotFoldersAreFoundAtTheFirstCountWithinTheirTime(t *testing.T) {
	if ResolveTimeout != 3*time.Second {
		t.Fatalf("ResolveTimeout = %s", ResolveTimeout)
	}
	now := start
	runs := newFakeRuns(map[string]*fakeRun{"new": run(product, history(minutesAgo(now, 1), ""), now)})
	var mu sync.Mutex
	searches, release, fail := 0, make(chan struct{}), true
	search := func(ctx context.Context, path string) (string, error) {
		mu.Lock()
		searches++
		hang := searches == 1
		failing := fail
		mu.Unlock()
		if hang {
			<-release
			return "", errors.New("git rev-parse hung, then failed")
		}
		if failing {
			return "", errors.New("not a git repository")
		}
		return path, nil
	}
	reader, err := New(Config{
		SlotsPerRepository: 3, Repositories: []Repository{{Key: product, Path: product}}, SlotFolder: search, SlotPaths: slotPaths,
		Held: runs.held, Owners: runs, States: runs, Live: runs.live, Clock: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	reader.resolveTimeout = 50 * time.Millisecond
	searched := func() int { mu.Lock(); defer mu.Unlock(); return searches }
	if searched() != 0 {
		t.Fatal("New searched for a slot folder")
	}
	started := time.Now()
	if _, err := reader.Capacity(context.Background()); !errors.Is(err, ErrSlotsUnresolved) || time.Since(started) > time.Second || searched() != 1 || runs.listed != 0 {
		t.Fatalf("a hung search = %v after %s (%d searches, %d counts)", err, time.Since(started), searched(), runs.listed)
	}
	now = now.Add(CacheFor)
	started = time.Now()
	if _, err := reader.Capacity(context.Background()); !errors.Is(err, ErrSlotsUnresolved) || time.Since(started) > 25*time.Millisecond || searched() != 1 {
		t.Fatalf("while the hung search runs = %v after %s (%d searches)", err, time.Since(started), searched())
	}
	// The hung search ends, failing: the next count sees it and tries again, and that search fails too.
	close(release)
	for deadline := time.Now().Add(5 * time.Second); len(reader.checkouts[0].resolving.done) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the released search did not end")
		}
	}
	now = now.Add(CacheFor)
	if _, err := reader.Capacity(context.Background()); !errors.Is(err, ErrSlotsUnresolved) || searched() != 2 {
		t.Fatalf("after a hung search and a failing one = %v (%d searches)", err, searched())
	}
	mu.Lock()
	fail = false
	mu.Unlock()
	now = now.Add(CacheFor)
	if answer, err := reader.Capacity(context.Background()); err != nil || answer.Slots.Local != 3 || answer.WaitingForSlot != 1 || searched() != 3 {
		t.Fatalf("once found = %+v, %v (%d searches)", answer, err, searched())
	}
	now = now.Add(CacheFor)
	if _, err := reader.Capacity(context.Background()); err != nil || searched() != 3 {
		t.Fatalf("a found folder is searched again: %v (%d searches)", err, searched())
	}
}

// An answer is kept for less than CacheFor: within it nothing is read again; at it the runs are counted again. A clock
// that went back counts again.
func TestCapacityKeepsAnAnswerForFiveSeconds(t *testing.T) {
	if CacheFor != 5*time.Second {
		t.Fatalf("CacheFor = %s", CacheFor)
	}
	now := start
	runs := newFakeRuns(map[string]*fakeRun{"new": run(product, history(minutesAgo(now, 1), ""), now)})
	queueCalls := 0
	queue := func() ([]Queued, int, error) { queueCalls++; return nil, 0, nil }
	reader := newTestReader(t, []string{product}, runs, queue, &now)
	first, err := reader.Capacity(context.Background())
	if err != nil || first.WaitingForSlot != 1 || runs.listed != 1 || runs.heldReads != 1 || queueCalls != 1 {
		t.Fatalf("first = %+v, %v (%d lists, %d lock reads, %d queue reads)", first, err, runs.listed, runs.heldReads, queueCalls)
	}
	runs.runs["second"] = &fakeRun{key: product, events: history(minutesAgo(now, 0), ""), slot: -1, pid: 2000}
	now = start.Add(CacheFor - time.Nanosecond)
	if kept, err := reader.Capacity(context.Background()); err != nil || kept.WaitingForSlot != 1 || runs.listed != 1 || runs.heldReads != 1 || queueCalls != 1 || len(runs.read) != 1 {
		t.Fatalf("within 5 s = %+v, %v (%d lists, %d reads)", kept, err, runs.listed, len(runs.read))
	}
	now = start.Add(CacheFor)
	counted, err := reader.Capacity(context.Background())
	if err != nil || counted.WaitingForSlot != 2 || counted.At != "2026-11-29T10:00:05Z" || runs.listed != 2 || runs.heldReads != 2 || queueCalls != 2 {
		t.Fatalf("at 5 s = %+v, %v (%d lists)", counted, err, runs.listed)
	}
	now = start
	if again, err := reader.Capacity(context.Background()); err != nil || again.At != "2026-11-29T10:00:00Z" || runs.listed != 3 {
		t.Fatalf("a clock that went back = %+v, %v (%d lists)", again, err, runs.listed)
	}
}

// The owners, the lock table and the queue's folder must be readable, and the lock table must answer every slot:
// otherwise there is no answer, never a guess.
func TestCapacityFailsClosedWithoutItsSources(t *testing.T) {
	now := start
	runs := newFakeRuns(map[string]*fakeRun{})
	runs.ownersErr = runtimecatalog.ErrIntegrity
	if _, err := newTestReader(t, []string{product}, runs, nil, &now).Capacity(context.Background()); !errors.Is(err, runtimecatalog.ErrIntegrity) {
		t.Fatalf("unreadable owners = %v", err)
	}
	lockTable := errors.New("lock table unreadable")
	runs = newFakeRuns(map[string]*fakeRun{})
	runs.heldErr = lockTable
	if _, err := newTestReader(t, []string{product}, runs, nil, &now).Capacity(context.Background()); !errors.Is(err, lockTable) {
		t.Fatalf("an unreadable lock table = %v", err)
	}
	runs = newFakeRuns(map[string]*fakeRun{})
	short, err := New(Config{
		SlotsPerRepository: 3, Repositories: []Repository{{Key: product, Path: product}}, SlotFolder: findFolder, SlotPaths: slotPaths,
		Held: func([]string) ([]Slot, error) { return []Slot{{}}, nil }, Owners: runs, States: runs, Live: runs.live,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := short.Capacity(context.Background()); err == nil {
		t.Fatal("a lock table answering one slot of three was answered")
	}
	queueDown := errors.New("queue folder unreadable")
	if _, err := newTestReader(t, []string{product}, runs, func() ([]Queued, int, error) { return nil, 0, queueDown }, &now).Capacity(context.Background()); !errors.Is(err, queueDown) {
		t.Fatalf("an unreadable queue = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	reader := newTestReader(t, []string{product}, runs, nil, &now)
	reader.gate <- struct{}{}
	if _, err := reader.Capacity(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("a request that ends while another counts = %v", err)
	}
	valid := Config{SlotsPerRepository: 3, Repositories: []Repository{{Key: product, Path: "/repository"}}, SlotFolder: findFolder, SlotPaths: slotPaths, Owners: runs, States: runs}
	for name, edit := range map[string]func(*Config){
		"no slots":        func(c *Config) { c.SlotsPerRepository = 0 },
		"nine slots":      func(c *Config) { c.SlotsPerRepository = 9 },
		"no repository":   func(c *Config) { c.Repositories = nil },
		"a path as key":   func(c *Config) { c.Repositories = []Repository{{Key: "/repository", Path: "/repository"}} },
		"no checkout":     func(c *Config) { c.Repositories = []Repository{{Key: product}} },
		"no slot folder":  func(c *Config) { c.SlotFolder = nil },
		"no slot paths":   func(c *Config) { c.SlotPaths = nil },
		"no owners":       func(c *Config) { c.Owners = nil },
		"no states":       func(c *Config) { c.States = nil },
		"65 repositories": func(c *Config) { c.Repositories = make([]Repository, serviceapi.MaxCapacityRepositories+1) },
	} {
		config := valid
		edit(&config)
		if _, err := New(config); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
	if _, err := New(valid); err != nil {
		t.Fatal(err)
	}
	var none *Reader
	if _, err := none.Capacity(context.Background()); err == nil {
		t.Fatal("a nil reader answered")
	}
}

// PR 3, with the builder pool: slots.builders is the slots of the builders not draining that ANY build may use, 0
// while dispatch is limited; builders.slots every registered builder's; waiting_for_builder the waiting builds a
// builder could take now that asked serve for one, with the oldest's wait; a run holding a builder slot never waits.
// PR 4: a resumed build asks for a builder too, and so does one whose builder was lost, at its own RECOVERY_REQUIRED
// (builder-recovery), until it is dispatched again; a run stopping at the RECOVERY_REQUIRED it recorded on its way out
// does not wait.
func TestWithTheBuilderPoolTheCapacityCountsBuildersAndTheBuildsTheyCouldTake(t *testing.T) {
	now := start
	ago := func(minutes int) time.Time { return now.Add(-time.Duration(minutes) * time.Minute) }
	runs := newFakeRuns(map[string]*fakeRun{
		"holder":          run(product, history(minutesAgo(now, 9, 8), "authority-validator", domain.StateAuthorityValidated), ago(9)).holding(0),
		"on-a-builder":    run(product, history(minutesAgo(now, 9, 8, 7, 6), "ralphex-adapter", domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing), ago(9)),
		"new-qa":          run(product, history(minutesAgo(now, 6), ""), ago(6)),
		"new-customer":    run(product, history(minutesAgo(now, 8), ""), ago(8)),
		"new-development": run(development, history(minutesAgo(now, 3), ""), ago(3)),
		"resumed-qa":      run(product, history(minutesAgo(now, 50, 49, 48, 47, 20), "resume-controller", domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing, domain.StateRecoveryRequired), ago(21)),
		"new-refused":     run(product, history(minutesAgo(now, 7), ""), ago(7)),
		"lost-qa":         run(product, history(minutesAgo(now, 30, 29, 28, 27, 4), "builder-recovery", domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing, domain.StateRecoveryRequired), ago(30)),
		"stopping-qa":     run(product, history(minutesAgo(now, 30, 29, 28, 27, 2), "ralphex-adapter", domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing, domain.StateRecoveryRequired), ago(30)),
	})
	eligible := map[string]bool{"new-qa": true, "new-development": true, "resumed-qa": true, "new-refused": true, "lost-qa": true, "stopping-qa": true}
	// new-refused could go, but serve refused it for good (not its owner): it asks no more, so it is not asking.
	pool := Builders{Registered: 3, Draining: 1, Slots: 6, Running: 1, Free: 3, Leased: map[string]bool{"on-a-builder": true},
		Asking: map[string]bool{"new-qa": true, "new-development": true, "resumed-qa": true, "new-customer": true, "lost-qa": true, "stopping-qa": true}}
	count := func(open int) serviceapi.CapacityV1 {
		t.Helper()
		pool.Open = open
		reader, err := New(Config{
			SlotsPerRepository: 3, Repositories: []Repository{{Key: product, Path: product}, {Key: development, Path: development}}, SlotFolder: findFolder,
			SlotPaths: slotPaths, Held: runs.held, Owners: runs, States: runs, Live: runs.live, Clock: func() time.Time { return now },
			Builders: func() Builders { return pool }, Eligible: func(runID string) bool { return eligible[runID] },
		})
		if err != nil {
			t.Fatal(err)
		}
		answer, err := reader.Capacity(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if err := serviceapi.ValidateCapacityV1(answer); err != nil {
			t.Fatalf("the answer does not check: %+v", answer)
		}
		return answer
	}
	// Limited (dispatch_tasks names QA's task): no builder slot for any build, every registered builder's in builders.
	limited := count(0)
	if limited.Slots.Builders != 0 || limited.Builders == nil || *limited.Builders != (serviceapi.CapacityBuildersV1{Registered: 3, Draining: 1, Slots: 6, Running: 1, Free: 3}) {
		t.Fatalf("limited: slots %+v builders %+v", limited.Slots, limited.Builders)
	}
	if limited.WaitingForSlot != 6 || *limited.WaitingForBuilder != 4 || *limited.OldestBuilderWaitSeconds != 20*60 || limited.Running != 1 {
		t.Fatalf("limited: waiting %d for a builder %d oldest %d running %d", limited.WaitingForSlot, *limited.WaitingForBuilder, *limited.OldestBuilderWaitSeconds, limited.Running)
	}
	for _, repository := range limited.Repositories {
		if want := map[string]int{product: 3, development: 1}[repository.Key]; *repository.WaitingForBuilder != want {
			t.Fatalf("repository %s waits %d for a builder, want %d", repository.Key, *repository.WaitingForBuilder, want)
		}
	}
	// Open (neither list names anything): the builders not draining's slots, the same as builders.slots without them.
	if open := count(4); open.Slots.Builders != 4 || open.Builders.Slots != 6 {
		t.Fatalf("open: slots %+v builders %+v", open.Slots, open.Builders)
	}
	pool.Draining, pool.Free = 0, 5
	if open := count(6); open.Slots.Builders != 6 || open.Builders.Slots != 6 {
		t.Fatalf("open, none draining: slots %+v builders %+v", open.Slots, open.Builders)
	}
	for _, runID := range runs.read {
		if runID == "on-a-builder" || runID == "holder" {
			t.Fatalf("a run holding a slot was read: %v", runs.read)
		}
	}
}
