// Package run orchestrates one governed EP-002 Ralphex lifecycle. Its
// authority ends at BRANCH_ACCEPTED; integration and completion states are
// deliberately outside this package.
package run

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/acceptance"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/authority"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/blocker"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
	contextcapsule "github.com/pankajleh/autonomous-builder-control-plane/internal/context"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/domain"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/enginelane"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/evidence"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/gitexec"
	governancev3 "github.com/pankajleh/autonomous-builder-control-plane/internal/governance"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/ledger"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/openmodel"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/ralphex"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runfailure"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/supervisor"
)

const (
	eventStateTransition       = "STATE_TRANSITION"
	actorController            = "control-plane"
	ralphexEnvironmentPolicy   = "ralphex-env-v2"
	runnerSnapshotCloseWait    = 2 * time.Second
	executionPlanOwnerKind     = "ExecutionPlanHandoffOwnerV1"
	executionPlanOwnerRoot     = "abcp-ralphex-plan-handoffs"
	executionPlanLockName      = "abcp-ralphex-execution.lock"
	executionSlotDirectoryName = "abcp-ralphex-slots"
	maxExecutionPlanOwners     = 1024
	maxExecutionPlanOwnerBytes = 4096
	// MaxParallelRuns bounds how many runs of one repository may execute at
	// once (design note docs/plans/parallel-builds.md).
	MaxParallelRuns = 8
)

// worktreeSetupTimeout bounds how long a worktree run keeps the repository
// execution lease while Ralphex creates its worktree.
var worktreeSetupTimeout = 3 * time.Minute

const apiCancelEventDomain = "ep006-api-cancel-request-v1"

// APICancelProvenanceV1 is the only controller provenance attached to a
// service-caused CANCELLED transition.
type APICancelProvenanceV1 struct {
	OperationID  string
	OwnerLeaseID string
}

type apiCancelCause struct{ provenance APICancelProvenanceV1 }

func (c *apiCancelCause) Error() string { return "service API cancellation requested" }

// NewAPICancelCause constructs the typed, generation-bound cancellation cause
// used by the in-process owner watcher. It carries no caller-selected path,
// process identity, or recovery authority.
func NewAPICancelCause(operationID, ownerLeaseID string) error {
	if runtimecatalog.ValidateIdentifier(operationID) != nil || !validLowerDigest(ownerLeaseID) {
		return errors.New("invalid service API cancellation provenance")
	}
	return &apiCancelCause{provenance: APICancelProvenanceV1{OperationID: operationID, OwnerLeaseID: ownerLeaseID}}
}

func APICancelProvenance(ctx context.Context) (APICancelProvenanceV1, bool) {
	if ctx == nil {
		return APICancelProvenanceV1{}, false
	}
	var cause *apiCancelCause
	if !errors.As(context.Cause(ctx), &cause) || cause == nil {
		return APICancelProvenanceV1{}, false
	}
	return cause.provenance, true
}

func validLowerDigest(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && hex.EncodeToString(decoded) == value
}

type eventSnapshotter interface {
	Snapshot() ([]byte, string, error)
}

type atomicTransitionEventAppender interface {
	eventSnapshotter
	AcquireRunTransition(string) (*ledger.RunTransitionLease, error)
	AppendOrVerifyLeased(ledger.Event, *ledger.RunTransitionLease) error
}

// FinalizationHook freezes any external admission surface before Runner makes
// a successful terminal selection. BeginClose must not wait for external work
// to drain: Runner may still need the transition lease to append its selected
// lifecycle edge.
type FinalizationHook interface {
	BeginClose(context.Context) error
}

// SnapshotCoordinator reserves one service-root-wide authoritative-snapshot
// slot around a complete transition decision. Service-root runners configure
// it before Run starts; standalone runners leave it unset.
type SnapshotCoordinator interface {
	WithSnapshot(context.Context, func() error) error
}

type apiCancellationSelected struct{ cause error }

func (e *apiCancellationSelected) Error() string {
	return "service API cancellation won transition selection"
}
func (e *apiCancellationSelected) Unwrap() error { return e.cause }

func (r *Runner) cancellationPayload(ctx context.Context, base map[string]any) (map[string]any, error) {
	provenance, api := APICancelProvenance(ctx)
	if !api {
		return base, nil
	}
	requestEventID, err := r.proveAPICancelRequest(provenance)
	if err != nil {
		return nil, err
	}
	result := make(map[string]any, len(base)+3)
	for key, value := range base {
		result[key] = value
	}
	result["operation_id"] = provenance.OperationID
	result["owner_lease_id"] = provenance.OwnerLeaseID
	result["request_event_id"] = requestEventID
	return result, nil
}

func (r *Runner) proveAPICancelRequest(provenance APICancelProvenanceV1) (string, error) {
	snapshotter, ok := r.events.(eventSnapshotter)
	if !ok {
		return "", errors.New("durable API cancellation request proof is unavailable")
	}
	data, _, err := snapshotter.Snapshot()
	if err != nil || len(data) == 0 || data[len(data)-1] != '\n' {
		return "", errors.Join(errors.New("durable API cancellation request proof is unavailable"), err)
	}
	sum := sha256.Sum256([]byte(apiCancelEventDomain + "\x00" + provenance.OperationID))
	expectedID := hex.EncodeToString(sum[:])
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 4096), 256<<10)
	found := false
	for scanner.Scan() {
		var event ledger.Event
		if json.Unmarshal(scanner.Bytes(), &event) != nil || event.Validate() != nil {
			return "", errors.New("durable API cancellation request proof is invalid")
		}
		if event.EventID != expectedID {
			continue
		}
		if found || !r.validAPICancelRequestEvent(event, provenance) {
			return "", errors.New("durable API cancellation request proof conflicts")
		}
		found = true
	}
	if scanner.Err() != nil || !found {
		return "", errors.Join(fmt.Errorf("durable API cancellation request event is absent"), scanner.Err())
	}
	return expectedID, nil
}

func (r *Runner) validAPICancelRequestEvent(event ledger.Event, provenance APICancelProvenanceV1) bool {
	if event.SchemaVersion != ledger.CurrentSchemaVersion || event.RunID != r.governed.RunID() || event.AttemptID != r.provenance.AttemptID ||
		event.ProjectID != r.provenance.ProjectID || event.PlanID != r.provenance.PlanID || event.TaskID != "" || event.AgentSessionID != "" ||
		event.CorrelationID != "" || event.EventType != "API_CANCEL_REQUESTED" || event.StateFrom != "" || event.StateTo != "" ||
		event.Actor != "control-plane" || event.Source != "service-action-watcher" || len(event.EvidenceRefs) != 0 ||
		payloadNumber(event.Payload, "record_schema_version") != 1 || payloadText(event.Payload, "action") != "cancel" ||
		payloadText(event.Payload, "operation_id") != provenance.OperationID || payloadText(event.Payload, "owner_lease_id") != provenance.OwnerLeaseID ||
		runtimecatalog.ValidateIdentifier(payloadText(event.Payload, "principal_id")) != nil || runtimecatalog.ValidateIdentifier(payloadText(event.Payload, "request_id")) != nil ||
		!validLowerDigest(payloadText(event.Payload, "request_sha256")) || payloadText(event.Payload, "expected_state") == "" ||
		!validLowerDigest(payloadText(event.Payload, "expected_revision")) || runtimecatalog.ValidateIdentifier(payloadText(event.Payload, "admitted_state_transition_event_id")) != nil {
		return false
	}
	principalType := payloadText(event.Payload, "principal_type")
	if principalType != "service" && principalType != "user" && principalType != "operator" && principalType != "test" {
		return false
	}
	_, delegatedID := event.Payload["delegated_actor_id"]
	_, delegatedType := event.Payload["delegated_actor_type"]
	if delegatedID != delegatedType {
		return false
	}
	wantFields := 12
	if delegatedID {
		wantFields = 14
		actorType := payloadText(event.Payload, "delegated_actor_type")
		if runtimecatalog.ValidateIdentifier(payloadText(event.Payload, "delegated_actor_id")) != nil || (actorType != "user" && actorType != "operator") {
			return false
		}
	}
	return len(event.Payload) == wantFields
}

func payloadText(payload map[string]any, key string) string {
	value, _ := payload[key].(string)
	return value
}

func payloadNumber(payload map[string]any, key string) int {
	switch value := payload[key].(type) {
	case float64:
		return int(value)
	case int:
		return value
	default:
		return 0
	}
}

// EventAppender is the durable, append-only operation required by a Runner.
// ledger.JSONLLedger satisfies this interface.
type EventAppender interface {
	Append(ledger.Event) error
}

// TransitionProvenance is controller-owned identity copied onto every state
// transition so later lifecycle stages can reconstruct one exact run history.
type TransitionProvenance struct {
	ProjectID string
	PlanID    string
	AttemptID string
}

// CommandRunner is the supervised structured-command operation required by a
// Runner. supervisor.Runner satisfies this interface.
type CommandRunner interface {
	Run(context.Context, supervisor.Command) (supervisor.Result, error)
}

// ContainedCommandRunner is the mandatory V3 Linux handoff. Implementations
// must create the scope before spawn, place every descendant in it, and prove
// the scope empty before returning.
type ContainedCommandRunner interface {
	RunContained(context.Context, supervisor.Command, ContainmentRequestV1) (supervisor.Result, ContainmentEvidenceV1, error)
}

// ContainmentRequestV1 is the controller-selected, non-reusable scope request.
type ContainmentRequestV1 struct {
	Identity         string `json:"identity"`
	WallClockTimeout string `json:"wall_clock_timeout"`
}

// ContainmentEvidenceV1 proves membership and verified empty-scope teardown.
type ContainmentEvidenceV1 struct {
	Kind               string `json:"kind"`
	ScopeIdentity      string `json:"scope_identity"`
	Primitive          string `json:"primitive"`
	MembershipVerified bool   `json:"membership_verified"`
	EmptyScopeVerified bool   `json:"empty_scope_verified"`
}

// Result is the terminal EP-002 conclusion and its controller-owned evidence.
type Result struct {
	State                 domain.State
	Ralphex               supervisor.Result
	RalphexMetadataRef    ledger.EvidenceRef
	Acceptance            acceptance.Result
	AuthorityEvidenceRef  ledger.EvidenceRef
	ValidationEvidenceRef ledger.EvidenceRef
	CandidateEvidenceRef  ledger.EvidenceRef
	MutationReceiptRef    ledger.EvidenceRef
	FailureReason         string
}

// Accepted reports whether independent controller acceptance produced the
// terminal state BRANCH_ACCEPTED.
func (r Result) Accepted() bool {
	return r.State == domain.StateBranchAccepted && r.Acceptance.Passed()
}

// Runner owns the state transitions for one validated authority.
type Runner struct {
	governed      authority.Authority
	capsule       authority.ContextCapsuleManifest
	provenance    TransitionProvenance
	events        EventAppender
	artifacts     supervisor.ArtifactWriter
	processes     CommandRunner
	controller    *governancev3.ControllerV1
	parsedCapsule contextcapsule.Capsule
	lifecycleMu   sync.Mutex
	started       bool
	resume        bool
	resumeOrdinal int
	finalization  FinalizationHook
	snapshots     SnapshotCoordinator
	parallelRuns  int
	// attempt is the Ralphex attempt the run is on: 1, then 2 for a fresh attempt (R3); a resumed run's is one more
	// than the attempts its ledger shows started (R6).
	attempt int
	// interrupted: the run is resumed after an interruption (RunResumeInterrupted, R6); freshAttemptUsed: R3's fresh
	// attempt has run (its ledger says so, for a resumed run), so it gets none more.
	interrupted      bool
	freshAttemptUsed bool
	// openModelOptions are the open-model start's seams; zero is live.
	openModelOptions openmodel.StartOptions
	// wall walls every Ralphex run (SetBuildWall, or loaded from wallFile by
	// Run, which must hold wallSHA256, the digest abcp serve probed); a runner
	// with neither runs unwalled, which only tests do.
	wall       *Wall
	wallFile   string
	wallSHA256 string
	// builders lets a dispatchable run take a builder slot when no local one is free (SetBuilderDispatch, builder pool
	// PR 2); nil keeps every run local.
	builders builderproto.Dispatcher
	// preferBuilder asks for a builder slot before a local one (SetBuilderPreferred).
	preferBuilder bool
	// acceptOnBuilders runs the branch acceptance of a run whose engine ran on a builder on that builder (PR 5,
	// SetBuilderAcceptance).
	acceptOnBuilders bool
	// prepareLosses counts the builders lost here before anything started on them (PR 4): they count toward
	// MaxBuilderLosses with the ledger's.
	prepareLosses int
}

// New constructs an EP-002 runner from validated authority and explicit
// ledger, evidence, and subprocess dependencies.
func New(governed authority.Authority, events EventAppender, artifacts supervisor.ArtifactWriter, processes CommandRunner) (*Runner, error) {
	return newRunner(governed, DerivedTransitionProvenance(governed), events, artifacts, processes, nil)
}

// NewWithController constructs the mandatory durable V3 execution path.
func NewWithController(governed authority.Authority, events EventAppender, artifacts supervisor.ArtifactWriter, processes CommandRunner, controller *governancev3.ControllerV1) (*Runner, error) {
	return newRunner(governed, DerivedTransitionProvenance(governed), events, artifacts, processes, controller)
}

// DerivedTransitionProvenance supplies a stable legacy mapping when an outer
// controller has not assigned explicit project/plan/attempt identifiers.
func DerivedTransitionProvenance(governed authority.Authority) TransitionProvenance {
	return TransitionProvenance{ProjectID: governed.Repository().Identity, PlanID: governed.Plan().SHA256, AttemptID: governed.RunID()}
}

// NewWithProvenance constructs a runner with explicit controller provenance.
func NewWithProvenance(governed authority.Authority, provenance TransitionProvenance, events EventAppender, artifacts supervisor.ArtifactWriter, processes CommandRunner) (*Runner, error) {
	return newRunner(governed, provenance, events, artifacts, processes, nil)
}

func newRunner(governed authority.Authority, provenance TransitionProvenance, events EventAppender, artifacts supervisor.ArtifactWriter, processes CommandRunner, controller *governancev3.ControllerV1) (*Runner, error) {
	if governed.RunID() == "" || governed.SHA256() == "" {
		return nil, errors.New("validated authority is required")
	}
	if events == nil {
		return nil, errors.New("event ledger is required")
	}
	if artifacts == nil {
		return nil, errors.New("evidence writer is required")
	}
	if processes == nil {
		return nil, errors.New("process supervisor is required")
	}
	if err := validateTransitionProvenance(provenance); err != nil {
		return nil, err
	}
	capsule, err := validateOperationAuthority(governed)
	if err != nil {
		return nil, err
	}
	capsuleData, err := os.ReadFile(capsule.Path)
	if err != nil {
		return nil, fmt.Errorf("read admitted context capsule: %w", err)
	}
	parsedCapsule, err := contextcapsule.Parse(capsuleData)
	if err != nil {
		return nil, fmt.Errorf("parse admitted context capsule: %w", err)
	}
	if autonomousDevelopmentCapsule(parsedCapsule) {
		if controller == nil || !governed.ControllerAdmitted() || governed.ControllerIdentity() == "" || governed.ControllerIdentity() != controller.ControllerIdentity() {
			return nil, errors.New("CAPSULE_LINEAGE_INVALID: exact repository governance controller admission is required")
		}
		if err := controller.AdmitWorkflowAuthority(governed.Repository().Path, governed.Repository().Identity, parsedCapsule.PolicyVersion, governed.SHA256()); err != nil {
			return nil, fmt.Errorf("revalidate repository governance controller admission: %w", err)
		}
	}
	if parsedCapsule.PolicyVersion == contextcapsule.PolicyVersionV3 {
		if _, ok := processes.(ContainedCommandRunner); !ok {
			return nil, errors.New("EXECUTION_BOUNDS_INVALID: Linux containment handoff is unavailable")
		}
	}
	return &Runner{governed: governed, capsule: capsule, provenance: provenance, events: events, artifacts: artifacts, processes: processes, controller: controller, parsedCapsule: parsedCapsule}, nil
}

// SetFinalizationHook binds the service-owned admission freeze used by the
// successful return edges. It must be configured before Run starts.
func (r *Runner) SetFinalizationHook(hook FinalizationHook) error {
	if r == nil || hook == nil {
		return errors.New("finalization hook is required")
	}
	r.lifecycleMu.Lock()
	defer r.lifecycleMu.Unlock()
	if r.started {
		return errors.New("runner has already started")
	}
	if r.finalization != nil {
		return errors.New("finalization hook is already configured")
	}
	r.finalization = hook
	return nil
}

// SetSnapshotCoordinator binds the service-root-wide snapshot authority used
// by every transition-state reconstruction and API-cancellation proof. It must
// be configured before Run starts.
func (r *Runner) SetSnapshotCoordinator(coordinator SnapshotCoordinator) error {
	if r == nil || coordinator == nil {
		return errors.New("snapshot coordinator is required")
	}
	r.lifecycleMu.Lock()
	defer r.lifecycleMu.Unlock()
	if r.started {
		return errors.New("runner has already started")
	}
	if r.snapshots != nil {
		return errors.New("snapshot coordinator is already configured")
	}
	r.snapshots = coordinator
	return nil
}

// SetParallelRuns sets how many runs of the repository may execute at once
// (design note docs/plans/parallel-builds.md); every run of a repository must
// use the same number. The default is one. It must be configured before Run
// starts.
func (r *Runner) SetParallelRuns(runs int) error {
	if r == nil || runs < 1 || runs > MaxParallelRuns {
		return fmt.Errorf("parallel runs must be between 1 and %d", MaxParallelRuns)
	}
	r.lifecycleMu.Lock()
	defer r.lifecycleMu.Unlock()
	if r.started {
		return errors.New("runner has already started")
	}
	r.parallelRuns = runs
	return nil
}

func autonomousDevelopmentCapsule(capsule contextcapsule.Capsule) bool {
	if capsule.PolicyVersion == contextcapsule.PolicyVersionV3 {
		return true
	}
	if capsule.PolicyVersion != contextcapsule.PolicyVersionV2 || capsule.OperationContext == nil {
		return false
	}
	switch capsule.OperationContext.Kind {
	case contextcapsule.OperationDesignPlanning, contextcapsule.OperationDesignReview,
		contextcapsule.OperationImplementation, contextcapsule.OperationImplementationReview,
		contextcapsule.OperationAcceptance, contextcapsule.OperationFinalReview,
		contextcapsule.OperationPRPublication, contextcapsule.OperationMergeAuthorization,
		contextcapsule.OperationPostMergeAcceptance:
		return true
	default:
		return false
	}
}

// RunResume re-enters a run that paused at HUMAN_DECISION_REQUIRED after a
// human decision was recorded. It reads the decision from the authoritative
// ledger and either aborts (FAILED) or restarts the implementation attempt
// (AUTHORITY_VALIDATED), then continues through branch acceptance.
func (r *Runner) RunResume(ctx context.Context) (Result, error) {
	r.resume = true
	return r.Run(ctx)
}

// Run executes exactly one governed implementation and branch-acceptance
// lifecycle. Process and acceptance failures are represented in Result;
// errors indicate that the controller itself could not preserve governance.
func (r *Runner) Run(ctx context.Context) (result Result, runErr error) {
	if ctx == nil {
		return result, errors.New("context is required")
	}
	r.lifecycleMu.Lock()
	if r.started {
		r.lifecycleMu.Unlock()
		return result, errors.New("runner can execute only once")
	}
	r.started = true
	r.lifecycleMu.Unlock()
	defer func() {
		var selected *apiCancellationSelected
		if errors.As(runErr, &selected) {
			result.State = domain.StateCancelled
			result.FailureReason = selected.cause.Error()
			runErr = nil
		}
	}()

	// A run executes under its run slots (one, or every slot for a run in the
	// shared checkout) and sets up under the repository execution lease, which a
	// worktree run releases once Ralphex has created its worktree.
	var repositoryLease *repositoryExecutionLease
	var slots *executionSlots
	// An open-model engine (Repo C design note OPEN_MODEL_ENGINES) is readied
	// first, before a run slot or the repository lease is taken, so a build
	// that waits for its provider holds up no other build: its key is read,
	// one of its model's build slots taken (held until Ralphex exits), the
	// provider asked when the manifest says so, and the model's Codex home
	// written. A provider that cannot take the build by its start deadline
	// fails it here, or leaves it to start on the manifest's fallback; once
	// Ralphex runs, the engine never changes. With builders (PR 6) it is
	// readied the same way, on df-live-1, before a builder is reserved, so a
	// run waiting for its model never holds a builder slot; its relay waits
	// until the run knows where its engine runs.
	var openModel *openmodel.Start
	var openModelUnavailable *openmodel.UnavailableError
	defer func() {
		if openModel != nil {
			runErr = errors.Join(runErr, openModel.Release())
		}
	}()
	// takeModelAgain takes an open-model run's model slot again before its next attempt's slot (PR 6): R3's attempt and a
	// recovery (PR 4) wait for their model as the first attempt does, before a builder is reserved or kept.
	takeModelAgain := func() error {
		if openModel != nil || r.governed.Executor().Provider == nil {
			return nil
		}
		var err error
		openModel, openModelUnavailable, err = r.beginOpenModel(ctx)
		return err
	}
	// onFallback: the open-model run starts on its fallback, the controller's own sign-in, which never goes to a builder.
	onFallback := func() bool { return openModel == nil && openModelUnavailable != nil }
	// A dispatchable run's first slot may be a builder's (builder pool, docs/plans/builder-pool-protocol.md §6.1): a
	// local slot when one is free, else a builder lease. Every later attempt, and every other run, is local.
	var builderLease builderproto.Lease
	var builderSignIn *builderproto.SignInSpec
	var remote *remoteBringBack
	var builderReleaseErr error
	firstLease := true
	// preparedLease is the lease whose builder holds the run's folder (its dispatch prepared there), and preparedHead the
	// run's branch that dispatch went on with ("" for a first dispatch): R3's fresh attempt goes through that lease, and
	// any other is dispatched afresh (builder pool PR 4).
	var preparedLease builderproto.Lease
	var preparedHead string
	// releaseBuilder gives the builder its slot back once the run's outcome needs it no more: its folder goes there.
	// releaseBuilderBecause says why to serve's log (a run paused for a person).
	releaseBuilderBecause := func(reason string) {
		if builderLease != nil {
			builderReleaseErr = errors.Join(builderReleaseErr, builderLease.ReleaseBecause(context.WithoutCancel(ctx), reason))
			builderLease = nil
		}
	}
	releaseBuilder := func() { releaseBuilderBecause("") }
	defer func() {
		releaseBuilder()
		runErr = errors.Join(runErr, builderReleaseErr)
	}()
	// slotAgain waits for a slot once more, local or another builder, as the first lease waited: a builder that refused
	// the dispatch as draining or busy (Stream B's review of PR 3), or one lost or moved (PR 4).
	var dispatchParallel int
	var dispatchCandidate BuilderCandidate
	slotAgain := func() error {
		// An open-model run's model slot first (PR 6); on its fallback, it waits for a local slot only.
		if err := takeModelAgain(); err != nil {
			return err
		}
		// Past the moves a run may make (MaxBuilderMoves), its next attempt waits for a local slot only: no builder's word
		// can send it round the pool for ever (PR 4).
		if moves, err := r.builderMoves(); err != nil || moves > maxBuilderMoves || onFallback() {
			acquired, err := acquireExecutionSlots(ctx, r.governed.Repository().Path, max(dispatchParallel, 1), !r.governed.Worktree().Enabled)
			if err != nil {
				return fmt.Errorf("acquire run slot: %w", err)
			}
			slots, builderLease = acquired, nil
			return nil
		}
		acquired, lease, err := r.acquireSlotOrBuilder(ctx, dispatchParallel, dispatchCandidate, true)
		if err != nil {
			return fmt.Errorf("acquire run slot: %w", err)
		}
		slots, builderLease = acquired, lease
		return nil
	}
	acquireLease := func() error {
		var err error
		if openModel, openModelUnavailable, err = r.beginOpenModel(ctx); err != nil {
			return err
		}
		if !repositoryExecutionLeasingSupported() {
			return nil
		}
		parallel := r.parallelRuns
		if parallel == 0 {
			parallel = 1
		}
		// An open-model run may go to a builder on its provider (PR 6), its model's slot held here already; on its fallback
		// it stays here.
		dispatch := firstLease && r.builders != nil && !onFallback()
		firstLease = false
		var candidate BuilderCandidate
		if dispatch {
			var notDispatchable error
			candidate, notDispatchable = r.dispatchable()
			dispatch, builderSignIn = notDispatchable == nil, candidate.SignIn
		}
		var acquired *executionSlots
		if dispatch {
			dispatchParallel, dispatchCandidate = parallel, candidate
			acquired, builderLease, err = r.acquireSlotOrBuilder(ctx, parallel, candidate, false)
		} else {
			acquired, err = acquireExecutionSlots(ctx, r.governed.Repository().Path, parallel, !r.governed.Worktree().Enabled)
		}
		if err != nil {
			return fmt.Errorf("acquire run slot: %w", err)
		}
		slots = acquired
		lease, err := acquireRepositoryExecutionLease(ctx, r.governed.Repository().Path)
		if err != nil {
			return fmt.Errorf("acquire repository execution lease: %w", err)
		}
		repositoryLease = lease
		if err := recoverExecutionPlanHandoffs(repositoryLease); err != nil {
			return fmt.Errorf("recover Ralphex execution plan handoffs: %w", err)
		}
		return nil
	}
	defer func() {
		if repositoryLease != nil {
			runErr = errors.Join(runErr, repositoryLease.Close())
		}
		if slots != nil {
			runErr = errors.Join(runErr, slots.Close())
		}
	}()

	// resumeAttempt is the attempt a run resumed after an interruption makes (R6), from RECOVERY_REQUIRED.
	resumeAttempt := 0
	if r.resume && r.interrupted {
		return result, errors.New("a run is resumed after a human decision or after an interruption, not both")
	}
	if r.resume {
		// Re-entry: the attempt already passed authority validation in its first
		// lifecycle. Perform the HUMAN_DECISION_REQUIRED -> next transition from
		// the recorded human decision, then continue implementation.
		result, err := r.resumeFromHumanDecision(ctx, result)
		if err != nil {
			return result, err
		}
		if result.State != domain.StateAuthorityValidated {
			return result, nil
		}
		if err := acquireLease(); err != nil {
			return r.fail(ctx, result, domain.StateAuthorityValidated, "resume-controller", err, nil)
		}
	} else if r.interrupted {
		// R6: the run passed authority validation in its first lifecycle; it goes on from RECOVERY_REQUIRED as a fresh
		// attempt, under its run slot and (until a walled run's setup is done) the repository lease again.
		var err error
		if resumeAttempt, err = r.beginResumeAfterInterruption(ctx); err != nil {
			return result, err
		}
		result.State = domain.StateRecoveryRequired
		if err := acquireLease(); err != nil {
			if ctx.Err() != nil {
				return r.cancel(ctx, result, domain.StateRecoveryRequired, "ralphex-adapter", err, nil)
			}
			return r.fail(ctx, result, domain.StateRecoveryRequired, "ralphex-adapter", err, nil)
		}
	} else {
		authorityRef, err := r.artifacts.WriteBytes("authority.json", "validated-authority", r.governed.CanonicalJSON())
		if err != nil {
			return result, fmt.Errorf("publish authority evidence: %w", err)
		}
		result.AuthorityEvidenceRef = authorityRef
		if err := r.appendCreated(authorityRef); err != nil {
			return result, err
		}
		result.State = domain.StateRunCreated
		failAuthorityValidation := func(validationErr error) (Result, error) {
			if ctx.Err() != nil {
				return r.cancel(ctx, result, domain.StateRunCreated, "authority-validator", validationErr, []ledger.EvidenceRef{authorityRef})
			}
			result.State = domain.StateFailed
			result.FailureReason = validationErr.Error()
			payload, refs := r.withFailureDetail(map[string]any{"reason": ledgerReason("authority-validator", validationErr, false)},
				r.stopDetail(ctx, domain.StateRunCreated, "authority-validator", validationErr, false), nil, []ledger.EvidenceRef{authorityRef})
			if appendErr := r.transition(ctx, domain.StateRunCreated, domain.StateFailed, "authority-validator", payload, r.withFailureText(validationErr, refs)); appendErr != nil {
				return result, errors.Join(validationErr, appendErr)
			}
			return result, fmt.Errorf("validate pinned authority: %w", validationErr)
		}
		if err := acquireLease(); err != nil {
			return failAuthorityValidation(err)
		}
		validation, err := validatePinnedIdentity(ctx, r.governed)
		if err != nil {
			return failAuthorityValidation(err)
		}
		validationRef, err := r.writeJSON("authority-validation.json", "authority-validation", validation)
		if err != nil {
			return result, fmt.Errorf("publish authority validation evidence: %w", err)
		}
		result.ValidationEvidenceRef = validationRef
		if err := r.transition(ctx, domain.StateRunCreated, domain.StateAuthorityValidated, "authority-validator", map[string]any{
			"authority_sha256": r.governed.SHA256(),
		}, []ledger.EvidenceRef{authorityRef, validationRef}); err != nil {
			return result, err
		}
		result.State = domain.StateAuthorityValidated
	}

	// An exact edit (Repo C design note BF01D_QUICK_EDIT.md §4.5) starts no
	// builder: it writes its branch itself, under the lease, then accepts it.
	if edit, ok := r.governed.ExactEdit(); ok {
		if r.resume {
			return r.fail(ctx, result, domain.StateAuthorityValidated, "exact-edit", errors.New("an exact edit run is never resumed"), nil)
		}
		return r.runExactEdit(ctx, result, edit, func() error {
			var err error
			if repositoryLease != nil {
				err = repositoryLease.Close()
				repositoryLease = nil
			}
			if slots != nil {
				err = errors.Join(err, slots.Close())
				slots = nil
			}
			return err
		})
	}

	// A walled run (Repo C design note BUILD_ISOLATION.md, phase 1) gets its own folder and repository while the setup
	// lease is held; the product repository is then needed only to bring its branch back, so the lease is let go.
	var walled *walledRun
	setupFrom := domain.StateAuthorityValidated
	if r.interrupted {
		setupFrom = domain.StateRecoveryRequired
	}
	if r.wall == nil && r.wallFile != "" {
		loaded, wallErr := LoadBuildWall(r.wallFile)
		if wallErr == nil && loaded.SHA256() != r.wallSHA256 {
			// abcp serve probed one wall file; a run never starts in another (the file changed since).
			wallErr = fmt.Errorf("%w: the wall file is not the one abcp serve probed (sha256 %s, probed %s)", ErrBuildWallUnavailable, loaded.SHA256(), r.wallSHA256)
		}
		if wallErr != nil {
			return r.fail(ctx, result, setupFrom, "build-wall", wallErr, nil)
		}
		r.wall = loaded
	}
	if r.wall != nil {
		var wallErr error
		if walled, wallErr = r.prepareWalledRun(ctx); wallErr != nil {
			return r.fail(ctx, result, setupFrom, "build-wall", wallErr, nil)
		}
		if repositoryLease != nil {
			if err := repositoryLease.Close(); err != nil {
				return r.fail(ctx, result, setupFrom, "build-wall", err, nil)
			}
			repositoryLease = nil
		}
	}

	// R3 (docs/plans/build-recovery.md §5): a run makes one Ralphex attempt, and one fresh attempt more when its profile
	// allows one and the first ended without its builder finishing.
	var first *firstAttempt
	var engineMounts []WallMount
	var engineEnv map[string]string
	if walled != nil {
		engineMounts, engineEnv = append([]WallMount{}, walled.mounts...), copyStrings(walled.env)
	}
	// R6: a run resumed after an interruption starts at the attempt after the ones its ledger shows, from
	// RECOVERY_REQUIRED, under the run slot taken above; R3's fresh attempt may still follow it.
	firstOfRun := 1
	if r.interrupted {
		firstOfRun = resumeAttempt
	}
	// recovering is the builder interruption the next attempt recovers from (builder pool PR 4: its builder lost, moved
	// off a draining builder, or its relay ended at a restart), "" for none. Its slot is taken before the attempt starts.
	recovering := ""
	for attempt := firstOfRun; ; attempt++ {
		r.attempt = attempt
		startFrom := domain.StateAuthorityValidated
		planHandoff := false
		recoveryOf := recovering
		recovering = ""
		resuming := r.interrupted && attempt == firstOfRun || recoveryOf != ""
		if resuming {
			startFrom = domain.StateRecoveryRequired
		}
		if attempt > firstOfRun && recoveryOf == "" {
			startFrom = domain.StateRetrying
			// The run slot, the open-model engine's build slot and (for an unwalled run) the repository execution lease
			// are taken again, as for the first attempt; a walled run needs no lease past its setup. A remote run keeps
			// its builder slot: its fresh attempt goes through the same dispatch (builder pool PR 3). An open-model one
			// takes its model's slot again first (PR 6), and one whose provider is unavailable now starts on its fallback
			// here, the builder given back; one that fails to start fails as it would here.
			if builderLease != nil {
				if err := takeModelAgain(); err != nil {
					return r.fail(ctx, result, startFrom, "ralphex-adapter", err, nil)
				}
				if onFallback() {
					releaseBuilder()
					preparedLease, preparedHead = nil, ""
					acquired, err := acquireExecutionSlots(ctx, r.governed.Repository().Path, max(dispatchParallel, 1), !r.governed.Worktree().Enabled)
					if err != nil {
						return r.fail(ctx, result, startFrom, "ralphex-adapter", fmt.Errorf("acquire run slot: %w", err), nil)
					}
					slots = acquired
				}
			} else if err := acquireLease(); err != nil {
				return r.fail(ctx, result, startFrom, "ralphex-adapter", err, nil)
			}
			if walled != nil && repositoryLease != nil {
				if err := repositoryLease.Close(); err != nil {
					return r.fail(ctx, result, startFrom, "build-wall", err, nil)
				}
				repositoryLease = nil
			}
		}
		configDir, err := os.MkdirTemp("", "abcp-ralphex-config-")
		if err != nil {
			return r.fail(ctx, result, startFrom, "ralphex-adapter", fmt.Errorf("create isolated Ralphex config directory: %w", err), nil)
		}
		defer os.RemoveAll(configDir)
		validationSpecPath, err := r.prepareValidationSpec(configDir)
		if err != nil {
			return r.fail(ctx, result, startFrom, "ralphex-adapter", err, nil)
		}
		// R2: the profile's task_retry_count goes to Ralphex through its isolated configuration; without one, Ralphex keeps
		// its own default and the configuration folder is as before.
		if retries := r.governed.Ralphex().TaskRetryCount; retries > 0 {
			if err := appendRalphexConfig(configDir, fmt.Sprintf("task_retry_count = %d", retries)); err != nil {
				return r.fail(ctx, result, startFrom, "ralphex-adapter", fmt.Errorf("write the Ralphex task retry count: %w", err), nil)
			}
		}
		if agents := r.governed.Ralphex().ReviewAgents; len(agents) > 0 {
			if err := ralphex.WriteReviewPrompt(configDir, agents); err != nil {
				return r.fail(ctx, result, startFrom, "ralphex-adapter", err, nil)
			}
		}
		// R3: a fresh attempt's task prompt is Ralphex's own with what the first attempt ended with after it; R6: a resumed
		// one's says the attempt before it was interrupted.
		if first != nil {
			if err := ralphex.WriteFreshAttemptPrompt(configDir, freshAttemptSummary(first.detail, first.body)); err != nil {
				return r.fail(ctx, result, startFrom, "ralphex-adapter", err, nil)
			}
		} else if resuming {
			if err := ralphex.WriteResumedAttemptPrompt(configDir); err != nil {
				return r.fail(ctx, result, startFrom, "ralphex-adapter", err, nil)
			}
		}
		var executionPlanPath string
		var cleanupExecutionPlan func() error
		if walled != nil {
			executionPlanPath, err = walled.executionPlanFor(ctx, r.governed.Plan(), attempt)
			cleanupExecutionPlan = walled.removePlanCopy
			planHandoff = walled.planCopy != ""
		} else {
			executionPlanPath, cleanupExecutionPlan, err = r.prepareExecutionPlan(ctx, repositoryLease)
			planHandoff = cleanupExecutionPlan != nil
		}
		if err == nil && resuming && walled == nil && planHandoff {
			// An unwalled run's untracked plan copy would be the same file again (only tests run unwalled).
			err = fmt.Errorf("%w: an unwalled run's untracked plan cannot be handed to Ralphex again", ErrNotResumable)
		}
		if err != nil {
			if cleanupExecutionPlan != nil {
				err = errors.Join(err, cleanupExecutionPlan())
			}
			return r.fail(ctx, result, startFrom, "ralphex-adapter", err, nil)
		}
		defer func() {
			if cleanupExecutionPlan != nil {
				runErr = errors.Join(runErr, cleanupExecutionPlan())
			}
		}()
		invocation, err := r.invocation(configDir, executionPlanPath)
		if err == nil {
			invocation.ValidationSpecPath = validationSpecPath
		}
		if err != nil {
			return r.fail(ctx, result, startFrom, "ralphex-adapter", err, nil)
		}
		// A walled build from a template copy reviews only what it did after the copy (reviewBaseBranch); a base that
		// cannot be written leaves Ralphex's own, as before.
		if walled != nil && walled.startReviewBase() {
			invocation.BaseRef = walled.reviewBase
		}
		// An engine lane (Repo C design note A6) replaces the inherited settings of
		// its engine for this build only. It is read now, so a changed or removed
		// file stops the build before the engine starts; only its name, SHA-256 and
		// setting names are recorded, never a value.
		var lane *enginelane.Lane
		if policy := r.governed.Executor(); policy.Lane != "" {
			loaded, err := enginelane.Load(policy.Lane, policy.LaneFile, policy.Executor)
			if err != nil {
				return r.fail(ctx, result, startFrom, "ralphex-adapter", err, nil)
			}
			lane = &loaded
			// Ralphex removes ANTHROPIC_API_KEY from Claude Code's environment unless asked to keep it.
			_, invocation.PreserveAnthropicAPIKey = loaded.Settings["ANTHROPIC_API_KEY"]
		}
		// A walled run's engine gets a home in the run's folder (an open-model engine's configuration is written there)
		// before its start is recorded, so the evidence names the home it runs with.
		engine := r.governed.Executor().Executor
		if walled != nil {
			if openModel == nil && openModelUnavailable != nil {
				engine = "codex"
			}
			walled.mounts, walled.env = append([]WallMount{}, engineMounts...), copyStrings(engineEnv)
			if err := walled.prepareEngine(engine, lane, openModel); err != nil {
				return r.fail(ctx, result, startFrom, "build-wall", err, nil)
			}
		}
		if err := r.applyOpenModel(configDir, &invocation, openModel, openModelUnavailable); err != nil {
			return r.fail(ctx, result, startFrom, "open-model-engine", err, nil)
		}
		argv, err := invocation.Argv()
		if err != nil {
			return r.fail(ctx, result, startFrom, "ralphex-adapter", err, nil)
		}
		ralphexTimeout, err := time.ParseDuration(r.governed.Ralphex().Timeout)
		if err != nil {
			return r.fail(ctx, result, startFrom, "ralphex-adapter", fmt.Errorf("parse governed Ralphex timeout: %w", err), nil)
		}
		environment := ralphexEnvironment(r.governed.Executor().Executor, r.capsule)
		startEvidence := map[string]any{"argv": argv, "timeout": r.governed.Ralphex().Timeout, "environment_policy": ralphexEnvironmentPolicy}
		if retries := r.governed.Ralphex().TaskRetryCount; retries > 0 {
			startEvidence["task_retry_count"] = retries
		}
		if first != nil {
			startEvidence["attempt"] = attempt
			startEvidence["fresh_attempt_after"] = string(first.detail.Cause)
		} else if resuming {
			startEvidence["attempt"] = attempt
			startEvidence["resume_after"] = string(runfailure.CauseInterrupted)
			if recoveryOf != "" {
				startEvidence[RecoveryOfKey] = recoveryOf
			}
		}
		if openModel != nil {
			// The provider's key as <ID>_API_KEY and CODEX_HOME: on a builder, in the start frame's environment only (PR 6).
			environment = openModel.Environment(environment)
		}
		if lane != nil {
			environment = lane.Environment(environment)
			startEvidence["engine_lane"], startEvidence["engine_lane_sha256"], startEvidence["engine_lane_keys"] = lane.Name, lane.SHA256, lane.Keys()
		}
		// A remote attempt's dispatch. A dispatch makes the run's folder on the builder, which builds and checks its own
		// wall; one that goes on with the run (a resume, a recovery, or R3's attempt moved off its builder) starts from
		// the run's branch as df-live-1 holds it and its mirrored progress (builder pool PR 4). R3's fresh attempt on the
		// builder that holds the folder goes through the same dispatch: the worktree's removal and the attempt's own
		// files, then a second start. A builder that refuses either as draining or busy, or is lost before anything
		// started there, gives its slot back, and the run waits for another, local or another builder; a loss counts.
		var prepared builderproto.Prepared
		var dispatchedResume *resumeBase
		dispatched := false
		for walled != nil && builderLease != nil {
			var prepareErr error
			if preparedLease == builderLease {
				spec, streams, err := walled.dispatchSpec(ctx, r.governed, configDir, engine, builderSignIn, nil, openModel)
				if err != nil {
					return r.fail(ctx, result, startFrom, "build-wall", err, nil)
				}
				attemptSpec, attemptStreams := attemptOf(spec, streams, attempt)
				if prepared, prepareErr = builderLease.Attempt(ctx, attemptSpec, attemptStreams); prepareErr == nil {
					break
				}
			} else {
				var resume *resumeBase
				if r.resume || r.interrupted || attempt > 1 {
					var err error
					if resume, err = walled.resumeBase(ctx); err != nil {
						return r.fail(ctx, result, startFrom, "build-wall", err, nil)
					}
				}
				spec, streams, err := walled.dispatchSpec(ctx, r.governed, configDir, engine, builderSignIn, resume, openModel)
				if err != nil {
					return r.fail(ctx, result, startFrom, "build-wall", err, nil)
				}
				if prepared, prepareErr = builderLease.Prepare(ctx, spec, streams); prepareErr == nil {
					dispatched, dispatchedResume = true, resume
					break
				}
			}
			if errors.Is(prepareErr, builderproto.ErrRelayEnded) {
				r.waitForOwnStop(ctx)
			}
			// serve said it was stopping (a planned restart): as a builder that refused the dispatch, never a loss.
			stopping := errors.Is(prepareErr, builderproto.ErrServeStopping)
			lost := errors.Is(prepareErr, builderproto.ErrBuilderLost) && !stopping
			if ctx.Err() != nil || !lost && !stopping && !errors.Is(prepareErr, builderproto.ErrBuilderBusy) {
				return r.failOnBuilder(ctx, result, startFrom, prepareErr, nil)
			}
			if lost {
				r.prepareLosses++
				losses, err := r.builderLosses()
				if err != nil || losses >= MaxBuilderLosses {
					return r.failOnBuilder(ctx, result, startFrom, prepareErr, nil)
				}
				r.noteRecovery(ctx, recoveryReason(prepareErr), attempt, losses)
			}
			releaseBuilder()
			preparedLease, preparedHead = nil, ""
			if err := slotAgain(); err != nil {
				return r.stopWaitingForSlot(ctx, result, startFrom, err)
			}
		}
		commandArgv, commandCwd := argv, r.governed.Repository().Path
		if walled != nil && builderLease != nil {
			// Only the engine's command runs there; the run's branch starts in the product repository as for a local build.
			environment = walled.environment(environment)
			if dispatched {
				if dispatchedResume == nil {
					if err := walled.startBranch(ctx); err != nil {
						return r.fail(ctx, result, startFrom, "build-wall", err, nil)
					}
					// The builder's fetch-back bundles build on the start commit, as its folder does.
					if walled.fetched != walled.startSHA {
						return r.fail(ctx, result, startFrom, "build-wall", fmt.Errorf("%w: the run's branch in the product repository is not at its start commit", ErrBuildWallUnavailable), nil)
					}
				}
				remote = newRemoteBringBack(walled)
				if openModel != nil {
					// The builder's relay log comes back beside the model's other homes, never shown to a build (PR 6).
					remote.relayLog = openModelRelayLog(openModel.Provider, r.governed.RunID())
				}
				remote.seed(dispatchedResume)
				builderLease.SetBringBack(remote)
				preparedLease, preparedHead = builderLease, ""
				if dispatchedResume != nil {
					preparedHead = dispatchedResume.head
				}
			}
			startEvidence["isolation"] = remoteIsolation(builderLease, prepared, walled.evidence, preparedHead)
			commandCwd = walled.repository
		} else if walled != nil {
			// An attempt here that goes on with a run whose attempts all ran on builders (PR 4) starts from its local
			// repository brought to the branch df-live-1 holds; once a build has run in it, it is the build's.
			if r.resume || r.interrupted || recoveryOf != "" {
				here, err := r.attemptRanHere()
				if err != nil {
					// Whether the local repository is ABCP's mirror or a build's is the ledger's to say: without it the
					// attempt cannot know it starts from the branch df-live-1 holds (as dispatchable refuses then too).
					return r.fail(ctx, result, startFrom, "build-wall", fmt.Errorf("%w: read the run's ledger for where its attempts ran: %v", ErrBuildWallUnavailable, err), nil)
				}
				if !here {
					if err := walled.startBranch(ctx); err != nil {
						return r.fail(ctx, result, startFrom, "build-wall", err, nil)
					}
					if err := walled.syncMirror(ctx); err != nil {
						return r.fail(ctx, result, startFrom, "build-wall", err, nil)
					}
				}
			}
			environment = walled.environment(environment)
			wallArgs, err := walled.args(r.governed, configDir)
			if err != nil {
				return r.fail(ctx, result, startFrom, "build-wall", err, nil)
			}
			if err := r.wall.Check(ctx, wallArgs); err != nil {
				return r.fail(ctx, result, startFrom, "build-wall", err, nil)
			}
			// Its wall starts, so the run's branch starts in the product repository, for every fetch back to fast-forward.
			if err := walled.startBranch(ctx); err != nil {
				return r.fail(ctx, result, startFrom, "build-wall", err, nil)
			}
			isolation := r.wall.Evidence(wallArgs)
			for key, value := range walled.evidence {
				isolation[key] = value
			}
			startEvidence["isolation"] = isolation
			commandArgv, commandCwd = append(append([]string{}, wallArgs...), argv...), walled.repository
			if attempt > 1 {
				if err := r.removeRetainedWorktree(ctx, walled.repository, wallArgs, walled.environment(gitexec.Environment())); err != nil {
					return r.fail(ctx, result, startFrom, "build-wall", err, nil)
				}
			}
		} else if attempt > 1 {
			if err := r.removeRetainedWorktree(ctx, r.governed.Repository().Path, nil, nil); err != nil {
				return r.fail(ctx, result, startFrom, "ralphex-adapter", err, nil)
			}
		}
		if attempt > 1 {
			startEvidence["retained_worktree_removed"] = true
		}
		// Where the engine runs is known now (PR 6): an open-model build on a builder runs through that builder's own relay,
		// its Codex home the builder's; one here starts its relay here. Its evidence names where.
		if openModel != nil {
			if walled != nil && builderLease != nil {
				if err := onBuilderOpenModel(openModel, prepared, remote.relayLog); err != nil {
					return r.failOnBuilder(ctx, result, startFrom, err, nil)
				}
			} else if err := openModel.StartRelay(); err != nil {
				return r.fail(ctx, result, startFrom, "open-model-engine", err, nil)
			}
		}
		if openModelEvidence := r.openModelEvidence(openModel, openModelUnavailable); openModelEvidence != nil {
			startEvidence["open_model"] = openModelEvidence
		}
		if err := r.transition(ctx, startFrom, domain.StateExecutionStarting, "governed-runner", startEvidence, nil); err != nil {
			return result, err
		}
		result.State = domain.StateExecutionStarting
		if err := r.transition(ctx, domain.StateExecutionStarting, domain.StateImplementing, "ralphex-adapter", map[string]any{"argv": argv}, nil); err != nil {
			return result, err
		}
		result.State = domain.StateImplementing

		command := supervisor.Command{
			Argv:    commandArgv,
			Cwd:     commandCwd,
			Env:     environment,
			Timeout: ralphexTimeout,
			Stdout:  supervisor.EvidenceSink{Writer: r.artifacts, Name: r.ralphexArtifactName("ralphex-stdout.log"), Kind: "ralphex-stdout"},
			Stderr:  supervisor.EvidenceSink{Writer: r.artifacts, Name: r.ralphexArtifactName("ralphex-stderr.log"), Kind: "ralphex-stderr"},
		}
		var reservation governancev3.InvocationReservationV1
		if invocation.Bounds != nil {
			admission, _ := r.governed.Governance()
			reservation, err = r.controller.ReserveRalphexInvocationV1(r.parsedCapsule, admission.Operation, admission.Mutation, admission.LeaseSHA256)
			if err != nil {
				return r.fail(ctx, result, domain.StateImplementing, "governance-controller", err, nil)
			}
		}
		var process supervisor.Result
		var processErr, commandErr error
		var containment *ContainmentEvidenceV1
		stopSetupWatch := func() {}
		if repositoryLease != nil && r.governed.Worktree().Enabled && attempt == 1 {
			stopSetupWatch = r.releaseLeaseAfterWorktreeSetup(ctx, repositoryLease)
			defer stopSetupWatch()
		}
		stopBringBack := func() {}
		if walled != nil && builderLease == nil {
			stopBringBack = walled.bringBackWhileRunning(ctx)
			defer stopBringBack()
		}
		if invocation.Bounds != nil {
			contained, ok := r.processes.(ContainedCommandRunner)
			if !ok {
				return r.fail(ctx, result, domain.StateImplementing, "ralphex-adapter", errors.New("EXECUTION_BOUNDS_INVALID: Linux containment handoff is unavailable"), nil)
			}
			evidence, containedErr := ContainmentEvidenceV1{}, error(nil)
			process, evidence, containedErr = contained.RunContained(ctx, command, ContainmentRequestV1{
				Identity: r.governed.RunID(), WallClockTimeout: invocation.Bounds.WallClockTimeout,
			})
			processErr = containedErr
			containment = &evidence
			if processErr == nil && (evidence.Kind != "ContainmentEvidenceV1" || evidence.ScopeIdentity == "" || evidence.Primitive != "cgroup-v2" || !evidence.MembershipVerified || !evidence.EmptyScopeVerified) {
				processErr = errors.New("EXECUTION_BOUNDS_INVALID: containment membership or empty-scope proof is invalid")
			}
		} else if builderLease != nil {
			process, processErr = builderLease.Run(ctx, command)
			commandErr = processErr
		} else {
			process, processErr = r.processes.Run(ctx, command)
		}
		stopSetupWatch()
		stopBringBack()
		// sideErr is what failed here around the command: a remote attempt is recovered only when nothing did.
		var sideErr error
		joinSide := func(err error) {
			processErr, sideErr = errors.Join(processErr, err), errors.Join(sideErr, err)
		}
		if cleanupExecutionPlan != nil {
			joinSide(cleanupExecutionPlan())
			cleanupExecutionPlan = nil
		}
		// The branch is brought back once more after Ralphex exits, before acceptance reads it in the product repository.
		// A remote run's builder brought it back before its exit; what came back is checked here, and the builder keeps
		// its slot until the run's outcome is known (a fresh attempt goes through the same dispatch).
		var onBuilder *builderProcessV1
		var bringBackErr error
		if builderLease != nil {
			bringBackErr = remote.finally(builderLease.Head())
			processErr = errors.Join(processErr, bringBackErr)
			onBuilder = builderProcess(builderLease, remote)
		} else if walled != nil {
			processErr = errors.Join(processErr, walled.bringBackFinally(context.WithoutCancel(ctx)))
		}
		if repositoryLease != nil {
			joinSide(repositoryLease.Close())
			repositoryLease = nil
		}
		if slots != nil {
			joinSide(slots.Close())
			slots = nil
		}
		if openModel != nil {
			joinSide(openModel.Release())
			openModel = nil
		}
		if invocation.Bounds != nil {
			if finishErr := r.controller.FinishRalphexInvocationV1(reservation); finishErr != nil {
				joinSide(finishErr)
			}
		}
		if invocation.Mode == ralphex.ModeReview {
			if reviewErr := validateReadOnlyReviewRepositoryV1(ctx, r.governed.Repository().Path, r.governed.Repository().StartSHA); reviewErr != nil {
				joinSide(reviewErr)
			}
		}
		result.Ralphex = process
		writeMetadata := func() (ledger.EvidenceRef, error) {
			return r.writeJSON(r.ralphexArtifactName("ralphex-process.json"), "ralphex-process-metadata", struct {
				Process           supervisor.Result      `json:"process"`
				EnvironmentPolicy string                 `json:"environment_policy"`
				EvidenceRefs      []ledger.EvidenceRef   `json:"evidence_refs"`
				Containment       *ContainmentEvidenceV1 `json:"containment,omitempty"`
				Builder           *builderProcessV1      `json:"builder,omitempty"`
			}{Process: process, EnvironmentPolicy: ralphexEnvironmentPolicy, EvidenceRefs: processRefs(process), Containment: containment, Builder: onBuilder})
		}
		// PR 4: a builder lost, moved off a draining builder, or a relay ended at a restart, with all that came back
		// applied, starts the attempt again in this abcp run: IMPLEMENTING -> RECOVERY_REQUIRED as R6 records an
		// interruption, the builder's slot given back, then another slot, local or on another builder, by the same rules,
		// and the next attempt from the run's branch as df-live-1 holds it and its mirrored progress. A loss counts: the
		// run's second fails it as builder_lost, as before; a move never counts.
		// A rewrite at any time is BRANCH_REWRITTEN, as for a local walled run, whatever else happened to the builder: it is
		// never resumed nor started again.
		if onBuilder != nil && errors.Is(processErr, ErrBranchRewritten) {
			releaseBuilder()
			if _, api := APICancelProvenance(ctx); api {
				return r.cancel(ctx, result, domain.StateImplementing, "ralphex-adapter", processErr, processRefs(process))
			}
			return r.fail(ctx, result, domain.StateImplementing, "ralphex-adapter", processErr, processRefs(process))
		}
		// A relay that ended without serve's word may be serve stopped with its runs (SIGTERM to them all): the run's own
		// stop is waited for a moment, so it takes R6's path rather than a loss.
		if onBuilder != nil && errors.Is(commandErr, builderproto.ErrRelayEnded) {
			r.waitForOwnStop(ctx)
		}
		if how := remoteRecovery(commandErr, bringBackErr); onBuilder != nil && how != "" && sideErr == nil && ctx.Err() == nil {
			losses, lossErr := r.builderLosses()
			counted := how == builderproto.RecoveryBuilderLost || how == builderproto.RecoveryRestart
			if counted {
				losses++
			}
			if lossErr == nil && r.resumeGate() && r.attemptCanStartAgain(invocation, walled != nil, planHandoff) && (!counted || losses < MaxBuilderLosses) {
				refs := processRefs(process)
				if metadataRef, err := writeMetadata(); err == nil {
					refs = append(refs, metadataRef)
				}
				interruption := recoveryInterruption(how)
				payload := map[string]any{"interruption": interruption, "recovery": RecoveryResume, "next_attempt": attempt + 1, "builder_losses": losses,
					"builder": map[string]any{"instance_id": onBuilder.InstanceID, "slot": onBuilder.Slot, "dispatch_id": onBuilder.DispatchID, "epoch": onBuilder.Epoch}}
				payload, refs = r.withFailureDetail(payload, r.failureDetail(runfailure.CauseInterrupted, runfailure.PhaseFrom(domain.StateImplementing)), nil, refs)
				if err := r.transition(ctx, domain.StateImplementing, domain.StateRecoveryRequired, RecoverySource, payload, refs); err != nil {
					return result, err
				}
				result.State, result.FailureReason = domain.StateRecoveryRequired, ""
				releaseBuilder()
				preparedLease, preparedHead = nil, ""
				r.noteRecovery(ctx, how, attempt+1, losses)
				if err := slotAgain(); err != nil {
					return r.stopWaitingForSlot(ctx, result, domain.StateRecoveryRequired, err)
				}
				recovering, first = interruption, nil
				continue
			}
		}
		if processErr != nil && onBuilder != nil && builderFailure(processErr) {
			// R6 (PR 4): a remote run abcp run was sent SIGTERM for stops at RECOVERY_REQUIRED for abcp serve to resume it,
			// whatever its builder did on the way out.
			if ctx.Err() != nil && r.resumableInterruption(ctx, invocation, walled != nil, planHandoff) {
				return r.interruptedOnBuilder(ctx, result, attempt, processRefs(process))
			}
			return r.failOnBuilder(ctx, result, domain.StateImplementing, processErr, processRefs(process))
		}
		if processErr != nil {
			if _, api := APICancelProvenance(ctx); api {
				releaseBuilder()
				return r.cancel(ctx, result, domain.StateImplementing, "ralphex-adapter", processErr, processRefs(process))
			}
			if isHumanDecisionFailure(process, processErr) {
				// A paused run never holds a builder: its branch and progress came back before its exit.
				releaseBuilderBecause(builderproto.ReleasePaused)
				return r.blockHumanDecision(ctx, result, process, processErr, processRefs(process))
			}
			releaseBuilder()
			return r.fail(ctx, result, domain.StateImplementing, "ralphex-adapter", processErr, processRefs(process))
		}
		metadataRef, err := writeMetadata()
		if err != nil {
			return r.fail(ctx, result, domain.StateImplementing, "ralphex-adapter", err, processRefs(process))
		}
		result.RalphexMetadataRef = metadataRef
		implementationRefs := append(processRefs(process), metadataRef)

		_, apiCancelActive := APICancelProvenance(ctx)
		if process.Outcome != supervisor.OutcomeSucceeded || apiCancelActive {
			terminal := domain.StateFailed
			if process.Outcome == supervisor.OutcomeCanceled || apiCancelActive {
				terminal = domain.StateCancelled
			}
			// R6: abcp run received SIGTERM (not an API cancellation) while the builder ran, and the run may be resumed:
			// the attempt stops at RECOVERY_REQUIRED, for abcp serve to start it again, instead of CANCELLED. However
			// Ralphex itself ended (the same SIGTERM may have reached it first), the run was interrupted.
			// A remote run is resumed so too (builder pool PR 4): its resume dispatches it afresh.
			interrupted := !apiCancelActive && r.resumableInterruption(ctx, invocation, walled != nil, planHandoff)
			if interrupted {
				terminal = domain.StateCancelled
			}
			if !interrupted && !apiCancelActive && process.Outcome != supervisor.OutcomeCanceled &&
				isHumanDecisionFailure(process, nil) {
				// A paused run never holds a builder: its branch and progress came back before its exit (PR 4: serve says so).
				releaseBuilderBecause(builderproto.ReleasePaused)
				return r.blockHumanDecision(ctx, result, process, nil, implementationRefs)
			}
			reason := fmt.Sprintf("Ralphex ended with outcome %s", process.Outcome)
			result.State = terminal
			result.FailureReason = reason
			payload := map[string]any{
				"outcome": process.Outcome, "exit_code": process.ExitCode, "signal": process.TerminatingSignal,
			}
			classification := classificationOfRalphexFailure(process, nil)
			if terminal == domain.StateFailed {
				// Why it failed, from the implementer's own output (the classifier's
				// fixed class, never the matched text), so a reader can tell a stop
				// that running again would get past from one it would not.
				payload["failure_class"] = string(classification.Class)
				payload["retryability"] = string(classification.Retryability)
			}
			// R1: how Ralphex ended, by its own lines: the cause, the failing check, the repair turns and retries it used,
			// and the check's own output as evidence.
			detail, body := r.ralphexEnding(ctx, process, classification, terminal == domain.StateCancelled)
			payload, implementationRefs = r.withFailureDetail(payload, detail, body, implementationRefs)
			if interrupted {
				payload["interruption"], payload["recovery"], payload["next_attempt"] = InterruptionSIGTERM, RecoveryResume, attempt+1
				if err := r.transition(ctx, domain.StateImplementing, domain.StateRecoveryRequired, "ralphex-adapter", payload, implementationRefs); err != nil {
					return result, err
				}
				result.State, result.FailureReason = domain.StateRecoveryRequired, "interrupted by SIGTERM: abcp serve resumes the run"
				return result, nil
			}
			// R3: the first attempt's builder ended without finishing; one fresh attempt starts on the branch before the
			// run fails, recorded as IMPLEMENTING -> RETRYING with how the first attempt ended. A resumed run (R6) that had
			// not used its fresh attempt still has it.
			if terminal == domain.StateFailed && !r.freshAttemptUsed && r.freshAttemptEligible(invocation, walled != nil, planHandoff, detail) {
				payload["recovery"], payload["next_attempt"] = "FRESH_ATTEMPT", attempt+1
				if err := r.transition(ctx, domain.StateImplementing, domain.StateRetrying, "ralphex-adapter", payload, implementationRefs); err != nil {
					return result, err
				}
				result.State, result.FailureReason = domain.StateRetrying, ""
				first = &firstAttempt{detail: detail, body: body}
				r.freshAttemptUsed = true
				continue
			}
			releaseBuilder()
			if err := r.transition(ctx, domain.StateImplementing, terminal, "ralphex-adapter", payload, implementationRefs); err != nil {
				return result, err
			}
			return result, nil
		}
		if invocation.Bounds != nil {
			admission, _ := r.governed.Governance()
			if admission.Operation == contextcapsule.OperationImplementationReview && admission.Mutation {
				candidateSHA, headErr := gitOutput(ctx, r.governed.Repository().Path, "rev-parse", "--verify", "HEAD^{commit}")
				if headErr != nil {
					return r.fail(ctx, result, domain.StateImplementing, "governance-controller", fmt.Errorf("resolve mutation result HEAD: %w", headErr), implementationRefs)
				}
				receipt, receiptErr := r.controller.CompleteMutationReceiptV1(r.governed.Repository().Path, r.parsedCapsule, admission.LeaseSHA256, candidateSHA)
				if receiptErr != nil {
					return r.fail(ctx, result, domain.StateImplementing, "governance-controller", receiptErr, implementationRefs)
				}
				receiptRef, writeErr := r.writeJSON("mutation-receipt.json", "mutation-receipt", receipt)
				if writeErr != nil {
					return r.fail(ctx, result, domain.StateImplementing, "governance-controller", writeErr, implementationRefs)
				}
				result.MutationReceiptRef = receiptRef
				implementationRefs = append(implementationRefs, receiptRef)
			}
		}

		transition := r.transition
		if invocation.Bounds != nil {
			transition = r.finalTransition
		}
		if err := transition(ctx, domain.StateImplementing, domain.StateImplementationCompleted, "ralphex-adapter", map[string]any{
			"outcome": process.Outcome, "exit_code": process.ExitCode,
		}, implementationRefs); err != nil {
			return result, err
		}
		result.State = domain.StateImplementationCompleted
		if invocation.Bounds != nil {
			// B can produce implementation/review evidence only. Acceptance and
			// BRANCH_ACCEPTED-equivalent authority require a derived exact-head C.
			return result, nil
		}
		// A remote run keeps its builder through its acceptance when the pool accepts on builders (PR 5): the acceptance
		// runs there, and the slot is given back once it ends. Otherwise it gives its builder back first, and its
		// acceptance runs here as a local run's.
		var acceptOn builderproto.Lease
		if r.acceptOnBuilders && builderLease != nil {
			acceptOn = builderLease
		} else {
			releaseBuilder()
		}
		return r.acceptBranch(ctx, result, implementationRefs, r.ownValidationPassed(process), acceptOn)
	}
}

// acceptBranch runs the branch acceptance of a run whose implementation has
// completed: the candidate is checked out on its own, the acceptance commands
// run on it, and the run ends BRANCH_ACCEPTED, FAILED, VALIDATION_UNAVAILABLE
// or CANCELLED. ownValidation says the run's own governed checks last passed,
// which lets a failing acceptance run once more when the profile allows it (R5).
// onBuilder, when set, is the lease of the builder the run's engine ran on: the
// acceptance runs there, in a checkout of its own, or again here from its start
// when that builder cannot (builder pool PR 5). The candidate's checks, and its
// checkout here, are made here either way.
func (r *Runner) acceptBranch(ctx context.Context, result Result, implementationRefs []ledger.EvidenceRef, ownValidation bool, onBuilder builderproto.Lease) (Result, error) {
	target, cleanup, err := r.prepareAcceptanceTarget(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return r.cancel(ctx, result, domain.StateImplementationCompleted, "acceptance-controller", err, implementationRefs)
		}
		return r.fail(ctx, result, domain.StateImplementationCompleted, "acceptance-controller", err, implementationRefs)
	}
	candidateRef, err := r.writeJSON("candidate-branch.json", "candidate-branch", target)
	if err != nil {
		cleanupErr := cleanup()
		return r.fail(ctx, result, domain.StateImplementationCompleted, "acceptance-controller", errors.Join(err, cleanupErr), implementationRefs)
	}
	result.CandidateEvidenceRef = candidateRef
	implementationRefs = append(implementationRefs, candidateRef)
	if err := r.transition(ctx, domain.StateImplementationCompleted, domain.StateBranchAcceptancePending, "acceptance-controller", nil, implementationRefs); err != nil {
		return result, errors.Join(err, cleanup())
	}
	result.State = domain.StateBranchAcceptancePending

	accepted, partial, here, acceptanceErr := r.acceptOn(ctx, acceptance.New(r.processes, r.artifacts), onBuilder, builderproto.PhaseAccept, target)
	cleanupErr := cleanup()
	if cleanupErr != nil {
		acceptanceErr = errors.Join(acceptanceErr, cleanupErr)
	}
	result.Acceptance = accepted
	// What a builder lost partway wrote stays in the ledger's evidence, beside the acceptance that decides.
	acceptanceRefs := append(partial, collectAcceptanceRefs(accepted)...)
	acceptanceRefs = append(acceptanceRefs, candidateRef)
	if here != "" {
		// The builder could not finish it: the second run, if any, runs here too.
		onBuilder = nil
	}
	// R5: a required command the run's own validation passed fails by its exit; the acceptance runs once more, and its
	// second run decides.
	var flaky *acceptance.CommandResult
	runs := 1
	if failing, byExit := acceptanceFailedByExit(accepted); ctx.Err() == nil && acceptanceErr == nil && byExit &&
		ownValidation && r.governed.AcceptanceReruns() > 0 {
		again, againPartial, againHere, againErr := r.acceptAgain(ctx, target, onBuilder)
		accepted, acceptanceErr, runs = again, againErr, 2
		if againHere != "" {
			here = againHere
		}
		result.Acceptance = accepted
		acceptanceRefs = append(acceptanceRefs, againPartial...)
		acceptanceRefs = append(acceptanceRefs, collectAcceptanceRefs(accepted)...)
		if againErr == nil && accepted.Passed() {
			flaky = &failing
		}
	}
	if ctx.Err() != nil {
		result.State = domain.StateCancelled
		result.FailureReason = ctx.Err().Error()
		payload, refs := r.withFailureDetail(withAcceptanceHere(map[string]any{
			"status": accepted.Status(), "reason": ledgerReason("acceptance-controller", ctx.Err(), true),
		}, here), r.stopDetail(ctx, domain.StateBranchAcceptancePending, "acceptance-controller", ctx.Err(), true), nil, acceptanceRefs)
		if err := r.transition(ctx, domain.StateBranchAcceptancePending, domain.StateCancelled, "acceptance-controller", payload, r.withFailureWords(result.FailureReason, refs)); err != nil {
			return result, errors.Join(acceptanceErr, err)
		}
		return result, cleanupErr
	}
	if acceptanceErr != nil {
		result.State = domain.StateValidationUnavailable
		result.FailureReason = accepted.FailureReason()
		if result.FailureReason == "" {
			result.FailureReason = acceptanceErr.Error()
		}
		// The reason's words can carry Git's or a process's error, with paths: the ledger keeps a code, the evidence the
		// words.
		payload, refs := r.withFailureDetail(withAcceptanceHere(acceptanceRuns(map[string]any{
			"status": accepted.Status(), "reason": "ACCEPTANCE_UNAVAILABLE",
		}, runs), here), r.failureDetail(runfailure.CauseAcceptanceUnavailable, runfailure.PhaseAcceptance), nil, acceptanceRefs)
		if err := r.transition(ctx, domain.StateBranchAcceptancePending, domain.StateValidationUnavailable, "acceptance-controller", payload, r.withFailureWords(result.FailureReason, refs)); err != nil {
			return result, errors.Join(acceptanceErr, err)
		}
		return result, fmt.Errorf("run branch acceptance: %w", acceptanceErr)
	}
	if !accepted.Passed() {
		result.State = domain.StateFailed
		result.FailureReason = accepted.FailureReason()
		// The built branch did not pass its acceptance checks: the request was
		// built and checked, and building it again the same way ends the same.
		detail, body := r.acceptanceEnding(accepted)
		payload, refs := r.withFailureDetail(withAcceptanceHere(acceptanceRuns(map[string]any{
			"status": accepted.Status(), "reason": "ACCEPTANCE_FAILED",
			"failure_class": string(blocker.ClassTaskNotCompleted), "retryability": string(blocker.RetryableAfterChange),
		}, runs), here), detail, body, acceptanceRefs)
		if err := r.transition(ctx, domain.StateBranchAcceptancePending, domain.StateFailed, "acceptance-controller", payload, r.withFailureWords(result.FailureReason, refs)); err != nil {
			return result, err
		}
		return result, nil
	}

	accept := withAcceptanceHere(map[string]any{"status": accepted.Status()}, here)
	if flaky != nil {
		flakyRef, err := r.writeAcceptanceFlaky(*flaky)
		if err != nil {
			return r.fail(ctx, result, domain.StateBranchAcceptancePending, "acceptance-controller", err, acceptanceRefs)
		}
		acceptanceRefs = append(acceptanceRefs, flakyRef)
		accept = acceptanceRuns(accept, runs)
		accept["acceptance_flaky"] = acceptanceCheck(*flaky)
	}
	if err := r.finalTransition(ctx, domain.StateBranchAcceptancePending, domain.StateBranchAccepted, "acceptance-controller", accept, acceptanceRefs); err != nil {
		return result, err
	}
	result.State = domain.StateBranchAccepted
	return result, nil
}

func validateReadOnlyReviewRepositoryV1(ctx context.Context, repository, expectedHEAD string) error {
	head, err := gitOutput(ctx, repository, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || head != expectedHEAD {
		return errors.New("FINAL_REVIEW_INVALIDATED: read-only review changed the exact repository HEAD")
	}
	status, err := gitOutput(ctx, repository, "status", "--porcelain=v1", "--untracked-files=all")
	if err != nil || status != "" {
		return errors.New("FINAL_REVIEW_INVALIDATED: read-only review left repository content dirty")
	}
	return nil
}

func (r *Runner) invocation(configDir, executionPlanPath string) (ralphex.Invocation, error) {
	policy := r.governed.Executor()
	executor := strings.ToLower(strings.TrimSpace(policy.Executor))
	if executor != "" && executor != "claude" && executor != "codex" {
		return ralphex.Invocation{}, fmt.Errorf("unsupported executor %q", executor)
	}
	invocation := ralphex.Invocation{
		BinaryPath:                r.governed.Ralphex().BinaryPath,
		PlanPath:                  executionPlanPath,
		ConfigDir:                 configDir,
		Mode:                      r.governed.Ralphex().Mode,
		Codex:                     executor == "codex",
		Worktree:                  r.governed.Worktree().Enabled,
		Branch:                    r.governed.Worktree().Branch,
		KeepWorktree:              r.governed.Worktree().Retain,
		TaskModel:                 policy.TaskModel,
		TaskEffort:                policy.TaskEffort,
		ReviewModel:               policy.ReviewModel,
		ReviewEffort:              policy.ReviewEffort,
		WaitOnLimit:               r.governed.Ralphex().WaitOnLimit,
		MaxIterations:             r.governed.Ralphex().MaxIterations,
		SessionTimeout:            r.governed.Ralphex().SessionTimeout,
		IdleTimeout:               r.governed.Ralphex().IdleTimeout,
		MaxInternalReviewPasses:   r.governed.Ralphex().MaxInternalReviewPasses,
		ExternalReviewTool:        r.governed.Ralphex().ExternalReviewTool,
		LongRunningSubprocessMode: r.governed.Ralphex().LongRunningSubprocessMode,
	}
	data, err := os.ReadFile(r.capsule.Path)
	if err != nil {
		return ralphex.Invocation{}, fmt.Errorf("read context capsule for invocation: %w", err)
	}
	capsule, err := contextcapsule.Parse(data)
	if err != nil {
		return ralphex.Invocation{}, fmt.Errorf("parse context capsule for invocation: %w", err)
	}
	if capsule.PolicyVersion == contextcapsule.PolicyVersionV3 {
		if capsule.PhaseAuthority == nil || capsule.PhaseAuthority.ExecutionBounds == nil {
			return ralphex.Invocation{}, errors.New("EXECUTION_BOUNDS_INVALID: B V3 execution bounds are absent")
		}
		runtime := r.governed.Ralphex()
		invocation.BaseRef = r.governed.Repository().StartSHA
		invocation.Bounds = capsule.PhaseAuthority.ExecutionBounds
		invocation.Capability = runtime.Capability
		invocation.BinarySHA256 = runtime.BinarySHA256
		invocation.SourceSHA = runtime.SourceSHA
	}
	return invocation, nil
}

// beginOpenModel readies a build whose manifest names an open-model provider
// (openmodel.Begin). When the provider cannot take the build before its start
// deadline and the manifest names a fallback, it answers why, and the build
// starts on the fallback; any other failure fails the build. It answers
// nothing for a manifest without a provider.
func (r *Runner) beginOpenModel(ctx context.Context) (*openmodel.Start, *openmodel.UnavailableError, error) {
	policy := r.governed.Executor()
	if policy.Provider == nil {
		return nil, nil, nil
	}
	provider := *policy.Provider
	options := r.openModelOptions
	options.Run = r.governed.RunID()
	// A run that may go to a builder readies its engine without its relay (PR 6): it starts here once the run knows its
	// engine runs here, and a builder serves its own otherwise.
	options.DeferRelay = options.DeferRelay || r.builders != nil
	start, err := openmodel.Begin(ctx, provider, policy.TaskModel, options)
	if err != nil {
		var unavailable *openmodel.UnavailableError
		if errors.As(err, &unavailable) && provider.OnUnavailable == openmodel.UnavailableFallback && provider.Fallback != nil && ctx.Err() == nil {
			return nil, unavailable, nil
		}
		return nil, nil, err
	}
	return start, nil, nil
}

// applyOpenModel sets a readied open-model build's invocation: the provider's
// id for the task and the review, at the manifest's levels or else the model's
// default (a part with no level gets a Ralphex configuration that sends none);
// or, when the provider could not take it, the fallback's models and levels on
// the controller's own Codex.
func (r *Runner) applyOpenModel(configDir string, invocation *ralphex.Invocation, start *openmodel.Start, unavailable *openmodel.UnavailableError) error {
	policy := r.governed.Executor()
	if policy.Provider == nil {
		return nil
	}
	if start == nil {
		if unavailable == nil || policy.Provider.Fallback == nil {
			return errors.New("OPEN_MODEL_ENGINE_UNAVAILABLE: the open-model engine was not readied")
		}
		fallback := openModelFallback(*policy.Provider.Fallback)
		invocation.TaskModel, invocation.TaskEffort = fallback.TaskModel, fallback.TaskEffort
		invocation.ReviewModel, invocation.ReviewEffort = fallback.ReviewModel, fallback.ReviewEffort
		return nil
	}
	invocation.TaskModel, invocation.ReviewModel = start.Model.ID, start.Model.ID
	invocation.TaskEffort, invocation.ReviewEffort = start.Model.Effort(policy.TaskEffort), start.Model.Effort(policy.ReviewEffort)
	if invocation.TaskEffort == "" || invocation.ReviewEffort == "" {
		// Ralphex's own default level (high) would otherwise reach Codex for a
		// part that names none; an empty one sends none.
		if err := appendRalphexConfig(configDir, "codex_reasoning_effort ="); err != nil {
			return fmt.Errorf("write the Ralphex configuration for %s: %w", start.Model.Name, err)
		}
	}
	return nil
}

// openModelFallback is the fallback as Ralphex runs it: its review on its task's model when it names none, or Ralphex
// would review on its own default model.
func openModelFallback(fallback openmodel.Fallback) openmodel.Fallback {
	if fallback.ReviewModel == "" {
		fallback.ReviewModel = fallback.TaskModel
	}
	return fallback
}

// openModelEvidence answers what an open-model build's start records, once the run knows where its engine runs (PR 6):
// the provider, model and configuration it runs on (on a builder, the builder's relay and config.toml), never the key;
// or, on the fallback, the provider it was meant for and why not.
func (r *Runner) openModelEvidence(start *openmodel.Start, unavailable *openmodel.UnavailableError) map[string]any {
	policy := r.governed.Executor()
	switch {
	case policy.Provider == nil:
		return nil
	case start != nil:
		return start.Evidence()
	case unavailable != nil && policy.Provider.Fallback != nil:
		return openmodel.FallbackEvidence(*policy.Provider, policy.TaskModel, openModelFallback(*policy.Provider.Fallback), unavailable)
	}
	return nil
}

// appendRalphexConfig adds one "key = value" line to the isolated Ralphex configuration file (<config-dir>/config),
// which Ralphex merges over its embedded defaults key by key.
func appendRalphexConfig(configDir, line string) error {
	file, err := os.OpenFile(filepath.Join(configDir, "config"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := file.WriteString(line + "\n")
	return errors.Join(writeErr, file.Close())
}

func (r *Runner) prepareValidationSpec(configDir string) (string, error) {
	runtime := r.governed.Ralphex()
	if runtime.LongRunningSubprocessMode != "orchestrator" {
		return "", nil
	}
	if len(runtime.Validation) == 0 {
		return "", errors.New("governed orchestrator validation commands are absent")
	}
	type command struct {
		ID               string   `json:"id"`
		Argv             []string `json:"argv"`
		Cwd              string   `json:"cwd,omitempty"`
		Timeout          string   `json:"timeout"`
		ExpectedDuration string   `json:"expected_duration,omitempty"`
		StallTimeout     string   `json:"stall_timeout,omitempty"`
	}
	spec := struct {
		SchemaVersion int       `json:"schema_version"`
		Commands      []command `json:"commands"`
	}{SchemaVersion: 1}
	for _, configured := range runtime.Validation {
		argv := append([]string(nil), configured.Argv...)
		for i, arg := range argv {
			if arg == "{{repository_base_sha}}" {
				argv[i] = r.governed.Repository().StartSHA
			}
		}
		spec.Commands = append(spec.Commands, command{ID: configured.ID, Argv: argv, Cwd: configured.Cwd, Timeout: configured.Timeout, ExpectedDuration: configured.ExpectedDuration, StallTimeout: configured.StallTimeout})
	}
	data, err := json.Marshal(spec)
	if err != nil {
		return "", fmt.Errorf("marshal governed validation spec: %w", err)
	}
	path := filepath.Join(configDir, "abcp-validation-v1.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", fmt.Errorf("write governed validation spec: %w", err)
	}
	return path, nil
}

// prepareExecutionPlan keeps the immutable authority plan separate from the
// mutable plan Ralphex ticks and archives. A tracked authority plan is already
// present in a worktree. Product-admission plans are deliberately Git-ignored,
// however, so Ralphex cannot detect and copy them when it creates its worktree.
// For that case the controller creates a bounded untracked copy only after the
// clean-tree and authority-hash checks have passed.
func (r *Runner) prepareExecutionPlan(ctx context.Context, lease *repositoryExecutionLease) (string, func() error, error) {
	plan := r.governed.Plan()
	if !r.governed.Worktree().Enabled {
		return plan.Path, nil, nil
	}
	repository := r.governed.Repository()
	relative, err := filepath.Rel(repository.Path, plan.Path)
	if err != nil || relative == "." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
		return "", nil, errors.New("prepare Ralphex execution plan: governed plan is outside the repository")
	}
	tracked := exec.CommandContext(ctx, "git", "cat-file", "blob", repository.StartSHA+":"+filepath.ToSlash(relative))
	tracked.Dir = repository.Path
	tracked.Env = gitexec.Environment()
	trackedContents, err := tracked.Output()
	if err == nil {
		trackedSum := sha256.Sum256(trackedContents)
		if hex.EncodeToString(trackedSum[:]) != plan.SHA256 {
			return "", nil, errors.New("governed plan blob in start commit differs from governed plan")
		}
		return plan.Path, nil, nil
	} else {
		var exitError *exec.ExitError
		if !errors.As(err, &exitError) || exitError.ExitCode() != 128 {
			return "", nil, fmt.Errorf("inspect governed plan in start commit: %w", err)
		}
	}

	contents, err := os.ReadFile(plan.Path)
	if err != nil {
		return "", nil, fmt.Errorf("read governed plan for Ralphex execution copy: %w", err)
	}
	sum := sha256.Sum256([]byte(r.governed.RunID()))
	runDigest := hex.EncodeToString(sum[:])
	relativePath := filepath.ToSlash(filepath.Join(ralphex.ExecutionPlanHandoffPrefixV1+runDigest, "plan.md"))
	directory := filepath.Join(repository.Path, filepath.Dir(filepath.FromSlash(relativePath)))
	owner := executionPlanHandoffOwnerV1{
		Kind: executionPlanOwnerKind, SchemaVersion: 1, RunID: r.governed.RunID(),
		RelativePath: relativePath, SHA256: plan.SHA256,
	}
	ownerPath, handoffLock, err := writeExecutionPlanHandoffOwner(lease, owner)
	if err != nil {
		return "", nil, fmt.Errorf("record Ralphex execution plan ownership: %w", err)
	}
	// The handoff is removed under the repository execution lease; a worktree
	// run has released it by then, so it is taken again for that moment.
	cleanup := func() error {
		active := lease
		if !lease.held() {
			retaken, err := acquireRepositoryExecutionLease(context.WithoutCancel(ctx), repository.Path)
			if err != nil {
				return errors.Join(fmt.Errorf("retake repository execution lease to remove Ralphex execution plan: %w", err), handoffLock.Close())
			}
			defer retaken.Close()
			active = retaken
		}
		return errors.Join(removeExecutionPlanHandoff(active, ownerPath), handoffLock.Close())
	}
	if err := os.Mkdir(directory, 0o700); err != nil {
		_ = cleanup()
		return "", nil, fmt.Errorf("create Ralphex execution plan directory: %w", err)
	}
	path := filepath.Join(directory, "plan.md")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		_ = cleanup()
		return "", nil, fmt.Errorf("create Ralphex execution plan copy: %w", err)
	}
	written, writeErr := file.Write(contents)
	if writeErr == nil && written != len(contents) {
		writeErr = io.ErrShortWrite
	}
	syncErr := file.Sync()
	closeErr := file.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil {
		_ = cleanup()
		return "", nil, fmt.Errorf("write Ralphex execution plan copy: %w", errors.Join(writeErr, syncErr, closeErr))
	}
	copySHA, err := hashFile(path)
	if err != nil || copySHA != plan.SHA256 {
		_ = cleanup()
		return "", nil, errors.Join(errors.New("Ralphex execution plan copy differs from governed plan"), err)
	}
	copyRelative, err := filepath.Rel(repository.Path, path)
	if err != nil {
		_ = cleanup()
		return "", nil, fmt.Errorf("resolve Ralphex execution plan copy: %w", err)
	}
	status, err := gitOutput(ctx, repository.Path, "status", "--porcelain=v1", "--untracked-files=all", "--", filepath.ToSlash(copyRelative))
	if err != nil || status != "?? "+filepath.ToSlash(copyRelative) {
		_ = cleanup()
		return "", nil, errors.Join(errors.New("Ralphex execution plan copy is not visible to Git for worktree handoff"), err)
	}
	return path, cleanup, nil
}

type repositoryExecutionLease struct {
	mu         sync.Mutex
	file       *os.File
	repository string
	ownersDir  string
}

// executionSlots are the run slots a run holds while Ralphex executes.
type executionSlots struct {
	mu    sync.Mutex
	files []*os.File
}

// releaseLeaseAfterWorktreeSetup releases the repository execution lease once
// the run's branch carries a commit past the start commit (Ralphex has created
// the worktree and committed the plan copy on the branch), or after
// worktreeSetupTimeout, so another run can set up while this one executes. The
// returned stop ends the watcher and waits for it; it may be called repeatedly.
func (r *Runner) releaseLeaseAfterWorktreeSetup(ctx context.Context, lease *repositoryExecutionLease) func() {
	repository := r.governed.Repository()
	branch := "refs/heads/" + r.governed.Worktree().Branch + "^{commit}"
	done, finished := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		deadline := time.NewTimer(worktreeSetupTimeout)
		defer deadline.Stop()
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-deadline.C:
				_ = lease.Close()
				return
			case <-ticker.C:
				head, err := gitOutput(context.WithoutCancel(ctx), repository.Path, "rev-parse", "--verify", "--quiet", branch)
				if err == nil && head != "" && head != repository.StartSHA {
					_ = lease.Close()
					return
				}
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(done); <-finished }) }
}

type executionPlanHandoffOwnerV1 struct {
	Kind          string `json:"kind"`
	SchemaVersion int    `json:"schema_version"`
	RunID         string `json:"run_id"`
	RelativePath  string `json:"relative_path"`
	SHA256        string `json:"sha256"`
}

func recoverExecutionPlanHandoffs(lease *repositoryExecutionLease) error {
	if !lease.held() {
		return errors.New("repository execution lease is required")
	}
	if err := ensureProtectedRunDirectory(filepath.Dir(lease.ownersDir)); err != nil {
		return err
	}
	if err := ensureProtectedRunDirectory(lease.ownersDir); err != nil {
		return err
	}
	entries, err := os.ReadDir(lease.ownersDir)
	if err != nil {
		return err
	}
	if len(entries) > maxExecutionPlanOwners {
		return errors.New("too many Ralphex execution plan ownership records")
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasSuffix(name, ".lock") && validLowerDigest(strings.TrimSuffix(name, ".lock")) {
			// A lock with its record is handled with the record. One without a
			// record whose owner is gone is left over from a removal or a write
			// that was interrupted.
			if _, err := os.Lstat(filepath.Join(lease.ownersDir, strings.TrimSuffix(name, ".lock")+".json")); err == nil {
				continue
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			path := filepath.Join(lease.ownersDir, name)
			live, err := executionPlanHandoffLive(path)
			if err != nil {
				return err
			}
			if !live {
				if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
			}
			continue
		}
		if strings.HasSuffix(name, ".json.tmp") && validLowerDigest(strings.TrimSuffix(name, ".json.tmp")) {
			info, infoErr := entry.Info()
			if infoErr != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
				return errors.Join(errors.New("invalid temporary Ralphex execution plan ownership record"), infoErr)
			}
			if err := os.Remove(filepath.Join(lease.ownersDir, name)); err != nil {
				return err
			}
			continue
		}
		if !strings.HasSuffix(name, ".json") || !validLowerDigest(strings.TrimSuffix(name, ".json")) {
			return errors.New("invalid Ralphex execution plan ownership record name")
		}
		// A live run holds the lock beside its record: its handoff stays.
		live, err := executionPlanHandoffLive(filepath.Join(lease.ownersDir, strings.TrimSuffix(name, ".json")+".lock"))
		if err != nil {
			return err
		}
		if live {
			continue
		}
		if err := removeExecutionPlanHandoff(lease, filepath.Join(lease.ownersDir, name)); err != nil {
			return err
		}
	}
	return syncRunDirectory(lease.ownersDir)
}

// writeExecutionPlanHandoffOwner records the run's handoff ownership and
// returns the run's lock beside the record, which the run holds until its
// handoff is removed.
func writeExecutionPlanHandoffOwner(lease *repositoryExecutionLease, owner executionPlanHandoffOwnerV1) (string, *os.File, error) {
	if !lease.held() {
		return "", nil, errors.New("repository execution lease is required")
	}
	if err := ensureProtectedRunDirectory(filepath.Dir(lease.ownersDir)); err != nil {
		return "", nil, err
	}
	if err := ensureProtectedRunDirectory(lease.ownersDir); err != nil {
		return "", nil, err
	}
	digest := sha256.Sum256([]byte(owner.RunID))
	name := hex.EncodeToString(digest[:]) + ".json"
	if err := validateExecutionPlanHandoffOwner(owner, name); err != nil {
		return "", nil, err
	}
	data, err := json.Marshal(owner)
	if err != nil {
		return "", nil, err
	}
	lockPath := filepath.Join(lease.ownersDir, strings.TrimSuffix(name, ".json")+".lock")
	handoffLock, err := lockExecutionPlanHandoff(lockPath)
	if err != nil {
		return "", nil, err
	}
	abandon := func() {
		_ = os.Remove(lockPath)
		_ = handoffLock.Close()
	}
	path := filepath.Join(lease.ownersDir, name)
	temporary := path + ".tmp"
	file, err := os.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		abandon()
		return "", nil, err
	}
	written, writeErr := file.Write(data)
	if writeErr == nil && written != len(data) {
		writeErr = io.ErrShortWrite
	}
	closeErr := errors.Join(file.Sync(), file.Close())
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(temporary)
		abandon()
		return "", nil, errors.Join(writeErr, closeErr)
	}
	if err := os.Link(temporary, path); err != nil {
		_ = os.Remove(temporary)
		abandon()
		return "", nil, err
	}
	if err := os.Remove(temporary); err != nil {
		_ = os.Remove(path)
		abandon()
		return "", nil, err
	}
	if err := syncRunDirectory(lease.ownersDir); err != nil {
		_ = os.Remove(path)
		abandon()
		return "", nil, err
	}
	return path, handoffLock, nil
}

func removeExecutionPlanHandoff(lease *repositoryExecutionLease, ownerPath string) error {
	owner, err := readExecutionPlanHandoffOwner(ownerPath)
	if err != nil {
		return err
	}
	digest := sha256.Sum256([]byte(owner.RunID))
	if filepath.Base(ownerPath) != hex.EncodeToString(digest[:])+".json" {
		return errors.New("Ralphex execution plan ownership filename does not match run")
	}
	path := filepath.Join(lease.repository, filepath.FromSlash(owner.RelativePath))
	directory := filepath.Dir(path)
	if info, statErr := os.Lstat(path); statErr == nil {
		if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
			return errors.New("owned Ralphex execution plan is not a protected regular file")
		}
		observed, hashErr := hashFile(path)
		if hashErr != nil || observed != owner.SHA256 {
			return errors.Join(errors.New("owned Ralphex execution plan hash changed"), hashErr)
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	if info, statErr := os.Lstat(directory); statErr == nil {
		if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
			return errors.New("owned Ralphex execution plan directory is not protected")
		}
		if err := os.Remove(directory); err != nil {
			return err
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	if err := os.Remove(ownerPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Remove(strings.TrimSuffix(ownerPath, ".json") + ".lock"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncRunDirectory(lease.ownersDir)
}

func readExecutionPlanHandoffOwner(path string) (executionPlanHandoffOwnerV1, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return executionPlanHandoffOwnerV1{}, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > maxExecutionPlanOwnerBytes {
		return executionPlanHandoffOwnerV1{}, errors.New("invalid Ralphex execution plan ownership record")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return executionPlanHandoffOwnerV1{}, err
	}
	var owner executionPlanHandoffOwnerV1
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&owner); err != nil {
		return executionPlanHandoffOwnerV1{}, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return executionPlanHandoffOwnerV1{}, errors.New("Ralphex execution plan ownership record has trailing data")
	}
	if err := validateExecutionPlanHandoffOwner(owner, filepath.Base(path)); err != nil {
		return executionPlanHandoffOwnerV1{}, err
	}
	return owner, nil
}

func validateExecutionPlanHandoffOwner(owner executionPlanHandoffOwnerV1, name string) error {
	if owner.Kind != executionPlanOwnerKind || owner.SchemaVersion != 1 || owner.RunID == "" || !validLowerDigest(owner.SHA256) {
		return errors.New("invalid Ralphex execution plan ownership record")
	}
	digest := sha256.Sum256([]byte(owner.RunID))
	runDigest := hex.EncodeToString(digest[:])
	wantRelative := ralphex.ExecutionPlanHandoffPrefixV1 + runDigest + "/plan.md"
	if owner.RelativePath != wantRelative || name != runDigest+".json" {
		return errors.New("Ralphex execution plan ownership binding is invalid")
	}
	return nil
}

func ensureProtectedRunDirectory(path string) error {
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return errors.Join(errors.New("Ralphex execution plan ownership directory is not protected"), err)
	}
	return nil
}

// withoutLiveExecutionPlanHandoffs leaves out of a porcelain status the plan
// copies of runs still executing beside this one (design note
// docs/plans/parallel-builds.md): an untracked
// abcp-ralphex-plan-<run digest>/plan.md whose owner holds the lock beside its
// ownership record. Anything else, an abandoned handoff included, still counts.
func withoutLiveExecutionPlanHandoffs(ctx context.Context, repository, status string) (string, error) {
	if status == "" || !repositoryExecutionLeasingSupported() {
		return status, nil
	}
	ownersDir := ""
	kept := make([]string, 0)
	for _, line := range strings.Split(status, "\n") {
		path, untracked := strings.CutPrefix(line, "?? ")
		digest, isHandoff := strings.CutPrefix(path, ralphex.ExecutionPlanHandoffPrefixV1)
		digest, isHandoff = strings.CutSuffix(digest, "/plan.md")
		if !untracked || !isHandoff || !validLowerDigest(digest) {
			kept = append(kept, line)
			continue
		}
		if ownersDir == "" {
			common, err := gitCommonDirectory(ctx, repository)
			if err != nil {
				return "", err
			}
			ownersDir = executionPlanOwnersDirectory(common, repository)
		}
		owner, err := readExecutionPlanHandoffOwner(filepath.Join(ownersDir, digest+".json"))
		if err != nil || validateExecutionPlanHandoffOwner(owner, digest+".json") != nil {
			kept = append(kept, line)
			continue
		}
		live, err := executionPlanHandoffLive(filepath.Join(ownersDir, digest+".lock"))
		if err != nil {
			return "", err
		}
		if !live {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n"), nil
}

func executionPlanOwnersDirectory(common, repository string) string {
	sum := sha256.Sum256([]byte(repository))
	return filepath.Join(common, executionPlanOwnerRoot, hex.EncodeToString(sum[:]))
}

func syncRunDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(directory.Sync(), directory.Close())
}

func (r *Runner) appendCreated(authorityRef ledger.EvidenceRef) error {
	event, err := ledger.NewEvent(r.governed.RunID(), string(domain.StateRunCreated), actorController, "governed-runner")
	if err != nil {
		return fmt.Errorf("create RUN_CREATED event: %w", err)
	}
	event.Payload = map[string]any{"state": domain.StateRunCreated, "authority_sha256": r.governed.SHA256()}
	event.EvidenceRefs = []ledger.EvidenceRef{authorityRef}
	r.applyTransitionProvenance(&event)
	if err := r.events.Append(event); err != nil {
		return fmt.Errorf("append RUN_CREATED event: %w", err)
	}
	return nil
}

func (r *Runner) transition(ctx context.Context, from, to domain.State, source string, payload map[string]any, refs []ledger.EvidenceRef) error {
	return r.transitionWithFinalization(ctx, from, to, source, payload, refs, false)
}

func (r *Runner) finalTransition(ctx context.Context, from, to domain.State, source string, payload map[string]any, refs []ledger.EvidenceRef) error {
	return r.transitionWithFinalization(ctx, from, to, source, payload, refs, true)
}

func (r *Runner) transitionWithFinalization(ctx context.Context, from, to domain.State, source string, payload map[string]any, refs []ledger.EvidenceRef, successfulReturn bool) (resultErr error) {
	if ctx == nil {
		return errors.New("transition context is required")
	}
	if !ep002State(to) {
		return fmt.Errorf("EP-002 runner cannot transition to %s", to)
	}
	if err := domain.ValidateTransition(from, to); err != nil {
		return fmt.Errorf("validate %s -> %s transition: %w", from, to, err)
	}
	r.lifecycleMu.Lock()
	snapshots := r.snapshots
	r.lifecycleMu.Unlock()
	if snapshots != nil {
		// Cancellation is part of the durable transition being selected, not a
		// reason to abandon its authoritative reconstruction. Acquisition starts
		// with the caller context; if cancellation wins before the operation is
		// invoked, one bounded close-out attempt can still select the durable
		// terminal edge. Acquiring before the transition lease preserves the
		// service action lock order.
		invoked := false
		operation := func() error {
			invoked = true
			return r.transitionWithReservedSnapshot(ctx, from, to, source, payload, refs, successfulReturn)
		}
		if ctx.Err() == nil {
			err := snapshots.WithSnapshot(ctx, operation)
			if invoked || ctx.Err() == nil || (!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)) {
				return err
			}
		}
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), runnerSnapshotCloseWait)
		defer cancel()
		return snapshots.WithSnapshot(closeCtx, operation)
	}
	return r.transitionWithReservedSnapshot(ctx, from, to, source, payload, refs, successfulReturn)
}

func (r *Runner) transitionWithReservedSnapshot(ctx context.Context, from, to domain.State, source string, payload map[string]any, refs []ledger.EvidenceRef, successfulReturn bool) (resultErr error) {
	atomic, ok := r.events.(atomicTransitionEventAppender)
	if !ok {
		return errors.New("atomic run-transition appender is required")
	}
	lease, err := atomic.AcquireRunTransition(r.governed.RunID())
	if err != nil {
		return fmt.Errorf("acquire %s transition selection: %w", to, err)
	}
	defer func() { resultErr = errors.Join(resultErr, lease.Close()) }()
	current, err := r.currentStateUnderTransitionLease(atomic)
	if err != nil {
		return err
	}
	if current != from {
		return fmt.Errorf("run transition selection advanced from %s to %s", from, current)
	}
	selectedCancellation := false
	if _, api := APICancelProvenance(ctx); api {
		if to != domain.StateCancelled {
			selectedCancellation = true
			to = domain.StateCancelled
			payload = map[string]any{"reason": context.Cause(ctx).Error()}
			if err := domain.ValidateTransition(from, to); err != nil {
				return fmt.Errorf("select API cancellation from %s: %w", from, err)
			}
		}
		payload, err = r.cancellationPayload(ctx, payload)
		if err != nil {
			return err
		}
	}
	if successfulReturn && !selectedCancellation && r.finalization != nil {
		if err := r.finalization.BeginClose(ctx); err != nil {
			return fmt.Errorf("freeze successful run finalization: %w", err)
		}
	}
	event, err := ledger.NewEvent(r.governed.RunID(), eventStateTransition, actorController, source)
	if err != nil {
		return fmt.Errorf("create %s transition: %w", to, err)
	}
	event.StateFrom = from
	event.StateTo = to
	r.applyTransitionProvenance(&event)
	event.Payload = payload
	event.EvidenceRefs = append([]ledger.EvidenceRef(nil), refs...)
	if err := atomic.AppendOrVerifyLeased(event, lease); err != nil {
		return fmt.Errorf("append %s transition: %w", to, err)
	}
	if selectedCancellation {
		return &apiCancellationSelected{cause: context.Cause(ctx)}
	}
	return nil
}

func (r *Runner) currentStateUnderTransitionLease(snapshotter eventSnapshotter) (domain.State, error) {
	data, _, err := snapshotter.Snapshot()
	if err != nil || len(data) == 0 || data[len(data)-1] != '\n' {
		return "", errors.Join(errors.New("atomic run-transition history is unavailable"), err)
	}
	current := domain.State("")
	seen := make(map[string]struct{})
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 4096), 256<<10)
	for scanner.Scan() {
		var event ledger.Event
		if json.Unmarshal(scanner.Bytes(), &event) != nil || event.Validate() != nil || event.RunID != r.governed.RunID() {
			return "", errors.New("atomic run-transition history is invalid")
		}
		if _, duplicate := seen[event.EventID]; duplicate {
			return "", errors.New("atomic run-transition history contains a duplicate event")
		}
		seen[event.EventID] = struct{}{}
		if event.StateFrom == "" {
			if event.EventType == string(domain.StateRunCreated) {
				state, _ := event.Payload["state"].(string)
				if current != "" || state != string(domain.StateRunCreated) {
					return "", errors.New("atomic run-transition initial state is invalid")
				}
				current = domain.StateRunCreated
			}
			continue
		}
		if current == "" || event.StateFrom != current {
			return "", errors.New("atomic run-transition chronology is invalid")
		}
		current = event.StateTo
	}
	if scanner.Err() != nil || current == "" {
		return "", errors.Join(errors.New("atomic run-transition history is incomplete"), scanner.Err())
	}
	return current, nil
}

func (r *Runner) applyTransitionProvenance(event *ledger.Event) {
	event.ProjectID = r.provenance.ProjectID
	event.PlanID = r.provenance.PlanID
	event.AttemptID = r.provenance.AttemptID
}

func validateTransitionProvenance(value TransitionProvenance) error {
	for name, field := range map[string]string{"project": value.ProjectID, "plan": value.PlanID, "attempt": value.AttemptID} {
		if field == "" || len(field) > 4096 || strings.TrimSpace(field) != field || strings.IndexAny(field, "\r\n\x00") >= 0 {
			return fmt.Errorf("%s transition provenance is invalid", name)
		}
	}
	return nil
}

func (r *Runner) fail(ctx context.Context, result Result, from domain.State, source string, cause error, refs []ledger.EvidenceRef) (Result, error) {
	result.State = domain.StateFailed
	result.FailureReason = cause.Error()
	payload, refs := r.withFailureDetail(map[string]any{"reason": ledgerReason(source, cause, false)}, r.stopDetail(ctx, from, source, cause, false), nil, refs)
	if err := r.transition(ctx, from, domain.StateFailed, source, payload, r.withFailureText(cause, refs)); err != nil {
		return result, errors.Join(cause, err)
	}
	return result, cause
}

func (r *Runner) cancel(ctx context.Context, result Result, from domain.State, source string, cause error, refs []ledger.EvidenceRef) (Result, error) {
	result.State = domain.StateCancelled
	result.FailureReason = cause.Error()
	payload, refs := r.withFailureDetail(map[string]any{"reason": ledgerReason(source, cause, true)}, r.stopDetail(ctx, from, source, cause, true), nil, refs)
	if err := r.transition(ctx, from, domain.StateCancelled, source, payload, r.withFailureText(cause, refs)); err != nil {
		return result, errors.Join(cause, err)
	}
	return result, nil
}

// FailureReasonEvidenceName is the evidence body that keeps a failed, cancelled or unvalidated run's cause in words,
// for the operator; a later one of the same run is failure-reason-2.txt, -3 and so on (evidence is never overwritten).
// A forget removes them with the run's other evidence bodies, their hashes kept.
const FailureReasonEvidenceName = "failure-reason.txt"

// maxFailureReasons bounds the failure-reason bodies of one run.
const maxFailureReasons = 16

var ledgerSource = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)

// ledgerReason is the reason a FAILED or CANCELLED transition records in the ledger: a fixed code from the step that
// stopped the run, never the cause's text, which can carry the person's words or file names (an exact edit's names the
// file it could not change). The ledger is kept when a run is forgotten, so none of its payloads may (Repo C design
// note APP_DELETION.md §4); the text is kept in the run's failure-reason evidence instead (withFailureText).
func ledgerReason(source string, cause error, cancelled bool) string {
	if errors.Is(cause, ErrExactEditDoesNotApply) {
		return "EXACT_EDIT_DOES_NOT_APPLY"
	}
	step := "RUN"
	if ledgerSource.MatchString(source) {
		step = strings.ToUpper(strings.ReplaceAll(source, "-", "_"))
	}
	if cancelled {
		return step + "_CANCELLED"
	}
	return step + "_FAILED"
}

// withFailureText writes the cause's text as the run's failure-reason evidence and answers refs with it, under the
// first of its names not taken (an earlier stop whose transition did not land keeps its own). The evidence is the
// operator's account of the stop; a run that cannot write it still stops, with refs as they were.
func (r *Runner) withFailureText(cause error, refs []ledger.EvidenceRef) []ledger.EvidenceRef {
	if r.artifacts == nil || cause == nil {
		return refs
	}
	return r.withFailureWords(cause.Error(), refs)
}

func (r *Runner) withFailureWords(text string, refs []ledger.EvidenceRef) []ledger.EvidenceRef {
	if r.artifacts == nil || text == "" {
		return refs
	}
	for i := 1; i <= maxFailureReasons; i++ {
		name := FailureReasonEvidenceName
		if i > 1 {
			name = fmt.Sprintf("failure-reason-%d.txt", i)
		}
		ref, err := r.artifacts.WriteBytes(name, "failure-reason", []byte(text+"\n"))
		if err == nil {
			return append(append([]ledger.EvidenceRef{}, refs...), ref)
		}
		if !errors.Is(err, evidence.ErrArtifactExists) {
			return refs
		}
	}
	return refs
}

func (r *Runner) writeJSON(name, kind string, value any) (ledger.EvidenceRef, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return ledger.EvidenceRef{}, err
	}
	return r.artifacts.WriteBytes(name, kind, data)
}

func ep002State(state domain.State) bool {
	switch state {
	case domain.StateAuthorityValidated, domain.StateExecutionStarting, domain.StateImplementing, domain.StateRetrying,
		domain.StateImplementationCompleted, domain.StateBranchAcceptancePending, domain.StateBranchAccepted,
		domain.StateValidationUnavailable, domain.StateHumanDecisionRequired, domain.StateRecoveryRequired, domain.StateFailed, domain.StateCancelled:
		return true
	default:
		return false
	}
}

type identityValidation struct {
	RepositoryPath       string            `json:"repository_path"`
	RepositoryID         string            `json:"repository_identity,omitempty"`
	HeadSHA              string            `json:"head_sha"`
	Branch               string            `json:"branch,omitempty"`
	WorkingTreeClean     bool              `json:"working_tree_clean"`
	Remotes              map[string]string `json:"remotes,omitempty"`
	PlanSHA256           string            `json:"plan_sha256"`
	BinarySHA256         string            `json:"ralphex_binary_sha256"`
	ContextCapsuleSHA256 string            `json:"context_capsule_sha256,omitempty"`
	AuthoritySHA256      string            `json:"authority_sha256"`
}

func validatePinnedIdentity(ctx context.Context, governed authority.Authority) (identityValidation, error) {
	repository := governed.Repository()
	plan := governed.Plan()
	binary := governed.Ralphex()
	validation := identityValidation{
		RepositoryPath:  repository.Path,
		Remotes:         make(map[string]string),
		AuthoritySHA256: governed.SHA256(),
	}

	var err error
	validation.PlanSHA256, err = hashFile(plan.Path)
	if err != nil {
		return validation, fmt.Errorf("hash governed plan: %w", err)
	}
	if validation.PlanSHA256 != plan.SHA256 {
		return validation, errors.New("governed plan SHA256 changed after authority validation")
	}
	validation.BinarySHA256, err = hashFile(binary.BinaryPath)
	if err != nil {
		return validation, fmt.Errorf("hash Ralphex binary: %w", err)
	}
	if validation.BinarySHA256 != binary.BinarySHA256 {
		return validation, errors.New("Ralphex binary SHA256 changed after authority validation")
	}
	capsule, present := governed.ContextCapsule()
	if !present {
		return validation, errors.New("verified v2 context capsule is required before execution")
	}
	verified, err := contextcapsule.VerifyFile(repository.Path, capsule.Path)
	if err != nil {
		return validation, fmt.Errorf("verify context capsule before execution: %w", err)
	}
	validation.ContextCapsuleSHA256 = verified.SHA256
	if validation.ContextCapsuleSHA256 != capsule.SHA256 {
		return validation, errors.New("context capsule SHA256 changed after authority validation")
	}
	if verified.PolicyVersion != contextcapsule.PolicyVersionV2 && verified.PolicyVersion != contextcapsule.PolicyVersionV3 {
		return validation, fmt.Errorf("context capsule policy version changed to %q after authority validation", verified.PolicyVersion)
	}
	repositoryRoot, err := gitOutput(ctx, repository.Path, "rev-parse", "--show-toplevel")
	if err != nil {
		return validation, fmt.Errorf("resolve repository root: %w", err)
	}
	repositoryRoot, err = filepath.EvalSymlinks(repositoryRoot)
	if err != nil {
		return validation, fmt.Errorf("canonicalize repository root: %w", err)
	}
	if filepath.Clean(repositoryRoot) != repository.Path {
		return validation, fmt.Errorf("governed repository path %q is not Git repository root %q", repository.Path, repositoryRoot)
	}
	if governed.Worktree().Enabled {
		branch := governed.Worktree().Branch
		checked, checkErr := gitOutput(ctx, repository.Path, "check-ref-format", "--branch", branch)
		if checkErr != nil || checked != branch {
			return validation, fmt.Errorf("invalid governed worktree branch %q", branch)
		}
		exists, existsErr := localBranchExists(ctx, repository.Path, branch)
		if existsErr != nil {
			return validation, fmt.Errorf("inspect governed worktree branch: %w", existsErr)
		}
		if exists {
			return validation, fmt.Errorf("governed worktree branch %q already exists", branch)
		}
	}

	validation.HeadSHA, err = gitOutput(ctx, repository.Path, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return validation, fmt.Errorf("resolve repository HEAD: %w", err)
	}
	if validation.HeadSHA != repository.StartSHA {
		return validation, fmt.Errorf("repository HEAD %s does not match governed start SHA %s", validation.HeadSHA, repository.StartSHA)
	}
	if repository.DefaultBranch != "" {
		validation.Branch, err = gitOutput(ctx, repository.Path, "symbolic-ref", "--quiet", "--short", "HEAD")
		if err != nil {
			return validation, fmt.Errorf("resolve repository branch: %w", err)
		}
		if validation.Branch != repository.DefaultBranch {
			return validation, fmt.Errorf("repository branch %q does not match governed default branch %q", validation.Branch, repository.DefaultBranch)
		}
	}
	status, err := gitOutput(ctx, repository.Path, "status", "--porcelain=v1", "--untracked-files=all")
	if err != nil {
		return validation, fmt.Errorf("inspect repository working tree: %w", err)
	}
	status, err = withoutLiveExecutionPlanHandoffs(ctx, repository.Path, status)
	if err != nil {
		return validation, fmt.Errorf("inspect repository working tree: %w", err)
	}
	validation.WorkingTreeClean = status == ""
	if !validation.WorkingTreeClean {
		return validation, errors.New("governed repository working tree is not clean")
	}
	if err := validateRalphexLocalConfiguration(repository.Path); err != nil {
		return validation, err
	}

	names := make([]string, 0, len(repository.Remotes))
	for name := range repository.Remotes {
		names = append(names, name)
	}
	sort.Strings(names)
	actualNamesOutput, err := gitOutput(ctx, repository.Path, "remote")
	if err != nil {
		return validation, fmt.Errorf("enumerate repository remotes: %w", err)
	}
	var actualNames []string
	if actualNamesOutput != "" {
		actualNames = strings.Split(actualNamesOutput, "\n")
	}
	sort.Strings(actualNames)
	if len(actualNames) != len(names) {
		return validation, fmt.Errorf("repository remote set does not match governed remotes")
	}
	for index := range names {
		if actualNames[index] != names[index] {
			return validation, fmt.Errorf("repository remote set does not match governed remotes")
		}
	}
	for _, name := range names {
		actual, remoteErr := gitOutput(ctx, repository.Path, "remote", "get-url", "--all", name)
		if remoteErr != nil {
			return validation, fmt.Errorf("resolve repository remote %q: %w", name, remoteErr)
		}
		if actual != repository.Remotes[name] {
			return validation, fmt.Errorf("repository remote %q does not match governed URL", name)
		}
		push, pushErr := gitOutput(ctx, repository.Path, "remote", "get-url", "--push", "--all", name)
		if pushErr != nil {
			return validation, fmt.Errorf("resolve repository remote %q push URL: %w", name, pushErr)
		}
		if push != repository.Remotes[name] {
			return validation, fmt.Errorf("repository remote %q push URL does not match governed URL", name)
		}
		validation.Remotes[name] = actual
	}
	validation.RepositoryID = repository.Identity
	return validation, nil
}

func validateRalphexLocalConfiguration(repositoryPath string) error {
	boundary := filepath.Join(repositoryPath, ".ralphex")
	info, err := os.Lstat(boundary)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect repository-local Ralphex configuration boundary: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return errors.New("repository-local .ralphex configuration boundary must not be a symlink")
	}
	if !info.IsDir() {
		return errors.New("repository-local .ralphex configuration boundary must be a directory")
	}

	for _, name := range []string{"config", "prompts", "agents"} {
		override := filepath.Join(boundary, name)
		if _, err := os.Lstat(override); err == nil {
			return fmt.Errorf("repository-local .ralphex/%s configuration is not allowed for governed execution", name)
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect repository-local .ralphex/%s configuration: %w", name, err)
		}
	}
	return nil
}

func ralphexEnvironment(executor string, capsule authority.ContextCapsuleManifest) []string {
	keys := []string{
		"HOME", "PATH", "LANG", "LANGUAGE", "LC_ALL", "LC_CTYPE", "TZ", "TERM",
		"TMPDIR", "XDG_CACHE_HOME", "XDG_CONFIG_HOME", "SSL_CERT_FILE", "SSL_CERT_DIR",
		"HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "NO_PROXY",
		"https_proxy", "http_proxy", "all_proxy", "no_proxy",
	}
	switch executor {
	case "codex":
		keys = append(keys,
			"CODEX_HOME", "OPENAI_API_KEY", "OPENAI_BASE_URL", "OPENAI_ORG_ID", "OPENAI_PROJECT_ID",
			"AZURE_OPENAI_API_KEY", "AZURE_OPENAI_ENDPOINT",
		)
	case "claude":
		keys = append(keys,
			"CLAUDE_CONFIG_DIR", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL",
		)
	}
	environment := make([]string, 0, len(keys)+2)
	for _, key := range keys {
		if value, ok := os.LookupEnv(key); ok {
			environment = append(environment, key+"="+value)
		}
	}
	environment = append(environment,
		"ABCP_CONTEXT_CAPSULE_PATH="+capsule.Path,
		"ABCP_CONTEXT_CAPSULE_SHA256="+capsule.SHA256,
	)
	return environment
}

func validateOperationAuthority(governed authority.Authority) (authority.ContextCapsuleManifest, error) {
	capsule, present := governed.ContextCapsule()
	if !present {
		return authority.ContextCapsuleManifest{}, errors.New("verified v2 context capsule is required for legacy execution; V3 successor is required after activation")
	}
	verified, err := contextcapsule.VerifyFile(governed.Repository().Path, capsule.Path)
	if err != nil {
		return authority.ContextCapsuleManifest{}, fmt.Errorf("verify operation context capsule: %w", err)
	}
	if verified.SHA256 != capsule.SHA256 {
		return authority.ContextCapsuleManifest{}, fmt.Errorf("context capsule SHA256 mismatch: authority binds %s, verified exact bytes are %s", capsule.SHA256, verified.SHA256)
	}
	mode := governed.Ralphex().Mode
	if verified.PolicyVersion == contextcapsule.PolicyVersionV2 {
		if verified.BaseSHA != governed.Repository().StartSHA {
			return authority.ContextCapsuleManifest{}, fmt.Errorf("context capsule base SHA %s does not match governed start SHA %s", verified.BaseSHA, governed.Repository().StartSHA)
		}
		if err := validateOperationMode(verified.OperationKind, mode, false); err != nil {
			return authority.ContextCapsuleManifest{}, err
		}
	} else if verified.PolicyVersion == contextcapsule.PolicyVersionV3 {
		admission, present := governed.Governance()
		if !present {
			return authority.ContextCapsuleManifest{}, errors.New("CAPSULE_USAGE_INVALID: V3 governance admission is required")
		}
		capsuleData, err := os.ReadFile(capsule.Path)
		if err != nil {
			return authority.ContextCapsuleManifest{}, fmt.Errorf("read V3 operation capsule: %w", err)
		}
		parsed, err := contextcapsule.Parse(capsuleData)
		if err != nil {
			return authority.ContextCapsuleManifest{}, fmt.Errorf("parse V3 operation capsule: %w", err)
		}
		if _, err := governancev3.ValidateCandidateV1(governed.Repository().Path, parsed, governed.Repository().StartSHA); err != nil {
			return authority.ContextCapsuleManifest{}, fmt.Errorf("validate V3 invocation candidate: %w", err)
		}
		if err := validateOperationMode(admission.Operation, mode, admission.Mutation); err != nil {
			return authority.ContextCapsuleManifest{}, err
		}
	} else {
		return authority.ContextCapsuleManifest{}, fmt.Errorf("context capsule policy version %q cannot authorize governed execution; %s or activated %s is required", verified.PolicyVersion, contextcapsule.PolicyVersionV2, contextcapsule.PolicyVersionV3)
	}
	policy := governed.Executor()
	// An open-model engine's levels are the ones its model accepts, which the
	// authority already checked (Repo C design note OPEN_MODEL_ENGINES); the
	// controller's own Codex runs at xhigh only.
	if strings.EqualFold(strings.TrimSpace(policy.Executor), "codex") && policy.Provider == nil {
		if policy.TaskEffort != "xhigh" {
			return authority.ContextCapsuleManifest{}, fmt.Errorf("Codex task_effort must be xhigh, got %q", policy.TaskEffort)
		}
		if policy.ReviewEffort != "xhigh" {
			return authority.ContextCapsuleManifest{}, fmt.Errorf("Codex review_effort must be xhigh, got %q", policy.ReviewEffort)
		}
	}
	if mode == ralphex.ModeFull || mode == ralphex.ModeTasksOnly {
		plan, err := os.ReadFile(governed.Plan().Path)
		if err != nil {
			return authority.ContextCapsuleManifest{}, fmt.Errorf("read implementation task plan: %w", err)
		}
		sections, err := countIncompleteExecutableSections(plan)
		if err != nil {
			return authority.ContextCapsuleManifest{}, fmt.Errorf("inspect implementation task plan: %w", err)
		}
		if sections > 1 {
			return authority.ContextCapsuleManifest{}, fmt.Errorf("implementation operation plan contains %d incomplete executable Task/Iteration sections; maximum is 1", sections)
		}
	}
	return capsule, nil
}

func validateOperationMode(kind contextcapsule.OperationKind, mode ralphex.Mode, mutation bool) error {
	switch mode {
	case ralphex.ModeFull:
		if mutation {
			return fmt.Errorf("Ralphex full mode cannot expose the controller review-to-lease-to-fix boundary")
		}
		if kind != contextcapsule.OperationImplementation {
			return fmt.Errorf("Ralphex mode %q requires operation kind %q, got %q", mode, contextcapsule.OperationImplementation, kind)
		}
	case ralphex.ModeTasksOnly:
		if kind != contextcapsule.OperationImplementation && !(kind == contextcapsule.OperationImplementationReview && mutation) {
			return fmt.Errorf("Ralphex mode %q requires operation kind %q or a leased %q fix, got %q", mode, contextcapsule.OperationImplementation, contextcapsule.OperationImplementationReview, kind)
		}
	case ralphex.ModeReview:
		if mutation {
			return fmt.Errorf("Ralphex review mode is read-only and cannot consume a mutation lease")
		}
		if kind != contextcapsule.OperationDesignReview && kind != contextcapsule.OperationImplementationReview {
			return fmt.Errorf("Ralphex mode %q requires operation kind %q or %q, got %q", mode, contextcapsule.OperationDesignReview, contextcapsule.OperationImplementationReview, kind)
		}
	default:
		return fmt.Errorf("unsupported Ralphex mode %q for operation kind %q", mode, kind)
	}
	return nil
}

func countIncompleteExecutableSections(plan []byte) (int, error) {
	scanner := bufio.NewScanner(strings.NewReader(string(plan)))
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	inExecutableSection := false
	currentIncomplete := false
	inFence := false
	fenceMarker := byte(0)
	fenceLength := 0
	fenceLine := 0
	incompleteSections := 0
	finishSection := func() {
		if inExecutableSection && currentIncomplete {
			incompleteSections++
		}
		inExecutableSection = false
		currentIncomplete = false
	}
	lineNumber := 0
	for scanner.Scan() {
		lineNumber++
		line := scanner.Text()
		if inFence {
			if closesMarkdownFence(line, fenceMarker, fenceLength) {
				inFence = false
				fenceMarker = 0
				fenceLength = 0
				fenceLine = 0
			}
			continue
		}
		if marker, length, opens := opensMarkdownFence(line); opens {
			inFence = true
			fenceMarker = marker
			fenceLength = length
			fenceLine = lineNumber
			continue
		}
		level := markdownHeadingLevel(line)
		if level > 0 && level <= 3 {
			finishSection()
			inExecutableSection = level == 3 && executableSectionHeading(line)
			continue
		}
		if inExecutableSection && incompleteCheckbox(strings.TrimSpace(line)) {
			currentIncomplete = true
		}
	}
	if err := scanner.Err(); err != nil {
		return 0, err
	}
	if inFence {
		return 0, fmt.Errorf("unterminated Markdown %c fence of length %d opened on line %d", fenceMarker, fenceLength, fenceLine)
	}
	finishSection()
	return incompleteSections, nil
}

func opensMarkdownFence(line string) (byte, int, bool) {
	content, validIndent := markdownFenceContent(line)
	if !validIndent || len(content) < 3 || content[0] != '`' && content[0] != '~' {
		return 0, 0, false
	}
	marker := content[0]
	count := 0
	for count < len(content) && content[count] == marker {
		count++
	}
	if count < 3 || marker == '`' && strings.ContainsRune(content[count:], '`') {
		return 0, 0, false
	}
	return marker, count, true
}

func closesMarkdownFence(line string, marker byte, openingLength int) bool {
	content, validIndent := markdownFenceContent(line)
	if !validIndent || len(content) < openingLength || content[0] != marker {
		return false
	}
	count := 0
	for count < len(content) && content[count] == marker {
		count++
	}
	return count >= openingLength && strings.Trim(content[count:], " \t") == ""
}

func markdownFenceContent(line string) (string, bool) {
	column := 0
	index := 0
	for index < len(line) {
		switch line[index] {
		case ' ':
			column++
		case '\t':
			column += 4 - column%4
		default:
			return line[index:], column <= 3
		}
		if column > 3 {
			return "", false
		}
		index++
	}
	return "", true
}

func markdownHeadingLevel(line string) int {
	spaces := 0
	for spaces < len(line) && line[spaces] == ' ' {
		spaces++
	}
	if spaces > 3 {
		return 0
	}
	line = line[spaces:]
	level := 0
	for level < len(line) && line[level] == '#' {
		level++
	}
	if level == 0 || level > 6 || level == len(line) || line[level] != ' ' && line[level] != '\t' {
		return 0
	}
	return level
}

func executableSectionHeading(line string) bool {
	spaces := 0
	for spaces < len(line) && line[spaces] == ' ' {
		spaces++
	}
	title := strings.TrimSpace(line[spaces+3:])
	for _, prefix := range []string{"Task ", "Iteration "} {
		if !strings.HasPrefix(title, prefix) {
			continue
		}
		remainder := title[len(prefix):]
		digits := 0
		for digits < len(remainder) && remainder[digits] >= '0' && remainder[digits] <= '9' {
			digits++
		}
		return digits > 0 && digits < len(remainder) && remainder[digits] == ':'
	}
	return false
}

func incompleteCheckbox(trimmed string) bool {
	if len(trimmed) < len("- [ ]") {
		return false
	}
	return strings.HasPrefix(trimmed, "- [ ]") || strings.HasPrefix(trimmed, "* [ ]") || strings.HasPrefix(trimmed, "+ [ ]")
}

func hashFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:]), nil
}

func gitOutput(ctx context.Context, repository string, args ...string) (string, error) {
	command := exec.CommandContext(ctx, "git", args...)
	command.Dir = repository
	command.Env = gitexec.Environment()
	output, err := command.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(output)), nil
}

func localBranchExists(ctx context.Context, repository, branch string) (bool, error) {
	command := exec.CommandContext(ctx, "git", "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	command.Dir = repository
	command.Env = gitexec.Environment()
	err := command.Run()
	if err == nil {
		return true, nil
	}
	var exitError *exec.ExitError
	if errors.As(err, &exitError) && exitError.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

func (r *Runner) prepareAcceptanceTarget(ctx context.Context) (acceptance.Target, func() error, error) {
	repository := r.governed.Repository()
	branch := r.governed.Worktree().Branch
	if !r.governed.Worktree().Enabled {
		currentBranch, err := gitOutput(ctx, repository.Path, "symbolic-ref", "--quiet", "--short", "HEAD")
		if err != nil {
			return acceptance.Target{}, func() error { return nil }, fmt.Errorf("discover candidate branch: %w", err)
		}
		headSHA, err := gitOutput(ctx, repository.Path, "rev-parse", "--verify", "HEAD")
		if err != nil {
			return acceptance.Target{}, func() error { return nil }, fmt.Errorf("discover candidate HEAD: %w", err)
		}
		if err := requireDescendsFrom(ctx, repository.Path, repository.StartSHA, headSHA); err != nil {
			return acceptance.Target{}, func() error { return nil }, fmt.Errorf("candidate branch %q does not descend from governed start SHA: %w", currentBranch, err)
		}
		if r.governed.Ralphex().Mode != ralphex.ModeReview && headSHA == repository.StartSHA {
			return acceptance.Target{}, func() error { return nil }, fmt.Errorf("candidate branch %q did not advance beyond governed start SHA", currentBranch)
		}
		if err := r.requireGovernedTemplateCopy(ctx, headSHA); err != nil {
			return acceptance.Target{}, func() error { return nil }, fmt.Errorf("candidate branch %q: %w", currentBranch, err)
		}
		branch = currentBranch
		return materializeAcceptanceTarget(ctx, repository.Path, branch, headSHA)
	}

	headSHA, err := gitOutput(ctx, repository.Path, "rev-parse", "--verify", "refs/heads/"+branch+"^{commit}")
	if err != nil {
		return acceptance.Target{}, func() error { return nil }, fmt.Errorf("resolve candidate branch %q: %w", branch, err)
	}
	if err := requireDescendsFrom(ctx, repository.Path, repository.StartSHA, headSHA); err != nil {
		return acceptance.Target{}, func() error { return nil }, fmt.Errorf("candidate branch %q does not descend from governed start SHA: %w", branch, err)
	}
	if r.governed.Ralphex().Mode != ralphex.ModeReview && headSHA == repository.StartSHA {
		return acceptance.Target{}, func() error { return nil }, fmt.Errorf("candidate branch %q did not advance beyond governed start SHA", branch)
	}
	if err := r.requireGovernedTemplateCopy(ctx, headSHA); err != nil {
		return acceptance.Target{}, func() error { return nil }, fmt.Errorf("candidate branch %q: %w", branch, err)
	}

	return materializeAcceptanceTarget(ctx, repository.Path, branch, headSHA)
}

// requireGovernedTemplateCopy refuses a run whose authority names a template
// when none of its first commits holds the template's files unchanged; a run
// that starts fresh, or a read-only review, is not checked.
func (r *Runner) requireGovernedTemplateCopy(ctx context.Context, headSHA string) error {
	template, ok := r.governed.TemplateCopy()
	if !ok || r.governed.Ralphex().Mode == ralphex.ModeReview {
		return nil
	}
	_, err := requireTemplateCopy(ctx, r.governed.Repository().Path, r.governed.Repository().StartSHA, headSHA, template)
	return err
}

func materializeAcceptanceTarget(ctx context.Context, repository, branch, headSHA string) (acceptance.Target, func() error, error) {
	temporaryRoot, err := os.MkdirTemp("", "abcp-acceptance-")
	if err != nil {
		return acceptance.Target{}, func() error { return nil }, fmt.Errorf("create acceptance checkout root: %w", err)
	}
	checkout := filepath.Join(temporaryRoot, "checkout")
	add := exec.CommandContext(ctx, "git", "worktree", "add", "--detach", checkout, headSHA)
	add.Dir = repository
	add.Env = gitexec.Environment()
	if output, addErr := add.CombinedOutput(); addErr != nil {
		_ = os.RemoveAll(temporaryRoot)
		return acceptance.Target{}, func() error { return nil }, fmt.Errorf("materialize candidate checkout: %w: %s", addErr, strings.TrimSpace(string(output)))
	}

	cleanup := func() error {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		remove := exec.CommandContext(cleanupCtx, "git", "worktree", "remove", "--force", checkout)
		remove.Dir = repository
		remove.Env = gitexec.Environment()
		removeErr := remove.Run()
		filesystemErr := os.RemoveAll(temporaryRoot)
		if removeErr != nil || filesystemErr != nil {
			return fmt.Errorf("remove temporary acceptance checkout: %w", errors.Join(removeErr, filesystemErr))
		}
		return nil
	}
	return acceptance.Target{RepositoryPath: checkout, Branch: branch, HeadSHA: headSHA}, cleanup, nil
}

func requireDescendsFrom(ctx context.Context, repository, startSHA, headSHA string) error {
	ancestor := exec.CommandContext(ctx, "git", "merge-base", "--is-ancestor", startSHA, headSHA)
	ancestor.Dir = repository
	ancestor.Env = gitexec.Environment()
	return ancestor.Run()
}

func processRefs(process supervisor.Result) []ledger.EvidenceRef {
	refs := make([]ledger.EvidenceRef, 0, 2)
	if process.StdoutRef.URI != "" {
		refs = append(refs, process.StdoutRef)
	}
	if process.StderrRef.URI != "" {
		refs = append(refs, process.StderrRef)
	}
	return refs
}

func collectAcceptanceRefs(result acceptance.Result) []ledger.EvidenceRef {
	return result.EvidenceRefs()
}
