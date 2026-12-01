// Package runadmission implements the bounded EP-006 product-facing run
// admission bridge. Product requests select a public profile; all execution
// policy and filesystem authority remains controller-owned.
package runadmission

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"sort"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/authority"
	runctl "github.com/pankajleh/autonomous-builder-control-plane/internal/run"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/serviceapi"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/strictjson"
)

const (
	MaxProfileFileBytes      = 256 << 10
	MaxManifestTemplateBytes = 256 << 10
	// MaxRunManifestBytes bounds a run's own manifest.json, which a template's copy with exact writes makes larger
	// than any other (Repo C TEMPLATE_LIBRARY_ROUND_2 §10.5): up to 256 KB of JSON values, each a JSON string in the
	// manifest, where Go escapes a quote in two bytes and <, > and & in six. Every other manifest is far below
	// MaxManifestTemplateBytes, as it was.
	MaxRunManifestBytes      = 2 << 20
	MaxProfiles              = 64
	MaxReceiptBytes          = 16 << 10
	MaxBindingBytes          = 32 << 10
	MaxLaunchIntentBytes     = 4 << 10
	ReceiptLockTimeout       = 2 * time.Second
	DevelopmentProfileID     = "repo-c-development-v1"
	DevelopmentProfileIDV2   = "repo-c-development-v2"
	admissionKindDevelopment = "development"
	developmentDigestDomain  = "abcp-development-authority-v1"
)

type CatalogReader interface {
	ReadRun(string) (runtimecatalog.RunRegistrationV1, error)
}

type Config struct {
	ProfileFile string
	ServiceRoot string
	Executable  string
	Catalog     CatalogReader
	Clock       func() time.Time
	// ParallelRuns is how many runs of a repository may execute at once (design note docs/plans/parallel-builds.md).
	// Zero or one keeps them one at a time; launched runs are told the number with --parallel-runs.
	ParallelRuns int
	// Wall is the build wall every launched run starts in (Repo C design note BUILD_ISOLATION.md, phase 1). It is
	// probed at start and before the first build after it; without it, or while its probe fails, every admission and
	// resume answers build_wall_unavailable and every engine reads not ready. No setting builds unwalled.
	Wall *runctl.Wall
	// WallProbeEvery is how long a passed probe holds before an admission probes again; zero is ten minutes.
	WallProbeEvery time.Duration
}

type ProfileFileV1 struct {
	SchemaVersion int         `json:"schema_version"`
	Profiles      []ProfileV1 `json:"profiles"`
}

type ProfileV1 struct {
	ProfileID                   string `json:"profile_id"`
	RepositoryPath              string `json:"repository_path"`
	RepositoryIdentity          string `json:"repository_identity"`
	ManifestTemplatePath        string `json:"manifest_template_path"`
	InputDirectory              string `json:"input_directory"`
	LedgerRoot                  string `json:"ledger_root"`
	EvidenceRoot                string `json:"evidence_root"`
	CgroupRoot                  string `json:"cgroup_root"`
	WorkflowAuthorityConfigPath string `json:"workflow_authority_config_path"`
	// TemplateMirrorPath is a bare mirror of the template library that ABCP
	// only reads (Repo C design note DECORATION.md, phase 2). A profile
	// without it admits no request that names a template; omitted, so every
	// existing profile keeps its binding digest.
	TemplateMirrorPath string `json:"template_mirror_path,omitempty"`
	// ExecutorChoices lists the models and reasoning levels a request may pick
	// for the build's task (Repo C design note AI_KEYS_AND_MODELS.md, step
	// 4b). A profile without it admits no request that names one; omitted, so
	// every existing profile keeps its binding digest.
	ExecutorChoices *ExecutorChoicesV1 `json:"executor_choices,omitempty"`
	// QueueAdmissions (R7, docs/plans/build-recovery.md §6.3) answers an admission whose launch meets a passing cause
	// (the wall's probe failing, the workflow database unreachable, the run exiting before it registers, its start
	// failing) with 202 and queues it, for abcp serve to launch once the cause clears, instead of refusing it with 503.
	// Not part of the profile's binding digest. Omitted, admissions are refused as before.
	QueueAdmissions bool `json:"queue_admissions,omitempty"`
}

// QueuedAdmission is an admission waiting in the queue (R7) for its passing cause to clear: its run, since when, and
// its repository's identity digest from its frozen binding ("" when the binding cannot be read).
type QueuedAdmission struct {
	RunID                    string
	QueuedSince              time.Time
	RepositoryIdentityDigest string
}

// ExecutorChoicesV1 is a profile's allowlist. Either list may be empty, never
// both. A Codex profile may list only xhigh, the one level Codex runs at.
type ExecutorChoicesV1 struct {
	Models  []string `json:"models,omitempty"`
	Efforts []string `json:"efforts,omitempty"`
}

// MaxExecutorChoices bounds each list of a profile's executor choices.
const MaxExecutorChoices = 16

type AdmissionReceiptV1 struct {
	Kind                   string               `json:"kind"`
	SchemaVersion          int                  `json:"schema_version"`
	AdmissionKind          string               `json:"admission_kind,omitempty"`
	Principal              serviceapi.Principal `json:"principal"`
	RequestID              string               `json:"request_id"`
	CanonicalRequestSHA256 string               `json:"canonical_request_sha256"`
	RunID                  string               `json:"run_id"`
	ProfileID              string               `json:"profile_id"`
	ProfileBindingSHA256   string               `json:"profile_binding_sha256"`
	CreatedAt              string               `json:"created_at"`
}

// AdmissionBindingV1 freezes the private controller-owned materialization and
// launch binding selected for one durable receipt. It is never service-visible.
type AdmissionBindingV1 struct {
	Kind                          string `json:"kind"`
	SchemaVersion                 int    `json:"schema_version"`
	AdmissionKind                 string `json:"admission_kind,omitempty"`
	PrincipalID                   string `json:"principal_id"`
	RequestID                     string `json:"request_id"`
	CanonicalRequestSHA256        string `json:"canonical_request_sha256"`
	RunID                         string `json:"run_id"`
	ProfileID                     string `json:"profile_id"`
	ProfileBindingSHA256          string `json:"profile_binding_sha256"`
	RepositoryPath                string `json:"repository_path"`
	RepositoryIdentity            string `json:"repository_identity"`
	RepositoryIdentityDigest      string `json:"repository_identity_digest"`
	AuthorityDigest               string `json:"authority_digest"`
	InputDirectory                string `json:"input_directory"`
	PlanPath                      string `json:"plan_path"`
	ContextCapsulePath            string `json:"context_capsule_path"`
	ManifestPath                  string `json:"manifest_path"`
	LedgerRoot                    string `json:"ledger_root"`
	CanonicalLedgerPath           string `json:"canonical_ledger_path"`
	EvidenceRoot                  string `json:"evidence_root"`
	CanonicalEvidenceRoot         string `json:"canonical_evidence_root"`
	CgroupRoot                    string `json:"cgroup_root"`
	WorkflowAuthorityConfigPath   string `json:"workflow_authority_config_path"`
	WorkflowAuthorityConfigSHA256 string `json:"workflow_authority_config_sha256"`
}

// AdmissionLaunchIntentV1 durably records that the controller crossed the
// launch boundary. An unregistered run with this record is ambiguous and may
// not be launched again by admission replay.
type AdmissionLaunchIntentV1 struct {
	Kind                   string `json:"kind"`
	SchemaVersion          int    `json:"schema_version"`
	AdmissionKind          string `json:"admission_kind,omitempty"`
	PrincipalID            string `json:"principal_id"`
	RequestID              string `json:"request_id"`
	RunID                  string `json:"run_id"`
	AdmissionBindingSHA256 string `json:"admission_binding_sha256"`
}

type loadedProfile struct {
	configuration                 ProfileV1
	template                      authority.Manifest
	inputPath                     string
	ledgerRoot                    string
	evidenceRoot                  string
	cgroupRoot                    string
	workflowAuthorityConfigPath   string
	workflowAuthorityConfigSHA256 string
	profileBindingSHA256          string
}

type Controller struct {
	serviceRoot  string
	executable   string
	catalog      CatalogReader
	clock        func() time.Time
	profiles     map[string]loadedProfile
	admissionsFD int
	launchesFD   int
	// queuedFD is admissions/queued, R7's queue of admissions waiting for a passing cause to clear (queue_linux.go).
	queuedFD     int
	start        func(string, []string, *os.File) error
	parallelRuns int
	// R6 (docs/plans/build-recovery.md §6.2): workflowProbe reaches the profile's workflow database before a run is
	// launched, and launchWait bounds how long admission waits for the launched run to register or exit, so a run that
	// cannot open its database is answered 503, never 202 and nothing.
	workflowProbe func(context.Context, string) error
	launchWait    time.Duration
	// getenv reads the controller's environment for Engines; nil is os.Getenv.
	getenv func(string) string
	// The build wall and its probe's last answer (wall.go).
	wall      *runctl.Wall
	wallState *wallState
	// builderSocket is the builder pool's dispatch socket while the pool file asks for dispatch (SetBuilderDispatchSocket);
	// builderPrefer, with prefer_builder, says which runs ask for a builder slot before a local one.
	builderSocket atomic.Pointer[string]
	builderPrefer atomic.Pointer[func(runctl.BuilderCandidate) bool]
	// builderAccept, with accept_on_builders, runs the acceptance of a run whose engine ran on a builder on that builder.
	builderAccept atomic.Bool
}

// runArgs is the argv of a launched run, with the parallel run count when runs may execute at once.
func (c *Controller) runArgs(args []string) []string {
	if c.wall != nil {
		// The run loads the wall file again and refuses one that is not the file probed here.
		args = append(args, "--build-wall-file", c.wall.Path(), "--build-wall-sha256", c.wall.SHA256())
	}
	if c.parallelRuns > 1 {
		args = append(args, "--parallel-runs", strconv.Itoa(c.parallelRuns))
	}
	if socket := c.builderSocket.Load(); socket != nil {
		// A dispatchable run takes a builder slot there when no local slot is free (docs/plans/builder-pool-protocol.md).
		args = append(args, "--builder-dispatch-socket", *socket)
		if c.builderAccept.Load() {
			// accept_on_builders (PR 5): a run whose engine runs on a builder is accepted there; one that runs here is
			// accepted here, whichever way it was launched (a new run, a resume, an interrupted one).
			args = append(args, "--builder-accept")
		}
	}
	return args
}

// SetBuilderDispatchSocket names the builder pool's dispatch socket every run launched from now on is given (abcp serve
// sets it once the pool file with "dispatch": true has loaded and its socket listens). Without it, runs are launched
// with exactly the arguments they had before the pool.
func (c *Controller) SetBuilderDispatchSocket(path string) {
	if c == nil || path == "" {
		return
	}
	c.builderSocket.Store(&path)
}

// SetBuilderAcceptance makes every run launched with the dispatch socket from now on run its branch acceptance on the
// builder its engine ran on (abcp run --builder-accept): the pool file's accept_on_builders. A run whose engine runs
// here is accepted here as before.
func (c *Controller) SetBuilderAcceptance() {
	if c == nil {
		return
	}
	c.builderAccept.Store(true)
}

// SetBuilderPreference makes every new run the pool would take (prefer answers true for what abcp run would dispatch
// it as) ask for a builder slot before a local one: the pool file's prefer_builder. A run it would not take is
// launched as before, local first.
func (c *Controller) SetBuilderPreference(prefer func(runctl.BuilderCandidate) bool) {
	if c == nil || prefer == nil {
		return
	}
	c.builderPrefer.Store(&prefer)
}

// prefersBuilder reports whether the new run binding binds asks for a builder slot first.
func (c *Controller) prefersBuilder(binding AdmissionBindingV1) bool {
	prefer := c.builderPrefer.Load()
	if prefer == nil || c.builderSocket.Load() == nil {
		return false
	}
	candidate, err := dispatchFacts(binding)
	return err == nil && (*prefer)(candidate)
}

// dispatchFacts reads a new run's dispatch facts (a seam: tests answer a run the pool would take).
var dispatchFacts = dispatchFactsOf

func RequestDigest(request serviceapi.RunAdmissionRequestV1) string {
	data, _ := json.Marshal(request)
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func DevelopmentRequestDigest(request serviceapi.DevelopmentRunAdmissionRequestV1) string {
	data, _ := json.Marshal(request)
	digest := sha256.Sum256(append([]byte(developmentDigestDomain+"\x00"), data...))
	return hex.EncodeToString(digest[:])
}

func DeriveRunID(principalID, requestID string) string {
	digest := sha256.Sum256([]byte(principalID + "\x00" + requestID))
	return "admission-" + hex.EncodeToString(digest[:])
}

func DeriveDevelopmentRunID(principalID, requestID string) string {
	digest := sha256.Sum256([]byte(developmentDigestDomain + "\x00" + principalID + "\x00" + requestID))
	return "admission-" + hex.EncodeToString(digest[:])
}

func receiptKey(principalID, requestID string) string {
	digest := sha256.Sum256([]byte(principalID + "\x00" + requestID))
	return hex.EncodeToString(digest[:])
}

func receiptKeyFor(admissionKind, principalID, requestID string) string {
	if admissionKind == "" {
		return receiptKey(principalID, requestID)
	}
	digest := sha256.Sum256([]byte(developmentDigestDomain + "\x00receipt\x00" + principalID + "\x00" + requestID))
	return hex.EncodeToString(digest[:])
}

func strictJSON(data []byte, target any) error {
	return strictjson.Decode(data, target)
}

func (c *Controller) Close() error {
	if c == nil || c.profiles == nil {
		return nil
	}
	var result error
	if c.launchesFD >= 0 {
		result = errors.Join(result, closeFD(c.launchesFD))
		c.launchesFD = -1
	}
	if c.queuedFD > 0 {
		result = errors.Join(result, closeFD(c.queuedFD))
		c.queuedFD = -1
	}
	if c.admissionsFD >= 0 {
		result = errors.Join(result, closeFD(c.admissionsFD))
		c.admissionsFD = -1
	}
	return result
}

// ProductRepository is a repository the profiles build in: its checkout, and its identity's digest, as a run's
// registration and GET /v1/runs name it (runtimecatalog.RepositoryIdentityDigest).
type ProductRepository struct {
	Path           string
	IdentityDigest string
}

// Repositories answers the product repositories the profiles build in, each once, by identity digest and then path:
// each checkout has run slots of its own (GET /v1/capacity, docs/plans/capacity-read.md).
func (c *Controller) Repositories() []ProductRepository {
	if c == nil {
		return nil
	}
	seen := map[ProductRepository]bool{}
	repositories := []ProductRepository{}
	for _, profile := range c.profiles {
		repository := ProductRepository{
			Path:           profile.configuration.RepositoryPath,
			IdentityDigest: runtimecatalog.RepositoryIdentityDigest(profile.configuration.RepositoryIdentity),
		}
		if !seen[repository] {
			seen[repository] = true
			repositories = append(repositories, repository)
		}
	}
	sort.Slice(repositories, func(i, j int) bool {
		if repositories[i].IdentityDigest != repositories[j].IdentityDigest {
			return repositories[i].IdentityDigest < repositories[j].IdentityDigest
		}
		return repositories[i].Path < repositories[j].Path
	})
	return repositories
}

// RalphexBinary is a profile's Ralphex: its path and the digest its manifest names.
type RalphexBinary struct {
	Path, SHA256 string
}

// PooledRalphex answers the Ralphex binaries of the profiles whose engine lane is one of lanes, or whose open-model
// provider offers a model openModels names ("<provider id>/<model name>", PR 6) (builder pool,
// docs/plans/builder-pool-protocol.md §3.4, §16.4): a builder must have each, with the digest its profile names.
func (c *Controller) PooledRalphex(lanes, openModels []string) []RalphexBinary {
	if c == nil {
		return nil
	}
	pooled := map[string]bool{}
	for _, lane := range lanes {
		pooled[lane] = true
	}
	open := map[string]bool{}
	for _, pair := range openModels {
		open[pair] = true
	}
	takes := func(executor authority.ExecutorPolicy) bool {
		if executor.Provider == nil {
			return executor.Lane != "" && pooled[executor.Lane]
		}
		// A run of the profile may pick any of its provider's models its choices allow: the profile is pooled when one is.
		for _, model := range executor.Provider.Models {
			if open[executor.Provider.ID+"/"+model.Name] {
				return true
			}
		}
		return false
	}
	seen := map[RalphexBinary]bool{}
	binaries := []RalphexBinary{}
	for _, profile := range c.profiles {
		if !takes(profile.template.Executor) {
			continue
		}
		binary := RalphexBinary{Path: profile.template.Ralphex.BinaryPath, SHA256: profile.template.Ralphex.BinarySHA256}
		if !seen[binary] {
			seen[binary] = true
			binaries = append(binaries, binary)
		}
	}
	sort.Slice(binaries, func(i, j int) bool { return binaries[i].Path+binaries[i].SHA256 < binaries[j].Path+binaries[j].SHA256 })
	return binaries
}

// Keep context in the interface even though an accepted launch deliberately
// outlives the HTTP request that admitted it.
func (c *Controller) AdmitRun(ctx context.Context, principal serviceapi.Principal, request serviceapi.RunAdmissionRequestV1) (serviceapi.RunAdmissionResponseV1, error) {
	return c.admitRun(ctx, principal, request)
}

func (c *Controller) AdmitDevelopmentRun(ctx context.Context, principal serviceapi.Principal, request serviceapi.DevelopmentRunAdmissionRequestV1) (serviceapi.RunAdmissionResponseV1, error) {
	return c.admitDevelopmentRun(ctx, principal, request)
}
