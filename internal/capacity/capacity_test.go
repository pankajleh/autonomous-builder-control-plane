package capacity

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/domain"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/ledger"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/readmodel"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/serviceapi"
)

var start = time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)

// fakeRuns is the catalog's owners and their ledgers: each run's events, its owner live or dead, or its ledger
// unreadable. It counts the reads.
type fakeRuns struct {
	events     map[string][]ledger.Event
	dead       map[string]bool
	unreadable map[string]bool
	ownersErr  error
	listed     int
	read       []string
}

func (f *fakeRuns) OwnerLeases() ([]runtimecatalog.ActiveOwnerLeaseV1, error) {
	f.listed++
	if f.ownersErr != nil {
		return nil, f.ownersErr
	}
	var leases []runtimecatalog.ActiveOwnerLeaseV1
	for runID := range f.events {
		leases = append(leases, runtimecatalog.ActiveOwnerLeaseV1{RunID: runID})
	}
	for runID := range f.unreadable {
		leases = append(leases, runtimecatalog.ActiveOwnerLeaseV1{RunID: runID})
	}
	return leases, nil
}

func (f *fakeRuns) Snapshot(_ context.Context, runID string) (readmodel.Snapshot, error) {
	f.read = append(f.read, runID)
	if f.unreadable[runID] {
		return readmodel.Snapshot{}, serviceapi.ErrProjectionIntegrity
	}
	events := f.events[runID]
	state := ""
	for _, event := range events {
		if event.StateTo != "" {
			state = string(event.StateTo)
		} else if state == "" {
			state = event.EventType
		}
	}
	return readmodel.Snapshot{Projection: readmodel.RunProjectionV1{RunID: runID, CurrentState: state}, Events: events}, nil
}

func (f *fakeRuns) live(lease runtimecatalog.ActiveOwnerLeaseV1) bool { return !f.dead[lease.RunID] }

// history is a run's ledger: RUN_CREATED at the first time, then one transition per state at each next time.
func history(at []time.Time, states ...domain.State) []ledger.Event {
	events := []ledger.Event{{EventType: string(domain.StateRunCreated), Timestamp: at[0]}}
	from := domain.StateRunCreated
	for index, to := range states {
		events = append(events, ledger.Event{EventType: "STATE_TRANSITION", StateFrom: from, StateTo: to, Timestamp: at[index+1]})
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

func newTestReader(t *testing.T, runs *fakeRuns, queue Queue, now *time.Time) *Reader {
	t.Helper()
	reader, err := New(Config{LocalSlots: 3, Owners: runs, States: runs, Queue: queue, Live: runs.live, Clock: func() time.Time { return *now }})
	if err != nil {
		t.Fatal(err)
	}
	return reader
}

// The counts: a builder running and a new build setting up with its slot are running; a new build, a resumed one and a
// fresh attempt wait; a dead owner's run, a finished one, a paused one and an ended one are neither; an unreadable
// ledger and a state this binary does not know are unknown; a queued admission is queued, unless its run registered.
func TestCapacityCountsRunningWaitingQueuedAndUnknown(t *testing.T) {
	now := start
	runs := &fakeRuns{
		events: map[string][]ledger.Event{
			"implementing":      history(minutesAgo(now, 40, 39, 38, 37), domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing),
			"starting":          history(minutesAgo(now, 3, 2, 1), domain.StateAuthorityValidated, domain.StateExecutionStarting),
			"setting-up":        history(minutesAgo(now, 5, 1), domain.StateAuthorityValidated),
			"new":               history(minutesAgo(now, 12)),
			"resumed-decision":  history(minutesAgo(now, 90, 89, 88, 87, 60, 2), domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing, domain.StateHumanDecisionRequired, domain.StateAuthorityValidated),
			"resumed-interrupt": history(minutesAgo(now, 50, 49, 48, 47, 20), domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing, domain.StateRecoveryRequired),
			"fresh-attempt":     history(minutesAgo(now, 30, 29, 28, 27, 4), domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing, domain.StateRetrying),
			"interrupted":       history(minutesAgo(now, 70, 69, 68, 67), domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing),
			"dead-waiting":      history(minutesAgo(now, 300)),
			"accepting":         history(minutesAgo(now, 9, 8, 7, 6, 5, 4), domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing, domain.StateImplementationCompleted, domain.StateBranchAcceptancePending),
			"paused":            history(minutesAgo(now, 9, 8, 7, 6, 5), domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing, domain.StateHumanDecisionRequired),
			"failed":            history(minutesAgo(now, 9, 8), domain.StateFailed),
			"future-state":      {{EventType: "SOMETHING_NEW", Timestamp: now}},
		},
		dead:       map[string]bool{"interrupted": true, "dead-waiting": true},
		unreadable: map[string]bool{"unreadable": true},
	}
	queue := func() ([]Queued, int, error) {
		return []Queued{{RunID: "queued", Since: now.Add(-25 * time.Minute)}, {RunID: "new", Since: now.Add(-13 * time.Minute)}}, 1, nil
	}
	reader := newTestReader(t, runs, queue, &now)
	answer, err := reader.Capacity(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := serviceapi.CapacityV1{
		SchemaVersion: 1, At: "2026-11-29T10:00:00Z", Slots: serviceapi.CapacitySlotsV1{Local: 3, Builders: 0},
		Running: 3, WaitingForSlot: 4, QueuedForCause: 1, OldestWaitSeconds: 25 * 60, Unknown: 3,
	}
	if answer != want {
		t.Fatalf("capacity = %+v\nwant       %+v", answer, want)
	}
	if err := serviceapi.ValidateCapacityV1(answer); err != nil {
		t.Fatal(err)
	}
	for _, runID := range runs.read {
		if runID == "interrupted" || runID == "dead-waiting" {
			t.Fatalf("the ledger of a run whose owner is gone was read: %v", runs.read)
		}
	}
	if len(runs.read) != 12 {
		t.Fatalf("read %d ledgers, want the 12 live runs': %v", len(runs.read), runs.read)
	}

	// Without the queued admission, the oldest wait is the resumed build's: 20 minutes in RECOVERY_REQUIRED.
	now = now.Add(CacheFor)
	reader.queue = nil
	if answer, err := reader.Capacity(context.Background()); err != nil || answer.OldestWaitSeconds != 20*60+5 || answer.QueuedForCause != 0 || answer.Unknown != 2 {
		t.Fatalf("without the queue = %+v, %v", answer, err)
	}
}

// Nothing running or waiting answers zeros, oldest_wait_seconds 0 included.
func TestCapacityWithNothingRunning(t *testing.T) {
	now := start
	runs := &fakeRuns{events: map[string][]ledger.Event{"failed": history(minutesAgo(now, 9, 8), domain.StateFailed)}}
	answer, err := newTestReader(t, runs, nil, &now).Capacity(context.Background())
	want := serviceapi.CapacityV1{SchemaVersion: 1, At: "2026-11-29T10:00:00Z", Slots: serviceapi.CapacitySlotsV1{Local: 3}}
	if err != nil || answer != want {
		t.Fatalf("capacity = %+v, %v", answer, err)
	}
}

// An answer is kept for less than CacheFor: within it nothing is read again; at it the runs are counted again. A count
// that fails is not kept, and a clock that went back counts again.
func TestCapacityKeepsAnAnswerForFiveSeconds(t *testing.T) {
	if CacheFor != 5*time.Second {
		t.Fatalf("CacheFor = %s", CacheFor)
	}
	now := start
	runs := &fakeRuns{events: map[string][]ledger.Event{"new": history(minutesAgo(now, 1))}}
	queueCalls := 0
	queue := func() ([]Queued, int, error) { queueCalls++; return nil, 0, nil }
	reader := newTestReader(t, runs, queue, &now)
	first, err := reader.Capacity(context.Background())
	if err != nil || first.WaitingForSlot != 1 || runs.listed != 1 || queueCalls != 1 {
		t.Fatalf("first = %+v, %v (%d lists, %d queue reads)", first, err, runs.listed, queueCalls)
	}
	runs.events["second"] = history(minutesAgo(now, 0))
	now = start.Add(CacheFor - time.Nanosecond)
	if kept, err := reader.Capacity(context.Background()); err != nil || kept != first || runs.listed != 1 || queueCalls != 1 || len(runs.read) != 1 {
		t.Fatalf("within 5 s = %+v, %v (%d lists, %d reads)", kept, err, runs.listed, len(runs.read))
	}
	now = start.Add(CacheFor)
	counted, err := reader.Capacity(context.Background())
	if err != nil || counted.WaitingForSlot != 2 || counted.At != "2026-11-29T10:00:05Z" || runs.listed != 2 || queueCalls != 2 {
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

// The owners and the queue's folder must be readable: without them there is no answer, never a guess of zero.
func TestCapacityFailsClosedWithoutItsSources(t *testing.T) {
	now := start
	runs := &fakeRuns{ownersErr: runtimecatalog.ErrIntegrity}
	if _, err := newTestReader(t, runs, nil, &now).Capacity(context.Background()); !errors.Is(err, runtimecatalog.ErrIntegrity) {
		t.Fatalf("unreadable owners = %v", err)
	}
	queueDown := errors.New("queue folder unreadable")
	runs = &fakeRuns{events: map[string][]ledger.Event{}}
	if _, err := newTestReader(t, runs, func() ([]Queued, int, error) { return nil, 0, queueDown }, &now).Capacity(context.Background()); !errors.Is(err, queueDown) {
		t.Fatalf("an unreadable queue = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	reader := newTestReader(t, runs, nil, &now)
	reader.gate <- struct{}{}
	if _, err := reader.Capacity(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("a request that ends while another counts = %v", err)
	}
	for _, config := range []Config{
		{LocalSlots: 0, Owners: runs, States: runs},
		{LocalSlots: 9, Owners: runs, States: runs},
		{LocalSlots: 1, States: runs},
		{LocalSlots: 1, Owners: runs},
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
