package capacity

import (
	"context"
	"errors"
	"sort"
	"testing"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/domain"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/ledger"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/readmodel"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/recovery"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/serviceapi"
)

var start = time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)

// fakeRun is one registered run: its ledger, its owner's process and when its owner record was written, whether that
// process holds a run slot, and whether it lives or its ledger reads.
type fakeRun struct {
	events     []ledger.Event
	written    time.Time
	holds      bool
	dead       bool
	unreadable bool
	pid        int
}

// fakeRuns is the catalog's owners, the lock table and the ledgers. It counts the reads, and may answer each ledger
// read through onRead.
type fakeRuns struct {
	runs      map[string]*fakeRun
	others    int // slots held by processes that are not a run's owner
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
	return &fakeRuns{runs: runs}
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

func (f *fakeRuns) held() (int, map[int]bool, error) {
	f.heldReads++
	if f.heldErr != nil {
		return 0, nil, f.heldErr
	}
	held, holders := f.others, map[int]bool{}
	for _, run := range f.runs {
		if run.holds && !run.dead {
			held++
			holders[run.pid] = true
		}
	}
	return held, holders, nil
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
	return readmodel.Snapshot{Projection: readmodel.RunProjectionV1{RunID: runID, CurrentState: state}, Events: run.events}, nil
}

func (f *fakeRuns) live(lease runtimecatalog.ActiveOwnerLeaseV1) bool {
	return !f.runs[lease.RunID].dead
}

// history is a run's ledger: RUN_CREATED at the first time, then one transition per state at each next time, the last
// one by source.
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

func newTestReader(t *testing.T, slots int, runs *fakeRuns, queue Queue, now *time.Time) *Reader {
	t.Helper()
	reader, err := New(Config{LocalSlots: slots, Held: runs.held, Owners: runs, States: runs, Queue: queue, Live: runs.live, Clock: func() time.Time { return *now }})
	if err != nil {
		t.Fatal(err)
	}
	return reader
}

// The review's case: three slots and a burst of three new builds, each holding its slot while still in RUN_CREATED
// (waiting for the setup lease or checking its authority) or setting up. All three slots run; a fourth build waits.
func TestABurstOfNewBuildsHoldingTheirSlotsRuns(t *testing.T) {
	now := start
	runs := newFakeRuns(map[string]*fakeRun{
		"burst-1": {events: history(minutesAgo(now, 3), ""), holds: true, written: now.Add(-3 * time.Minute)},
		"burst-2": {events: history(minutesAgo(now, 3), ""), holds: true, written: now.Add(-3 * time.Minute)},
		"burst-3": {events: history(minutesAgo(now, 3, 1), "authority-validator", domain.StateAuthorityValidated), holds: true, written: now.Add(-3 * time.Minute)},
		"fourth":  {events: history(minutesAgo(now, 2), ""), written: now.Add(-2 * time.Minute)},
	})
	answer, err := newTestReader(t, 3, runs, nil, &now).Capacity(context.Background())
	want := serviceapi.CapacityV1{SchemaVersion: 1, At: "2026-11-29T10:00:00Z", Slots: serviceapi.CapacitySlotsV1{Local: 3}, Running: 3, WaitingForSlot: 1, OldestWaitSeconds: 120}
	if err != nil || answer != want {
		t.Fatalf("capacity = %+v, %v\nwant       %+v", answer, err, want)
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
	runs := newFakeRuns(map[string]*fakeRun{
		"implementing":      {events: history(minutesAgo(now, 40, 39, 38, 37), "ralphex-adapter", domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing), holds: true, written: ago(40)},
		"holder-unreadable": {unreadable: true, holds: true, written: ago(5)},
		"new":               {events: history(minutesAgo(now, 12), ""), written: ago(12)},
		"resumed-decision":  {events: history(minutesAgo(now, 90, 89, 88, 87, 60, 2), "resume-controller", domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing, domain.StateHumanDecisionRequired, domain.StateAuthorityValidated), written: ago(3)},
		"resumed-interrupt": {events: history(minutesAgo(now, 50, 49, 48, 47, 20), "resume-controller", domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing, domain.StateRecoveryRequired), written: ago(21)},
		"fresh-attempt":     {events: history(minutesAgo(now, 30, 29, 28, 27, 4), "ralphex-adapter", domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing, domain.StateRetrying), written: ago(30)},
		"builder-exited":    {events: history(minutesAgo(now, 30, 29, 28, 27), "ralphex-adapter", domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing), written: ago(30)},
		"exact-edit":        {events: history(minutesAgo(now, 2, 1), "authority-validator", domain.StateAuthorityValidated), written: ago(2)},
		"stopping":          {events: history(minutesAgo(now, 30, 29, 28, 27, 0), "ralphex-adapter", domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing, domain.StateRecoveryRequired), written: ago(30)},
		"interrupted":       {events: history(minutesAgo(now, 70, 69, 68, 67), "ralphex-adapter", domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing), dead: true, written: ago(70)},
		"dead-waiting":      {events: history(minutesAgo(now, 300), ""), dead: true, written: ago(300)},
		"accepting":         {events: history(minutesAgo(now, 9, 8, 7, 6, 5, 4), "ralphex-adapter", domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing, domain.StateImplementationCompleted, domain.StateBranchAcceptancePending), written: ago(9)},
		"paused":            {events: history(minutesAgo(now, 9, 8, 7, 6, 5), "ralphex-adapter", domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing, domain.StateHumanDecisionRequired), written: ago(9)},
		"failed":            {events: history(minutesAgo(now, 9, 8), "authority-validator", domain.StateFailed), written: ago(9)},
		"future-state":      {events: []ledger.Event{{EventType: "SOMETHING_NEW", Timestamp: now}}, written: ago(1)},
		"unreadable":        {unreadable: true, written: ago(1)},
	})
	queue := func() ([]Queued, int, error) {
		return []Queued{{RunID: "queued", Since: now.Add(-25 * time.Minute)}, {RunID: "new", Since: now.Add(-13 * time.Minute)}}, 1, nil
	}
	reader := newTestReader(t, 3, runs, queue, &now)
	answer, err := reader.Capacity(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := serviceapi.CapacityV1{
		SchemaVersion: 1, At: "2026-11-29T10:00:00Z", Slots: serviceapi.CapacitySlotsV1{Local: 3, Builders: 0},
		Running: 2, WaitingForSlot: 4, QueuedForCause: 1, OldestWaitSeconds: 25 * 60, Unknown: 3,
	}
	if answer != want {
		t.Fatalf("capacity = %+v\nwant       %+v", answer, want)
	}
	if err := serviceapi.ValidateCapacityV1(answer); err != nil {
		t.Fatal(err)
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

// A build resumed after a long stop waits from its resume, not from its stop: its ledger's RECOVERY_REQUIRED is three
// hours old, its new owner two minutes. A run its own builder adapter moved to RECOVERY_REQUIRED after its owner was
// installed is being stopped, and does not wait.
func TestAResumeAfterALongStopWaitsFromItsResume(t *testing.T) {
	now := start
	runs := newFakeRuns(map[string]*fakeRun{
		"resumed":  {events: history(minutesAgo(now, 200, 199, 198, 197, 180), "ralphex-adapter", domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing, domain.StateRecoveryRequired), written: now.Add(-2 * time.Minute)},
		"stopping": {events: history(minutesAgo(now, 60, 59, 58, 57, 0), "ralphex-adapter", domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing, domain.StateRecoveryRequired), written: now.Add(-time.Hour)},
	})
	answer, err := newTestReader(t, 3, runs, nil, &now).Capacity(context.Background())
	if err != nil || answer.WaitingForSlot != 1 || answer.OldestWaitSeconds != 120 {
		t.Fatalf("capacity = %+v, %v", answer, err)
	}
}

// Nothing running or waiting answers zeros, oldest_wait_seconds 0 included.
func TestCapacityWithNothingRunning(t *testing.T) {
	now := start
	runs := newFakeRuns(map[string]*fakeRun{"failed": {events: history(minutesAgo(now, 9, 8), "authority-validator", domain.StateFailed)}})
	answer, err := newTestReader(t, 3, runs, nil, &now).Capacity(context.Background())
	want := serviceapi.CapacityV1{SchemaVersion: 1, At: "2026-11-29T10:00:00Z", Slots: serviceapi.CapacitySlotsV1{Local: 3}}
	if err != nil || answer != want {
		t.Fatalf("capacity = %+v, %v", answer, err)
	}
}

// The review's probe: the request that asks is cancelled after the second of three ledger reads. The count goes on
// apart from it, counts all three, and its answer is kept and given to the next request.
func TestACancelledRequestNeitherCutsNorSpoilsTheCount(t *testing.T) {
	now := start
	runs := newFakeRuns(map[string]*fakeRun{
		"a": {events: history(minutesAgo(now, 3), "")},
		"b": {events: history(minutesAgo(now, 2), "")},
		"c": {events: history(minutesAgo(now, 1), "")},
	})
	request, cancel := context.WithCancel(context.Background())
	runs.onRead = func(ctx context.Context, reads int) error {
		if reads == 2 {
			cancel()
		}
		return ctx.Err()
	}
	reader := newTestReader(t, 3, runs, nil, &now)
	answer, err := reader.Capacity(request)
	if err != nil || answer.WaitingForSlot != 3 || answer.Unknown != 0 {
		t.Fatalf("a request cancelled during its count = %+v, %v", answer, err)
	}
	runs.onRead = nil
	if kept, err := reader.Capacity(context.Background()); err != nil || kept != answer || runs.listed != 1 {
		t.Fatalf("the next request = %+v, %v (%d counts)", kept, err, runs.listed)
	}
}

// A count that does not finish in its own time gives no answer and none is kept: never runs read so far and the rest
// counted unknown.
func TestACountThatRunsOutOfTimeIsNotKept(t *testing.T) {
	if CountTimeout != 10*time.Second {
		t.Fatalf("CountTimeout = %s", CountTimeout)
	}
	now := start
	runs := newFakeRuns(map[string]*fakeRun{
		"a": {events: history(minutesAgo(now, 3), "")},
		"b": {events: history(minutesAgo(now, 2), "")},
		"c": {events: history(minutesAgo(now, 1), "")},
	})
	runs.onRead = func(ctx context.Context, reads int) error {
		if reads == 2 {
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	reader := newTestReader(t, 3, runs, nil, &now)
	reader.countTimeout = 50 * time.Millisecond
	if answer, err := reader.Capacity(context.Background()); !errors.Is(err, context.DeadlineExceeded) || answer != (serviceapi.CapacityV1{}) {
		t.Fatalf("a count out of time = %+v, %v", answer, err)
	}
	runs.onRead = nil
	if answer, err := reader.Capacity(context.Background()); err != nil || answer.WaitingForSlot != 3 || answer.Unknown != 0 || runs.listed != 2 {
		t.Fatalf("the next count = %+v, %v (%d counts)", answer, err, runs.listed)
	}
}

// An answer is kept for less than CacheFor: within it nothing is read again; at it the runs are counted again. A count
// that fails is not kept, and a clock that went back counts again.
func TestCapacityKeepsAnAnswerForFiveSeconds(t *testing.T) {
	if CacheFor != 5*time.Second {
		t.Fatalf("CacheFor = %s", CacheFor)
	}
	now := start
	runs := newFakeRuns(map[string]*fakeRun{"new": {events: history(minutesAgo(now, 1), "")}})
	queueCalls := 0
	queue := func() ([]Queued, int, error) { queueCalls++; return nil, 0, nil }
	reader := newTestReader(t, 3, runs, queue, &now)
	first, err := reader.Capacity(context.Background())
	if err != nil || first.WaitingForSlot != 1 || runs.listed != 1 || runs.heldReads != 1 || queueCalls != 1 {
		t.Fatalf("first = %+v, %v (%d lists, %d lock reads, %d queue reads)", first, err, runs.listed, runs.heldReads, queueCalls)
	}
	runs.runs["second"] = &fakeRun{events: history(minutesAgo(now, 0), ""), pid: 2000}
	now = start.Add(CacheFor - time.Nanosecond)
	if kept, err := reader.Capacity(context.Background()); err != nil || kept != first || runs.listed != 1 || runs.heldReads != 1 || queueCalls != 1 || len(runs.read) != 1 {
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
	runs.ownersErr = runtimecatalog.ErrBusy
	now = start.Add(time.Minute)
	if _, err := reader.Capacity(context.Background()); !errors.Is(err, runtimecatalog.ErrBusy) {
		t.Fatalf("a busy catalog = %v", err)
	}
	runs.ownersErr = nil
	if answer, err := reader.Capacity(context.Background()); err != nil || answer.At != "2026-11-29T10:01:00Z" || runs.listed != 5 {
		t.Fatalf("after a failed count = %+v, %v (%d lists)", answer, err, runs.listed)
	}
}

// The owners, the lock table and the queue's folder must be readable, and the slots held no more than there are:
// otherwise there is no answer, never a guess.
func TestCapacityFailsClosedWithoutItsSources(t *testing.T) {
	now := start
	runs := newFakeRuns(map[string]*fakeRun{})
	runs.ownersErr = runtimecatalog.ErrIntegrity
	if _, err := newTestReader(t, 3, runs, nil, &now).Capacity(context.Background()); !errors.Is(err, runtimecatalog.ErrIntegrity) {
		t.Fatalf("unreadable owners = %v", err)
	}
	lockTable := errors.New("lock table unreadable")
	runs = newFakeRuns(map[string]*fakeRun{})
	runs.heldErr = lockTable
	if _, err := newTestReader(t, 3, runs, nil, &now).Capacity(context.Background()); !errors.Is(err, lockTable) {
		t.Fatalf("an unreadable lock table = %v", err)
	}
	runs = newFakeRuns(map[string]*fakeRun{})
	runs.others = 4
	if _, err := newTestReader(t, 3, runs, nil, &now).Capacity(context.Background()); err == nil {
		t.Fatal("four slots held of three was answered")
	}
	queueDown := errors.New("queue folder unreadable")
	runs = newFakeRuns(map[string]*fakeRun{})
	if _, err := newTestReader(t, 3, runs, func() ([]Queued, int, error) { return nil, 0, queueDown }, &now).Capacity(context.Background()); !errors.Is(err, queueDown) {
		t.Fatalf("an unreadable queue = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	reader := newTestReader(t, 3, runs, nil, &now)
	reader.gate <- struct{}{}
	if _, err := reader.Capacity(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("a request that ends while another counts = %v", err)
	}
	for _, config := range []Config{
		{LocalSlots: 0, Held: runs.held, Owners: runs, States: runs},
		{LocalSlots: serviceapi.MaxCapacityLocalSlots + 1, Held: runs.held, Owners: runs, States: runs},
		{LocalSlots: 1, Owners: runs, States: runs},
		{LocalSlots: 1, Held: runs.held, States: runs},
		{LocalSlots: 1, Held: runs.held, Owners: runs},
	} {
		if _, err := New(config); err == nil {
			t.Fatalf("config %+v was accepted", config)
		}
	}
	var none *Reader
	if _, err := none.Capacity(context.Background()); err == nil {
		t.Fatal("a nil reader answered")
	}
}
