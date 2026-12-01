package run

// Builds on builder machines (docs/plans/builder-pool-protocol.md, builder pool PRs 2 and 3): only the engine's command
// moves to a builder, never the run's state. abcp run keeps the run's lifecycle, its ledger, evidence, catalog and
// owner lease; it makes the run's folder here as for a local build, describes it in a dispatch, and runs the engine's
// command through a builder lease, a second CommandRunner used for that command only; with accept_on_builders (PR 5),
// the run's branch acceptance runs through the same lease (builder_accept.go). Every other command stays on
// r.processes. The builder brings the branch, the progress and the session logs back as the command
// runs (builder_bringback.go), so after the command a remote run goes on as a local walled run does after its
// bring-back; one whose bring-back failed stops BUILDER_BRING_BACK_UNAVAILABLE. A run whose builder is lost, moved off
// a machine that is going, or whose relay ends at a restart starts its attempt again in the same abcp run (PR 4), from
// the run's branch as df-live-1 holds it and its mirrored progress, on another builder or here; a SIGTERM stops it at
// RECOVERY_REQUIRED for its resume, which is dispatched afresh, as is a resume after a person's decision.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/authority"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
	contextcapsule "github.com/pankajleh/autonomous-builder-control-plane/internal/context"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/domain"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/enginelane"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/gitexec"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/ledger"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/openmodel"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runfailure"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
)

const (
	// ReasonBuilderBringBackUnavailable: the engine's command ran on a builder and its work did not come back whole (a
	// bundle that did not apply for another reason than a rewrite, or a last commit that never arrived).
	ReasonBuilderBringBackUnavailable = "BUILDER_BRING_BACK_UNAVAILABLE"
	// ReasonBuilderLost: the run's builder was lost a second time, or lost or moved when the run cannot start again
	// (PR 4 dispatches it again after a first loss and after any move).
	ReasonBuilderLost = "BUILDER_LOST"
	// ReasonBuilderOutputIncomplete: the output that arrived is not what the builder counted.
	ReasonBuilderOutputIncomplete = "BUILDER_OUTPUT_INCOMPLETE"
	// ReasonBuilderPrepareFailed: the builder could not make the run's folder or start its wall.
	ReasonBuilderPrepareFailed = "BUILDER_PREPARE_FAILED"

	builderSlotPoll         = 250 * time.Millisecond
	maxDispatchFileBytes    = 16 << 20
	maxDispatchStreamBytes  = 2 << 30
	builderRepositoryWords  = "own clone of a bundle (git clone --no-local)"
	codexSignInFile         = "auth.json"
	claudeSignInFile        = ".credentials.json"
	maxCodexSignInFileBytes = 64 << 10
)

// SetBuilderPreferred makes a dispatchable run ask for a builder slot before a local one (abcp run --builder-prefer,
// which serve gives a new run its pool takes when the pool file says prefer_builder). With no builder slot free it takes
// a local slot as before, in the same loop. It must be configured before Run starts.
func (r *Runner) SetBuilderPreferred() error {
	if r == nil {
		return errors.New("runner is required")
	}
	r.lifecycleMu.Lock()
	defer r.lifecycleMu.Unlock()
	if r.started {
		return errors.New("runner has already started")
	}
	r.preferBuilder = true
	return nil
}

// SetBuilderDispatch lets a dispatchable run take a builder slot when no local one is free (abcp run
// --builder-dispatch-socket). It must be configured before Run starts; without it, nothing of the pool happens.
func (r *Runner) SetBuilderDispatch(dispatcher builderproto.Dispatcher) error {
	if r == nil || dispatcher == nil {
		return errors.New("builder dispatcher is required")
	}
	r.lifecycleMu.Lock()
	defer r.lifecycleMu.Unlock()
	if r.started {
		return errors.New("runner has already started")
	}
	r.builders = dispatcher
	return nil
}

// errNotDispatchable says why a run takes a local slot only. unread says a file it needed did not read this time (its
// lane file, its auth.json, its plan): not a final answer, which serve's capacity read never keeps.
type errNotDispatchable struct {
	why    string
	unread bool
}

func (e *errNotDispatchable) Error() string { return "not dispatchable: " + e.why }

// NotDispatchable reports whether err says, for good, that a run may not go to a builder (BuilderCandidateOf's
// answer), rather than that a file it needed could not be read this time.
func NotDispatchable(err error) bool {
	var not *errNotDispatchable
	return errors.As(err, &not) && !not.unread
}

// dispatchable answers whether the run may go to a builder (§4.1): a fresh walled run on a runner with a builder
// dispatch, and a BuilderCandidateOf its manifest. Every other run takes a local slot only.
func (r *Runner) dispatchable() (BuilderCandidate, error) {
	not := func(why string) (BuilderCandidate, error) { return BuilderCandidate{}, &errNotDispatchable{why: why} }
	switch {
	case r.builders == nil:
		return not("no builder dispatch")
	case r.wall == nil && r.wallFile == "":
		return not("an unwalled run")
	}
	if r.resume || r.interrupted {
		// A resumed run goes to a builder afresh (PR 4), only while no attempt of it has run here: its local folder's
		// repository is then ABCP's own mirror of its branch, which the bring-back may write. Once a build has run in it,
		// it is that build's (walled.go), and the run stays here.
		local, err := r.attemptRanHere()
		if err != nil {
			return BuilderCandidate{}, &errNotDispatchable{why: "its ledger does not read", unread: true}
		}
		if local {
			return not("a resumed run whose attempt ran on df-live-1")
		}
		if moves, err := r.builderMoves(); err != nil || moves > maxBuilderMoves {
			return not("a run moved off draining builders more often than a run may be")
		}
	}
	plan, err := readPlanHeader(r.governed.Plan().Path)
	if err != nil {
		return BuilderCandidate{}, &errNotDispatchable{why: "its plan does not read", unread: true}
	}
	return BuilderCandidateOf(r.governed.Manifest(), r.parsedCapsule.PolicyVersion, plan)
}

// BuilderCandidate is a run a builder could take: its engine lane, or its open-model provider and model (PR 6, its lane
// then empty), the sign-in the builder makes for it from the lane's key (nil when it needs none), and whom and what it
// is for (its delegated actor and product task), which serve compares with the pool file's lists.
type BuilderCandidate struct {
	Lane, Account, Task string
	Provider, Model     string
	SignIn              *builderproto.SignInSpec
}

// BuilderCandidateOf answers whether a fresh walled run of manifest, whose context capsule's policy is capsulePolicy
// and whose governed plan is plan, could go to a builder (§4.1), and as what: a worktree run with its own folder, not
// V3, not an exact edit, either on an open-model provider's model (PR 6: its key, model slot, preflight and fallback
// stay on df-live-1; only its relay and Codex home move) or on an API-key engine lane that names its own home with no
// sign-in in the lane's home but a Codex auth.json in API-key form, which the builder makes from the lane's key alone.
// Its task is the plan's product task, none when the manifest's isolation names another. abcp run's dispatch, the task
// it reserves with, and serve's capacity read (waiting_for_builder) all decide by it, so a run counted as one a builder
// could take is one that would take it. An open-model run whose provider is unavailable when it starts runs on its
// fallback, the controller's own sign-in, which never goes to a builder: that is decided as it starts, not here.
func BuilderCandidateOf(manifest authority.Manifest, capsulePolicy string, plan []byte) (BuilderCandidate, error) {
	not := func(why string) (BuilderCandidate, error) { return BuilderCandidate{}, &errNotDispatchable{why: why} }
	switch {
	case !manifest.Worktree.Enabled:
		return not("not a worktree run")
	case capsulePolicy == contextcapsule.PolicyVersionV3:
		return not("a V3 run")
	case manifest.ExactEdit != nil:
		return not("an exact edit")
	case manifest.Isolation == nil:
		return not("no run folder")
	}
	policy := manifest.Executor
	if policy.Provider != nil {
		// An open-model engine: Codex on the provider's model, no lane and no sign-in (authority refuses a lane beside it).
		if strings.ToLower(strings.TrimSpace(policy.Executor)) != "codex" || policy.Lane != "" {
			return not("an open-model engine on another executor or a lane")
		}
		if _, ok := policy.Provider.Model(policy.TaskModel); !ok {
			return not("an open-model engine's model its provider does not offer")
		}
		candidate := BuilderCandidate{Provider: policy.Provider.ID, Model: policy.TaskModel}
		candidate.Account, candidate.Task = builderproto.ParseAdmissionPlan(plan)
		if manifest.Isolation.ProductTaskID != "" && manifest.Isolation.ProductTaskID != candidate.Task {
			candidate.Task = ""
		}
		return candidate, nil
	}
	if policy.Lane == "" {
		return not("no engine lane")
	}
	lane, err := enginelane.Load(policy.Lane, policy.LaneFile, policy.Executor)
	if err != nil {
		return BuilderCandidate{}, &errNotDispatchable{why: "its lane does not load", unread: true}
	}
	if _, oauth := lane.Settings["CLAUDE_CODE_OAUTH_TOKEN"]; oauth {
		return not("an account lane")
	}
	candidate := BuilderCandidate{Lane: policy.Lane}
	candidate.Account, candidate.Task = builderproto.ParseAdmissionPlan(plan)
	if manifest.Isolation.ProductTaskID != "" && manifest.Isolation.ProductTaskID != candidate.Task {
		// The manifest names the app's task when it has read paths: one that is not the plan's names no task.
		candidate.Task = ""
	}
	switch strings.ToLower(strings.TrimSpace(policy.Executor)) {
	case "codex":
		home, key := lane.Settings["CODEX_HOME"], lane.Settings["OPENAI_API_KEY"]
		if !filepath.IsAbs(home) || key == "" {
			return not("its lane names no Codex home and key of its own")
		}
		candidate.SignIn, err = codexAPIKeySignIn(filepath.Join(home, codexSignInFile), key)
		if err != nil {
			return BuilderCandidate{}, err
		}
		return candidate, nil
	case "claude":
		home := lane.Settings["CLAUDE_CONFIG_DIR"]
		if !filepath.IsAbs(home) || lane.Settings["ANTHROPIC_API_KEY"] == "" {
			return not("its lane names no Claude home and key of its own")
		}
		if _, err := os.Lstat(filepath.Join(home, claudeSignInFile)); !errors.Is(err, os.ErrNotExist) {
			return not("its lane's home holds a sign-in")
		}
		return candidate, nil
	default:
		return not("an engine without lanes")
	}
}

// readPlanHeader reads a governed plan, at most maxAccountPlanBytes of it: its header names whom and what the run is
// for.
func readPlanHeader(plan string) ([]byte, error) {
	file, err := os.Open(plan)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(io.LimitReader(file, maxAccountPlanBytes))
}

// codexAPIKeySignIn answers the sign-in a builder makes for a Codex lane whose home holds auth.json: only one in API-key
// form (OPENAI_API_KEY, the lane's own key, and auth_mode; no tokens) is made on a builder, from the key alone. A home
// without one needs none.
func codexAPIKeySignIn(path, key string) (*builderproto.SignInSpec, error) {
	data, err := readEngineFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, &errNotDispatchable{why: "its lane's auth.json does not read", unread: true}
	}
	if len(data) > maxCodexSignInFileBytes {
		return nil, &errNotDispatchable{why: "its lane's auth.json is larger than a key's"}
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil {
		return nil, &errNotDispatchable{why: "its lane's auth.json does not decode"}
	}
	spec := &builderproto.SignInSpec{Kind: builderproto.SignInKindCodexAPIKey}
	for name, value := range fields {
		switch name {
		case "OPENAI_API_KEY":
			var fileKey string
			if json.Unmarshal(value, &fileKey) != nil || fileKey != key {
				return nil, &errNotDispatchable{why: "its lane's auth.json holds another key than its lane"}
			}
		case "auth_mode":
			if json.Unmarshal(value, &spec.AuthMode) != nil || len(spec.AuthMode) > 64 {
				return nil, &errNotDispatchable{why: "its lane's auth.json has an auth_mode that is not a word"}
			}
		case "tokens", "last_refresh":
			if !bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
				return nil, &errNotDispatchable{why: "its lane's auth.json is a sign-in, which never goes to a builder"}
			}
		default:
			return nil, &errNotDispatchable{why: "its lane's auth.json holds more than an API key"}
		}
	}
	if _, ok := fields["OPENAI_API_KEY"]; !ok {
		return nil, &errNotDispatchable{why: "its lane's auth.json holds no API key"}
	}
	return spec, nil
}

// attemptRanHere reports whether an attempt of the run started on df-live-1: an EXECUTION_STARTING whose start evidence
// names no builder it runs on.
func (r *Runner) attemptRanHere() (bool, error) {
	snapshotter, ok := r.events.(eventSnapshotter)
	if !ok {
		return false, errors.New("durable ledger snapshot is required")
	}
	events, err := readAttemptEvents(snapshotter)
	if err != nil {
		return false, err
	}
	for _, event := range events {
		if event.StateTo != domain.StateExecutionStarting {
			continue
		}
		isolation, _ := event.Payload["isolation"].(map[string]any)
		runsOn, _ := isolation["runs_on"].(map[string]any)
		if runsOn["kind"] != "builder" {
			return true, nil
		}
	}
	return false, nil
}

// readAttemptEvents reads the ledger attemptRanHere decides by (a seam: tests make it fail).
var readAttemptEvents = readRunEvents

// MaxBuilderLosses is the builder losses that fail a run (PR 4): its first loss starts the attempt again, its second
// fails it as builder_lost. A move off a draining builder is never one.
const MaxBuilderLosses = 2

// builderLosses answers the run's builder losses so far: the ledger's (every process of the run) and the ones lost
// here before anything started on them.
func (r *Runner) builderLosses() (int, error) {
	snapshotter, ok := r.events.(eventSnapshotter)
	if !ok {
		return 0, errors.New("durable ledger snapshot is required to count builder losses")
	}
	events, err := readRunEvents(snapshotter)
	if err != nil {
		return 0, err
	}
	return InterruptionOf(events).BuilderLosses + r.prepareLosses, nil
}

// recoveryReason answers why a lost lease is recovered: serve said it was stopping (a planned restart, never a loss),
// serve's relay ended without a word (serve gone: a restart, counted), or the builder was lost.
func recoveryReason(err error) string {
	switch {
	case errors.Is(err, builderproto.ErrServeStopping):
		return builderproto.RecoveryStopping
	case errors.Is(err, builderproto.ErrRelayEnded):
		return builderproto.RecoveryRestart
	}
	return builderproto.RecoveryBuilderLost
}

// relayEndGrace is how long a run whose relay ended without serve's word waits for its own stop before it takes the end
// for serve gone (a restart, counted): serve stopped with its runs would send them SIGTERM too.
var relayEndGrace = 3 * time.Second

// waitForOwnStop waits relayEndGrace at most for the run's own context to end.
func (r *Runner) waitForOwnStop(ctx context.Context) {
	timer := time.NewTimer(relayEndGrace)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

// maxBuilderMoves (MaxBuilderMoves) is a variable for tests.
var maxBuilderMoves = MaxBuilderMoves

// MaxBuilderMoves is the moves off a draining builder a run may make on builders (PR 4): past it, its next attempt waits
// for a local slot only. A move needs the builder's notice of termination (serve refuses a move from any other), and the
// cap is the backstop that bounds the run's attempts whatever a builder says: at most 1 + R3's 1 + R6's 1 + one loss +
// 5 moves (the fifth's attempt local), within the 16 a builder takes for R3's attempt on it.
const MaxBuilderMoves = 4

// builderMoves answers the run's moves off draining builders so far, from its ledger.
func (r *Runner) builderMoves() (int, error) {
	snapshotter, ok := r.events.(eventSnapshotter)
	if !ok {
		return 0, errors.New("durable ledger snapshot is required to count builder moves")
	}
	events, err := readRunEvents(snapshotter)
	if err != nil {
		return 0, err
	}
	return InterruptionOf(events).BuilderMoves, nil
}

// remoteRecovery answers how a remote command's end is recovered (PR 4), "" when it is not: a builder lost, a relay
// ended or serve stopping, with everything that came back applied; or a move off a builder whose machine is going, with
// everything that came back applied, even when its last commit did not make it before the notice's time. A rewrite never
// is.
func remoteRecovery(commandErr, bringBackErr error) string {
	switch {
	case errors.Is(commandErr, builderproto.ErrBuilderMoved):
		if bringBackErr == nil || errors.Is(bringBackErr, errLastCommitMissing) && !errors.Is(bringBackErr, ErrBranchRewritten) {
			return builderproto.RecoveryDraining
		}
	case errors.Is(commandErr, builderproto.ErrBuilderLost):
		if bringBackErr == nil {
			return recoveryReason(commandErr)
		}
	}
	return ""
}

// recoveryInterruption is the ledger's interruption for a recovery's reason.
func recoveryInterruption(how string) string {
	switch how {
	case builderproto.RecoveryDraining:
		return InterruptionBuilderMoved
	case builderproto.RecoveryRestart:
		return InterruptionBuilderRestart
	case builderproto.RecoveryStopping:
		return InterruptionServeStopping
	}
	return InterruptionBuilderLost
}

// noteRecovery tells serve the run starts attempt again after its builder was lost or moved, for serve's log (abcp
// run's output goes nowhere). Best effort.
func (r *Runner) noteRecovery(ctx context.Context, how string, attempt, losses int) {
	if noter, ok := r.builders.(builderproto.RecoveryNoter); ok {
		noter.NoteRecovery(ctx, builderproto.Recovery{RunID: r.governed.RunID(), Reason: how, Attempt: attempt, Losses: losses, Limit: MaxBuilderLosses})
	}
}

// stopWaitingForSlot ends a run whose wait for a slot again ended before it took one: at a recovery's RECOVERY_REQUIRED,
// SIGTERM leaves it there for abcp serve to resume when serve may still resume it (R6: never resumed before, nor asked to
// stop, nor itself a resume); any other end of the wait cancels it, and an error fails it.
func (r *Runner) stopWaitingForSlot(ctx context.Context, result Result, from domain.State, cause error) (Result, error) {
	if ctx.Err() == nil {
		return r.fail(ctx, result, from, "ralphex-adapter", cause, nil)
	}
	if from == domain.StateRecoveryRequired && !r.interrupted && interruptedBySigterm(ctx) && r.resumeGate() {
		if snapshotter, ok := r.events.(eventSnapshotter); ok {
			if events, err := readRunEvents(snapshotter); err == nil {
				if facts := InterruptionOf(events); facts.Resumable() {
					result.State, result.FailureReason = domain.StateRecoveryRequired, "interrupted by SIGTERM: abcp serve resumes the run"
					return result, nil
				}
			}
		}
	}
	return r.cancel(ctx, result, from, "ralphex-adapter", cause, nil)
}

// interruptedOnBuilder records a remote attempt abcp run was sent SIGTERM for as R6 records a local one (PR 4):
// IMPLEMENTING -> RECOVERY_REQUIRED, R1's INTERRUPTED, for abcp serve to resume it; the resume dispatches it afresh.
func (r *Runner) interruptedOnBuilder(ctx context.Context, result Result, attempt int, refs []ledger.EvidenceRef) (Result, error) {
	payload := map[string]any{"interruption": InterruptionSIGTERM, "recovery": RecoveryResume, "next_attempt": attempt + 1}
	payload, refs = r.withFailureDetail(payload, r.failureDetail(runfailure.CauseInterrupted, runfailure.PhaseFrom(domain.StateImplementing)), nil, refs)
	if err := r.transition(ctx, domain.StateImplementing, domain.StateRecoveryRequired, "ralphex-adapter", payload, refs); err != nil {
		return result, err
	}
	result.State, result.FailureReason = domain.StateRecoveryRequired, "interrupted by SIGTERM: abcp serve resumes the run"
	return result, nil
}

// resumeBase is what a dispatch that goes on with the run starts from (PR 4): the run's branch in the product
// repository (made at the start commit if it is not there), the review base moved to it, and the mirrored progress.
func (w *walledRun) resumeBase(ctx context.Context) (*resumeBase, error) {
	if err := w.startBranch(ctx); err != nil {
		return nil, err
	}
	if err := w.syncMirror(ctx); err != nil {
		return nil, err
	}
	w.moveReviewBase(ctx)
	progress, err := w.mirroredProgress()
	if err != nil {
		return nil, err
	}
	w.mu.Lock()
	head := w.fetched
	w.mu.Unlock()
	return &resumeBase{head: head, progress: progress}, nil
}

// syncMirror brings the run's own repository in its local folder to the run's branch in the product repository, fast-
// forward only, for an attempt that goes on with a run whose earlier attempts all ran on builders (PR 4): that
// repository is then ABCP's own mirror of the branch, which only the bring-back writes, and could lag the product
// repository only when abcp run stopped between the two fetches of one bundle. Nothing is fetched when it holds the
// branch already.
func (w *walledRun) syncMirror(ctx context.Context) error {
	w.mu.Lock()
	head := w.fetched
	w.mu.Unlock()
	if err := realDirectory(filepath.Join(w.repository, ".git")); err != nil {
		return fmt.Errorf("%w: the run's local repository: %v", ErrBuildWallUnavailable, err)
	}
	ref := "refs/heads/" + w.branch
	if have, err := gitOutput(ctx, w.repository, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err == nil && have == head {
		return nil
	}
	fetch := exec.CommandContext(ctx, "git", "-c", "protocol.file.allow=always", "fetch", "--no-progress", "--no-tags", "--no-write-fetch-head",
		"--no-recurse-submodules", "--", w.product, ref+":"+ref)
	fetch.Dir = w.repository
	fetch.Env = gitexec.Environment()
	if output, err := fetch.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: bring the run's local repository to its branch: %v: %s", ErrBuildWallUnavailable, err, bounded(output))
	}
	w.markBroughtBack(head)
	return nil
}

// acquireSlotOrBuilder looks for a free local slot first, then a builder slot, every 250 ms (§6.1): at low load a run
// stays local, and costs no machine time. A no_builder that holds for the run's whole life (the pool off, its lane not
// pooled, its account not one dispatch_accounts names) makes it wait for a local slot only, asking serve no more. Asked
// again (again: its builder refused the dispatch, was lost or moved), held is the lease given back not yet freed there,
// so it is asked again: a local slot is still taken as soon as one is free.
func (r *Runner) acquireSlotOrBuilder(ctx context.Context, parallel int, candidate BuilderCandidate, again bool) (*executionSlots, builderproto.Lease, error) {
	reserve := builderproto.Reserve{RunID: r.governed.RunID(), Lane: candidate.Lane, Provider: candidate.Provider, Model: candidate.Model,
		RepositoryIdentityDigest: runtimecatalog.RepositoryIdentityDigest(r.governed.Repository().Identity), Account: candidate.Account, ProductTaskID: candidate.Task,
		Prefer: r.preferBuilder}
	for {
		// prefer_builder: the builder slot is asked for first, the local one right after, in the same pass.
		if !r.preferBuilder {
			slots, err := tryExecutionSlots(ctx, r.governed.Repository().Path, parallel)
			if err != nil || slots != nil {
				return slots, nil, err
			}
		}
		lease, err := r.builders.Reserve(ctx, reserve)
		if err == nil {
			return nil, lease, nil
		}
		var none *builderproto.ErrNoBuilder
		if !errors.As(err, &none) {
			return nil, nil, err
		}
		if builderproto.PermanentNoBuilder[none.Reason] && !(again && none.Reason == "held") {
			slots, err := acquireExecutionSlots(ctx, r.governed.Repository().Path, parallel, !r.governed.Worktree().Enabled)
			return slots, nil, err
		}
		if r.preferBuilder {
			slots, err := tryExecutionSlots(ctx, r.governed.Repository().Path, parallel)
			if err != nil || slots != nil {
				return slots, nil, err
			}
		}
		select {
		case <-ctx.Done():
			return nil, nil, context.Cause(ctx)
		case <-time.After(builderSlotPoll):
		}
	}
}

// maxAccountPlanBytes bounds the governed plan read for its account.
const maxAccountPlanBytes = 4 << 20

// runAdmission answers whom and what the run is for, from its governed plan's header (builderproto.ParseAdmissionPlan).
func runAdmission(plan string) (account, task string) {
	data, err := readPlanHeader(plan)
	if err != nil {
		return "", ""
	}
	return builderproto.ParseAdmissionPlan(data)
}

// resumeBase is what a dispatch that goes on with a run carries besides its first dispatch's (builder pool PR 4): the
// run's branch in the product repository, the last commit df-live-1 applied, and the run's mirrored progress files, so
// Ralphex goes on with its plan's one progress session on another machine. It loses at most the uncommitted edits of
// the step it was on.
type resumeBase struct {
	head     string
	progress []mirroredProgressFile
}

// mirroredProgressFile is one progress file of the run's local folder, as a dispatch carries it.
type mirroredProgressFile struct {
	name string
	data []byte
}

// dispatchSpec describes the run's prepared folder for its builder (§4.2), reading every file it sends with the same
// real-path checks as today, and answers the streams: a bundle of the run's own repository, each file, and each of the
// app's read paths as a tree. Nothing new is written on df-live-1's disk. A dispatch that goes on with the run
// (resume, PR 4) bundles the run's branch from the product repository instead, at the head df-live-1 holds, and carries
// the mirrored progress files. An open-model run's dispatch (PR 6) names its provider's public settings and model and
// the digests of the Codex home df-live-1 wrote, and carries no engine settings file: the builder writes its own,
// naming its own relay.
func (w *walledRun) dispatchSpec(ctx context.Context, governed authority.Authority, configDir, engine string, signIn *builderproto.SignInSpec, resume *resumeBase, openModel *openmodel.Start) (builderproto.Dispatch, []builderproto.StreamSource, error) {
	isolation, _ := governed.Isolation()
	branch, err := gitOutput(ctx, w.repository, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil || branch == "" {
		return builderproto.Dispatch{}, nil, fmt.Errorf("%w: the run's repository has no branch to bundle", ErrBuildWallUnavailable)
	}
	history, err := gitOutput(ctx, w.repository, "rev-list", w.startSHA)
	if err != nil {
		return builderproto.Dispatch{}, nil, fmt.Errorf("%w: list the start commit's history: %v", ErrBuildWallUnavailable, err)
	}
	spec := builderproto.Dispatch{RunID: w.runID, RunFolder: w.folder,
		Repository: builderproto.RepositorySpec{Branch: branch, RunBranch: w.branch, StartSHA: w.startSHA, HistorySHA256: HistorySHA256(history)},
		Files:      []builderproto.FileSpec{}, Folders: []builderproto.FolderSpec{}, ReadPaths: []builderproto.ReadPathSpec{}, SignIn: signIn,
		Ralphex: builderproto.Binary{Path: governed.Ralphex().BinaryPath, SHA256: governed.Ralphex().BinarySHA256}, WallFileSHA256: w.wall.SHA256()}
	bundleFrom, bundleBranch := w.repository, branch
	if resume != nil {
		// The last commit df-live-1 applied: the run's branch in the product repository, which only this run moves.
		if !fullCommitSHA.MatchString(resume.head) || branch == w.branch {
			return builderproto.Dispatch{}, nil, fmt.Errorf("%w: the run's branch to go on with", ErrBuildWallUnavailable)
		}
		if _, err := gitOutput(ctx, w.product, "merge-base", "--is-ancestor", w.startSHA, resume.head); err != nil {
			return builderproto.Dispatch{}, nil, fmt.Errorf("%w: the run's branch does not start at its start commit", ErrBuildWallUnavailable)
		}
		all, err := gitOutput(ctx, w.product, "rev-list", w.startSHA, resume.head)
		if err != nil {
			return builderproto.Dispatch{}, nil, fmt.Errorf("%w: list the run's branch's history: %v", ErrBuildWallUnavailable, err)
		}
		spec.Repository.ResumeHead, spec.Repository.ResumeHistorySHA256 = resume.head, HistorySetSHA256(all)
		bundleFrom, bundleBranch = w.product, w.branch
	}
	if signIn != nil {
		spec.SignIn.Target = filepath.Join(w.engineHome, codexSignInFile)
	}
	spec.Repository.UserName, _ = gitOutput(ctx, w.repository, "config", "--local", "--get", "user.name")
	spec.Repository.UserEmail, _ = gitOutput(ctx, w.repository, "config", "--local", "--get", "user.email")
	if w.reviewBase != "" && w.evidence["review_base"] == w.reviewBase {
		at := w.reviewBaseAt
		if at == "" {
			at = w.startSHA
		}
		spec.ReviewBase = &builderproto.ReviewBaseSpec{Branch: w.reviewBase, At: at}
	}
	streams := []builderproto.StreamSource{{Name: builderproto.StreamBundle, Limit: maxDispatchStreamBytes, Open: func(ctx context.Context) (io.ReadCloser, error) {
		return startBundle(ctx, bundleFrom, bundleBranch)
	}}}
	addFile := func(role, path string) error {
		if err := realFile(path); err != nil {
			return fmt.Errorf("%w: %s: %v", ErrBuildWallPath, path, err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if len(data) > maxDispatchFileBytes {
			return fmt.Errorf("%w: %s is larger than %d bytes", ErrBuildWallPath, path, maxDispatchFileBytes)
		}
		sum := sha256.Sum256(data)
		id := "f" + strconv.Itoa(len(spec.Files))
		spec.Files = append(spec.Files, builderproto.FileSpec{ID: id, Role: role, Target: path, Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])})
		streams = append(streams, builderproto.StreamSource{Name: builderproto.FileStream(id), Limit: int64(len(data)), Open: func(context.Context) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(data)), nil
		}})
		return nil
	}
	if w.planCopy != "" {
		if err := addFile(builderproto.RolePlanCopy, filepath.Join(w.planCopy, "plan.md")); err != nil {
			return spec, nil, err
		}
	}
	if err := addFile(builderproto.RolePlan, governed.Plan().Path); err != nil {
		return spec, nil, err
	}
	if capsule, ok := governed.ContextCapsule(); ok {
		if err := addFile(builderproto.RoleCapsule, capsule.Path); err != nil {
			return spec, nil, err
		}
	}
	settings, sessions := "settings.json", "projects"
	if strings.ToLower(strings.TrimSpace(engine)) == "codex" {
		settings, sessions = "config.toml", "sessions"
	}
	if openModel != nil {
		spec.OpenModel = builderproto.OpenModelOf(openModel.Provider, openModel.Model.Name, openModel.ConfigSHA256, openModel.CatalogSHA256)
	} else if path := filepath.Join(w.engineHome, settings); realFile(path) == nil {
		if err := addFile(builderproto.RoleEngineSettings, path); err != nil {
			return spec, nil, err
		}
	}
	spec.Folders = append(spec.Folders, builderproto.FolderSpec{Role: builderproto.RoleSessions, Target: filepath.Join(w.engineHome, sessions)})
	if err := realDirectory(configDir); err != nil {
		return spec, nil, fmt.Errorf("%w: Ralphex settings folder: %v", ErrBuildWallPath, err)
	}
	spec.Folders = append(spec.Folders, builderproto.FolderSpec{Role: builderproto.RoleRalphexConfig, Target: configDir})
	var written []string
	if err := filepath.WalkDir(configDir, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.Type().IsRegular() {
			written = append(written, path)
		}
		return err
	}); err != nil {
		return spec, nil, err
	}
	sort.Strings(written)
	for _, path := range written {
		if err := addFile(builderproto.RoleRalphexConfig, path); err != nil {
			return spec, nil, err
		}
	}
	if resume != nil {
		for index, file := range resume.progress {
			data := file.data
			sum := sha256.Sum256(data)
			id := "p" + strconv.Itoa(index)
			spec.Files = append(spec.Files, builderproto.FileSpec{ID: id, Role: builderproto.RoleProgress, Target: filepath.Join(w.repository, ".ralphex", "progress", file.name),
				Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])})
			streams = append(streams, builderproto.StreamSource{Name: builderproto.FileStream(id), Limit: int64(len(data)), Open: func(context.Context) (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(data)), nil
			}})
		}
	}
	for index, path := range w.readPaths {
		if err := realDirectory(path); err != nil {
			return spec, nil, fmt.Errorf("%w: %s: %v", ErrBuildWallPath, path, err)
		}
		id := "r" + strconv.Itoa(index)
		spec.ReadPaths = append(spec.ReadPaths, builderproto.ReadPathSpec{ID: id, Target: path, App: isolation.ProductTaskID})
		root := path
		streams = append(streams, builderproto.StreamSource{Name: builderproto.ReadStream(id), Limit: maxDispatchStreamBytes, Open: func(context.Context) (io.ReadCloser, error) {
			reader, writer := io.Pipe()
			go func() {
				_, err := builderproto.WriteTree(writer, root)
				writer.CloseWithError(err)
			}()
			return reader, nil
		}})
	}
	return spec, streams, nil
}

// openModelRelayLog is where a builder's relay log for the run is mirrored on df-live-1 (PR 6):
// <codex_home>/relay-logs/<run>.log, beside the model's other homes and never shown to a build.
func openModelRelayLog(provider openmodel.Provider, runID string) string {
	return filepath.Join(provider.CodexHome, "relay-logs", runID+".log")
}

// onBuilderOpenModel checks what the builder made for an open-model dispatch (PR 6) and records it in the build's
// evidence: the catalog the run's own, a config.toml's digest, and its relay on its own loopback (none for a provider
// without the relay). Anything else is a builder that could not prepare the dispatch.
func onBuilderOpenModel(start *openmodel.Start, prepared builderproto.Prepared, relayLog string) error {
	made := prepared.OpenModel
	switch {
	case made == nil:
		return fmt.Errorf("%w: the builder answered no open model for an open-model dispatch", builderproto.ErrPrepareFailed)
	case made.CatalogSHA256 != start.CatalogSHA256 || !builderproto.ValidDigest(made.ConfigSHA256):
		return fmt.Errorf("%w: the builder's Codex home is not the run's", builderproto.ErrPrepareFailed)
	}
	if start.Provider.Relay {
		address, err := netip.ParseAddrPort(made.RelayAddress)
		if err != nil || address.Addr() != netip.AddrFrom4([4]byte{127, 0, 0, 1}) || address.Port() == 0 {
			return fmt.Errorf("%w: the builder's relay is not on its own 127.0.0.1", builderproto.ErrPrepareFailed)
		}
	} else if made.RelayAddress != "" {
		return fmt.Errorf("%w: the builder serves a relay its provider does not ask for", builderproto.ErrPrepareFailed)
	}
	return start.OnBuilder(made.RelayAddress, made.ConfigSHA256, relayLog)
}

// bundleStream is git bundle create's output; Close waits for git, killing it first when the stream was not read to
// its end.
type bundleStream struct {
	stdout  io.Reader
	command *exec.Cmd
	stderr  *bytes.Buffer
	ended   bool
}

func (b *bundleStream) Read(p []byte) (int, error) {
	n, err := b.stdout.Read(p)
	if errors.Is(err, io.EOF) {
		b.ended = true
	}
	return n, err
}

func (b *bundleStream) Close() error {
	if !b.ended {
		_ = b.command.Process.Kill()
	}
	if err := b.command.Wait(); err != nil && b.ended {
		return fmt.Errorf("bundle the run's repository: %v: %s", err, bounded(b.stderr.Bytes()))
	}
	return nil
}

// startBundle streams a bundle of the run's own repository's branch: ABCP made that repository from the product
// repository under the setup lease, checked it holds the start commit's history only, and nothing else has written it.
func startBundle(ctx context.Context, repository, branch string) (io.ReadCloser, error) {
	command := exec.CommandContext(ctx, "git", "bundle", "create", "--quiet", "-", "refs/heads/"+branch)
	command.Dir = repository
	command.Env = gitexec.Environment()
	stdout, err := command.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr := &bytes.Buffer{}
	command.Stderr = &limitWriter{w: stderr, left: 2048}
	if err := command.Start(); err != nil {
		return nil, err
	}
	return &bundleStream{stdout: stdout, command: command, stderr: stderr}, nil
}

// builderProcessV1 is the process metadata's builder: where the engine's command ran, what came back of its output,
// the branch brought back and the fetch-backs applied, and the mirror's refusals.
type builderProcessV1 struct {
	Kind          string                     `json:"kind"`
	InstanceID    string                     `json:"instance_id"`
	Slot          int                        `json:"slot"`
	DispatchID    string                     `json:"dispatch_id"`
	Epoch         uint64                     `json:"epoch"`
	AbcpSHA256    string                     `json:"abcp_sha256"`
	Stdout        builderproto.StreamSummary `json:"stdout"`
	Stderr        builderproto.StreamSummary `json:"stderr"`
	Head          string                     `json:"head,omitempty"`
	BroughtBack   string                     `json:"brought_back"`
	Fetches       int                        `json:"fetches"`
	MirrorRefused int                        `json:"mirror_refused"`
}

func builderProcess(lease builderproto.Lease, remote *remoteBringBack) *builderProcessV1 {
	reserved := lease.Reserved()
	stdout, stderr := lease.Output()
	process := &builderProcessV1{Kind: "builder", InstanceID: reserved.InstanceID, Slot: reserved.Slot, DispatchID: reserved.DispatchID,
		Epoch: reserved.Epoch, AbcpSHA256: reserved.AbcpSHA256, Stdout: stdout, Stderr: stderr, Head: lease.Head()}
	if remote != nil {
		remote.w.mu.Lock()
		process.BroughtBack = remote.w.fetched
		remote.w.mu.Unlock()
		process.Fetches, process.MirrorRefused = remote.counts()
	}
	return process
}

// attemptOf answers R3's fresh attempt from the dispatch the attempt would have: its plan copy and Ralphex's settings
// folder and files only (the rest is the builder's already), each file under an ID of the attempt's own.
func attemptOf(spec builderproto.Dispatch, streams []builderproto.StreamSource, attempt int) (builderproto.Attempt, []builderproto.StreamSource) {
	out := builderproto.Attempt{Attempt: attempt, Files: []builderproto.FileSpec{}, Folders: []builderproto.FolderSpec{}}
	byName := map[string]builderproto.StreamSource{}
	for _, stream := range streams {
		byName[stream.Name] = stream
	}
	var sources []builderproto.StreamSource
	for _, file := range spec.Files {
		if file.Role != builderproto.RolePlanCopy && file.Role != builderproto.RoleRalphexConfig {
			continue
		}
		source := byName[builderproto.FileStream(file.ID)]
		file.ID = fmt.Sprintf("a%d-%s", attempt, file.ID)
		source.Name = builderproto.FileStream(file.ID)
		out.Files = append(out.Files, file)
		sources = append(sources, source)
	}
	for _, folder := range spec.Folders {
		if folder.Role == builderproto.RoleRalphexConfig {
			out.Folders = append(out.Folders, folder)
		}
	}
	return out, sources
}

// builderFailure reports whether a remote command's error is the builder's: lost or moved, its output incomplete, its
// folder or wall not made, or its bring-back failed. Any other (a rewritten branch among them) is handled as a local
// run's.
func builderFailure(err error) bool {
	return errors.Is(err, builderproto.ErrBuilderLost) || errors.Is(err, builderproto.ErrBuilderMoved) || errors.Is(err, builderproto.ErrOutputIncomplete) ||
		errors.Is(err, builderproto.ErrPrepareFailed) || errors.Is(err, builderproto.ErrBringBackFailed)
}

// remoteIsolation is a remote run's start evidence: the builder's own wall, the run's folder as walled.evidence names it
// (its sessions the path on df-live-1, which forget reads), the repository from a bundle, and where it runs; for a
// dispatch that went on with the run (PR 4), the branch's head it went on from.
func remoteIsolation(lease builderproto.Lease, prepared builderproto.Prepared, walled map[string]any, resumeHead string) map[string]any {
	isolation := map[string]any{}
	for key, value := range prepared.Isolation {
		isolation[key] = value
	}
	for key, value := range walled {
		isolation[key] = value
	}
	reserved := lease.Reserved()
	isolation["repository"] = builderRepositoryWords
	runsOn := map[string]any{"kind": "builder", "instance_id": reserved.InstanceID, "slot": reserved.Slot,
		"dispatch_id": reserved.DispatchID, "epoch": reserved.Epoch, "abcp_sha256": reserved.AbcpSHA256}
	if resumeHead != "" {
		runsOn["resume_head"] = resumeHead
	}
	isolation["runs_on"] = runsOn
	return isolation
}

// failOnBuilder ends a remote run its builder could not serve: lost, its output incomplete, or its folder or wall not
// made. Anything else is the adapter's failure, as for a local run.
func (r *Runner) failOnBuilder(ctx context.Context, result Result, from domain.State, cause error, refs []ledger.EvidenceRef) (Result, error) {
	if ctx.Err() != nil {
		if from == domain.StateRecoveryRequired {
			// A recovery's next dispatch, stopped: left for abcp serve to resume when SIGTERM stopped it and it may be.
			return r.stopWaitingForSlot(ctx, result, from, cause)
		}
		return r.cancel(ctx, result, from, "ralphex-adapter", cause, refs)
	}
	var code string
	failure := runfailure.CauseControllerError
	switch {
	case errors.Is(cause, ErrBranchRewritten):
		// A rewrite at any time is BRANCH_REWRITTEN, as for a local walled run, whatever else failed (PR 3's review).
		return r.fail(ctx, result, from, "ralphex-adapter", cause, refs)
	case errors.Is(cause, builderproto.ErrBuilderLost), errors.Is(cause, builderproto.ErrBuilderMoved):
		code, failure = ReasonBuilderLost, runfailure.CauseInterrupted
	case errors.Is(cause, builderproto.ErrOutputIncomplete):
		code = ReasonBuilderOutputIncomplete
	case errors.Is(cause, builderproto.ErrPrepareFailed):
		code, failure = ReasonBuilderPrepareFailed, runfailure.CauseSandbox
	case errors.Is(cause, builderproto.ErrBringBackFailed):
		code = ReasonBuilderBringBackUnavailable
	default:
		return r.fail(ctx, result, from, "ralphex-adapter", cause, refs)
	}
	result.State, result.FailureReason = domain.StateFailed, cause.Error()
	payload, refs := r.withFailureDetail(map[string]any{"reason": code}, r.failureDetail(failure, runfailure.PhaseFrom(from)), nil, refs)
	if err := r.transition(ctx, from, domain.StateFailed, "ralphex-adapter", payload, r.withFailureText(cause, refs)); err != nil {
		return result, errors.Join(cause, err)
	}
	return result, cause
}
