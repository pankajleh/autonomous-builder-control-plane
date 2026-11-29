package preview

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/activity"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/authority"
	capsule "github.com/pankajleh/autonomous-builder-control-plane/internal/context"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/eviction"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/relocation"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runadmission"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/serviceapi"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/strictjson"
)

type ActivityReader interface {
	ReadActivity(context.Context, string, serviceapi.PageRequestV1) (json.RawMessage, error)
}
type Source struct {
	RunID, CheckpointActivityID, SHA, Repository, RepositoryIdentityDigest, Branch, Base string
	ProductAuthorizationID, ProductTaskID, ProductVersionID                              string
	ValidationID                                                                         string
	// FetchRef is set for a controller-evicted run: the checkpoint is fetched by
	// its pinned ref, so the source stays available even without the branch.
	FetchRef string
}
type SourceResolver interface {
	Resolve(context.Context, string, string) (Source, error)
}

// EvictionReader returns the sealed record of a controller-evicted worktree.
type EvictionReader interface {
	Read(run string) (eviction.RecordV1, bool, error)
}
type Resolver struct {
	Root      string
	Catalog   activity.Catalog
	Activity  ActivityReader
	Evictions EvictionReader
}

func (r Resolver) Resolve(ctx context.Context, run, checkpoint string) (Source, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	fail := func() (Source, error) { return Source{}, ErrIneligible }
	if r.Catalog == nil || r.Activity == nil || !runtimecatalog.ValidIdentifier(run) || !sha256Pattern.MatchString(checkpoint) {
		return fail()
	}
	// BP-01 verifies the registration, manifest, plan, repository and governed
	// worktree without granting this extension any ledger or transition methods.
	binding := activity.Resolver{Root: r.Root, Catalog: r.Catalog}
	scope, err := binding.Resolve(ctx, run)
	var sealed *eviction.RecordV1
	if err != nil {
		// A controller-evicted run keeps its verified binding without the
		// worktree; its checkpoints must then resolve through pinned refs.
		if r.Evictions == nil {
			return fail()
		}
		record, ok, readErr := r.Evictions.Read(run)
		if readErr != nil || !ok {
			return fail()
		}
		if scope, err = binding.ResolveBinding(ctx, run); err != nil || record.AuthorityDigest != scope.AuthorityDigest ||
			record.Repository != scope.Repository || record.Branch != scope.Branch || record.Base != scope.Base {
			return fail()
		}
		sealed = &record
	}
	if !repositoryIdentity(ctx, scope.Repository, scope.RepositoryIdentity) {
		return fail()
	}
	reg, err := r.Catalog.ReadRun(run)
	if err != nil || reg.RunID != run || reg.AuthorityDigest != scope.AuthorityDigest {
		return fail()
	}
	dir, err := privateDirectory(filepath.Join(r.Root, "admissions"), false)
	if err != nil {
		return fail()
	}
	entries, err := dir.ReadDir(20001)
	dir.Close()
	if (err != nil && err != io.EOF) || len(entries) > 20000 {
		return fail()
	}
	var b runadmission.AdmissionBindingV1
	matches := 0
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".binding.json") {
			continue
		}
		data, e := readFile(filepath.Join(r.Root, "admissions", entry.Name()), runadmission.MaxBindingBytes, true)
		var next runadmission.AdmissionBindingV1
		if e != nil || strictjson.Decode(data, &next) != nil {
			return fail()
		}
		if next.RunID == run {
			matches++
			b = next
			if entry.Name() != digest([]byte(b.PrincipalID+"\x00"+b.RequestID))+".binding.json" {
				return fail()
			}
		}
	}
	if matches != 1 || b.AdmissionKind != "" || runadmission.DeriveRunID(b.PrincipalID, b.RequestID) != run || !identifier.MatchString(b.PrincipalID) || !identifier.MatchString(b.RequestID) || b.Kind != "AdmissionBindingV1" || b.SchemaVersion != 1 || b.AuthorityDigest != reg.AuthorityDigest || b.RepositoryIdentityDigest != reg.RepositoryIdentityDigest || runtimecatalog.RepositoryIdentityDigest(b.RepositoryIdentity) != reg.RepositoryIdentityDigest || b.RepositoryPath != scope.Repository || b.CanonicalLedgerPath != reg.CanonicalLedgerPath || b.CanonicalEvidenceRoot != reg.CanonicalEvidenceRoot {
		return fail()
	}
	admitted := filepath.Join(b.RepositoryPath, b.InputDirectory, run)
	if b.ContextCapsulePath != filepath.Join(admitted, "context-capsule.json") || b.ManifestPath != filepath.Join(admitted, "manifest.json") || b.PlanPath != filepath.Join(admitted, "plan.md") {
		return fail()
	}
	data, err := readFile(b.ManifestPath, runadmission.MaxRunManifestBytes, false)
	var m authority.Manifest
	if err != nil || digest(data) != reg.AuthorityDigest || strictjson.Decode(data, &m) != nil || m.RunID != run || m.Repository.Path != scope.Repository || m.Repository.Identity != b.RepositoryIdentity || m.Repository.StartSHA != scope.Base || m.ContextCapsule == nil || m.ContextCapsule.Path != b.ContextCapsulePath {
		return fail()
	}
	data, err = readFile(b.ContextCapsulePath, capsule.MaxCapsuleBytes, false)
	if err != nil || digest(data) != m.ContextCapsule.SHA256 {
		return fail()
	}
	c, err := capsule.Parse(data)
	if err != nil || c.PolicyVersion != capsule.PolicyVersionV2 || c.RoadmapPhase != "product-run-admission" || c.Repository != b.RepositoryIdentity || c.BaseSHA != scope.Base || c.Task != b.RequestID || !identifier.MatchString(c.Project) || !identifier.MatchString(c.Plan) || !identifier.MatchString(c.ExecutionPack) || c.PhaseAuthority != nil || c.OperationContext == nil || c.OperationContext.Kind != capsule.OperationImplementation {
		return fail()
	}
	// Parse proves canonical field order. The payload hash is precisely the
	// canonical capsule with its final capsule_sha256 field omitted.
	suffix := []byte(`,"capsule_sha256":"` + c.CapsuleSHA256 + `"}`)
	if !sha256Pattern.MatchString(c.CapsuleSHA256) || !bytes.HasSuffix(data, suffix) || digest(append(append([]byte{}, data[:len(data)-len(suffix)]...), '}')) != c.CapsuleSHA256 {
		return fail()
	}
	plan, err := readFile(b.PlanPath, runadmission.MaxManifestTemplateBytes, false)
	rel, relErr := filepath.Rel(b.RepositoryPath, b.PlanPath)
	if err != nil || relErr != nil || m.Plan.Path != b.PlanPath || digest(plan) != m.Plan.SHA256 || len(c.Sources) != 1 || c.Sources[0].Path != filepath.ToSlash(rel) || c.Sources[0].SHA256 != m.Plan.SHA256 {
		return fail()
	}
	// Read every bounded page, including events after the requested checkpoint:
	// an integrity/ambiguity marker invalidates the source, even after a match.
	var selected activity.Event
	found := 0
	// The latest binding-unavailable marker's ordinal: a checkpoint observed after
	// it was recorded with the binding resolved again (see bindingMarker).
	marker := uint64(0)
	cursor := ""
	last := uint64(0)
	seen := map[string]bool{}
	for count := 0; ; count++ {
		if count >= activity.MaxEvents/activity.MaxPageSize+1 || ctx.Err() != nil {
			return fail()
		}
		raw, e := r.Activity.ReadActivity(ctx, run, serviceapi.PageRequestV1{PageSize: activity.MaxPageSize, Cursor: cursor})
		var page activity.Page
		if e != nil || strictjson.Decode(raw, &page) != nil || page.RunID != run || page.SchemaVersion != "ActivityPageV1" || len(page.Events) > activity.MaxPageSize {
			return fail()
		}
		for _, event := range page.Events {
			if event.RunID != run || event.Ordinal <= last || event.Category == "UNKNOWN" {
				return fail()
			}
			if event.Status == "UNKNOWN" && !providerWarning(event) && !providerGap(event) {
				switch {
				case bindingMarker(run, event):
					marker = event.Ordinal
				case r.reviewedMarker(run, event):
					// An operator found it was a run record the catalog could not
					// give for a moment: it says nothing about any checkpoint.
				case r.relocatedMarker(run, event):
					// The move of the service root left the run's provider proof
					// naming the old disk's progress file until relocate-provider-proofs
					// translated it: it says nothing about any checkpoint either.
				default:
					return fail()
				}
			}
			last = event.Ordinal
			if event.ActivityID == checkpoint {
				selected = event
				found++
			}
		}
		if page.NextCursor == "" {
			break
		}
		if seen[page.NextCursor] || len(page.Events) == 0 {
			return fail()
		}
		seen[page.NextCursor] = true
		cursor = page.NextCursor
	}
	e := selected
	if marker != 0 && e.Ordinal <= marker {
		return fail()
	}
	if found != 1 || e.SchemaVersion != "ActivityEventV1" || e.AuthorityLevel != "ABCP_STATE" || e.Category != "CHECKPOINT" || e.Status != "AVAILABLE" || e.SourceKind != "ABCP_CHECKPOINT_OBSERVER" || !e.CheckpointClean || !gitSHA.MatchString(e.CheckpointSHA) || e.CheckpointSHA == scope.Base || e.ActivityID != jsonDigest([]string{run, "checkpoint", e.CheckpointSHA}) || e.SourceDigest != jsonDigest([]string{run, e.CheckpointSHA}) {
		return fail()
	}
	if _, err = git(ctx, scope.Repository, "merge-base", "--is-ancestor", scope.Base, e.CheckpointSHA); err != nil {
		return fail()
	}
	fetchRef := ""
	if sealed != nil {
		ref := eviction.CheckpointRef(run, e.CheckpointSHA)
		if !sealed.Pinned(e.CheckpointSHA) {
			return fail()
		}
		if pinned, err := git(ctx, scope.Repository, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err != nil || pinned != e.CheckpointSHA {
			return fail()
		}
		fetchRef = ref
	} else if _, err = git(ctx, scope.Repository, "merge-base", "--is-ancestor", e.CheckpointSHA, "refs/heads/"+scope.Branch); err != nil {
		return fail()
	}
	again, err := r.Catalog.ReadRun(run)
	if err != nil || again != reg {
		return fail()
	}
	return Source{RunID: run, CheckpointActivityID: checkpoint, SHA: e.CheckpointSHA, Repository: scope.Repository, RepositoryIdentityDigest: reg.RepositoryIdentityDigest, Branch: scope.Branch, Base: scope.Base, ProductAuthorizationID: c.Project, ProductTaskID: c.Plan, ProductVersionID: c.ExecutionPack, ValidationID: jsonDigest([]string{jsonDigest(reg), jsonDigest(b), c.CapsuleSHA256, jsonDigest(e)}), FetchRef: fetchRef}, nil
}

// Ordinary provider warnings retain both hashed provider source identities.
// Controller integrity/ambiguity markers deliberately have neither identity.
func providerWarning(e activity.Event) bool {
	return e.SchemaVersion == "ActivityEventV1" && e.AuthorityLevel == "PROVIDER_DETAIL" && e.SourceKind == "RALPHEX_PROGRESS" && e.Category == "WARNING" &&
		strings.HasPrefix(e.SourceSessionID, "sha256-") && sha256Pattern.MatchString(strings.TrimPrefix(e.SourceSessionID, "sha256-")) &&
		strings.HasPrefix(e.SourceEventID, "sha256-") && sha256Pattern.MatchString(strings.TrimPrefix(e.SourceEventID, "sha256-"))
}

// providerGap is ABCP's own marker that some provider narration was not observed (activity.ProviderGapTitle). It says
// nothing about checkpoints, which ABCP observes itself (ABCP_STATE) and git verifies here, so it does not make a run
// ineligible. A builder that restarts its progress numbering mid-run leaves one, and every such run had become impossible
// to preview (Repo C design note TRYING_APPS.md, 2026-10-11). Every other marker (integrity failure, detail unavailable)
// still does.
func providerGap(e activity.Event) bool {
	return e.SchemaVersion == "ActivityEventV1" && e.AuthorityLevel == "PROVIDER_DETAIL" && e.SourceKind == "RALPHEX_PROGRESS" &&
		e.Category == "WARNING" && e.Status == "UNKNOWN" && e.Title == activity.ProviderGapTitle
}

// bindingMarker is ABCP's own marker that a run's binding was unresolved for a
// while (activity.BindingUnavailableID). ABCP records a checkpoint only from a
// resolved binding and its worktree (activity's checkpoint observer), and git
// verifies the checkpoint here, so a checkpoint observed after the marker is not
// made ineligible by it; one observed before or at it still is. A run whose
// binding failed once had otherwise become impossible to preview (Repo C,
// 2026-11-05). Every other marker still makes the run ineligible.
func bindingMarker(run string, e activity.Event) bool {
	return e.SchemaVersion == "ActivityEventV1" && e.AuthorityLevel == "PROVIDER_DETAIL" && e.SourceKind == "RALPHEX_PROGRESS" &&
		e.Category == "WARNING" && e.Status == "UNKNOWN" && e.Title == activity.BindingUnavailableTitle &&
		e.ActivityID == activity.BindingUnavailableID(run) && e.SourceSessionID == "" && e.SourceEventID == ""
}

// MarkerReviewV1 is <service-root>/marker-reviews/<run>.json (mode 0600, in a 0700 folder), written by an operator: the
// run's provider-integrity marker at Ordinal was, by ABCP's diagnostic line for it (`abcp activity marker … run=<run>
// marker=provider-integrity step=revalidate-binding/registration`), a run record the catalog could not give for a moment,
// not a failed check. Until this correction a collector batch recorded that as an integrity failure, which made every
// checkpoint of the run ineligible for ever (2026-11-06: a Repo C deploy kept the catalog lock busy). Such a marker is
// recorded no more (activity.refreshClassifies), so a review is only for a marker recorded before. Reason is for people.
// Marker is the marker's name in that line: "provider-integrity", or, for a run whose provider proofs
// relocate-provider-proofs translated, activity.ProviderIntegrityAfterTranslation (the same step rule holds for both).
type MarkerReviewV1 struct {
	Kind          string `json:"kind"`
	SchemaVersion int    `json:"schema_version"`
	RunID         string `json:"run_id"`
	Marker        string `json:"marker"`
	Ordinal       uint64 `json:"ordinal"`
	Step          string `json:"step"`
	Reason        string `json:"reason"`
}

const (
	markerReviewKind     = "ActivityMarkerReviewV1"
	markerReviewStep     = "revalidate-binding/registration"
	maxMarkerReviewBytes = 4 << 10
)

// providerIntegrityMarker answers which of the run's provider-integrity markers e is, by the name its diagnostic line
// and a review give it: "provider-integrity", the run's first, or activity.ProviderIntegrityAfterTranslation, the one a
// run whose proofs relocate-provider-proofs translated records for a later failure. Each has its exact identity, the
// title, kind and no source IDs; anything else answers false.
func providerIntegrityMarker(run string, e activity.Event) (string, bool) {
	if e.SchemaVersion != "ActivityEventV1" || e.AuthorityLevel != "PROVIDER_DETAIL" || e.SourceKind != "RALPHEX_PROGRESS" ||
		e.Category != "WARNING" || e.Status != "UNKNOWN" || e.Title != activity.ProviderIntegrityTitle ||
		e.SourceSessionID != "" || e.SourceEventID != "" || e.Ordinal == 0 {
		return "", false
	}
	switch e.ActivityID {
	case activity.ProviderIntegrityID(run):
		return "provider-integrity", true
	case activity.ProviderIntegrityAfterTranslationID(run):
		return activity.ProviderIntegrityAfterTranslation, true
	}
	return "", false
}

// relocatedMarker reports whether e is the provider-integrity marker the move of the service root left on a run, which
// relocate-provider-proofs put right (Repo B docs/plans/relocate-provider-proofs.md). All three must hold, each read
// from the relocation ledger with its chain checked (relocation.ProviderProofTranslations); any read or check error
// leaves the marker making the run ineligible:
//
//   - e is the run's provider-integrity marker exactly as a collector batch's failed check records it (its identity,
//     title, kind, its key's source digest, no source IDs). The step is not in a marker, only in the collector's
//     diagnostic line, so it is taken from the translation: until then the run's proof named a progress file the
//     collector could not find here, which fails a batch's progress-before check;
//   - a translation record names the run as one whose provider proofs it rewrote (not a run whose file was gone, nor a
//     proof that came across as it was);
//   - e was recorded after the move that translation puts right and before the translation: its ordinal is above the
//     activity sequence the move recorded and at most the one the translation recorded, with ABCP stopped.
//
// A failure of the run after the translation is recorded as a marker of its own
// (activity.ProviderIntegrityAfterTranslationID), which this never accepts, nor any other marker.
func (r Resolver) relocatedMarker(run string, e activity.Event) bool {
	if name, ok := providerIntegrityMarker(run, e); !ok || name != "provider-integrity" || e.SourceDigest != activity.ProviderIntegritySource(run) {
		return false
	}
	translations, err := relocation.ProviderProofTranslations(r.Root)
	if err != nil {
		return false
	}
	for _, translation := range translations {
		if e.Ordinal <= translation.ActivityAfter || e.Ordinal > translation.ActivityThrough {
			continue
		}
		for _, translated := range translation.Runs {
			if translated == run {
				return true
			}
		}
	}
	return false
}

// reviewedMarker reports whether e is one of the run's provider-integrity markers (providerIntegrityMarker: the run's
// first, or the one a translated run records for a later failure) and an operator's MarkerReviewV1 names exactly it: the
// run, the marker by its name, its ordinal and the one step a review may name. Anything else, a missing or unreadable
// review included, leaves the marker making the run ineligible.
func (r Resolver) reviewedMarker(run string, e activity.Event) bool {
	name, ok := providerIntegrityMarker(run, e)
	if !ok {
		return false
	}
	folder := filepath.Join(r.Root, "marker-reviews")
	dir, err := privateDirectory(folder, false)
	if err != nil {
		return false
	}
	dir.Close()
	data, err := readFile(filepath.Join(folder, run+".json"), maxMarkerReviewBytes, true)
	if err != nil {
		return false
	}
	var review MarkerReviewV1
	return strictjson.Decode(data, &review) == nil && review.Kind == markerReviewKind && review.SchemaVersion == 1 &&
		review.RunID == run && review.Marker == name && review.Ordinal == e.Ordinal &&
		review.Step == markerReviewStep && strings.TrimSpace(review.Reason) != ""
}

func repositoryIdentity(ctx context.Context, path, identity string) bool {
	root, err := git(ctx, path, "rev-parse", "--show-toplevel")
	if err != nil || root != path {
		return false
	}
	remotes, err := git(ctx, path, "remote")
	if err != nil {
		return false
	}
	matched := false
	for _, name := range strings.Fields(remotes) {
		urls, err := git(ctx, path, "remote", "get-url", "--all", name)
		if err != nil {
			return false
		}
		for _, raw := range strings.Split(urls, "\n") {
			value := raw
			if parsed, err := url.Parse(raw); err == nil && parsed.Scheme != "" {
				value = parsed.Path
			} else if colon := strings.IndexByte(raw, ':'); colon >= 0 && !strings.Contains(raw[:colon], "/") {
				value = raw[colon+1:]
			}
			value = strings.TrimSuffix(strings.Trim(strings.ReplaceAll(value, "\\", "/"), "/"), ".git")
			if value == identity {
				matched = true
			}
		}
	}
	return matched
}
