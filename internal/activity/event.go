// Package activity exposes read-only implementation telemetry. Nothing in this
// package can append to the authoritative run ledger or drive a run transition.
package activity

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/ledger"
)

const (
	DefaultPageSize = 100
	MaxPageSize     = 500
	MaxEvents       = 100000
	MaxBytes        = 64 << 20
	MaxStreams      = 16
	MaxSourceID     = 512
)

var (
	ErrIntegrity   = errors.New("activity integrity failure")
	ErrUnavailable = errors.New("activity unavailable")
	ErrExhausted   = errors.New("activity resource ceiling reached")
)

type Event struct {
	SchemaVersion   string `json:"schema_version"`
	Ordinal         uint64 `json:"ordinal"`
	ActivityID      string `json:"activity_id"`
	RunID           string `json:"run_id"`
	OccurredAt      string `json:"occurred_at"`
	ObservedAt      string `json:"observed_at"`
	AuthorityLevel  string `json:"authority_level"`
	Category        string `json:"category"`
	Phase           string `json:"phase"`
	Status          string `json:"status"`
	Title           string `json:"title"`
	Detail          string `json:"detail"`
	TaskNumber      int    `json:"task_number"`
	IterationNumber int    `json:"iteration_number"`
	SourceKind      string `json:"source_kind"`
	SourceSessionID string `json:"source_session_id"`
	SourceEventID   string `json:"source_event_id"`
	SourceDigest    string `json:"source_digest"`
	CheckpointSHA   string `json:"checkpoint_sha,omitempty"`
	CheckpointClean bool   `json:"checkpoint_clean"`
}

type Page struct {
	SchemaVersion string  `json:"schema_version"`
	RunID         string  `json:"run_id"`
	Events        []Event `json:"events"`
	NextCursor    string  `json:"next_cursor"`
}

// ProviderEvent is the pinned provider's machine payload, never a public DTO.
type ProviderEvent struct {
	Type         string `json:"type"`
	Phase        string `json:"phase"`
	Section      string `json:"section,omitempty"`
	Text         string `json:"text"`
	Timestamp    string `json:"timestamp"`
	Signal       string `json:"signal,omitempty"`
	TaskNum      int    `json:"task_num,omitempty"`
	IterationNum int    `json:"iteration_num,omitempty"`
}

var sensitive = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b(?:bearer|basic)\s+[a-z0-9._~+/=-]+`),
	regexp.MustCompile(`(?i)(?:password|passwd|secret|token|api[_-]?key|authorization|credential)["']?\s*[:=]\s*(?:"[^"\r\n]*"|'[^'\r\n]*'|[^\s"'<>]+)`),
	regexp.MustCompile(`(?is)-----BEGIN[^\n]*PRIVATE KEY-----.*?(?:-----END[^\n]*PRIVATE KEY-----|$)`),
	regexp.MustCompile(`(?i)(?:bearer\s+|(?:password|passwd|secret|token|api[_-]?key|authorization|credential)\s*[=:]\s*["']?)[^\s"'<>]+`),
	regexp.MustCompile(`(?i)\b(?:sk-[a-z0-9_-]+|gh[pousr]_[a-z0-9_]+|github_pat_[a-z0-9_]+|AKIA[A-Z0-9]{16}|eyJ[a-z0-9_-]+\.[a-z0-9_-]+\.[a-z0-9_-]+)\b`),
	regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*:(?://)?[^\s<>"']+`),
	regexp.MustCompile(`(?:[A-Za-z]:[\\/]|\\\\|/)[^\s<>"']+`),
	regexp.MustCompile(`[A-Za-z0-9_+/=-]{40,}`),
}

func redact(value string, limit int) string {
	value = strings.ToValidUTF8(value, "\uFFFD")
	value = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, value)
	for _, pattern := range sensitive {
		value = pattern.ReplaceAllString(value, "[redacted]")
	}
	value = html.EscapeString(value)
	if len(value) > limit {
		value = value[:limit]
		for !utf8.ValidString(value) {
			value = value[:len(value)-1]
		}
	}
	return value
}

func digest(data []byte) string       { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }
func identity(parts ...string) string { encoded, _ := json.Marshal(parts); return digest(encoded) }
func jsonDigest(value any) string     { data, _ := json.Marshal(value); return digest(data) }
func stamp(t time.Time) string        { return t.UTC().Format(time.RFC3339Nano) }

// Source IDs are opaque hashes in the projection. Their original bytes are
// inputs to identity but are never persisted where they could disclose secrets.
func sourceID(value string) string {
	if value == "" {
		return ""
	}
	return "sha256-" + digest([]byte(value))
}

func baseEvent(run string, now time.Time) Event {
	return Event{SchemaVersion: "ActivityEventV1", RunID: run, OccurredAt: stamp(now), ObservedAt: stamp(now), AuthorityLevel: "PROVIDER_DETAIL", Phase: "abcp"}
}

func normalizeProvider(run, session, id string, p ProviderEvent, now time.Time) (Event, error) {
	if id == "" || len(id) > MaxSourceID || session == "" || len(session) > MaxSourceID || p.Timestamp == "" || p.TaskNum < 0 || p.IterationNum < 0 || !utf8.ValidString(p.Text) || !utf8.ValidString(p.Section) {
		return Event{}, ErrIntegrity
	}
	e := baseEvent(run, now)
	occurred, err := time.Parse(time.RFC3339Nano, p.Timestamp)
	if err != nil || occurred.IsZero() {
		return Event{}, ErrIntegrity
	}
	e.OccurredAt = stamp(occurred)
	p.Timestamp = e.OccurredAt
	e.SourceKind, e.SourceSessionID, e.SourceEventID = "RALPHEX_PROGRESS", sourceID(session), sourceID(id)
	switch p.Phase {
	case "task", "review", "codex", "eval":
		e.Phase = p.Phase
	case "claude-eval":
		e.Phase = "eval"
	case "plan", "finalize":
		e.Phase = "task"
	default:
		return Event{}, ErrIntegrity
	}
	e.TaskNumber, e.IterationNumber = p.TaskNum, p.IterationNum
	e.Category, e.Status, e.Title = "IMPLEMENTATION", "PROGRESS", "Implementation progress"
	switch {
	case p.Type == "error" || p.Signal == "FAILED":
		e.Category, e.Status, e.Title = "ERROR", "FAILED", "Implementation workflow failed"
	case p.Type == "signal" && p.Signal == "COMPLETED":
		e.Category, e.Status, e.Title = "LIFECYCLE", "COMPLETED", "Implementation workflow completed"
	case p.Type == "signal" && (p.Signal == "REVIEW_DONE" || p.Signal == "CODEX_REVIEW_DONE"):
		e.Category, e.Status, e.Title = "REVIEW", "COMPLETED", "Review completed"
	case p.Type == "task_start":
		e.Status, e.Title = "STARTED", "Implementation task started"
	case p.Type == "task_end":
		e.Status, e.Title = "COMPLETED", "Implementation task completed"
	case p.Type == "iteration_start" && (p.Phase == "review" || p.Phase == "codex"):
		e.Category, e.Status, e.Title = "REVIEW", "STARTED", "Review iteration started"
	case p.Type == "warn":
		e.Category, e.Status, e.Title = "WARNING", "UNKNOWN", "Implementation warning"
	case p.Phase == "review" || p.Phase == "codex":
		e.Category, e.Title = "REVIEW", "Review progress"
	case e.Phase == "eval":
		e.Category, e.Title = "REVIEW", "Review evaluation progress"
	case p.Phase == "finalize":
		e.Category, e.Title = "LIFECYCLE", "Implementation workflow progress"
	}
	e.Detail = redact(p.Text, 4096)
	// The provider synthesizes timestamps for plain lines and task/section
	// boundaries, and historical replay can assign different times from live
	// parsing. Bind identity to semantic payload, preserving the first stored
	// timestamps when the same session/event is replayed.
	p.Timestamp = ""
	p.Text, p.Section = redact(p.Text, 4096), redact(p.Section, 256)
	if p.Type == "section" {
		// Ralphex live tailing historically emitted section boundaries with the
		// label only in Text, while historical replay can also populate Section
		// with the same provider-only label. Section is not projected into
		// ActivityEventV1, and Text already binds the displayed section meaning.
		// Canonicalize the redundant field away so replay stays compatible with
		// already-persisted BP-01 section digests as well as new live events.
		p.Section = ""
	}
	e.SourceDigest = jsonDigest(p)
	e.ActivityID = identity(run, session, id, e.SourceDigest)
	return e, nil
}

func normalizeLedger(f ledger.Event, now time.Time) (Event, bool) {
	e := baseEvent(f.RunID, now)
	e.SourceKind, e.SourceEventID, e.SourceDigest = "ABCP_LEDGER", sourceID(f.EventID), jsonDigest(f)
	e.AuthorityLevel = "ABCP_STATE"
	e.OccurredAt = stamp(f.Timestamp)
	// Only the validated ledger state edge carries state authority. Payload text
	// and an event type that merely spells ACCEPTED cannot establish acceptance.
	switch string(f.StateTo) {
	case "HUMAN_DECISION_REQUIRED":
		e.Category, e.Status, e.Title = "HUMAN_REQUIRED", "REQUIRED", "Human decision required"
	case "BRANCH_ACCEPTANCE_PENDING":
		e.Category, e.Status, e.Title = "ACCEPTANCE", "PROGRESS", "Branch acceptance pending"
	case "BRANCH_ACCEPTED":
		e.AuthorityLevel = "ABCP_ACCEPTANCE"
		e.Category, e.Status, e.Title = "ACCEPTANCE", "ACCEPTED", "Branch accepted"
	case "FAILED":
		e.Category, e.Status, e.Title = "LIFECYCLE", "FAILED", "Run failed"
	case "CANCELLED":
		e.Category, e.Status, e.Title = "LIFECYCLE", "FAILED", "Run cancelled"
	default:
		return Event{}, false
	}
	e.ActivityID = identity(f.RunID, "ledger", f.EventID, e.SourceDigest)
	return e, true
}

// ProviderGapTitle is the title of ABCP's marker that some of the provider's narration (Ralphex progress lines) was not
// observed: a replay gap, or progress that grew without a resumable event. It is about implementation detail only; Preview
// Runtime still resolves a checkpoint past it (preview.providerGap).
const ProviderGapTitle = "Implementation detail replay gap"

// BindingUnavailableTitle is the title of the controller marker recorded when a
// run's binding stays unresolved (refresh). Other markers may share the title;
// BindingUnavailableID names this one exactly.
const BindingUnavailableTitle = "Implementation detail unavailable"

// BindingUnavailableID is the activity identity of a run's binding-unavailable
// marker, as unknown writes it.
func BindingUnavailableID(run string) string { return identity(run, "unknown", "binding-unavailable") }

// ProviderIntegrityTitle is the title of the controller marker recorded when a
// collector batch fails an integrity check (collect). A run has at most one:
// ProviderIntegrityID names it.
const ProviderIntegrityTitle = "Implementation detail integrity failure"

// ProviderIntegrityID is the activity identity of a run's provider-integrity
// marker, as unknown writes it.
func ProviderIntegrityID(run string) string { return identity(run, "unknown", "provider-integrity") }

// ProviderIntegritySource is the source digest of a run's provider-integrity
// marker, as unknown writes it for its key.
func ProviderIntegritySource(run string) string { return identity(run, "provider-integrity") }

// ProviderIntegrityAfterTranslation is the key of the provider-integrity
// marker a run whose provider proofs relocate-provider-proofs translated
// records for a later failure (Service.SetTranslatedRuns), and the marker's
// name in the collector's diagnostic line and in a marker review.
const ProviderIntegrityAfterTranslation = "provider-integrity-after-translation"

// ProviderIntegrityAfterTranslationID is the activity identity of that marker.
// It is never the run's first marker, so a failure after the translation is
// never folded into the one the move left, which the preview resolver may
// accept (docs/plans/relocate-provider-proofs.md); it keeps the run ineligible.
func ProviderIntegrityAfterTranslationID(run string) string {
	return identity(run, "unknown", ProviderIntegrityAfterTranslation)
}

func unknown(run, key, title string, now time.Time) Event {
	e := baseEvent(run, now)
	e.Category, e.Status, e.Title = "WARNING", "UNKNOWN", title
	e.SourceKind, e.SourceDigest = "RALPHEX_PROGRESS", identity(run, key)
	e.ActivityID = identity(run, "unknown", key)
	return e
}

// evictionTitles are the fixed titles of a worktree eviction event, one per
// eviction reason. Repo C maps each to fixed customer text.
var evictionTitles = map[string]string{
	"idle":           "Worktree evicted after inactivity",
	"max-age":        "Worktree evicted at maximum age",
	"quota":          "Worktree evicted to free repository space",
	"task-closed":    "Worktree released: task closed",
	"tenant-deleted": "Worktree released: tenant deleted",
}

// evictionEvent is the ABCP state fact that the run's governed worktree was
// removed. A run has at most one: its identity does not depend on the reason.
func evictionEvent(run, reason string, at, now time.Time) (Event, bool) {
	title, ok := evictionTitles[reason]
	if !ok || at.IsZero() {
		return Event{}, false
	}
	return Event{SchemaVersion: "ActivityEventV1", ActivityID: identity(run, "worktree-eviction"), RunID: run,
		OccurredAt: stamp(at), ObservedAt: stamp(now), AuthorityLevel: "ABCP_STATE", Category: "WORKSPACE", Phase: "abcp",
		Status: "RELEASED", Title: title, SourceKind: "ABCP_WORKTREE_EVICTION", SourceDigest: identity(run, "worktree-eviction", reason, stamp(at))}, true
}
