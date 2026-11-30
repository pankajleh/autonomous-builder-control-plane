package builderproto

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/openmodel"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/strictjson"
)

// Message is one of the protocol's messages (§3.7). Each carries its type in its header's "type".
type Message interface{ base() *Base }

// Base is every header's type.
type Base struct {
	Type string `json:"type"`
}

func (b *Base) base() *Base { return b }

// Ref names a dispatch and the epoch of its lease; every dispatch frame carries it.
type Ref struct {
	DispatchID string `json:"dispatch_id"`
	Epoch      uint64 `json:"epoch"`
}

// DispatchMessage is a message about one dispatch.
type DispatchMessage interface {
	Message
	DispatchRef() Ref
}

// DispatchRef answers the frame's dispatch and epoch.
func (r Ref) DispatchRef() Ref { return r }

// WallFacts are a wall's facts as registration compares them (§3.4).
type WallFacts struct {
	FileSHA256      string      `json:"file_sha256"`
	BwrapSHA256     string      `json:"bwrap_sha256"`
	BwrapVersion    string      `json:"bwrap_version"`
	Links           [][2]string `json:"links"`
	Probe           string      `json:"probe,omitempty"`
	CanariesPresent int         `json:"canaries_present"`
}

// Binary is a binary's path and SHA-256.
type Binary struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

// Tool is a tool's name and version.
type Tool struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// Facts are what registration compares, a builder's in hello and serve's own (§3.4). Serve's synced folders are not
// re-hashed: they come from the packer's manifest at each registration (ReadSyncManifest).
type Facts struct {
	AbcpSHA256 string    `json:"abcp_sha256"`
	Wall       WallFacts `json:"wall"`
	Ralphex    []Binary  `json:"ralphex"`
	Tools      []Tool    `json:"tools"`
}

// Connection messages, between a builder and serve.

type Hello struct {
	Base
	Protocol   string    `json:"protocol"`
	InstanceID string    `json:"instance_id"`
	PrivateIP  string    `json:"private_ip"`
	Market     string    `json:"market"`
	Credential string    `json:"credential"`
	BootID     string    `json:"boot_id"`
	AbcpSHA256 string    `json:"abcp_sha256"`
	Slots      int       `json:"slots"`
	Wall       WallFacts `json:"wall"`
	Ralphex    []Binary  `json:"ralphex"`
	Tools      []Tool    `json:"tools"`
	// Sync are the facts of the manifest the builder's boot sync extracted by: each folder's fingerprint, each packed
	// file's digest, the wall file it was packed with.
	Sync SyncFacts `json:"sync"`
	// Draining says the builder takes no new dispatch (its notice file said terminating or spot_interruption before it
	// connected, after a restart among others): serve leases it nothing from its registration on.
	Draining bool `json:"draining,omitempty"`
	// IdentityDocument is the instance's signed identity document (§14), AWS's rsa2048 PKCS#7 in PEM, as root fetched it
	// at boot (abcp builder --identity-file); none without the flag. serve checks it only when its pool file has an
	// identity block.
	IdentityDocument string `json:"identity_document,omitempty"`
	// OpenModels says the builder takes an open-model dispatch (PR 6): it decodes a dispatch's open_model, serves the
	// build's relay and writes its Codex home. serve reserves an open-model run only on a builder that says so, so a
	// builder still on an older abcp (one that would refuse the field) is never given one (Stream B's review).
	OpenModels bool `json:"open_models,omitempty"`
}

// MaxIdentityDocumentBytes bounds hello's identity_document, so a hello stays within MaxHelloBytes: AWS's rsa2048
// document is about 1.5 KiB in PEM.
const MaxIdentityDocumentBytes = 8 << 10

type Welcome struct {
	Base
	SessionID        string `json:"session_id"`
	Generation       uint64 `json:"generation"`
	HeartbeatSeconds int    `json:"heartbeat_seconds"`
	LostAfterSeconds int    `json:"lost_after_seconds"`
	MaxHeaderBytes   int    `json:"max_header_bytes"`
	MaxBodyBytes     int    `json:"max_body_bytes"`
	WindowBytes      int    `json:"window_bytes"`
}

type Refused struct {
	Base
	Code   string `json:"code"`
	Detail string `json:"detail,omitempty"`
}

// DispatchState is one dispatch as a heartbeat reports it.
type DispatchState struct {
	DispatchID string `json:"dispatch_id"`
	Epoch      uint64 `json:"epoch"`
	State      string `json:"state"`
}

type Heartbeat struct {
	Base
	Seq               uint64          `json:"seq"`
	FreeSlots         int             `json:"free_slots"`
	Dispatches        []DispatchState `json:"dispatches"`
	Load1             float64         `json:"load1"`
	MemAvailableBytes uint64          `json:"mem_available_bytes"`
	BuildsFreeBytes   uint64          `json:"builds_free_bytes"`
	Draining          bool            `json:"draining"`
}

type HeartbeatAck struct {
	Base
	Seq uint64 `json:"seq"`
}

// Leases (serve): how many of this builder's slots serve holds leases on now, reserved or dispatched. Sent at once
// on every change and after welcome, so the builder's state file counts a slot reserved before its dispatch arrives
// and root's helper keeps scale-in protection on (Stream B's review of PR 3).
type Leases struct {
	Base
	Count int `json:"count"`
}

type Drain struct {
	Base
	Reason string `json:"reason"`
}

// Notice is root's helper's notice of the machine going (§3.4). PR 4: spot_interruption and terminating drain the
// builder and move its running dispatches (each stops its command, brings its work back once more and exits Moved);
// rebalance stays a word in the log.
type Notice struct {
	Base
	Kind     string `json:"kind"`
	ActionAt string `json:"action_at"`
}

type Bye struct {
	Base
	Reason string `json:"reason"`
}

// Refusal codes (§3.3). A builder exits 3 on the codes a re-sync from df-live-1 fixes (ResyncFixes), 4 on those only a
// new image fixes (ImageFixes), and retries the rest with backoff.
const (
	CodeProtocol        = "protocol"
	CodeVersion         = "version"
	CodeCredential      = "credential"
	CodeInstanceID      = "instance_id"
	CodeAddress         = "address"
	CodeDuplicate       = "duplicate"
	CodePoolFull        = "pool_full"
	CodeSlots           = "slots"
	CodeWallMismatch    = "wall_mismatch"
	CodeBwrapMismatch   = "bwrap_mismatch"
	CodeAbcpMismatch    = "abcp_mismatch"
	CodeRalphexMismatch = "ralphex_mismatch"
	CodeToolsMismatch   = "tools_mismatch"
	CodeSyncMismatch    = "sync_mismatch"
	CodeSyncUnavailable = "sync_manifest_unavailable"
	CodeCanaries        = "canaries_present"
	CodeProbe           = "probe"
	// CodeIdentityMissing: the pool file has an identity block and hello carries no document; CodeIdentity: its
	// document does not check (§14).
	CodeIdentityMissing = "identity_missing"
	CodeIdentity        = "identity"
)

// ResyncFixes are the refusals a re-sync from df-live-1 fixes (the packer packs serve's running abcp, the tools, the
// libraries, Ralphex and the wall file); ImageFixes those only a new image fixes (bubblewrap is held in the image, and a
// canary existing is the image's). The identity refusals are a re-sync's too (§14, Stream B): its sync fetches the
// document again, and a genuine builder's document that does not check means serve's pool file or certificate is
// wrong, which replacing machines never fixes. So are protocol and version (§14.6): a serve that cannot read the
// builder's hello (one rolled back below a field the builder sends) is answered by a re-sync to the abcp it runs.
var (
	ResyncFixes = map[string]bool{CodeAbcpMismatch: true, CodeWallMismatch: true, CodeRalphexMismatch: true, CodeToolsMismatch: true, CodeSyncMismatch: true, CodeIdentityMissing: true, CodeIdentity: true,
		CodeProtocol: true, CodeVersion: true}
	ImageFixes = map[string]bool{CodeBwrapMismatch: true, CodeCanaries: true}
)

// Reservation messages, between abcp run and serve on the local socket.

type Reserve struct {
	Base
	RunID                    string `json:"run_id"`
	OwnerLeaseID             string `json:"owner_lease_id"`
	Lane                     string `json:"lane"`
	RepositoryIdentityDigest string `json:"repository_identity_digest"`
	// Account is its admission's delegated actor (the subject ID its governed plan's "Delegated actor" line names),
	// empty when the plan names none; ProductTaskID its admission's product task (the plan's "Product task ID" line),
	// empty for a development run. Serve compares them with the pool file's dispatch_accounts and dispatch_tasks.
	Account       string `json:"account,omitempty"`
	ProductTaskID string `json:"product_task_id,omitempty"`
	// Prefer says the run asks before taking a local slot (prefer_builder): serve logs its choice once.
	Prefer bool `json:"prefer,omitempty"`
	// Provider and Model name an open-model run's engine (PR 6), its lane then empty: serve dispatches it only for a
	// pair the pool file's open_models names, and only to a builder that takes open models.
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
}

type Reserved struct {
	Base
	Ref
	InstanceID string    `json:"instance_id"`
	Slot       int       `json:"slot"`
	AbcpSHA256 string    `json:"abcp_sha256"`
	Wall       WallFacts `json:"wall"`
	// LeaseWindowBytes is what serve lets this lease owe its builder in all, every stream together (half the
	// builder's connection queue, shared by its slots): the run holds its streams to it, so an honest run on a builder
	// of many slots is never cut off.
	LeaseWindowBytes int64 `json:"lease_window_bytes"`
	// BringBackBudgetBytes is what the dispatch may bring back to df-live-1 in all, its bundles and its mirrored files
	// (the pool file's bring_back_budget_bytes): past it the run ends the lease.
	BringBackBudgetBytes int64 `json:"bring_back_budget_bytes"`
}

type NoBuilder struct {
	Base
	Reason string `json:"reason"`
	Free   int    `json:"free"`
}

// Recovery reasons (PR 4): why a run starts its attempt again in the same abcp run, its builder lost (a lost frame),
// moved off a draining builder (a notice of termination), serve's relay ended without a word (serve gone while the run
// lived), or serve stopping (its bye on the relay first: a planned restart).
const (
	RecoveryBuilderLost = "builder_lost"
	RecoveryDraining    = "draining"
	RecoveryRestart     = "restart"
	// RecoveryStopping: serve said it was stopping before the relay ended (a planned restart), never a loss.
	RecoveryStopping = "stopping"
)

// Recovery (run, the first and only frame of its own socket connection): the run starts its attempt again after its
// builder was lost, moved or its relay ended (PR 4). serve checks the caller as for reserve and logs it once, since
// abcp run has no log of its own (its output goes nowhere). Attempt is the attempt the recovery starts; Losses the
// builder losses the run has had, this one with them when it counts (a move or a planned stop never does); Limit the
// losses that fail it.
type Recovery struct {
	Base
	RunID        string `json:"run_id"`
	OwnerLeaseID string `json:"owner_lease_id"`
	Reason       string `json:"reason"`
	Attempt      int    `json:"attempt"`
	Losses       int    `json:"losses"`
	Limit        int    `json:"limit"`
}

// Dispatch messages, relayed; every one carries its dispatch and epoch.

// RepositorySpec is the run's repository as the builder makes it from the base bundle.
type RepositorySpec struct {
	// Branch is the bundle's branch (the product repository's checked-out branch the run's repository was cloned
	// from); RunBranch the run's own branch, which the rewrite guard names.
	Branch        string `json:"branch"`
	RunBranch     string `json:"run_branch"`
	StartSHA      string `json:"start_sha"`
	HistorySHA256 string `json:"history_sha256"`
	UserName      string `json:"user_name,omitempty"`
	UserEmail     string `json:"user_email,omitempty"`
	// ResumeHead, set for a dispatch that goes on with a run whose branch has come back already (PR 4: after a lost
	// builder, a move, an interruption or a pause), is the run's branch in the product repository: the bundle is then
	// that branch's, made from the product repository, and the builder makes the run's repository with the branch at
	// ResumeHead and the start branch at StartSHA. ResumeHistorySHA256 is the digest of that repository's whole history,
	// sorted (HistorySetSHA256 of git rev-list StartSHA ResumeHead).
	ResumeHead          string `json:"resume_head,omitempty"`
	ResumeHistorySHA256 string `json:"resume_history_sha256,omitempty"`
}

// ReviewBaseSpec is the review base of a build from a template copy.
type ReviewBaseSpec struct {
	Branch string `json:"branch"`
	At     string `json:"at"`
}

// File roles: where a dispatch's file goes on the builder.
const (
	// RolePlanCopy is the plan copy, written in the run's repository.
	RolePlanCopy = "plan_copy"
	// RoleEngineSettings is the engine's settings file, written in the run's engine home.
	RoleEngineSettings = "engine_settings"
	// RolePlan and RoleCapsule are the governed plan and the context capsule, staged and shown read-only at their path.
	RolePlan    = "plan"
	RoleCapsule = "capsule"
	// RoleRalphexConfig is a file of Ralphex's settings folder, written in that folder and shown read-only over itself.
	RoleRalphexConfig = "ralphex_config"
	// RoleSessions is the engine's session folder, a writable folder in the run's engine home.
	RoleSessions = "sessions"
	// RoleProgress is one of the run's mirrored progress files (PR 4), written new in the run's repository's
	// .ralphex/progress, so Ralphex goes on with its plan's one progress session on another machine.
	RoleProgress = "progress"
)

// FileSpec is one file the dispatch carries, in the stream file:<id>.
type FileSpec struct {
	ID     string `json:"id"`
	Role   string `json:"role"`
	Target string `json:"target"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// FolderSpec is one writable folder the builder makes empty and shows at its target.
type FolderSpec struct {
	Role   string `json:"role"`
	Target string `json:"target"`
}

// ReadPathSpec is one of the app's own folders, sent as a tar stream read:<id> and shown read-only at its target.
type ReadPathSpec struct {
	ID     string `json:"id"`
	Target string `json:"target"`
	App    string `json:"app"`
}

// SignInKindCodexAPIKey is a Codex sign-in file in API-key form: the builder makes it from the lane's key in the start
// frame's environment alone (OPENAI_API_KEY and auth_mode), in its runtime folder, and shows it at Target writable.
const SignInKindCodexAPIKey = "codex_api_key"

// SignInSpec is the engine's sign-in file a builder makes from the lane's key; a sign-in with tokens is never sent.
type SignInSpec struct {
	Kind     string `json:"kind"`
	Target   string `json:"target"`
	AuthMode string `json:"auth_mode,omitempty"`
}

// OpenModelProvider is what a builder is given of an open-model provider (PR 6): its public settings, everything
// config.toml, the model's catalog and the relay are made of. Never its key, its key file's path, its Codex home or its
// start policy: those stay on df-live-1, which reads the key, holds the model's slot and decides the fallback.
type OpenModelProvider struct {
	ID                string            `json:"id"`
	BaseURL           string            `json:"base_url"`
	WireAPI           string            `json:"wire_api"`
	Models            []openmodel.Model `json:"models"`
	RequestMaxRetries int               `json:"request_max_retries,omitempty"`
	StreamMaxRetries  int               `json:"stream_max_retries,omitempty"`
	Relay             bool              `json:"relay,omitempty"`
}

// Provider answers the provider these settings describe, with no key file and no Codex home.
func (o OpenModelProvider) Provider() openmodel.Provider {
	provider := openmodel.Provider{ID: o.ID, BaseURL: o.BaseURL, WireAPI: o.WireAPI, Models: o.Models,
		RequestMaxRetries: o.RequestMaxRetries, StreamMaxRetries: o.StreamMaxRetries, Relay: o.Relay}
	return *provider.Clone()
}

// OpenModelSpec is an open-model dispatch's engine (PR 6): the provider's public settings and the model the build runs
// on. ConfigSHA256 is the SHA-256 of the config.toml df-live-1 wrote in the run's engine home with the provider's own
// base_url (its relay deferred), CatalogSHA256 the model's catalog file's (empty without one): the builder writes the
// same bytes but for its own relay's address, and refuses a dispatch whose bytes it would not make.
type OpenModelSpec struct {
	Provider      OpenModelProvider `json:"provider"`
	Model         string            `json:"model"`
	ConfigSHA256  string            `json:"config_sha256"`
	CatalogSHA256 string            `json:"catalog_sha256,omitempty"`
}

// OpenModelOf answers the dispatch's open model for a provider and model df-live-1 readied.
func OpenModelOf(p openmodel.Provider, model, configSHA256, catalogSHA256 string) *OpenModelSpec {
	clone := p.Clone()
	return &OpenModelSpec{Provider: OpenModelProvider{ID: clone.ID, BaseURL: clone.BaseURL, WireAPI: clone.WireAPI, Models: clone.Models,
		RequestMaxRetries: clone.RequestMaxRetries, StreamMaxRetries: clone.StreamMaxRetries, Relay: clone.Relay},
		Model: model, ConfigSHA256: configSHA256, CatalogSHA256: catalogSHA256}
}

type Dispatch struct {
	Base
	Ref
	RunID          string          `json:"run_id"`
	Slot           int             `json:"slot"`
	RunFolder      string          `json:"run_folder"`
	Repository     RepositorySpec  `json:"repository"`
	ReviewBase     *ReviewBaseSpec `json:"review_base,omitempty"`
	Files          []FileSpec      `json:"files"`
	Folders        []FolderSpec    `json:"folders"`
	ReadPaths      []ReadPathSpec  `json:"read_paths"`
	SignIn         *SignInSpec     `json:"sign_in,omitempty"`
	Ralphex        Binary          `json:"ralphex"`
	WallFileSHA256 string          `json:"wall_file_sha256"`
	// OpenModel (PR 6) is an open-model run's engine: the builder serves the build's relay on its own 127.0.0.1 and
	// writes the engine home's config.toml and the model's catalog itself, so the dispatch carries no engine settings
	// file and no sign-in. The key comes only in the start frame's environment, as the provider's <ID>_API_KEY.
	OpenModel *OpenModelSpec `json:"open_model,omitempty"`
}

type Data struct {
	Base
	Ref
	Stream string `json:"stream"`
	Offset int64  `json:"offset"`
}

type End struct {
	Base
	Ref
	Stream string `json:"stream"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

type Credit struct {
	Base
	Ref
	Stream string `json:"stream"`
	Bytes  int64  `json:"bytes"`
}

type Prepared struct {
	Base
	Ref
	ArgvPrefix []string       `json:"argv_prefix"`
	Isolation  map[string]any `json:"isolation"`
	// OpenModel answers an open-model dispatch (PR 6): what the builder wrote and serves for it.
	OpenModel *PreparedOpenModel `json:"open_model,omitempty"`
}

// PreparedOpenModel is what a builder made for an open-model dispatch: its relay's 127.0.0.1:<port> (empty for a
// provider without the relay; never the relay's path token) and the SHA-256 of the config.toml and the model's catalog
// it wrote in the run's engine home, which the run's evidence keeps.
type PreparedOpenModel struct {
	RelayAddress  string `json:"relay_address,omitempty"`
	ConfigSHA256  string `json:"config_sha256"`
	CatalogSHA256 string `json:"catalog_sha256,omitempty"`
}

// Start carries the engine's exact environment, the lane's key with it: kept in memory, never logged or written. Phase
// (PR 5) is empty for the engine's command, else the acceptance phase the command is one of (PhaseAccept,
// PhaseAcceptAgain): its environment is then acceptance-env-v1's, with no key.
type Start struct {
	Base
	Ref
	CommandID        string   `json:"command_id"`
	Phase            string   `json:"phase,omitempty"`
	Argv             []string `json:"argv"`
	Cwd              string   `json:"cwd"`
	Env              []string `json:"env"`
	TimeoutMS        int64    `json:"timeout_ms"`
	WaitDelayMS      int64    `json:"wait_delay_ms"`
	OutputLimitBytes int64    `json:"output_limit_bytes"`
}

// String never shows the environment.
func (s Start) String() string {
	return fmt.Sprintf("start{dispatch=%s epoch=%d command=%s phase=%q argv=%d env=%d}", s.DispatchID, s.Epoch, s.CommandID, s.Phase, len(s.Argv), len(s.Env))
}

// GoString never shows the environment.
func (s Start) GoString() string { return s.String() }

// Times are RFC 3339 with nanoseconds, in UTC: what each side records, never compared across machines.

// FormatTime and ParseTime write and read a frame's time.
func FormatTime(at time.Time) string { return at.UTC().Format(time.RFC3339Nano) }

func ParseTime(value string) (time.Time, error) { return time.Parse(time.RFC3339Nano, value) }

type Started struct {
	Base
	Ref
	CommandID string `json:"command_id"`
	Phase     string `json:"phase,omitempty"`
	PID       int    `json:"pid"`
	PGID      int    `json:"pgid"`
	StartedAt string `json:"started_at"`
}

type Output struct {
	Base
	Ref
	CommandID string `json:"command_id"`
	Phase     string `json:"phase,omitempty"`
	Stream    string `json:"stream"`
	Offset    int64  `json:"offset"`
}

// StreamSummary is one output stream's kept bytes.
type StreamSummary struct {
	Bytes     int64  `json:"bytes"`
	SHA256    string `json:"sha256"`
	Truncated bool   `json:"truncated"`
}

// UnreadHead is the head an exit names when the run's branch could not be read at exit: no commit, so abcp run never
// takes it for what came back, and stops the run as its bring-back failing.
const UnreadHead = "0000000000000000000000000000000000000000"

type Exit struct {
	Base
	Ref
	CommandID string        `json:"command_id"`
	Phase     string        `json:"phase,omitempty"`
	Outcome   string        `json:"outcome"`
	ExitCode  int           `json:"exit_code"`
	Signal    string        `json:"signal,omitempty"`
	StartedAt string        `json:"started_at"`
	EndedAt   string        `json:"ended_at"`
	Stdout    StreamSummary `json:"stdout"`
	Stderr    StreamSummary `json:"stderr"`
	// Head is the run's branch in the run's repository on the builder once its last fetch-back was answered (PR 3),
	// empty when the build never made the branch: abcp run checks that it is what came back. An acceptance command's
	// exit (PR 5) names none.
	Head string `json:"head,omitempty"`
	// Moved (PR 4) is the notice's kind when the builder stopped the command itself because its machine is going
	// (spot_interruption, terminating), after its last fetch-back and appends: the run goes on elsewhere, nothing lost.
	Moved string `json:"moved,omitempty"`
}

type Cancel struct {
	Base
	Ref
	CommandID string `json:"command_id"`
	Reason    string `json:"reason"`
}

type Failed struct {
	Base
	Ref
	Stage string `json:"stage"`
	Code  string `json:"code"`
	Words string `json:"words,omitempty"`
}

type Release struct {
	Base
	Ref
	// Reason (PR 4) is why the run gives its slot back before its end, for serve's log: ReleasePaused for a run paused
	// for a person, once its branch and progress came back.
	Reason string `json:"reason,omitempty"`
}

// ReleasePaused is the release of a run paused for a person (HUMAN_DECISION_REQUIRED): a paused run never holds a
// builder.
const ReleasePaused = "paused"

type Released struct {
	Base
	Ref
	Removed bool `json:"removed"`
}

type Lost struct {
	Base
	Ref
	Reason string `json:"reason"`
}

type Stale struct {
	Base
	Ref
}

// Bringing the work back (PR 3, docs/plans/builder-pool-protocol.md §5): the branch by bundle, the progress files and
// the session logs by appends, and the worktree's state with each fetch.

// Fetch-back streams: one bundle per fetch, fetch:<seq>.
func FetchStream(seq uint64) string { return fmt.Sprintf("fetch:%d", seq) }

// AppendStream names an append's credit: the file it is of.
func AppendStream(kind, name string) string { return "append:" + kind + ":" + name }

// Worktree states, as the collector's own checks find the run's worktree on the builder.
const (
	WorktreePresent     = "present"
	WorktreeMissing     = "missing"
	WorktreeIntegrity   = "integrity"
	WorktreeUnavailable = "unavailable"
)

// MaxListedWorktrees bounds a worktree report's listed worktrees.
const MaxListedWorktrees = 64

// WorktreeReport is the run's worktree as the builder finds it, with the activity collector's own checks
// (activity.ReportWorktree) run inside an observer wall there (§5.3): the worktree that holds the run's branch (Path,
// "" when none does), the branch it holds, its HEAD and whether it is clean at it, every worktree Git lists, and the
// branch's commit in the run's repository. Paths are the dispatch's (the run's folder on df-live-1).
type WorktreeReport struct {
	State      string   `json:"state"`
	Path       string   `json:"path"`
	Branch     string   `json:"branch"`
	Head       string   `json:"head"`
	Clean      bool     `json:"clean"`
	Listed     []string `json:"listed"`
	BranchHead string   `json:"branch_head"`
}

// WorktreeFileName is a remote run's worktree report in its local folder on df-live-1 (0600), written by abcp run as
// its builder sends it and read by the activity collector, only for a run whose attempt runs on a builder.
const WorktreeFileName = "abcp-builder-worktree.json"

// WorktreeFileKind is WorktreeFileV1's kind.
const WorktreeFileKind = "BuilderWorktreeV1"

// WorktreeFileV1 is the file WorktreeFileName holds.
type WorktreeFileV1 struct {
	Kind          string         `json:"kind"`
	SchemaVersion int            `json:"schema_version"`
	RunID         string         `json:"run_id"`
	Worktree      WorktreeReport `json:"worktree"`
}

// Fetch (builder): the run's branch moved, or its worktree's report changed. Head is the branch's commit now,
// Previous the last one the run applied (the bundle's base); when Bundle, the bundle <head> ^<previous> follows as the
// stream FetchStream(Seq). A fetch whose head is its previous carries no bundle, only the report. One fetch is in
// flight at a time: the next waits for fetched.
type Fetch struct {
	Base
	Ref
	Seq      uint64          `json:"seq"`
	Head     string          `json:"head"`
	Previous string          `json:"previous"`
	Bundle   bool            `json:"bundle"`
	Worktree *WorktreeReport `json:"worktree,omitempty"`
}

// Fetch refusals, in fetched.
const (
	RefusedNonFastForward = "non_fast_forward"
	RefusedStale          = "stale"
	RefusedBundle         = "bundle"
	RefusedPrevious       = "previous"
	RefusedUnavailable    = "unavailable"
)

// Fetched (run): the fetch seq was applied (Refused empty) or refused, and Head is the run's branch in the product
// repository after it. The builder then writes its brought-back mark at Head, so its rewrite guard works as on
// df-live-1.
type Fetched struct {
	Base
	Ref
	Seq     uint64 `json:"seq"`
	Head    string `json:"head"`
	Refused string `json:"refused,omitempty"`
}

// MoveRef (run): the review base moved on df-live-1 after a fetch (moveReviewBase); the builder points its own there.
type MoveRef struct {
	Base
	Ref
	Branch string `json:"branch"`
	SHA    string `json:"sha"`
}

// Append kinds: a progress file of <run folder>/repo/.ralphex/progress, a session log of the engine's session folder,
// and (PR 6) an open-model build's relay log, RelayLogName, which df-live-1 keeps as <codex_home>/relay-logs/<run>.log.
const (
	AppendProgress = "progress"
	AppendSessions = "sessions"
	AppendRelay    = "relay"
)

// RelayLogName is the one name an append of the relay's log has.
const RelayLogName = "relay.log"

// MaxRelayLogBytes caps a builder's relay log (PR 6): past it, its lines are dropped and counted, and nothing is moved
// aside, so it comes back as one growing file.
const MaxRelayLogBytes = 4 << 20

// Mirror limits: the progress files and session logs one dispatch mirrors, and their sizes. A progress file is at most
// what the activity collector reads (64 MiB).
const (
	MaxProgressFiles    = 64
	MaxProgressBytes    = 64 << 20
	MaxSessionFiles     = 1024
	MaxSessionFileBytes = 1 << 30
	MaxSessionDepth     = 4
)

// appendPart is one plain name of an append's file. It may start with "-": Claude Code names its project folders after
// the working path with each "/" and "." made "-" (-home-devagent-builds-<run>-repo/<session>.jsonl). It never starts
// with ".", so it is never "." or "..", and it holds no "/" and no NUL.
var appendPart = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]{0,254}$`)

// ValidAppendName reports whether name can be an append's file: a progress file's plain name, or a session log's
// path of at most MaxSessionDepth plain names under the session folder.
func ValidAppendName(kind, name string) bool {
	parts := strings.Split(name, "/")
	switch kind {
	case AppendRelay:
		return name == RelayLogName
	case AppendProgress:
		return len(parts) == 1 && appendPart.MatchString(name)
	case AppendSessions:
		if len(parts) > MaxSessionDepth {
			return false
		}
		for _, part := range parts {
			if !appendPart.MatchString(part) {
				return false
			}
		}
		return true
	}
	return false
}

// Append (builder): the bytes of the file Name from Offset, in its body. Size is the file's size on the builder now,
// and PrefixSHA256 the SHA-256 of its bytes before Offset as the builder read them. abcp run takes only an append at
// its own file's size whose prefix is its own file's bytes: a shorter file (Size below Offset, sent with no body), a
// changed byte before the end, or another start of a progress session already mirrored under another name is refused.
type Append struct {
	Base
	Ref
	Kind         string `json:"kind"`
	Name         string `json:"name"`
	Offset       int64  `json:"offset"`
	Size         int64  `json:"size"`
	PrefixSHA256 string `json:"prefix_sha256"`
}

// Attempt (run): R3's fresh attempt in the same folder, through the same dispatch (§5.4). The builder removes the
// run's worktree inside its wall, makes the attempt's own files (its plan copy, Ralphex's settings folder and files for
// the attempt, in the streams file:<id> after it), builds its wall again and answers prepared; the second start
// follows.
type Attempt struct {
	Base
	Ref
	Attempt int          `json:"attempt"`
	Files   []FileSpec   `json:"files"`
	Folders []FolderSpec `json:"folders"`
}

// Acceptance on builders (PR 5, docs/plans/builder-pool-protocol.md §15): a run whose engine's command ran on a builder
// keeps its lease through its branch acceptance, and the acceptance's commands run on that builder, each phase in a
// fresh checkout of its own and a wall of its own. The commands go through start, output and exit, marked with the
// phase; one phase at a time.
const (
	// PhaseAccept is the acceptance's first run; PhaseAcceptAgain R5's second run on the same candidate.
	PhaseAccept      = "accept"
	PhaseAcceptAgain = "accept_again"
)

// AcceptancePhase reports whether phase is one of the acceptance's (the engine's command has none).
func AcceptancePhase(phase string) bool { return phase == PhaseAccept || phase == PhaseAcceptAgain }

// Accept (run): make the phase's folder beside the run's folder, a fresh clone of the run's repository at Head (the
// candidate head df-live-1 holds after the bring-back; the builder refuses another than its own), and the phase's
// wall, then answer accept_prepared. Sent once the engine's command has ended.
type Accept struct {
	Base
	Ref
	Phase string `json:"phase"`
	Head  string `json:"head"`
}

// AcceptPrepared (builder): the phase's checkout (writable in its wall, at Head, detached, the run's branch at Head),
// acceptance-env-v1's folders there (HOME, TMPDIR, XDG_CACHE_HOME, XDG_CONFIG_HOME and GOCACHE, each in the phase's
// folder), its wall's arguments up to "--" and its wall's evidence.
type AcceptPrepared struct {
	Base
	Ref
	Phase      string            `json:"phase"`
	Checkout   string            `json:"checkout"`
	Folders    map[string]string `json:"folders"`
	ArgvPrefix []string          `json:"argv_prefix"`
	Isolation  map[string]any    `json:"isolation"`
}

var messageTypes = map[string]reflect.Type{}
var typeNames = map[reflect.Type]string{}

func register(name string, message Message) {
	kind := reflect.TypeOf(message).Elem()
	messageTypes[name], typeNames[kind] = kind, name
}

func init() {
	register("hello", &Hello{})
	register("welcome", &Welcome{})
	register("refused", &Refused{})
	register("heartbeat", &Heartbeat{})
	register("heartbeat_ack", &HeartbeatAck{})
	register("drain", &Drain{})
	register("leases", &Leases{})
	register("notice", &Notice{})
	register("bye", &Bye{})
	register("reserve", &Reserve{})
	register("reserved", &Reserved{})
	register("no_builder", &NoBuilder{})
	register("recovery", &Recovery{})
	register("dispatch", &Dispatch{})
	register("data", &Data{})
	register("end", &End{})
	register("credit", &Credit{})
	register("prepared", &Prepared{})
	register("start", &Start{})
	register("started", &Started{})
	register("output", &Output{})
	register("exit", &Exit{})
	register("cancel", &Cancel{})
	register("failed", &Failed{})
	register("release", &Release{})
	register("released", &Released{})
	register("lost", &Lost{})
	register("stale", &Stale{})
	register("fetch", &Fetch{})
	register("fetched", &Fetched{})
	register("move_ref", &MoveRef{})
	register("append", &Append{})
	register("attempt", &Attempt{})
	register("accept", &Accept{})
	register("accept_prepared", &AcceptPrepared{})
}

// TypeOf answers a message's type name.
func TypeOf(message Message) string {
	return typeNames[reflect.TypeOf(message).Elem()]
}

// carriesBody reports whether a type's frames may have a body: only data, output and append do.
func carriesBody(name string) bool { return name == "data" || name == "output" || name == "append" }

// Encode answers a message's header, its type set.
func Encode(message Message) ([]byte, error) {
	name := TypeOf(message)
	if name == "" {
		return nil, fmt.Errorf("%w: unknown message", ErrFrame)
	}
	message.base().Type = name
	header, err := json.Marshal(message)
	if err != nil {
		return nil, err
	}
	if len(header) > MaxHeaderBytes {
		return nil, fmt.Errorf("%w: header of %d bytes", ErrFrame, len(header))
	}
	return header, nil
}

// Decode decodes a header strictly: unknown and duplicate fields, unknown types and a body on a frame that carries none
// are refused.
func Decode(header, body []byte) (Message, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(header, &envelope); err != nil {
		return nil, fmt.Errorf("%w: header does not decode", ErrFrame)
	}
	var name string
	if raw, ok := envelope["type"]; !ok || json.Unmarshal(raw, &name) != nil {
		return nil, fmt.Errorf("%w: header has no type", ErrFrame)
	}
	kind, ok := messageTypes[name]
	if !ok {
		return nil, fmt.Errorf("%w: unknown type %q", ErrFrame, name)
	}
	if len(body) > 0 && !carriesBody(name) {
		return nil, fmt.Errorf("%w: a %s frame carries no body", ErrFrame, name)
	}
	message := reflect.New(kind).Interface().(Message)
	if err := strictjson.Decode(header, message); err != nil {
		return nil, fmt.Errorf("%w: %s header: %v", ErrFrame, name, err)
	}
	return message, nil
}
