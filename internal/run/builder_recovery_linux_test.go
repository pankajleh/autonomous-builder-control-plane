//go:build linux

package run_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/authority"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builder"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderpool"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/domain"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/ledger"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/ralphex"
	runctl "github.com/pankajleh/autonomous-builder-control-plane/internal/run"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/supervisor"
)

// Builder pool PR 4 (docs/plans/builder-pool-protocol.md §13): a lost builder, a Spot notice, a restart of serve and a
// run paused for a person each go on, in the same abcp run or its resume, from the run's branch as df-live-1 holds it
// and its mirrored progress.

// resumingEngine keeps the pinned Ralphex's rules, as freshEngine does: it refuses to start while the branch's worktree
// is there, adds it from the branch when the branch exists (a start that goes on with the run), copies the plan into it
// and commits it. A first start commits one and writes its progress, then ends with first; a start that goes on checks
// that the first's commit and progress are there, then commits two and succeeds.
func resumingEngine(first string) string {
	return `
branch=
plan=
while [ "$#" -gt 0 ]; do
	case "$1" in
		--branch) branch=$2; shift 2 ;;
		--*) shift ;;
		*) plan=$1; shift ;;
	esac
done
[ -n "$branch" ] || exit 20
[ -r "$plan" ] || exit 21
root=$(git rev-parse --show-toplevel) || exit 24
rel=${plan#"$root"/}
worktree="$root/.ralphex/worktrees/$branch"
progress="$root/.ralphex/progress/progress-plan.txt"
if [ -e "$worktree" ]; then
	echo "error: create worktree: worktree already exists at $worktree" >&2
	exit 1
fi
mkdir -p "$root/.ralphex/worktrees" "$root/.ralphex/progress"
resumed=
if git rev-parse --verify -q "refs/heads/$branch" > /dev/null; then
	resumed=1
	git worktree add -q "$worktree" "$branch" || exit 26
else
	git worktree add -q -b "$branch" "$worktree" HEAD || exit 26
fi
mkdir -p "$worktree/$(dirname "$rel")" || exit 27
cp "$plan" "$worktree/$rel" || exit 28
cd "$worktree" || exit 29
commit() { git -c user.name=E -c user.email=e@example.test commit -qm "$1"; }
git add "$rel" && commit 'add execution plan' || exit 32
if [ -z "$resumed" ]; then
	printf '# Ralphex progress plan.md\nstarted\n' >> "$progress"
	echo one > one.txt && git add one.txt && commit 'build: one' || exit 33
	printf 'task 1 done\n' >> "$progress"
	` + first + `
fi
grep -q 'task 1 done' "$progress" || { echo 'the progress did not come with the run' >&2; exit 40; }
git log --format=%s | grep -q 'build: one' || { echo 'the branch did not come with the run' >&2; exit 41; }
printf 'resumed\n' >> "$progress"
echo two > two.txt && git add two.txt && commit 'build: two' || exit 34
printf 'task 2 done\n' >> "$progress"
`
}

// recoverable makes a fixture's run one whose profile allows a fresh attempt, as every live template does, with time for
// its builders to go and come.
func recoverable(m *authority.Manifest) {
	m.Ralphex.SourceSHA, m.Ralphex.FreshAttempts, m.Ralphex.Timeout = ralphex.TaskPromptSourceSHA, 1, "1m"
}

// writeNotice writes root's helper's notice file for a builder whose user is uid, whole (beside it, then renamed).
func writeNotice(t *testing.T, runtime, kind string, actionAt time.Time, uid int) {
	t.Helper()
	temp := filepath.Join(runtime, ".notice.json")
	writePrivate(t, temp, `{"kind":"`+kind+`","action_at":"`+actionAt.UTC().Format(time.RFC3339)+`"}`, 0o644)
	os.Chown(temp, uid, uid)
	if err := os.Rename(temp, filepath.Join(runtime, "notice.json")); err != nil {
		t.Fatal(err)
	}
}

// transitions answers the run's transitions, in order.
func transitions(events []ledger.Event) []ledger.Event {
	var out []ledger.Event
	for _, event := range events {
		if event.StateTo != "" && event.StateFrom != "" {
			out = append(out, event)
		}
	}
	return out
}

// startsOf answers the run's EXECUTION_STARTING transitions.
func startsOf(events []ledger.Event) []ledger.Event {
	var out []ledger.Event
	for _, event := range transitions(events) {
		if event.StateTo == domain.StateExecutionStarting {
			out = append(out, event)
		}
	}
	return out
}

func runsOn(event ledger.Event) map[string]any {
	isolation, _ := event.Payload["isolation"].(map[string]any)
	on, _ := isolation["runs_on"].(map[string]any)
	return on
}

// implementingAgain waits until the run implements for the n-th time.
func implementingAgain(t *testing.T, f *runctl.DispatchFixture, p *pool, n int) {
	t.Helper()
	waitFor(t, func() bool {
		count := 0
		for _, event := range transitions(f.Events(t)) {
			if event.StateTo == domain.StateImplementing {
				count++
			}
		}
		return count >= n
	}, p.serveLog.String)
}

// broughtBack waits until the product repository's run branch holds a commit of subject.
func broughtBack(t *testing.T, f *runctl.DispatchFixture, p *pool, subject string) {
	t.Helper()
	waitFor(t, func() bool {
		out, _ := exec.Command("git", "-C", f.Repository(), "log", "--format=%s", "refs/heads/abcp/run-fixture").Output()
		return strings.Contains(string(out), subject)
	}, p.serveLog.String)
}

// gapWatch records each builder's state file at each lease's first Prepare: what root's helper reads between a
// reservation and its dispatch.
type gapWatch struct {
	inner builderproto.Dispatcher
	p     *pool
	t     *testing.T
	mu    sync.Mutex
	seen  []map[string]int
}

func (g *gapWatch) NoteRecovery(ctx context.Context, recovery builderproto.Recovery) {
	g.inner.(builderproto.RecoveryNoter).NoteRecovery(ctx, recovery)
}

func (g *gapWatch) Reserve(ctx context.Context, reserve builderproto.Reserve) (builderproto.Lease, error) {
	lease, err := g.inner.Reserve(ctx, reserve)
	if err != nil {
		return nil, err
	}
	return &preparingLease{Lease: lease, before: func() {
		seen := map[string]int{}
		for _, b := range g.p.started {
			if _, err := os.Stat(filepath.Join(b.runtime, "state.json")); err == nil {
				seen[b.instance] = b.stateOf(g.t).Dispatches
			}
		}
		g.mu.Lock()
		g.seen = append(g.seen, seen)
		g.mu.Unlock()
	}}, nil
}

const secondBuilder = "i-0fedcba9876543210"

// A builder lost mid-command: the run records the interruption as R6 records one, IMPLEMENTING -> RECOVERY_REQUIRED
// (BUILDER_LOST, its own source), waits there as a run waiting for a builder while it asks, and goes on, in the same
// abcp run, on the next builder: from the commit df-live-1 applied and its progress, which goes on growing in place.
// The new builder's scale-in protection is on from its reservation, before the dispatch arrives.
func TestALostBuilderRecoversOnAnotherBuilderFromTheBranchAndProgressThatCameBack(t *testing.T) {
	f := runctl.NewDispatchFixture(t, "", engineScript(resumingEngine("echo waiting; exec sleep 60")), recoverable)
	// Every builder of the test's process starts before the run makes its folder in the builds root they share. The
	// second has one slot, which another run's reservation holds until the first builder is lost, and the first holds
	// another such reservation, so the run's goes to the first.
	p := startPool(t, f)
	second := p.addBuilder(t, f, secondBuilder, func(c *builder.Config) { c.Slots = 1 })
	other, err := builderpool.NewClient(p.socket, strings.Repeat("1", 64))
	if err != nil {
		t.Fatal(err)
	}
	hold := func(runID string) builderproto.Lease {
		lease, err := other.Reserve(context.Background(), builderproto.Reserve{RunID: runID, Lane: "codex-api", RepositoryIdentityDigest: strings.Repeat("2", 64)})
		if err != nil {
			t.Fatal(err)
		}
		return lease
	}
	hold("run-other-1")
	release := runctl.HoldRunSlots(t, f.Repository())
	defer release()
	watch := &gapWatch{inner: p.reserves, p: p, t: t}
	runner := f.Runner(t)
	if err := runner.SetBuilderDispatch(watch); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var result runctl.Result
	var runErr error
	go func() {
		defer close(done)
		result, runErr = runner.Run(context.Background())
	}()
	implementingAgain(t, f, p, 1)
	broughtBack(t, f, p, "build: one")
	progress := filepath.Join(f.Wall.RunFolder(f.RunID()), "repo", ".ralphex", "progress", "progress-plan.txt")
	waitFor(t, func() bool {
		data, _ := os.ReadFile(progress)
		return strings.Contains(string(data), "task 1 done")
	}, p.serveLog.String)
	identity := fileInode(progress)
	busy := hold("run-other-2")
	if busy.Reserved().InstanceID != secondBuilder {
		t.Fatalf("the second builder's slot was not the one held: %+v", busy.Reserved())
	}
	// The builder goes.
	p.builder()
	// The run waits to be dispatched again: at its own RECOVERY_REQUIRED, asking serve, so Stream B's scale-out sees it.
	waitFor(t, func() bool { return p.server.Capacity().Asking[f.RunID()] }, func() string {
		var words []string
		for _, event := range transitions(f.Events(t)) {
			words = append(words, string(event.StateTo)+" "+event.Source+" "+fmt.Sprint(event.Payload["reason"], event.Payload["interruption"]))
		}
		return p.serveLog.String() + strings.Join(words, "\n")
	})
	last := lastTransition(t, f.Events(t))
	if last.StateTo != domain.StateRecoveryRequired || last.Source != runctl.RecoverySource || last.Payload["interruption"] != runctl.InterruptionBuilderLost ||
		last.Payload["recovery"] != runctl.RecoveryResume || last.Payload["builder_losses"] != float64(1) || last.Payload["next_attempt"] != float64(2) {
		t.Fatalf("the recovery = %s %s %v", last.StateTo, last.Source, last.Payload)
	}
	busy.Release(context.Background())
	<-done
	if runErr != nil || !result.Accepted() {
		stderr, _ := os.ReadFile(result.Ralphex.StderrRef.URI)
		t.Fatalf("the recovered run = %s %q %v\n%s\nserve:\n%s", result.State, result.FailureReason, runErr, stderr, p.serveLog)
	}
	starts := startsOf(f.Events(t))
	if len(starts) != 2 || runsOn(starts[0])["instance_id"] != "i-0123456789abcdef0" || runsOn(starts[1])["instance_id"] != secondBuilder ||
		starts[1].StateFrom != domain.StateRecoveryRequired || starts[1].Payload[runctl.RecoveryOfKey] != runctl.InterruptionBuilderLost ||
		starts[1].Payload["attempt"] != float64(2) || starts[1].Payload["resume_after"] != "INTERRUPTED" {
		t.Fatalf("the starts = %v", starts)
	}
	// The second builder started from the commit df-live-1 applied, and its work came back on top of it.
	log := runGitOut(t, f.Repository(), "log", "--format=%s", "refs/heads/abcp/run-fixture")
	if !strings.HasPrefix(log, "build: two\nadd execution plan\nbuild: one\nadd execution plan") {
		t.Fatalf("the product repository's branch:\n%s", log)
	}
	if head := runctl.InterruptionOf(f.Events(t)); head.BuilderLosses != 1 || head.Resumed {
		t.Fatalf("the ledger's interruption = %+v", head)
	}
	if data, _ := os.ReadFile(progress); string(data) != "# Ralphex progress plan.md\nstarted\ntask 1 done\nresumed\ntask 2 done\n" || fileInode(progress) != identity {
		t.Fatalf("the mirrored progress = %q (identity kept: %t)", data, fileInode(progress) == identity)
	}
	if got := strings.Count(p.serveLog.String(), "abcp builder pool recovery starting run="+f.RunID()+" reason=builder_lost attempt=2 losses=1 of 2"); got != 1 {
		t.Fatalf("the recovery line %d times:\n%s", got, p.serveLog)
	}
	// Scale-in protection on the second builder from its reservation, before its dispatch arrived.
	watch.mu.Lock()
	seen := append([]map[string]int(nil), watch.seen...)
	watch.mu.Unlock()
	if len(seen) != 2 || seen[1][secondBuilder] != 1 {
		t.Fatalf("the builders' state files at each lease's dispatch = %v", seen)
	}
	waitFor(t, func() bool { return second.stateOf(t).Dispatches == 0 }, p.serveLog.String)
}

// A second loss fails the run as builder_lost, as before PR 4: the first starts the attempt again on the next builder.
func TestASecondLostBuilderFailsTheRunAsBuilderLost(t *testing.T) {
	f := runctl.NewDispatchFixture(t, "", engineScript("echo ready; exec sleep 60"), recoverable)
	p := startPool(t, f)
	second := p.addBuilder(t, f, secondBuilder, nil)
	release := runctl.HoldRunSlots(t, f.Repository())
	defer release()
	done := make(chan error, 1)
	var result runctl.Result
	go func() {
		var err error
		result, err = run(t, f, p, context.Background())
		done <- err
	}()
	implementingAgain(t, f, p, 1)
	p.builder()
	implementingAgain(t, f, p, 2)
	second.cancel()
	var err error
	select {
	case err = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the run did not end")
	}
	stop := lastTransition(t, f.Events(t))
	if !errors.Is(err, builderproto.ErrBuilderLost) || result.State != domain.StateFailed || stop.Payload["reason"] != runctl.ReasonBuilderLost {
		t.Fatalf("result %s %v, stop %v", result.State, err, stop.Payload)
	}
	recoveries := 0
	for _, event := range transitions(f.Events(t)) {
		if event.StateTo == domain.StateRecoveryRequired {
			recoveries++
		}
	}
	if recoveries != 1 || strings.Count(p.serveLog.String(), "abcp builder pool recovery starting run=") != 1 {
		t.Fatalf("%d recoveries:\n%s", recoveries, p.serveLog)
	}
}

// Spot's notice: the builder stops the engine as a cancel does, once its last bundle and the progress have come back
// (its periodic fetch-back is off here, so all of it comes in that last pass), and its exit says it moved. The run goes
// on on the next builder with nothing lost, and the move is not counted as a loss. The draining builder's count of
// dispatches comes down to 0, and it says it drained.
func TestASpotNoticeMovesTheRunningDispatchWithNothingLost(t *testing.T) {
	f := runctl.NewDispatchFixture(t, "", engineScript(resumingEngine("echo waiting; exec sleep 60")), recoverable)
	p := startServe(t, f, nil)
	first := p.addBuilder(t, f, "i-0123456789abcdef0", func(c *builder.Config) {
		c.Timing.FetchEvery, c.Timing.ReportEvery = time.Hour, time.Hour
	})
	p.addBuilder(t, f, secondBuilder, nil)
	release := runctl.HoldRunSlots(t, f.Repository())
	defer release()
	done := make(chan struct{})
	var result runctl.Result
	var runErr error
	go func() {
		defer close(done)
		result, runErr = run(t, f, p, context.Background())
	}()
	implementingAgain(t, f, p, 1)
	onBuilder := filepath.Join(first.builds, f.RunID(), "repo", ".ralphex", "progress", "progress-plan.txt")
	waitFor(t, func() bool {
		data, _ := os.ReadFile(onBuilder)
		return strings.Contains(string(data), "task 1 done")
	}, first.log.String)
	if out, _ := exec.Command("git", "-C", f.Repository(), "log", "--format=%s", "refs/heads/abcp/run-fixture").Output(); strings.Contains(string(out), "build: one") {
		t.Fatal("the commit came back before the notice: the test shows nothing")
	}
	writeNotice(t, first.runtime, "spot_interruption", time.Now().Add(2*time.Minute), os.Getuid())
	<-done
	if runErr != nil || !result.Accepted() {
		stderr, _ := os.ReadFile(result.Ralphex.StderrRef.URI)
		t.Fatalf("the moved run = %s %q %v\n%s\nserve:\n%s\nbuilder:\n%s", result.State, result.FailureReason, runErr, stderr, p.serveLog, first.log)
	}
	var moved ledger.Event
	for _, event := range transitions(f.Events(t)) {
		if event.StateTo == domain.StateRecoveryRequired {
			moved = event
		}
	}
	if moved.Source != runctl.RecoverySource || moved.Payload["interruption"] != runctl.InterruptionBuilderMoved || moved.Payload["builder_losses"] != float64(0) {
		t.Fatalf("the move = %s %v", moved.Source, moved.Payload)
	}
	starts := startsOf(f.Events(t))
	if len(starts) != 2 || runsOn(starts[1])["instance_id"] != secondBuilder || starts[1].Payload[runctl.RecoveryOfKey] != runctl.InterruptionBuilderMoved {
		t.Fatalf("the starts = %v", starts)
	}
	// Nothing lost: the commit and the progress the engine had when the notice came went on with the run.
	if log := runGitOut(t, f.Repository(), "log", "--format=%s", "refs/heads/abcp/run-fixture"); !strings.HasPrefix(log, "build: two\nadd execution plan\nbuild: one") {
		t.Fatalf("the product repository's branch:\n%s", log)
	}
	if facts := runctl.InterruptionOf(f.Events(t)); facts.BuilderLosses != 0 {
		t.Fatalf("a move counted as a loss: %+v", facts)
	}
	for line, want := range map[string]int{
		"abcp builder pool dispatch moved run=" + f.RunID() + " instance=i-0123456789abcdef0 slot=0 reason=spot_interruption": 1,
		"abcp builder pool recovery starting run=" + f.RunID() + " reason=draining attempt=2 losses=0 of 2":                   1,
	} {
		if got := strings.Count(p.serveLog.String(), line); got != want {
			t.Fatalf("%q %d times:\n%s", line, got, p.serveLog)
		}
	}
	waitFor(t, func() bool { return strings.Contains(first.log.String(), "abcp builder drained") }, first.log.String)
	if got := strings.Count(first.log.String(), "moving run="+f.RunID()+" reason=spot_interruption"); got != 1 {
		t.Fatalf("the move logged %d times:\n%s", got, first.log)
	}
	if state := first.stateOf(t); !state.Draining || state.Dispatches != 0 {
		t.Fatalf("the drained builder's state = %+v", state)
	}
}

// R6 on a builder (PR 4): abcp run sent SIGTERM while its engine runs on a builder stops at RECOVERY_REQUIRED, not
// CANCELLED, and its resume (abcp run --resume-interrupted) is dispatched afresh, from the branch and progress that came
// back.
func TestASigtermedRunOnABuilderStopsAtRecoveryRequiredAndItsResumeIsDispatched(t *testing.T) {
	f := runctl.NewDispatchFixture(t, "", engineScript(resumingEngine("echo waiting; exec sleep 60")), recoverable)
	p := startPool(t, f)
	release := runctl.HoldRunSlots(t, f.Repository())
	defer release()
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	done := make(chan runctl.Result, 1)
	go func() {
		result, _ := run(t, f, p, ctx)
		done <- result
	}()
	implementingAgain(t, f, p, 1)
	broughtBack(t, f, p, "build: one")
	cancel(runctl.NewSignalCause(syscall.SIGTERM))
	var stopped runctl.Result
	select {
	case stopped = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the run did not stop")
	}
	stop := lastTransition(t, f.Events(t))
	if stopped.State != domain.StateRecoveryRequired || stop.StateTo != domain.StateRecoveryRequired || stop.Payload["interruption"] != runctl.InterruptionSIGTERM ||
		stop.Payload["recovery"] != runctl.RecoveryResume {
		t.Fatalf("the interrupted run = %s, stop %s %v", stopped.State, stop.StateTo, stop.Payload)
	}
	waitFor(t, func() bool { return p.server.Builders()[0].Used == 0 }, p.serveLog.String)
	resumer := f.Runner(t)
	if err := resumer.SetBuilderDispatch(p.reserves); err != nil {
		t.Fatal(err)
	}
	result, err := resumer.RunResumeInterrupted(context.Background())
	if err != nil || !result.Accepted() {
		stderr, _ := os.ReadFile(result.Ralphex.StderrRef.URI)
		t.Fatalf("the resume = %s %q %v\n%s\nserve:\n%s", result.State, result.FailureReason, err, stderr, p.serveLog)
	}
	starts := startsOf(f.Events(t))
	head := runGitOut(t, f.Repository(), "rev-parse", "refs/heads/abcp/run-fixture~2")
	if len(starts) != 2 || runsOn(starts[1])["kind"] != "builder" || runsOn(starts[1])["resume_head"] != head || starts[1].Payload["resume_after"] != "INTERRUPTED" ||
		starts[1].Payload[runctl.RecoveryOfKey] != nil {
		t.Fatalf("the resume's start = %v (head %s)", starts, head)
	}
	if facts := runctl.InterruptionOf(f.Events(t)); !facts.Resumed {
		t.Fatalf("the resume is not the run's one resume: %+v", facts)
	}
}

// A planned ABCP restart while abcp run lives: serve says it stops on the run's relay, the builder loses serve and
// removes its folder at once (the dispatch again on that builder makes the folder new), the new serve's generation fences
// the old dispatch, and the run goes on, in the same abcp run, on the builder registered again with the new serve, from
// what came back. A planned restart never costs the run a loss (SERVE_STOPPING).
func TestARestartOfServeIsRecoveredOnTheNewGeneration(t *testing.T) {
	f := runctl.NewDispatchFixture(t, "", engineScript(resumingEngine("echo waiting; exec sleep 60")), recoverable)
	p := startPool(t, f)
	release := runctl.HoldRunSlots(t, f.Repository())
	defer release()
	done := make(chan struct{})
	var result runctl.Result
	var runErr error
	go func() {
		defer close(done)
		result, runErr = run(t, f, p, context.Background())
	}()
	implementingAgain(t, f, p, 1)
	broughtBack(t, f, p, "build: one")
	old := p.server.Generation()
	p.restartServe(t)
	<-done
	if runErr != nil || !result.Accepted() {
		stderr, _ := os.ReadFile(result.Ralphex.StderrRef.URI)
		t.Fatalf("the run after a restart = %s %q %v\n%s\nserve:\n%s\nbuilder:\n%s", result.State, result.FailureReason, runErr, stderr, p.serveLog, p.builderLog)
	}
	starts := startsOf(f.Events(t))
	epoch, _ := runsOn(starts[len(starts)-1])["epoch"].(float64)
	if len(starts) != 2 || starts[1].Payload[runctl.RecoveryOfKey] != runctl.InterruptionServeStopping || uint64(epoch)>>32 != p.server.Generation() || p.server.Generation() != old+1 {
		t.Fatalf("the starts = %v (generation %d, then %d)", starts, old, p.server.Generation())
	}
	if facts := runctl.InterruptionOf(f.Events(t)); facts.BuilderLosses != 0 {
		t.Fatalf("a planned restart counted as a loss: %+v", facts)
	}
	if !strings.Contains(p.builderLog.String(), "abcp builder connection lost reason=connection") {
		t.Fatalf("builder:\n%s", p.builderLog)
	}
}

// A run paused for a person gives its builder slot back once its branch and progress came back (serve says so once), so
// a paused run never holds a builder; its --resume is dispatched again, here to another builder, with a plan copy of its
// own, from the branch and progress that came back.
func TestAPausedRunGivesItsBuilderBackAndItsResumeIsDispatchedElsewhere(t *testing.T) {
	f := runctl.NewDispatchFixture(t, "", engineScript(resumingEngine("echo 'human decision required: authority is unavailable' >&2; exit 17")), func(m *authority.Manifest) {
		m.Ralphex.Timeout = "1m"
	})
	p := startPool(t, f)
	p.addBuilder(t, f, secondBuilder, nil)
	release := runctl.HoldRunSlots(t, f.Repository())
	defer release()
	paused, err := run(t, f, p, context.Background())
	if err != nil || paused.State != domain.StateHumanDecisionRequired {
		t.Fatalf("the run = %s %q %v\nserve:\n%s", paused.State, paused.FailureReason, err, p.serveLog)
	}
	if got := strings.Count(p.serveLog.String(), "abcp builder pool slot given back run="+f.RunID()+" instance=i-0123456789abcdef0 slot=0 reason=paused"); got != 1 {
		t.Fatalf("the paused run's slot given back %d times:\n%s", got, p.serveLog)
	}
	waitFor(t, func() bool { return p.server.Builders()[0].Used == 0 && !p.server.Capacity().Leased[f.RunID()] }, p.serveLog.String)
	if entries, _ := os.ReadDir(p.builds); len(entries) != 0 {
		t.Fatalf("the paused run's folder was left on the builder: %v", entries)
	}
	pausedHead := runGitOut(t, f.Repository(), "rev-parse", "refs/heads/abcp/run-fixture")
	progress := filepath.Join(f.Wall.RunFolder(f.RunID()), "repo", ".ralphex", "progress", "progress-plan.txt")
	identity := fileInode(progress)
	// Elsewhere: the first builder goes.
	p.builder()
	waitFor(t, func() bool { return len(p.server.Builders()) == 1 }, p.serveLog.String)
	f.RecordDecision(t, "proceed")
	resumer := f.Runner(t)
	if err := resumer.SetBuilderDispatch(p.reserves); err != nil {
		t.Fatal(err)
	}
	result, err := resumer.RunResume(context.Background())
	if err != nil || !result.Accepted() {
		stderr, _ := os.ReadFile(result.Ralphex.StderrRef.URI)
		t.Fatalf("the resume = %s %q %v\n%s\nserve:\n%s", result.State, result.FailureReason, err, stderr, p.serveLog)
	}
	starts := startsOf(f.Events(t))
	if len(starts) != 2 || runsOn(starts[1])["instance_id"] != secondBuilder || runsOn(starts[1])["resume_head"] != pausedHead {
		t.Fatalf("the resume's start = %v", starts)
	}
	if data, _ := os.ReadFile(progress); string(data) != "# Ralphex progress plan.md\nstarted\ntask 1 done\nresumed\ntask 2 done\n" || fileInode(progress) != identity {
		t.Fatalf("the mirrored progress = %q (identity kept: %t)", data, fileInode(progress) == identity)
	}
	// The resume's plan copy had a folder of its own, committed on the branch beside the first's.
	files := runGitOut(t, f.Repository(), "ls-tree", "-r", "--name-only", "refs/heads/abcp/run-fixture")
	if strings.Count(files, "abcp-ralphex-plan-") != 2 || !strings.Contains(files, "-resume-2/plan.md") {
		t.Fatalf("the branch's files:\n%s", files)
	}
}

// A lost builder's run goes on in a local slot when one is free, by the same rules as its first slot: in a local wall,
// from its local folder's repository brought to the branch that came back, and its progress goes on growing in place.
func TestALostBuilderRecoversInALocalSlotFromTheBranchAndProgressThatCameBack(t *testing.T) {
	bwrap := requireRealBwrap(t)
	t.Setenv("PATH", "/usr/bin:/bin")
	f := runctl.NewDispatchFixture(t, bwrap, engineScript(resumingEngine("echo waiting; exec sleep 60")), recoverable)
	p := startPool(t, f)
	release := runctl.HoldRunSlots(t, f.Repository())
	done := make(chan struct{})
	var result runctl.Result
	var runErr error
	go func() {
		defer close(done)
		result, runErr = run(t, f, p, context.Background())
	}()
	implementingAgain(t, f, p, 1)
	broughtBack(t, f, p, "build: one")
	progress := filepath.Join(f.Wall.RunFolder(f.RunID()), "repo", ".ralphex", "progress", "progress-plan.txt")
	waitFor(t, func() bool {
		data, _ := os.ReadFile(progress)
		return strings.Contains(string(data), "task 1 done")
	}, p.serveLog.String)
	identity := fileInode(progress)
	release()
	p.builder()
	<-done
	if runErr != nil || !result.Accepted() {
		stderr, _ := os.ReadFile(result.Ralphex.StderrRef.URI)
		t.Fatalf("the run recovered here = %s %q %v\n%s\nserve:\n%s", result.State, result.FailureReason, runErr, stderr, p.serveLog)
	}
	starts := startsOf(f.Events(t))
	if len(starts) != 2 || runsOn(starts[1]) != nil || starts[1].Payload[runctl.RecoveryOfKey] != runctl.InterruptionBuilderLost || p.reserves.count() != 1 {
		t.Fatalf("the starts = %v, %d reservations", starts, p.reserves.count())
	}
	if log := runGitOut(t, f.Repository(), "log", "--format=%s", "refs/heads/abcp/run-fixture"); !strings.HasPrefix(log, "build: two\nadd execution plan\nbuild: one") {
		t.Fatalf("the product repository's branch:\n%s", log)
	}
	if data, _ := os.ReadFile(progress); string(data) != "# Ralphex progress plan.md\nstarted\ntask 1 done\nresumed\ntask 2 done\n" || fileInode(progress) != identity {
		t.Fatalf("the progress = %q (identity kept: %t)", data, fileInode(progress) == identity)
	}
}

// stuckWorkspace never finishes making a run's folder: its builder is lost while it prepares.
type stuckWorkspace struct {
	doubleWorkspace
	preparing chan struct{}
	once      *sync.Once
}

func (s stuckWorkspace) Prepare(ctx context.Context, staged builder.Staged) ([]string, map[string]any, error) {
	s.once.Do(func() { close(s.preparing) })
	<-ctx.Done()
	return nil, nil, ctx.Err()
}

// A builder lost while it makes the run's folder, before anything ran there: the run takes another slot as for a
// builder that refused it, with nothing to record, and the loss counts toward the two that fail a run.
func TestABuilderLostWhileItPreparesIsReplacedAndCounted(t *testing.T) {
	f := runctl.NewDispatchFixture(t, "", engineScript(committingEngine), recoverable)
	p := startServe(t, f, nil)
	preparing := make(chan struct{})
	first := p.addBuilder(t, f, "i-0123456789abcdef0", func(c *builder.Config) {
		c.Workspace = stuckWorkspace{doubleWorkspace: c.Workspace.(doubleWorkspace), preparing: preparing, once: &sync.Once{}}
	})
	p.addBuilder(t, f, secondBuilder, nil)
	release := runctl.HoldRunSlots(t, f.Repository())
	defer release()
	done := make(chan struct{})
	var result runctl.Result
	var runErr error
	go func() {
		defer close(done)
		result, runErr = run(t, f, p, context.Background())
	}()
	<-preparing
	first.cancel()
	<-done
	if runErr != nil || !result.Accepted() {
		t.Fatalf("the run = %s %q %v\nserve:\n%s", result.State, result.FailureReason, runErr, p.serveLog)
	}
	for _, event := range transitions(f.Events(t)) {
		if event.StateTo == domain.StateRecoveryRequired {
			t.Fatalf("a loss before anything ran was recorded: %v", event.Payload)
		}
	}
	if starts := startsOf(f.Events(t)); len(starts) != 1 || runsOn(starts[0])["instance_id"] != secondBuilder {
		t.Fatalf("the starts = %v", starts)
	}
	if !strings.Contains(p.serveLog.String(), "abcp builder pool recovery starting run="+f.RunID()+" reason=builder_lost attempt=1 losses=1 of 2") {
		t.Fatalf("serve:\n%s", p.serveLog)
	}
}

// wrapDispatcher wraps the leases a dispatcher reserves: the n-th by wrap (n from 1), the others as they are.
type wrapDispatcher struct {
	inner builderproto.Dispatcher
	wrap  func(n int, lease builderproto.Lease) builderproto.Lease
	mu    sync.Mutex
	n     int
}

func (w *wrapDispatcher) NoteRecovery(ctx context.Context, recovery builderproto.Recovery) {
	if noter, ok := w.inner.(builderproto.RecoveryNoter); ok {
		noter.NoteRecovery(ctx, recovery)
	}
}

func (w *wrapDispatcher) Reserve(ctx context.Context, reserve builderproto.Reserve) (builderproto.Lease, error) {
	lease, err := w.inner.Reserve(ctx, reserve)
	if err != nil {
		return nil, err
	}
	w.mu.Lock()
	w.n++
	n := w.n
	w.mu.Unlock()
	return w.wrap(n, lease), nil
}

// losingLease is a lease whose builder is lost as the run is stopped: its command ends lost.
type losingLease struct{ builderproto.Lease }

func (l *losingLease) Run(ctx context.Context, command supervisor.Command) (supervisor.Result, error) {
	result, err := l.Lease.Run(ctx, command)
	if ctx.Err() != nil {
		err = errors.Join(err, builderproto.ErrBuilderLost)
	}
	return result, err
}

// endingLease is a lease whose relay ends without serve's word (serve gone) once end is closed: its command never
// starts.
type endingLease struct {
	builderproto.Lease
	end chan struct{}
}

func (l *endingLease) Run(ctx context.Context, command supervisor.Command) (supervisor.Result, error) {
	select {
	case <-l.end:
	case <-ctx.Done():
	}
	return supervisor.Result{ExitCode: -1}, fmt.Errorf("%w: %w", builderproto.ErrBuilderLost, builderproto.ErrRelayEnded)
}

// rewritingEngine commits, waits until the commit came back (the builder's brought-back mark), then moves the branch
// back past it, its rewrite guard bypassed, and works on.
const rewritingEngine = `
branch=
while [ "$#" -gt 0 ]; do case "$1" in --branch) branch=$2; shift 2 ;; *) shift ;; esac; done
root=$(git rev-parse --show-toplevel) || exit 24
git worktree add -q -b "$branch" "$root/.ralphex/worktrees/$branch" HEAD || exit 26
cd "$root/.ralphex/worktrees/$branch" || exit 27
echo one > one.txt && git add one.txt && git -c user.name=E -c user.email=e@example.test commit -qm 'build: one' || exit 28
mark="$root/.git/abcp-brought-back"
until [ "$(cat "$mark" 2>/dev/null)" = "$(git rev-parse HEAD)" ]; do sleep 0.1; done
git -c core.hooksPath=/dev/null update-ref "refs/heads/$branch" HEAD~1 || exit 29
echo rewritten
exec sleep 60
`

// Review of PR 4, finding 1: a branch rewritten on the builder is BRANCH_REWRITTEN, whatever else happened to the
// builder: a run stopped by SIGTERM whose builder is lost on the way out is never resumed with its rewrite.
func TestARewriteOnABuilderIsNeverResumed(t *testing.T) {
	f := runctl.NewDispatchFixture(t, "", engineScript(rewritingEngine), recoverable)
	p := startPool(t, f)
	release := runctl.HoldRunSlots(t, f.Repository())
	defer release()
	runner := f.Runner(t)
	runner.SetBuilderDispatch(&wrapDispatcher{inner: p.reserves, wrap: func(_ int, lease builderproto.Lease) builderproto.Lease { return &losingLease{lease} }})
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	done := make(chan runctl.Result, 1)
	go func() {
		result, _ := runner.Run(ctx)
		done <- result
	}()
	waitFor(t, func() bool { return strings.Contains(p.builderLog.String(), "refused: non_fast_forward") }, p.builderLog.String)
	cancel(runctl.NewSignalCause(syscall.SIGTERM))
	result := <-done
	stop := lastTransition(t, f.Events(t))
	if result.State != domain.StateFailed || stop.StateTo != domain.StateFailed || !strings.Contains(result.FailureReason, "BRANCH_REWRITTEN") {
		t.Fatalf("a rewrite with a lost builder at a SIGTERM = %s %q, stop %s %v", result.State, result.FailureReason, stop.StateTo, stop.Payload)
	}
}

// committingAnyEngine adds the run's worktree from its branch, or makes the branch, commits the plan and a file, and
// succeeds.
const committingAnyEngine = `
branch=
plan=
while [ "$#" -gt 0 ]; do
	case "$1" in
		--branch) branch=$2; shift 2 ;;
		--*) shift ;;
		*) plan=$1; shift ;;
	esac
done
root=$(git rev-parse --show-toplevel) || exit 24
rel=${plan#"$root"/}
worktree="$root/.ralphex/worktrees/$branch"
mkdir -p "$root/.ralphex/worktrees"
if git rev-parse --verify -q "refs/heads/$branch" > /dev/null; then
	git worktree add -q "$worktree" "$branch" || exit 26
else
	git worktree add -q -b "$branch" "$worktree" HEAD || exit 26
fi
mkdir -p "$worktree/$(dirname "$rel")" && cp "$plan" "$worktree/$rel" || exit 28
cd "$worktree" || exit 29
commit() { git -c user.name=E -c user.email=e@example.test commit -qm "$1"; }
git add "$rel" && commit 'add execution plan' || exit 32
echo done > done.txt && git add done.txt && commit 'build: done' || exit 33
`

// Review of PR 4, finding 9: a relay that ends without serve's word may be serve stopped with its runs; the run waits a
// moment for its own stop, and a SIGTERM within it takes R6's path, uncounted. Without one, serve is taken for gone: a
// restart, counted, recovered in the same abcp run.
func TestARelayEndIsARestartOnlyWhenTheRunIsNotStoppedToo(t *testing.T) {
	t.Run("stopped too", func(t *testing.T) {
		f := runctl.NewDispatchFixture(t, "", engineScript(committingAnyEngine), recoverable)
		p := startPool(t, f)
		release := runctl.HoldRunSlots(t, f.Repository())
		defer release()
		end := make(chan struct{})
		runner := f.Runner(t)
		runner.SetBuilderDispatch(&wrapDispatcher{inner: p.reserves, wrap: func(n int, lease builderproto.Lease) builderproto.Lease {
			if n == 1 {
				return &endingLease{Lease: lease, end: end}
			}
			return lease
		}})
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		done := make(chan runctl.Result, 1)
		go func() {
			result, _ := runner.Run(ctx)
			done <- result
		}()
		implementingAgain(t, f, p, 1)
		close(end)
		time.Sleep(300 * time.Millisecond)
		cancel(runctl.NewSignalCause(syscall.SIGTERM))
		result := <-done
		stop := lastTransition(t, f.Events(t))
		if result.State != domain.StateRecoveryRequired || stop.Payload["interruption"] != runctl.InterruptionSIGTERM || runctl.InterruptionOf(f.Events(t)).BuilderLosses != 0 {
			t.Fatalf("a relay end then SIGTERM = %s, stop %s %v", result.State, stop.Source, stop.Payload)
		}
	})
	t.Run("not stopped", func(t *testing.T) {
		defer runctl.SetRelayEndGraceForTests(200 * time.Millisecond)()
		f := runctl.NewDispatchFixture(t, "", engineScript(committingAnyEngine), recoverable)
		p := startPool(t, f)
		release := runctl.HoldRunSlots(t, f.Repository())
		defer release()
		end := make(chan struct{})
		close(end)
		runner := f.Runner(t)
		runner.SetBuilderDispatch(&wrapDispatcher{inner: p.reserves, wrap: func(n int, lease builderproto.Lease) builderproto.Lease {
			if n == 1 {
				return &endingLease{Lease: lease, end: end}
			}
			return lease
		}})
		result, err := runner.Run(context.Background())
		if err != nil || !result.Accepted() {
			t.Fatalf("a run whose relay ended = %s %q %v\nserve:\n%s", result.State, result.FailureReason, err, p.serveLog)
		}
		starts := startsOf(f.Events(t))
		if len(starts) != 2 || starts[1].Payload[runctl.RecoveryOfKey] != runctl.InterruptionBuilderRestart || runctl.InterruptionOf(f.Events(t)).BuilderLosses != 1 {
			t.Fatalf("the starts = %v", starts)
		}
	})
}

// Review of PR 4, findings 5 and 8: past the moves a run may make on builders, its next attempt waits for a local slot
// only, however many builders are free: no builder's word can send it round the pool for ever. (The cap is 4; 0 here.)
func TestARunMovedTooOftenGoesOnInALocalSlot(t *testing.T) {
	bwrap := requireRealBwrap(t)
	t.Setenv("PATH", "/usr/bin:/bin")
	defer runctl.SetMaxBuilderMovesForTests(0)()
	f := runctl.NewDispatchFixture(t, bwrap, engineScript(resumingEngine("echo waiting; exec sleep 60")), recoverable)
	p := startPool(t, f)
	p.addBuilder(t, f, secondBuilder, nil)
	release := runctl.HoldRunSlots(t, f.Repository())
	done := make(chan struct{})
	var result runctl.Result
	var runErr error
	go func() {
		defer close(done)
		result, runErr = run(t, f, p, context.Background())
	}()
	implementingAgain(t, f, p, 1)
	broughtBack(t, f, p, "build: one")
	waitFor(t, func() bool {
		data, _ := os.ReadFile(filepath.Join(f.Wall.RunFolder(f.RunID()), "repo", ".ralphex", "progress", "progress-plan.txt"))
		return strings.Contains(string(data), "task 1 done")
	}, p.serveLog.String)
	writeNotice(t, p.runtime, "spot_interruption", time.Now().Add(2*time.Minute), os.Getuid())
	// The move is recorded; the next attempt waits for a local slot, never asking serve again.
	waitFor(t, func() bool { return lastTransition(t, f.Events(t)).StateTo == domain.StateRecoveryRequired }, p.serveLog.String)
	time.Sleep(500 * time.Millisecond)
	if p.reserves.count() != 1 {
		t.Fatalf("a run past its moves asked serve %d times", p.reserves.count())
	}
	release()
	<-done
	if runErr != nil || !result.Accepted() {
		stderr, _ := os.ReadFile(result.Ralphex.StderrRef.URI)
		t.Fatalf("the run = %s %q %v\n%s\nserve:\n%s", result.State, result.FailureReason, runErr, stderr, p.serveLog)
	}
	starts := startsOf(f.Events(t))
	if len(starts) != 2 || runsOn(starts[1]) != nil || starts[1].Payload[runctl.RecoveryOfKey] != runctl.InterruptionBuilderMoved || p.reserves.count() != 1 {
		t.Fatalf("the starts = %v, %d reservations", starts, p.reserves.count())
	}
}

// Review of PR 4, finding 4: an attempt here that goes on with a run whose attempts ran on builders starts from its
// local repository brought to the branch df-live-1 holds; when the ledger that says where its attempts ran does not
// read, the attempt fails (the wall's), rather than run on a repository that may lag the branch.
func TestALocalResumeWhoseLedgerDoesNotReadFails(t *testing.T) {
	bwrap := requireRealBwrap(t)
	t.Setenv("PATH", "/usr/bin:/bin")
	f := runctl.NewDispatchFixture(t, bwrap, engineScript(resumingEngine("echo 'human decision required: authority is unavailable' >&2; exit 17")), func(m *authority.Manifest) {
		m.Ralphex.Timeout = "1m"
	})
	p := startPool(t, f)
	release := runctl.HoldRunSlots(t, f.Repository())
	paused, err := run(t, f, p, context.Background())
	release()
	if err != nil || paused.State != domain.StateHumanDecisionRequired {
		t.Fatalf("the run = %s %q %v", paused.State, paused.FailureReason, err)
	}
	f.RecordDecision(t, "proceed")
	defer runctl.FailAttemptLedgerReadsForTests()()
	resumer := f.Runner(t)
	if err := resumer.SetBuilderDispatch(p.reserves); err != nil {
		t.Fatal(err)
	}
	result, _ := resumer.RunResume(context.Background())
	stop := lastTransition(t, f.Events(t))
	if result.State != domain.StateFailed || !strings.Contains(result.FailureReason, "where its attempts ran") || len(startsOf(f.Events(t))) != 1 {
		t.Fatalf("a local resume whose ledger does not read = %s %q, stop %v", result.State, result.FailureReason, stop.Payload)
	}
}
