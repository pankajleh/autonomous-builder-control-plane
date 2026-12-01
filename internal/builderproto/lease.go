package builderproto

import (
	"context"
	"errors"
	"io"
	"strings"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/supervisor"
)

// ErrNoBuilder says serve has no builder slot for the run now; its reason is the no_builder frame's.
type ErrNoBuilder struct{ Reason string }

func (e *ErrNoBuilder) Error() string { return "no builder slot: " + e.Reason }

// PermanentNoBuilder are the no_builder reasons that hold for a run's whole life: the pool is off, its lane is not
// pooled (or its open model is not one open_models names, PR 6), neither its product task nor its delegated actor is
// one the pool file's dispatch_tasks and dispatch_accounts name, it is not the caller's, or it holds a lease already.
// The run then waits for a local slot only, and asks serve no more.
var PermanentNoBuilder = map[string]bool{"off": true, "lane": true, "open_model": true, "account": true, "task": true, "not_owner": true, "held": true}

// ErrBuilderLost says the dispatch's builder was lost (no frame for its lost-after time, or its connection closed), or
// the relay to it was. PR 4: the run starts the attempt again, on another builder or a local slot, and fails as
// builder_lost at its second loss.
var ErrBuilderLost = errors.New("builder_lost")

// ErrRelayEnded, with ErrBuilderLost, says serve's relay ended without a lost frame: serve itself stopped (an ABCP
// restart while abcp run lived). The run recovers as for a loss, with reason restart.
var ErrRelayEnded = errors.New("serve's relay ended")

// ErrServeStopping, with ErrBuilderLost, says serve told the run it was stopping (its bye: a planned ABCP restart) before
// its relay ended: the run recovers, and it is never counted as a loss.
var ErrServeStopping = errors.New("serve is stopping")

// ErrBuilderMoved says the builder stopped the command itself because its machine is going (Spot's notice, the
// termination hook), once its work came back (PR 4): the run starts the attempt again elsewhere, and the move never
// counts as a loss.
var ErrBuilderMoved = errors.New("builder_moved")

// ErrOutputIncomplete says the output that arrived is not what the builder's exit counted: the command fails.
var ErrOutputIncomplete = errors.New("builder_output_incomplete")

// ErrPrepareFailed says the builder could not make the run's folder or start its wall.
var ErrPrepareFailed = errors.New("builder_prepare_failed")

// ErrBuilderBusy says the builder refused the dispatch before making anything of it, as draining (its machine is
// going) or busy: the run gives the slot back and waits for another, local or on another builder, as it waited for this
// one (Stream B's review of PR 3). It never fails the run.
var ErrBuilderBusy = errors.New("builder_busy")

// ErrBringBackFailed says the build's work did not come back whole (PR 3): a fetch-back bundle that did not apply for
// another reason than a rewrite, or a last commit of the branch that never arrived. The run stops
// BUILDER_BRING_BACK_UNAVAILABLE; a rewrite stops it BRANCH_REWRITTEN, as a local walled run's does.
var ErrBringBackFailed = errors.New("builder_bring_back_unavailable")

// MaxFetchBundleBytes bounds one fetch-back bundle.
const MaxFetchBundleBytes = 2 << 30

// BringBack is what abcp run does with what its builder brings back while the engine's command runs (PR 3, §5).
type BringBack interface {
	// Fetch applies a fetch-back bundle (the file bundle, "" when the fetch carries none) into the product repository
	// under the setup lease, only while current answers true there, and writes the fetch's worktree report. It answers
	// the run's branch in the product repository after it, why the fetch was refused ("" when it applied), and the
	// review base's move when it moved.
	Fetch(ctx context.Context, fetch Fetch, bundle string, current func() bool) (head, refused string, move *MoveRef)
	// Append mirrors one append of a progress file or a session log on df-live-1; an error refuses it, and
	// ErrMirrorRefusedOften ends the lease.
	Append(message Append, body []byte) error
	// BundleDir answers a new private folder the lease's bundles arrive in, on the product repository's own filesystem
	// (they are fetched from there into it).
	BundleDir() (string, error)
}

// ErrMirrorRefusedOften says a builder sent more appends the run refused than any honest one does
// (MaxMirrorRefusals): the lease ends, and the run stops as its bring-back failing.
var ErrMirrorRefusedOften = errors.New("the builder's appends were refused too often")

// MaxMirrorRefusals bounds the appends a run refuses before it ends its lease. An honest builder sends one notice per
// file it stops mirroring.
const MaxMirrorRefusals = 64

// DefaultBringBackBudgetBytes is what one dispatch may bring back to df-live-1 in all (bundles and mirrored files)
// unless the pool file names another budget: a build's session logs are its largest part, tens to hundreds of MB.
const DefaultBringBackBudgetBytes = 8 << 30

// StreamSource is one of a dispatch's data streams, opened when it is sent.
type StreamSource struct {
	Name  string
	Limit int64
	Open  func(context.Context) (io.ReadCloser, error)
}

// Dispatcher reserves builder slots for one run (abcp run's side of the local socket).
type Dispatcher interface {
	Reserve(ctx context.Context, reserve Reserve) (Lease, error)
}

// RecoveryNoter is a Dispatcher that tells serve of a run's recovery, for serve's log (PR 4). Best effort: a note that
// does not reach serve (it is restarting) changes nothing of the run.
type RecoveryNoter interface {
	NoteRecovery(ctx context.Context, recovery Recovery)
}

// Lease is one builder slot for one run, with its epoch. It runs the engine's command (a run.CommandRunner) and, when
// the pool accepts on builders (PR 5), the commands of the run's branch acceptance, each phase in its own checkout and
// wall on the same builder.
type Lease interface {
	Reserved() Reserved
	// Prepare sends the dispatch and its streams, and answers the builder's prepared.
	Prepare(ctx context.Context, dispatch Dispatch, streams []StreamSource) (Prepared, error)
	// Run runs the engine's command on the builder: command.Argv is the engine's argv after the wall.
	Run(ctx context.Context, command supervisor.Command) (supervisor.Result, error)
	// Output answers the last command's streams as they arrived.
	Output() (stdout, stderr StreamSummary)
	// Release gives the slot back: the builder removes the run's folder, its staging and the secrets.
	Release(ctx context.Context) error
	// ReleaseBecause is Release with the reason serve logs (ReleasePaused).
	ReleaseBecause(ctx context.Context, reason string) error
	// SetBringBack names what the run does with what the builder brings back (PR 3); set before Run.
	SetBringBack(BringBack)
	// Attempt sends R3's fresh attempt (the worktree's removal and the attempt's files) and answers prepared again.
	Attempt(ctx context.Context, attempt Attempt, streams []StreamSource) (Prepared, error)
	// Head answers the run's branch on the builder at the last engine command's exit, "" when it named none.
	Head() string
	// Accept asks the builder for an acceptance phase once the engine's command has ended (PR 5): a fresh clone of the
	// run's repository at accept.Head in a folder and a wall of the phase's own; it answers accept_prepared. A builder
	// that refuses it answers ErrPrepareFailed (or ErrBuilderMoved when its machine is going).
	Accept(ctx context.Context, accept Accept) (AcceptPrepared, error)
	// RunPhase runs one command of the acceptance phase Accept prepared on the builder: command.Argv after the phase's
	// wall, in its checkout, with acceptance-env-v1 (no key). Its output goes to the command's sinks at exit, checked
	// by byte count and SHA-256 as the engine's is.
	RunPhase(ctx context.Context, phase string, command supervisor.Command) (supervisor.Result, error)
}

// ParseAdmissionPlan answers whom and what a run is for, from the lines admission writes in the governed plan's header
// before its first task (runadmission.admissionPlan): its delegated actor's subject ID ("- Delegated actor: `<id>`
// (`<type>`)") and its product task ID ("- Product task ID: `<id>`", a product admission's only). A line missing,
// malformed or there twice answers "" for it. abcp run sends both in reserve; serve's capacity read counts the runs
// that a builder could take by them.
func ParseAdmissionPlan(plan []byte) (account, task string) {
	accounts, tasks := []string{}, []string{}
	for _, line := range strings.Split(string(plan), "\n") {
		if strings.HasPrefix(line, "### ") {
			break
		}
		if rest, ok := strings.CutPrefix(line, "- Delegated actor: `"); ok {
			id, kind, ok := strings.Cut(rest, "` (`")
			if !ok || !strings.HasSuffix(kind, "`)") || strings.ContainsAny(kind[:len(kind)-2], "` ") {
				id = ""
			}
			accounts = append(accounts, id)
		}
		if rest, ok := strings.CutPrefix(line, "- Product task ID: `"); ok {
			id, ok := strings.CutSuffix(rest, "`")
			if !ok {
				id = ""
			}
			tasks = append(tasks, id)
		}
	}
	one := func(values []string) string {
		if len(values) != 1 || values[0] == "" || strings.ContainsAny(values[0], "` ") {
			return ""
		}
		return values[0]
	}
	return one(accounts), one(tasks)
}
