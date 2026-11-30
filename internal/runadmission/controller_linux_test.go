//go:build linux

package runadmission

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/authority"
	contextcapsule "github.com/pankajleh/autonomous-builder-control-plane/internal/context"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/ralphex"
	runctl "github.com/pankajleh/autonomous-builder-control-plane/internal/run"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/serviceapi"
)

type admissionTestCatalog struct {
	mu      sync.Mutex
	records map[string]runtimecatalog.RunRegistrationV1
	err     error
}

func (c *admissionTestCatalog) ReadRun(runID string) (runtimecatalog.RunRegistrationV1, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return runtimecatalog.RunRegistrationV1{}, c.err
	}
	if record, ok := c.records[runID]; ok {
		return record, nil
	}
	return runtimecatalog.RunRegistrationV1{}, os.ErrNotExist
}

type admissionFixture struct {
	controller *Controller
	catalog    *admissionTestCatalog
	request    serviceapi.RunAdmissionRequestV1
	principal  serviceapi.Principal
	repository string
	service    string
	input      string
	locks      []*os.File
	starts     [][]string
	mu         sync.Mutex
}

func TestDeterministicRunIdentityAndSemanticDigest(t *testing.T) {
	request := testAdmissionRequest(strings.Repeat("a", 40))
	firstID := DeriveRunID("service-1", request.RequestID)
	if firstID != DeriveRunID("service-1", request.RequestID) || firstID == DeriveRunID("service-2", request.RequestID) || runtimecatalog.ValidateIdentifier(firstID) != nil {
		t.Fatalf("derived run identity is not stable and catalog-safe: %q", firstID)
	}
	firstDigest := RequestDigest(request)
	if firstDigest != RequestDigest(request) || !lowerSHA256(firstDigest) {
		t.Fatalf("request digest is not deterministic: %q", firstDigest)
	}
	request.TaskMarkdown += " changed"
	if firstDigest == RequestDigest(request) {
		t.Fatal("semantic request change did not change digest")
	}
}

func TestAdmissionPlanHasExactlyOneExecutableTaskAndPreservesAuthorizedMarkdown(t *testing.T) {
	request := testAdmissionRequest(strings.Repeat("a", 40))
	request.TaskMarkdown = "### Task 7: Repo C task\n\n- [ ] preserve this requirement\n\n````markdown\n### Task 8: nested example\n- [ ] preserve this too\n````"
	principal := serviceapi.Principal{PrincipalID: "service-1", PrincipalType: serviceapi.PrincipalService, AuthnMethod: "bearer"}
	plan := admissionPlan(principal, request)
	if err := ralphex.ValidateSingleIncompleteTaskV1(plan); err != nil {
		t.Fatalf("admission plan is not exactly one executable task: %v\n%s", err, plan)
	}
	if !bytes.Contains(plan, []byte(request.TaskMarkdown)) {
		t.Fatalf("admission plan did not preserve authorized task markdown byte-for-byte:\n%s", plan)
	}
	if strings.Count(string(plan), "### Task 1: Implement the authorized product task") != 1 ||
		strings.Count(string(plan), "- [ ] Implement every requirement in the complete authorized product task below.") != 1 {
		t.Fatalf("admission plan does not expose one actionable Task 1 section:\n%s", plan)
	}
	if !bytes.Contains(plan, []byte("~~~markdown\n")) {
		t.Fatalf("admission plan did not choose the shorter collision-safe fence:\n%s", plan)
	}
}

func TestDevelopmentIdentityIsNamespacedAndPlanCarriesOnlyDevelopmentAuthority(t *testing.T) {
	request := testDevelopmentAdmissionRequest(strings.Repeat("a", 40), "### Task 7: capsule task\n\n- [ ] inert requirement\n\n````markdown\n### Task 8: nested\n- [ ] inert too\n````")
	principal := serviceapi.Principal{PrincipalID: "service-1", PrincipalType: serviceapi.PrincipalService, AuthnMethod: "bearer"}
	product := testAdmissionRequest(request.RepositoryBaseSHA)
	product.RequestID = request.RequestID

	developmentID := DeriveDevelopmentRunID(principal.PrincipalID, request.RequestID)
	if developmentID == DeriveRunID(principal.PrincipalID, request.RequestID) ||
		receiptKeyFor(admissionKindDevelopment, principal.PrincipalID, request.RequestID) == receiptKey(principal.PrincipalID, request.RequestID) ||
		DevelopmentRequestDigest(request) == RequestDigest(product) || runtimecatalog.ValidateIdentifier(developmentID) != nil {
		t.Fatal("development authority did not receive a distinct deterministic namespace")
	}

	plan := developmentAdmissionPlan(principal, request)
	if err := ralphex.ValidateSingleIncompleteTaskV1(plan); err != nil {
		t.Fatalf("development plan is not exactly one executable task: %v\n%s", err, plan)
	}
	if !bytes.Contains(plan, []byte(request.TaskMarkdown)) ||
		strings.Count(string(plan), "### Task 1: Implement the frozen development slice") != 1 ||
		strings.Count(string(plan), "- [ ] Implement every requirement in the complete frozen development capsule below.") != 1 ||
		!bytes.Contains(plan, []byte("~~~markdown\n")) {
		t.Fatalf("development plan does not preserve one collision-safe inert capsule:\n%s", plan)
	}
	metadata := string(plan[:bytes.Index(plan, []byte("~~~markdown\n"))])
	if strings.Contains(metadata, "Product") || strings.Contains(metadata, "product") {
		t.Fatalf("development plan emitted product authority labels:\n%s", metadata)
	}

	spec := developmentAdmissionCapsuleSpecForIdentity("example/product", request, ".abcp-input/run/plan.md")
	if spec.Project != "repo-c-development" || spec.RoadmapPhase != "repo-c-development" ||
		spec.ExecutionPack != request.DevelopmentCapsuleID || spec.Plan != request.DevelopmentSliceID || spec.Task != request.RequestID ||
		spec.OperationContext == nil || !reflect.DeepEqual(spec.OperationContext.OwnedScope, []string{"Development slice " + request.DevelopmentSliceID}) {
		t.Fatalf("development context labels = %+v", spec)
	}
}

func TestAdmissionMetadataUsesFullRunIDAndKeepsLegacyFormDeterministic(t *testing.T) {
	runID := "admission-" + strings.Repeat("a", 64)
	raw := []byte("# Development run admission\n\n## Objective\nShip the slice.\n")
	current := decorateAdmissionPlan(raw, "example/product", runID)
	legacy := legacyDecorateAdmissionPlan(raw, "example/product", runID)

	header := func(plan []byte, prefix string) string {
		t.Helper()
		for _, line := range strings.Split(string(plan), "\n") {
			if strings.HasPrefix(line, prefix) {
				return strings.TrimPrefix(line, prefix)
			}
		}
		return ""
	}
	if got := header(current, "Admission-ID: "); got != runID {
		t.Fatalf("current Admission-ID = %q, want %q", got, runID)
	}
	if got, want := header(legacy, "Admission-ID: "), strings.TrimPrefix(runID, "admission-"); got != want {
		t.Fatalf("legacy Admission-ID = %q, want %q", got, want)
	}
	for _, prefix := range []string{"Display-Title: ", "Project: ", "Repository: "} {
		if header(current, prefix) != header(legacy, prefix) {
			t.Fatalf("%s changed between current and legacy decoration", prefix)
		}
	}
	if got := header(decorateAdmissionPlan(raw, "example/product", ""), "Admission-ID: "); got != "" {
		t.Fatalf("empty run ID emitted Admission-ID %q", got)
	}
}

func TestLegacyAdmissionPlanRecoveryAndRegisteredReplay(t *testing.T) {
	t.Run("product", func(t *testing.T) {
		fixture := newAdmissionFixture(t, true)
		runID := DeriveRunID(fixture.principal.PrincipalID, fixture.request.RequestID)
		legacy := legacyDecorateAdmissionPlan(admissionPlan(fixture.principal, fixture.request), "example/product", runID)
		seedAdmissionPlan(t, fixture.input, runID, legacy)

		response, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request)
		if err != nil {
			t.Fatal(err)
		}
		assertAdmissionPlanBytes(t, fixture.input, runID, legacy)
		before := readAdmissionMaterial(t, fixture.input, runID)
		registerFixtureRun(t, fixture, runID)
		replayed, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request)
		if err != nil || replayed != response {
			t.Fatalf("legacy product registered replay = %+v, %v", replayed, err)
		}
		assertAdmissionPlanBytes(t, fixture.input, runID, legacy)
		assertAdmissionMaterialUnchanged(t, fixture.input, runID, before)
	})

	t.Run("development", func(t *testing.T) {
		fixture := newAdmissionFixture(t, true)
		request := testDevelopmentAdmissionRequest(fixture.request.RepositoryBaseSHA, "# Frozen capsule\n\nImplement it.\n")
		runID := DeriveDevelopmentRunID(fixture.principal.PrincipalID, request.RequestID)
		legacy := legacyDecorateAdmissionPlan(developmentAdmissionPlan(fixture.principal, request), "example/product", runID)
		seedAdmissionPlan(t, fixture.input, runID, legacy)

		response, err := fixture.controller.AdmitDevelopmentRun(context.Background(), fixture.principal, request)
		if err != nil {
			t.Fatal(err)
		}
		assertAdmissionPlanBytes(t, fixture.input, runID, legacy)
		before := readAdmissionMaterial(t, fixture.input, runID)
		registerFixtureRun(t, fixture, runID)
		replayed, err := fixture.controller.AdmitDevelopmentRun(context.Background(), fixture.principal, request)
		if err != nil || replayed != response {
			t.Fatalf("legacy development registered replay = %+v, %v", replayed, err)
		}
		assertAdmissionPlanBytes(t, fixture.input, runID, legacy)
		assertAdmissionMaterialUnchanged(t, fixture.input, runID, before)
	})

	t.Run("third form rejected", func(t *testing.T) {
		fixture := newAdmissionFixture(t, true)
		runID := DeriveRunID(fixture.principal.PrincipalID, fixture.request.RequestID)
		invalid := decorateAdmissionPlanWithID(admissionPlan(fixture.principal, fixture.request), "example/product", runID, "third-form")
		seedAdmissionPlan(t, fixture.input, runID, invalid)
		if _, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request); !errors.Is(err, serviceapi.ErrUnsafeAdmissionMaterialization) {
			t.Fatalf("third-form admission material = %v", err)
		}
	})
}

func TestDevelopmentV2AdmissionReplaysWithPersistedReceipt(t *testing.T) {
	fixture := newAdmissionFixture(t, true)
	request := testDevelopmentAdmissionRequest(fixture.request.RepositoryBaseSHA, "# Frozen v2 capsule\n\nImplement it.\n")
	request.ProfileID = DevelopmentProfileIDV2

	response, err := fixture.controller.AdmitDevelopmentRun(context.Background(), fixture.principal, request)
	if err != nil {
		t.Fatal(err)
	}
	runID := DeriveDevelopmentRunID(fixture.principal.PrincipalID, request.RequestID)
	registerFixtureRun(t, fixture, runID)

	replayed, err := fixture.controller.AdmitDevelopmentRun(context.Background(), fixture.principal, request)
	if err != nil || replayed != response {
		t.Fatalf("v2 development replay = %+v, %v", replayed, err)
	}

	conflict := request
	setDevelopmentMarkdown(&conflict, "changed v2 capsule")
	if _, err := fixture.controller.AdmitDevelopmentRun(context.Background(), fixture.principal, conflict); !errors.Is(err, serviceapi.ErrRequestIDConflict) {
		t.Fatalf("v2 conflicting replay = %v", err)
	}
}

func TestDevelopmentAdmissionMaterializesReplaysConflictsAndDoesNotAliasProduct(t *testing.T) {
	fixture := newAdmissionFixture(t, true)
	defer fixture.closeLocks()
	request := testDevelopmentAdmissionRequest(fixture.request.RepositoryBaseSHA, "# Frozen capsule\n\nImplement the development slice.\n")

	response, err := fixture.controller.AdmitDevelopmentRun(context.Background(), fixture.principal, request)
	if err != nil {
		t.Fatal(err)
	}
	expectedRunID := DeriveDevelopmentRunID(fixture.principal.PrincipalID, request.RequestID)
	if response.RunID != expectedRunID || response.RunURL != "/v1/runs/"+expectedRunID {
		t.Fatalf("development admission response = %+v", response)
	}
	plan, err := os.ReadFile(filepath.Join(fixture.input, expectedRunID, "plan.md"))
	if err != nil || !bytes.Contains(plan, []byte(request.TaskMarkdown)) || !bytes.Contains(plan, []byte(request.DevelopmentCapsuleSHA256)) ||
		!bytes.Contains(plan, []byte("Admission-ID: "+expectedRunID+"\n")) {
		t.Fatalf("materialized development plan = %q, err=%v", plan, err)
	}
	capsuleData, err := os.ReadFile(filepath.Join(fixture.input, expectedRunID, "context-capsule.json"))
	if err != nil {
		t.Fatal(err)
	}
	capsule, err := contextcapsule.Parse(capsuleData)
	if err != nil || capsule.RoadmapPhase != "repo-c-development" || capsule.ExecutionPack != request.DevelopmentCapsuleID ||
		capsule.Plan != request.DevelopmentSliceID || capsule.OperationContext == nil ||
		!reflect.DeepEqual(capsule.OperationContext.OwnedScope, []string{"Development slice " + request.DevelopmentSliceID}) {
		t.Fatalf("materialized development context = %+v, err=%v", capsule, err)
	}
	receiptPath := filepath.Join(fixture.service, "admissions", receiptKeyFor(admissionKindDevelopment, fixture.principal.PrincipalID, request.RequestID)+".json")
	receiptData, err := os.ReadFile(receiptPath)
	if err != nil {
		t.Fatal(err)
	}
	var receipt AdmissionReceiptV1
	if strictJSON(receiptData, &receipt) != nil || receipt.AdmissionKind != admissionKindDevelopment ||
		receipt.CanonicalRequestSHA256 != DevelopmentRequestDigest(request) || receipt.ProfileID != DevelopmentProfileID {
		t.Fatalf("development admission receipt = %s", receiptData)
	}

	registerFixtureRun(t, fixture, expectedRunID)
	replayed, err := fixture.controller.AdmitDevelopmentRun(context.Background(), fixture.principal, request)
	if err != nil || replayed != response {
		t.Fatalf("development replay = %+v, %v", replayed, err)
	}
	conflict := request
	setDevelopmentMarkdown(&conflict, "conflicting capsule")
	if _, err := fixture.controller.AdmitDevelopmentRun(context.Background(), fixture.principal, conflict); !errors.Is(err, serviceapi.ErrRequestIDConflict) {
		t.Fatalf("development conflict = %v", err)
	}

	productResponse, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request)
	if err != nil {
		t.Fatal(err)
	}
	if productResponse.RunID == response.RunID {
		t.Fatal("product and development admissions aliased the same public request identity")
	}
	if _, err := os.Stat(filepath.Join(fixture.service, "admissions", receiptKey(fixture.principal.PrincipalID, fixture.request.RequestID)+".json")); err != nil {
		t.Fatalf("product receipt namespace unavailable after development admission: %v", err)
	}
}

func TestDevelopmentAdmissionRejectsProfileAndBaseMismatchBeforeMaterialization(t *testing.T) {
	fixture := newAdmissionFixture(t, true)
	request := testDevelopmentAdmissionRequest(fixture.request.RepositoryBaseSHA, "frozen capsule")
	for _, profileID := range []string{"default", "local-p02"} {
		wrongProfile := request
		wrongProfile.ProfileID = profileID
		if _, err := fixture.controller.AdmitDevelopmentRun(context.Background(), fixture.principal, wrongProfile); !errors.Is(err, serviceapi.ErrUnknownAdmissionProfile) {
			t.Fatalf("development profile %q = %v", profileID, err)
		}
	}
	wrongBase := request
	wrongBase.RepositoryBaseSHA = strings.Repeat("b", 40)
	if wrongBase.RepositoryBaseSHA == request.RepositoryBaseSHA {
		wrongBase.RepositoryBaseSHA = strings.Repeat("c", 40)
	}
	if _, err := fixture.controller.AdmitDevelopmentRun(context.Background(), fixture.principal, wrongBase); !errors.Is(err, serviceapi.ErrRepositoryBaseMismatch) {
		t.Fatalf("development base mismatch = %v", err)
	}
	runID := DeriveDevelopmentRunID(fixture.principal.PrincipalID, request.RequestID)
	if _, err := os.Stat(filepath.Join(fixture.input, runID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("development base mismatch materialized inputs: %v", err)
	}
}

func TestDevelopmentAdmissionFailsClosedOnBindingCorruptionAndAmbiguousLaunch(t *testing.T) {
	t.Run("binding corruption", func(t *testing.T) {
		fixture := newAdmissionFixture(t, true)
		request := testDevelopmentAdmissionRequest(fixture.request.RepositoryBaseSHA, "frozen capsule")
		if _, err := fixture.controller.AdmitDevelopmentRun(context.Background(), fixture.principal, request); err != nil {
			t.Fatal(err)
		}
		bindingPath := filepath.Join(fixture.service, "admissions", bindingName(admissionKindDevelopment, fixture.principal.PrincipalID, request.RequestID))
		if err := os.WriteFile(bindingPath, []byte(`{"kind":"tampered"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.controller.AdmitDevelopmentRun(context.Background(), fixture.principal, request); !errors.Is(err, serviceapi.ErrUnsafeAdmissionMaterialization) {
			t.Fatalf("development binding corruption = %v", err)
		}
	})
	t.Run("ambiguous launch", func(t *testing.T) {
		fixture := newAdmissionFixture(t, true)
		request := testDevelopmentAdmissionRequest(fixture.request.RepositoryBaseSHA, "frozen capsule")
		if _, err := fixture.controller.AdmitDevelopmentRun(context.Background(), fixture.principal, request); err != nil {
			t.Fatal(err)
		}
		fixture.mu.Lock()
		lock := fixture.locks[0]
		fixture.mu.Unlock()
		if err := lock.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.controller.AdmitDevelopmentRun(context.Background(), fixture.principal, request); !errors.Is(err, serviceapi.ErrReconciliationRequired) {
			t.Fatalf("development ambiguous replay = %v", err)
		}
		fixture.mu.Lock()
		defer fixture.mu.Unlock()
		if len(fixture.starts) != 1 {
			t.Fatalf("development ambiguous replay relaunched %d processes", len(fixture.starts))
		}
	})
}

func TestAdmissionMaterializesV2InputsAndReplaysOrConflicts(t *testing.T) {
	fixture := newAdmissionFixture(t, true)
	defer fixture.closeLocks()
	response, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request)
	if err != nil {
		t.Fatal(err)
	}
	expectedRunID := DeriveRunID(fixture.principal.PrincipalID, fixture.request.RequestID)
	if response.RunID != expectedRunID || response.RunURL != "/v1/runs/"+expectedRunID {
		t.Fatalf("admission response = %+v", response)
	}
	fixture.mu.Lock()
	starts := append([][]string(nil), fixture.starts...)
	fixture.mu.Unlock()
	if len(starts) != 1 || starts[0][0] != fixture.controller.executable || !reflect.DeepEqual(starts[0][1:], []string{
		"run", "--manifest", filepath.Join(fixture.input, expectedRunID, "manifest.json"),
		"--ledger", filepath.Join(filepath.Dir(filepath.Dir(fixture.input)), "ledger", expectedRunID, "events.jsonl"),
		"--evidence-root", filepath.Join(filepath.Dir(filepath.Dir(fixture.input)), "evidence"),
		"--cgroup-root", filepath.Join(filepath.Dir(filepath.Dir(fixture.input)), "cgroup"),
		"--service-root", fixture.service,
		"--workflow-authority-config-file", filepath.Join(filepath.Dir(filepath.Dir(fixture.input)), "workflow-authority.json"),
		"--build-wall-file", fixture.controller.wall.Path(), "--build-wall-sha256", fixture.controller.wall.SHA256(),
	}) {
		t.Fatalf("launch argv = %#v", starts)
	}
	plan, err := os.ReadFile(filepath.Join(fixture.input, expectedRunID, "plan.md"))
	if err != nil || !strings.Contains(string(plan), fixture.request.ProductManifestSHA256) || !strings.Contains(string(plan), fixture.request.TaskMarkdown) ||
		strings.Contains(string(plan), "--manifest") || !strings.Contains(string(plan), "Admission-ID: "+expectedRunID+"\n") {
		t.Fatalf("materialized product plan = %q, err=%v", plan, err)
	}
	var manifest authority.Manifest
	manifestData, err := os.ReadFile(filepath.Join(fixture.input, expectedRunID, "manifest.json"))
	if err != nil || json.Unmarshal(manifestData, &manifest) != nil {
		t.Fatalf("read derived manifest: %v", err)
	}
	if manifest.RunID != expectedRunID || manifest.Repository.StartSHA != fixture.request.RepositoryBaseSHA ||
		manifest.Worktree.Branch != "abcp/"+expectedRunID || manifest.ContextCapsule == nil {
		t.Fatalf("derived manifest bindings = %+v", manifest)
	}
	pinnedRalphex := fixture.controller.profiles[fixture.request.ProfileID].template.Ralphex
	if !reflect.DeepEqual(manifest.Ralphex, pinnedRalphex) || manifest.Ralphex.BinaryPath == testExecutable(t) || manifest.Ralphex.SourceSHA == "" {
		t.Fatalf("derived manifest did not preserve controller-owned Ralphex identity: got %+v, want %+v", manifest.Ralphex, pinnedRalphex)
	}
	receiptPath := filepath.Join(fixture.service, "admissions", receiptKey(fixture.principal.PrincipalID, fixture.request.RequestID)+".json")
	receiptData, err := os.ReadFile(receiptPath)
	if err != nil {
		t.Fatal(err)
	}
	var receipt AdmissionReceiptV1
	if strictJSON(receiptData, &receipt) != nil || receipt.CanonicalRequestSHA256 != RequestDigest(fixture.request) || receipt.RunID != expectedRunID {
		t.Fatalf("admission receipt = %s", receiptData)
	}
	if bytes.Contains(receiptData, []byte("admission_kind")) {
		t.Fatalf("product admission receipt shape changed: %s", receiptData)
	}
	canonical, _ := json.Marshal(receipt)
	if !reflect.DeepEqual(receiptData, canonical) {
		t.Fatalf("receipt is not strict canonical JSON: %q", receiptData)
	}

	registerFixtureRun(t, fixture, expectedRunID)
	replayed, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request)
	if err != nil || replayed != response {
		t.Fatalf("same-request replay = %+v, %v", replayed, err)
	}
	fixture.mu.Lock()
	startCount := len(fixture.starts)
	fixture.mu.Unlock()
	if startCount != 1 {
		t.Fatalf("replay launched %d processes", startCount)
	}
	conflict := fixture.request
	conflict.TaskMarkdown = "different product task"
	if _, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, conflict); !errors.Is(err, serviceapi.ErrRequestIDConflict) {
		t.Fatalf("conflicting replay = %v", err)
	}
}

func TestAdmissionMaterializationIsDeterministicAfterAmbiguousLaunch(t *testing.T) {
	fixture := newAdmissionFixture(t, true)
	response, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request)
	if err != nil {
		t.Fatal(err)
	}
	runDirectory := filepath.Join(fixture.input, response.RunID)
	before := make(map[string][]byte)
	for _, name := range []string{"plan.md", "context-capsule.json", "manifest.json"} {
		before[name], err = os.ReadFile(filepath.Join(runDirectory, name))
		if err != nil {
			t.Fatal(err)
		}
	}
	fixture.mu.Lock()
	firstLock := fixture.locks[0]
	fixture.mu.Unlock()
	if err := firstLock.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request); !errors.Is(err, serviceapi.ErrReconciliationRequired) {
		t.Fatalf("ambiguous launch replay = %v", err)
	}
	for name, expected := range before {
		observed, err := os.ReadFile(filepath.Join(runDirectory, name))
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(observed, expected) {
			t.Fatalf("%s changed across deterministic materialization", name)
		}
	}
}

func TestAdmissionConcurrentDuplicateSuppressionAndExitedLauncherReconciliation(t *testing.T) {
	fixture := newAdmissionFixture(t, true)
	defer fixture.closeLocks()
	const callers = 16
	var wait sync.WaitGroup
	errorsSeen := make(chan error, callers)
	responses := make(chan serviceapi.RunAdmissionResponseV1, callers)
	for index := 0; index < callers; index++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			response, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request)
			errorsSeen <- err
			responses <- response
		}()
	}
	wait.Wait()
	close(errorsSeen)
	close(responses)
	successes, reconciliations := 0, 0
	for err := range errorsSeen {
		switch {
		case err == nil:
			successes++
		case errors.Is(err, serviceapi.ErrReconciliationRequired):
			reconciliations++
		default:
			t.Fatalf("concurrent admission: %v", err)
		}
	}
	if successes != 1 || reconciliations != callers-1 {
		t.Fatalf("concurrent outcomes: success=%d reconciliation=%d", successes, reconciliations)
	}
	want := DeriveRunID(fixture.principal.PrincipalID, fixture.request.RequestID)
	for response := range responses {
		if response.RunID != "" && response.RunID != want {
			t.Fatalf("concurrent response = %+v", response)
		}
	}
	fixture.mu.Lock()
	if len(fixture.starts) != 1 || len(fixture.locks) != 1 {
		fixture.mu.Unlock()
		t.Fatalf("concurrent launches = %d, locks=%d", len(fixture.starts), len(fixture.locks))
	}
	deadLock := fixture.locks[0]
	fixture.mu.Unlock()
	if err := deadLock.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request); !errors.Is(err, serviceapi.ErrReconciliationRequired) {
		t.Fatalf("replay after exited pre-registration launcher = %v", err)
	}
	fixture.mu.Lock()
	if len(fixture.starts) != 1 {
		fixture.mu.Unlock()
		t.Fatalf("exited launcher replay starts = %d", len(fixture.starts))
	}
	fixture.mu.Unlock()
	registerFixtureRun(t, fixture, want)
	if _, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request); err != nil {
		t.Fatalf("registered replay: %v", err)
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if len(fixture.starts) != 1 {
		t.Fatalf("registered run was relaunched: %d", len(fixture.starts))
	}
}

func TestAdmissionProfileRequiresIgnoredSymlinkFreeInput(t *testing.T) {
	for _, test := range []struct {
		name       string
		gitignore  bool
		symlinkDir bool
	}{
		{name: "not ignored"},
		{name: "symlink", gitignore: true, symlinkDir: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, repository, head := makeRepository(t, test.gitignore)
			input := filepath.Join(repository, ".abcp-input")
			if test.symlinkDir {
				outside := filepath.Join(root, "outside")
				if err := os.Mkdir(outside, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, input); err != nil {
					t.Fatal(err)
				}
			}
			config, catalog := writeAdmissionConfiguration(t, root, repository, head)
			service := filepath.Join(root, "service")
			if err := os.Mkdir(service, 0o700); err != nil {
				t.Fatal(err)
			}
			controller, err := NewController(Config{ProfileFile: config, ServiceRoot: service, Executable: testExecutable(t), Catalog: catalog})
			if err == nil {
				controller.Close()
				t.Fatal("unsafe admission input was accepted")
			}
		})
	}
}

func TestAdmissionProfileRequiresGitVisibleRalphexHandoffNamespace(t *testing.T) {
	for _, gitignore := range []string{
		"*\n",
		".abcp-input/\n*.md\n",
		".abcp-input/\nabcp-ralphex-plan-*\n",
	} {
		t.Run(strings.ReplaceAll(strings.TrimSpace(gitignore), "\n", "_"), func(t *testing.T) {
			root, repository, _ := makeRepository(t, true)
			if err := os.WriteFile(filepath.Join(repository, ".gitignore"), []byte(gitignore), 0o600); err != nil {
				t.Fatal(err)
			}
			git(t, repository, "add", ".gitignore")
			git(t, repository, "commit", "-m", "ignore Ralphex handoff namespace")
			head := git(t, repository, "rev-parse", "HEAD")
			config, catalog := writeAdmissionConfiguration(t, root, repository, head)
			service := filepath.Join(root, "service")
			if err := os.Mkdir(service, 0o700); err != nil {
				t.Fatal(err)
			}
			controller, err := NewController(Config{ProfileFile: config, ServiceRoot: service, Executable: testExecutable(t), Catalog: catalog})
			if err == nil {
				controller.Close()
				t.Fatal("profile with an ignored Ralphex handoff namespace was accepted")
			}
		})
	}
}

func TestAdmissionRejectsRunSpecificIgnoredRalphexHandoffPath(t *testing.T) {
	root, repository, _ := makeRepository(t, true)
	principal := serviceapi.Principal{PrincipalID: "repo-c-service", PrincipalType: serviceapi.PrincipalService, AuthnMethod: "test-v1"}
	requestID := "request-1"
	runID := DeriveRunID(principal.PrincipalID, requestID)
	runIDSum := sha256.Sum256([]byte(runID))
	ignored := ".abcp-input/\n" + ralphex.ExecutionPlanHandoffPrefixV1 + hex.EncodeToString(runIDSum[:]) + "/\n"
	if err := os.WriteFile(filepath.Join(repository, ".gitignore"), []byte(ignored), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, repository, "add", ".gitignore")
	git(t, repository, "commit", "-m", "ignore one run handoff")
	head := git(t, repository, "rev-parse", "HEAD")
	config, catalog := writeAdmissionConfiguration(t, root, repository, head)
	service := filepath.Join(root, "service")
	if err := os.Mkdir(service, 0o700); err != nil {
		t.Fatal(err)
	}
	controller, err := withTestWall(t, Config{ProfileFile: config, ServiceRoot: service, Executable: testExecutable(t), Catalog: catalog})
	if err != nil {
		t.Fatal(err)
	}
	defer controller.Close()
	request := testAdmissionRequest(head)
	request.RequestID = requestID
	if _, err := controller.AdmitRun(context.Background(), principal, request); !errors.Is(err, serviceapi.ErrUnsafeAdmissionMaterialization) {
		t.Fatalf("run-specific ignored handoff path admission = %v", err)
	}
}

func TestAdmissionProfileParsingRejectsUnsafeProtectedFiles(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*testing.T, string) string
	}{
		{
			name: "unknown JSON field",
			mutate: func(t *testing.T, path string) string {
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				data = bytes.Replace(data, []byte(`{"schema_version":1`), []byte(`{"schema_version":1,"unknown":true`), 1)
				if err := os.WriteFile(path, data, 0o600); err != nil {
					t.Fatal(err)
				}
				return path
			},
		},
		{
			name: "duplicate JSON field",
			mutate: func(t *testing.T, path string) string {
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				data = bytes.Replace(data, []byte(`{"schema_version":1`), []byte(`{"schema_version":1,"schema_version":1`), 1)
				if err := os.WriteFile(path, data, 0o600); err != nil {
					t.Fatal(err)
				}
				return path
			},
		},
		{
			name: "case-alias JSON field",
			mutate: func(t *testing.T, path string) string {
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				data = bytes.Replace(data, []byte(`"schema_version"`), []byte(`"Schema_Version"`), 1)
				if err := os.WriteFile(path, data, 0o600); err != nil {
					t.Fatal(err)
				}
				return path
			},
		},
		{
			name: "invalid UTF-8",
			mutate: func(t *testing.T, path string) string {
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				data = bytes.Replace(data, []byte("example/product"), []byte{'e', 'x', 'a', 'm', 'p', 'l', 'e', '/', 0xff}, 1)
				if err := os.WriteFile(path, data, 0o600); err != nil {
					t.Fatal(err)
				}
				return path
			},
		},
		{
			name: "bad mode",
			mutate: func(t *testing.T, path string) string {
				if err := os.Chmod(path, 0o640); err != nil {
					t.Fatal(err)
				}
				return path
			},
		},
		{
			name: "symlink",
			mutate: func(t *testing.T, path string) string {
				link := path + ".link"
				if err := os.Symlink(path, link); err != nil {
					t.Fatal(err)
				}
				return link
			},
		},
		{
			name: "multiple hard links",
			mutate: func(t *testing.T, path string) string {
				if err := os.Link(path, path+".hardlink"); err != nil {
					t.Fatal(err)
				}
				return path
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, repository, head := makeRepository(t, true)
			profilePath, catalog := writeAdmissionConfiguration(t, root, repository, head)
			profilePath = test.mutate(t, profilePath)
			service := filepath.Join(root, "service")
			if err := os.Mkdir(service, 0o700); err != nil {
				t.Fatal(err)
			}
			controller, err := NewController(Config{ProfileFile: profilePath, ServiceRoot: service, Executable: testExecutable(t), Catalog: catalog})
			if err == nil {
				controller.Close()
				t.Fatal("unsafe admission profile was accepted")
			}
		})
	}
}

func TestAdmissionProfileRequiresCanonicalProtectedWorkflowAuthorityConfig(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*testing.T, string, string)
	}{
		{
			name: "relative path",
			mutate: func(t *testing.T, profilePath, _ string) {
				var profiles ProfileFileV1
				data, err := os.ReadFile(profilePath)
				if err != nil || json.Unmarshal(data, &profiles) != nil {
					t.Fatalf("read profiles: %v", err)
				}
				profiles.Profiles[0].WorkflowAuthorityConfigPath = "workflow-authority.json"
				writeProtectedJSON(t, profilePath, profiles)
			},
		},
		{
			name: "bad mode",
			mutate: func(t *testing.T, _, authorityPath string) {
				if err := os.Chmod(authorityPath, 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "symlink",
			mutate: func(t *testing.T, profilePath, authorityPath string) {
				link := authorityPath + ".link"
				if err := os.Symlink(authorityPath, link); err != nil {
					t.Fatal(err)
				}
				var profiles ProfileFileV1
				data, err := os.ReadFile(profilePath)
				if err != nil || json.Unmarshal(data, &profiles) != nil {
					t.Fatalf("read profiles: %v", err)
				}
				profiles.Profiles[0].WorkflowAuthorityConfigPath = link
				writeProtectedJSON(t, profilePath, profiles)
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, repository, head := makeRepository(t, true)
			profilePath, catalog := writeAdmissionConfiguration(t, root, repository, head)
			authorityPath := filepath.Join(root, "workflow-authority.json")
			test.mutate(t, profilePath, authorityPath)
			service := filepath.Join(root, "service")
			if err := os.Mkdir(service, 0o700); err != nil {
				t.Fatal(err)
			}
			controller, err := NewController(Config{ProfileFile: profilePath, ServiceRoot: service, Executable: testExecutable(t), Catalog: catalog})
			if err == nil {
				controller.Close()
				t.Fatal("unsafe workflow-authority config was accepted")
			}
		})
	}
}

func TestAdmissionProfileRejectsRepositoryIdentityThatIsNotCanonicalOrigin(t *testing.T) {
	root, repository, head := makeRepository(t, true)
	profilePath, catalog := writeAdmissionConfiguration(t, root, repository, head)
	git(t, repository, "remote", "add", "upstream", "https://example.test/example/other.git")
	var profiles ProfileFileV1
	data, err := os.ReadFile(profilePath)
	if err != nil || json.Unmarshal(data, &profiles) != nil {
		t.Fatalf("read profile: %v", err)
	}
	profiles.Profiles[0].RepositoryIdentity = "example/other"
	writeProtectedJSON(t, profilePath, profiles)
	var template authority.Manifest
	data, err = os.ReadFile(profiles.Profiles[0].ManifestTemplatePath)
	if err != nil || json.Unmarshal(data, &template) != nil {
		t.Fatalf("read template: %v", err)
	}
	template.Repository.Remotes["upstream"] = "https://example.test/example/other.git"
	writeProtectedJSON(t, profiles.Profiles[0].ManifestTemplatePath, template)
	service := filepath.Join(root, "service")
	if err := os.Mkdir(service, 0o700); err != nil {
		t.Fatal(err)
	}
	controller, err := NewController(Config{ProfileFile: profilePath, ServiceRoot: service, Executable: testExecutable(t), Catalog: catalog})
	if err == nil {
		controller.Close()
		t.Fatal("non-origin repository identity was accepted")
	}
}

func TestAdmissionProfileOnAnEngineLaneLoadsOnlyWithTheOperatorsPrivateLaneFile(t *testing.T) {
	for _, test := range []struct {
		name    string
		mode    os.FileMode
		content string
		loads   bool
	}{
		{"private", 0o600, "OPENAI_API_KEY=lane-key-never-shown\nCODEX_HOME=/home/devagent/.codex-api\n", true},
		{"readable by others", 0o644, "OPENAI_API_KEY=lane-key-never-shown\n", false},
		{"a setting its engine does not take", 0o600, "AWS_SECRET_ACCESS_KEY=lane-key-never-shown\n", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, repository, head := makeRepository(t, true)
			profilePath, catalog := writeAdmissionConfiguration(t, root, repository, head)
			var profiles ProfileFileV1
			data, err := os.ReadFile(profilePath)
			if err != nil || json.Unmarshal(data, &profiles) != nil {
				t.Fatalf("read profile: %v", err)
			}
			laneFile := filepath.Join(root, "codex-api.env")
			if err := os.WriteFile(laneFile, []byte(test.content), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(laneFile, test.mode); err != nil {
				t.Fatal(err)
			}
			var template authority.Manifest
			data, err = os.ReadFile(profiles.Profiles[0].ManifestTemplatePath)
			if err != nil || json.Unmarshal(data, &template) != nil {
				t.Fatalf("read template: %v", err)
			}
			template.Executor.Lane, template.Executor.LaneFile = "codex-api", laneFile
			writeProtectedJSON(t, profiles.Profiles[0].ManifestTemplatePath, template)
			service := filepath.Join(root, "service")
			if err := os.Mkdir(service, 0o700); err != nil {
				t.Fatal(err)
			}
			controller, err := NewController(Config{ProfileFile: profilePath, ServiceRoot: service, Executable: testExecutable(t), Catalog: catalog})
			if err == nil {
				controller.Close()
			}
			if test.loads && err != nil {
				t.Fatalf("a private lane file was refused: %v", err)
			}
			if !test.loads && err == nil {
				t.Fatal("the lane file was accepted")
			}
			if err != nil && strings.Contains(err.Error(), "lane-key-never-shown") {
				t.Fatalf("the refusal names the lane's value: %v", err)
			}
		})
	}
}

func TestAdmissionCreateOrVerifyRejectsMaterialDrift(t *testing.T) {
	fixture := newAdmissionFixture(t, true)
	response, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request)
	if err != nil {
		t.Fatal(err)
	}
	fixture.mu.Lock()
	lock := fixture.locks[0]
	fixture.mu.Unlock()
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	planPath := filepath.Join(fixture.input, response.RunID, "plan.md")
	if err := os.WriteFile(planPath, []byte("drift"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request); !errors.Is(err, serviceapi.ErrUnsafeAdmissionMaterialization) {
		t.Fatalf("drifted material retry = %v", err)
	}
}

func TestAdmissionRegisteredReplayRejectsFrozenMaterialDrift(t *testing.T) {
	fixture := newAdmissionFixture(t, true)
	response, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request)
	if err != nil {
		t.Fatal(err)
	}
	registerFixtureRun(t, fixture, response.RunID)
	if err := os.WriteFile(filepath.Join(fixture.input, response.RunID, "plan.md"), []byte("drift"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request); !errors.Is(err, serviceapi.ErrUnsafeAdmissionMaterialization) {
		t.Fatalf("registered replay with drifted material = %v", err)
	}
}

func TestAdmissionPersistsReceiptBeforeBaseMismatch(t *testing.T) {
	fixture := newAdmissionFixture(t, true)
	request := fixture.request
	request.RepositoryBaseSHA = strings.Repeat("b", 40)
	if request.RepositoryBaseSHA == fixture.request.RepositoryBaseSHA {
		request.RepositoryBaseSHA = strings.Repeat("c", 40)
	}
	if _, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, request); !errors.Is(err, serviceapi.ErrRepositoryBaseMismatch) {
		t.Fatalf("base mismatch = %v", err)
	}
	receiptPath := filepath.Join(fixture.service, "admissions", receiptKey(fixture.principal.PrincipalID, request.RequestID)+".json")
	if _, err := os.Stat(receiptPath); err != nil {
		t.Fatalf("base mismatch was not durably receipted first: %v", err)
	}
	runID := DeriveRunID(fixture.principal.PrincipalID, request.RequestID)
	if _, err := os.Stat(filepath.Join(fixture.input, runID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("base mismatch materialized run inputs: %v", err)
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if len(fixture.starts) != 0 {
		t.Fatalf("base mismatch launched %d processes", len(fixture.starts))
	}
}

func TestAdmissionUnboundReceiptDoesNotAdoptChangedPrivateProfile(t *testing.T) {
	fixture := newAdmissionFixture(t, true)
	request := fixture.request
	request.RepositoryBaseSHA = strings.Repeat("b", 40)
	if request.RepositoryBaseSHA == fixture.request.RepositoryBaseSHA {
		request.RepositoryBaseSHA = strings.Repeat("c", 40)
	}
	if _, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, request); !errors.Is(err, serviceapi.ErrRepositoryBaseMismatch) {
		t.Fatalf("base mismatch = %v", err)
	}
	root := filepath.Dir(filepath.Dir(fixture.input))
	templatePath := filepath.Join(root, "manifest-template.json")
	data, err := os.ReadFile(templatePath)
	if err != nil {
		t.Fatal(err)
	}
	var template authority.Manifest
	if err := json.Unmarshal(data, &template); err != nil {
		t.Fatal(err)
	}
	template.Acceptance[0].Name = "changed-after-receipt"
	writeProtectedJSON(t, templatePath, template)
	if err := fixture.controller.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := withTestWall(t, Config{
		ProfileFile: filepath.Join(root, "admission-profiles.json"), ServiceRoot: fixture.service,
		Executable: testExecutable(t), Catalog: fixture.catalog,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	if _, err := restarted.AdmitRun(context.Background(), fixture.principal, request); !errors.Is(err, serviceapi.ErrReconciliationRequired) {
		t.Fatalf("changed-profile unbound replay = %v", err)
	}
}

func TestAdmissionFailsClosedOnDurableCatalogAndReceiptFailures(t *testing.T) {
	t.Run("catalog read", func(t *testing.T) {
		fixture := newAdmissionFixture(t, true)
		fixture.catalog.mu.Lock()
		fixture.catalog.err = errors.New("catalog unavailable")
		fixture.catalog.mu.Unlock()
		if _, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request); !errors.Is(err, serviceapi.ErrAdmissionUnavailable) {
			t.Fatalf("catalog read failure = %v", err)
		}
	})
	t.Run("corrupt receipt", func(t *testing.T) {
		fixture := newAdmissionFixture(t, true)
		receiptPath := filepath.Join(fixture.service, "admissions", receiptKey(fixture.principal.PrincipalID, fixture.request.RequestID)+".json")
		if err := os.WriteFile(receiptPath, []byte(`{"kind":"tampered"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request); !errors.Is(err, serviceapi.ErrUnsafeAdmissionMaterialization) {
			t.Fatalf("corrupt receipt = %v", err)
		}
	})
}

func TestAdmissionLaunchFailurePreservesOneDurableIdentity(t *testing.T) {
	fixture := newAdmissionFixture(t, true)
	starts := 0
	fixture.controller.start = func(string, []string, *os.File) error {
		starts++
		return errors.New("launch failed")
	}
	for attempt := 0; attempt < 2; attempt++ {
		if _, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request); !errors.Is(err, serviceapi.ErrAdmissionUnavailable) {
			t.Fatalf("launch attempt %d = %v", attempt+1, err)
		}
	}
	if starts != 2 {
		t.Fatalf("launch attempts = %d", starts)
	}
	receiptPath := filepath.Join(fixture.service, "admissions", receiptKey(fixture.principal.PrincipalID, fixture.request.RequestID)+".json")
	data, err := os.ReadFile(receiptPath)
	if err != nil {
		t.Fatal(err)
	}
	var receipt AdmissionReceiptV1
	if err := strictJSON(data, &receipt); err != nil || receipt.RunID != DeriveRunID(fixture.principal.PrincipalID, fixture.request.RequestID) {
		t.Fatalf("durable launch-failure receipt = %+v, %v", receipt, err)
	}
	conflict := fixture.request
	conflict.TaskMarkdown = "conflicting reuse"
	if _, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, conflict); !errors.Is(err, serviceapi.ErrRequestIDConflict) {
		t.Fatalf("conflicting reuse after launch failure = %v", err)
	}
}

func TestAdmissionHeldLaunchRequiresRegisteredExactBinding(t *testing.T) {
	fixture := newAdmissionFixture(t, true)
	defer fixture.closeLocks()
	if _, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request); !errors.Is(err, serviceapi.ErrReconciliationRequired) {
		t.Fatalf("ambiguous replay = %v", err)
	}
}

func TestAdmissionRejectsConflictingRegisteredRunBinding(t *testing.T) {
	fixture := newAdmissionFixture(t, true)
	runID := DeriveRunID(fixture.principal.PrincipalID, fixture.request.RequestID)
	fixture.catalog.mu.Lock()
	fixture.catalog.records[runID] = runtimecatalog.RunRegistrationV1{
		RunID: runID, RepositoryIdentityDigest: strings.Repeat("f", 64), AuthorityDigest: strings.Repeat("e", 64),
		CanonicalLedgerPath:   filepath.Join(filepath.Dir(filepath.Dir(fixture.input)), "foreign-ledger"),
		CanonicalEvidenceRoot: filepath.Join(filepath.Dir(filepath.Dir(fixture.input)), "foreign-evidence"),
	}
	fixture.catalog.mu.Unlock()
	if _, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request); !errors.Is(err, serviceapi.ErrUnsafeAdmissionMaterialization) {
		t.Fatalf("conflicting registered binding = %v", err)
	}
}

func TestAdmissionRegisteredExactReplaySurvivesRepositoryHeadAdvance(t *testing.T) {
	fixture := newAdmissionFixture(t, true)
	defer fixture.closeLocks()
	response, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request)
	if err != nil {
		t.Fatal(err)
	}
	registerFixtureRun(t, fixture, response.RunID)
	if err := os.WriteFile(filepath.Join(fixture.repository, "advance.txt"), []byte("advance\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, fixture.repository, "add", "advance.txt")
	git(t, fixture.repository, "commit", "-m", "advance")
	replayed, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request)
	if err != nil || replayed != response {
		t.Fatalf("registered exact replay after HEAD advance = %+v, %v", replayed, err)
	}
}

func TestAdmissionRegisteredExactReplaySurvivesPrivateProfileChange(t *testing.T) {
	fixture := newAdmissionFixture(t, true)
	defer fixture.closeLocks()
	response, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request)
	if err != nil {
		t.Fatal(err)
	}
	registerFixtureRun(t, fixture, response.RunID)

	root := filepath.Dir(filepath.Dir(fixture.input))
	templatePath := filepath.Join(root, "manifest-template.json")
	data, err := os.ReadFile(templatePath)
	if err != nil {
		t.Fatal(err)
	}
	var template authority.Manifest
	if err := json.Unmarshal(data, &template); err != nil {
		t.Fatal(err)
	}
	template.Acceptance[0].Name = "changed-after-admission"
	writeProtectedJSON(t, templatePath, template)
	if err := fixture.controller.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := withTestWall(t, Config{
		ProfileFile: filepath.Join(root, "admission-profiles.json"), ServiceRoot: fixture.service,
		Executable: testExecutable(t), Catalog: fixture.catalog,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()

	replayed, err := restarted.AdmitRun(context.Background(), fixture.principal, fixture.request)
	if err != nil || replayed != response {
		t.Fatalf("registered exact replay after private profile change = %+v, %v", replayed, err)
	}
}

func TestAdmissionRegisteredExactReplaySurvivesPrivateProfileRemoval(t *testing.T) {
	fixture := newAdmissionFixture(t, true)
	defer fixture.closeLocks()
	response, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request)
	if err != nil {
		t.Fatal(err)
	}
	registerFixtureRun(t, fixture, response.RunID)
	root := filepath.Dir(filepath.Dir(fixture.input))
	profilePath := filepath.Join(root, "admission-profiles.json")
	data, err := os.ReadFile(profilePath)
	if err != nil {
		t.Fatal(err)
	}
	var profiles ProfileFileV1
	if err := json.Unmarshal(data, &profiles); err != nil {
		t.Fatal(err)
	}
	profiles.Profiles[0].ProfileID = "replacement"
	writeProtectedJSON(t, profilePath, profiles)
	if err := fixture.controller.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := withTestWall(t, Config{ProfileFile: profilePath, ServiceRoot: fixture.service, Executable: testExecutable(t), Catalog: fixture.catalog})
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	replayed, err := restarted.AdmitRun(context.Background(), fixture.principal, fixture.request)
	if err != nil || replayed != response {
		t.Fatalf("registered exact replay after private profile removal = %+v, %v", replayed, err)
	}
}

func TestAdmissionBoundLaunchRequiresReconciliationAfterPrivateProfileChange(t *testing.T) {
	fixture := newAdmissionFixture(t, true)
	_, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request)
	if err != nil {
		t.Fatal(err)
	}
	fixture.mu.Lock()
	lock := fixture.locks[0]
	fixture.mu.Unlock()
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	root := filepath.Dir(filepath.Dir(fixture.input))
	templatePath := filepath.Join(root, "manifest-template.json")
	data, err := os.ReadFile(templatePath)
	if err != nil {
		t.Fatal(err)
	}
	var template authority.Manifest
	if err := json.Unmarshal(data, &template); err != nil {
		t.Fatal(err)
	}
	template.Acceptance[0].Name = "changed-after-bound-launch"
	writeProtectedJSON(t, templatePath, template)
	if err := fixture.controller.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := withTestWall(t, Config{
		ProfileFile: filepath.Join(root, "admission-profiles.json"), ServiceRoot: fixture.service,
		Executable: testExecutable(t), Catalog: fixture.catalog,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	starts := 0
	restarted.start = func(string, []string, *os.File) error {
		starts++
		return nil
	}
	_, err = restarted.AdmitRun(context.Background(), fixture.principal, fixture.request)
	if !errors.Is(err, serviceapi.ErrReconciliationRequired) || starts != 0 {
		t.Fatalf("bound ambiguous replay after private profile change = %v, starts=%d", err, starts)
	}
}

func TestAdmissionRejectsModeWidenedPrivateRoots(t *testing.T) {
	for _, rootName := range []string{"ledger", "evidence"} {
		t.Run(rootName, func(t *testing.T) {
			root, repository, head := makeRepository(t, true)
			profilePath, catalog := writeAdmissionConfiguration(t, root, repository, head)
			if err := os.Chmod(filepath.Join(root, rootName), 0o750); err != nil {
				t.Fatal(err)
			}
			service := filepath.Join(root, "service")
			if err := os.Mkdir(service, 0o700); err != nil {
				t.Fatal(err)
			}
			controller, err := NewController(Config{ProfileFile: profilePath, ServiceRoot: service, Executable: testExecutable(t), Catalog: catalog})
			if err == nil {
				controller.Close()
				t.Fatal("mode-widened private root was accepted")
			}
		})
	}
}

func TestAdmissionRevalidatesPrivateRootsBeforeMaterialization(t *testing.T) {
	fixture := newAdmissionFixture(t, true)
	root := filepath.Dir(filepath.Dir(fixture.input))
	if err := os.Chmod(filepath.Join(root, "ledger"), 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request); !errors.Is(err, serviceapi.ErrUnsafeAdmissionMaterialization) {
		t.Fatalf("mode-widened private root at admission = %v", err)
	}
}

func TestAdmissionManifestTemplateRequiresStrictJSON(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func([]byte) []byte
	}{
		{name: "case alias", mutate: func(data []byte) []byte {
			return bytes.Replace(data, []byte(`"policy_version"`), []byte(`"Policy_Version"`), 1)
		}},
		{name: "invalid UTF-8", mutate: func(data []byte) []byte {
			return bytes.Replace(data, []byte("product-v1"), []byte{'p', 'r', 'o', 'd', 'u', 'c', 't', '-', 0xff}, 1)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, repository, head := makeRepository(t, true)
			profilePath, catalog := writeAdmissionConfiguration(t, root, repository, head)
			var profiles ProfileFileV1
			profileData, err := os.ReadFile(profilePath)
			if err != nil || json.Unmarshal(profileData, &profiles) != nil {
				t.Fatalf("read profile: %v", err)
			}
			templatePath := profiles.Profiles[0].ManifestTemplatePath
			templateData, err := os.ReadFile(templatePath)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(templatePath, test.mutate(templateData), 0o600); err != nil {
				t.Fatal(err)
			}
			service := filepath.Join(root, "service")
			if err := os.Mkdir(service, 0o700); err != nil {
				t.Fatal(err)
			}
			controller, err := NewController(Config{ProfileFile: profilePath, ServiceRoot: service, Executable: testExecutable(t), Catalog: catalog})
			if err == nil {
				controller.Close()
				t.Fatal("unsafe admission manifest template was accepted")
			}
		})
	}
}

func newAdmissionFixture(t *testing.T, ignored bool) *admissionFixture {
	t.Helper()
	return newEditedAdmissionFixture(t, ignored, nil)
}

// newEditedAdmissionFixture lets a test change the profiles before the
// controller loads them.
func newEditedAdmissionFixture(t *testing.T, ignored bool, edit func(root string, profiles *ProfileFileV1)) *admissionFixture {
	t.Helper()
	root, repository, head := makeRepository(t, ignored)
	config, catalog := writeAdmissionConfiguration(t, root, repository, head)
	if edit != nil {
		data, err := os.ReadFile(config)
		if err != nil {
			t.Fatal(err)
		}
		var profiles ProfileFileV1
		if err := json.Unmarshal(data, &profiles); err != nil {
			t.Fatal(err)
		}
		edit(root, &profiles)
		if err := os.Remove(config); err != nil {
			t.Fatal(err)
		}
		writeProtectedJSON(t, config, profiles)
	}
	service := filepath.Join(root, "service")
	if err := os.Mkdir(service, 0o700); err != nil {
		t.Fatal(err)
	}
	controller, err := withTestWall(t, Config{
		ProfileFile: config, ServiceRoot: service, Executable: testExecutable(t), Catalog: catalog,
		Clock: func() time.Time { return time.Date(2026, 9, 19, 12, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatal(err)
	}
	fixture := &admissionFixture{
		controller: controller, catalog: catalog, request: testAdmissionRequest(head),
		principal:  serviceapi.Principal{PrincipalID: "repo-c-service", PrincipalType: serviceapi.PrincipalService, AuthnMethod: "test-v1"},
		repository: repository, service: service, input: filepath.Join(repository, ".abcp-input"),
	}
	// Tests that do not name R6's database probe or launch wait admit as before: no database, no wait.
	controller.workflowProbe = func(context.Context, string) error { return nil }
	controller.launchWait = 0
	controller.start = func(executable string, args []string, lock *os.File) error {
		duplicate, err := syscall.Dup(int(lock.Fd()))
		if err != nil {
			return err
		}
		fixture.mu.Lock()
		fixture.starts = append(fixture.starts, append([]string{executable}, args...))
		fixture.locks = append(fixture.locks, os.NewFile(uintptr(duplicate), "test-child-launch-lock"))
		fixture.mu.Unlock()
		return nil
	}
	t.Cleanup(func() {
		fixture.closeLocks()
		controller.Close()
	})
	return fixture
}

func (f *admissionFixture) closeLocks() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, lock := range f.locks {
		_ = lock.Close()
	}
	f.locks = nil
}

func makeRepository(t *testing.T, ignored bool) (string, string, string) {
	t.Helper()
	root := t.TempDir()
	repository := filepath.Join(root, "repository")
	git(t, "", "init", "-b", "main", repository)
	git(t, repository, "config", "user.email", "admission@example.test")
	git(t, repository, "config", "user.name", "Admission Test")
	git(t, repository, "remote", "add", "origin", "https://example.test/example/product.git")
	contents := "tracked\n"
	if ignored {
		contents = ".abcp-input/\n"
	}
	if err := os.WriteFile(filepath.Join(repository, ".gitignore"), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, repository, "add", ".gitignore")
	git(t, repository, "commit", "-m", "initial")
	return root, repository, git(t, repository, "rev-parse", "HEAD")
}

func writeAdmissionConfiguration(t *testing.T, root, repository, _ string) (string, *admissionTestCatalog) {
	t.Helper()
	runtimePath := filepath.Join(root, "approved-ralphex")
	if err := os.WriteFile(runtimePath, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Acceptance must be a command that could fail; manifest validation rejects
	// no-op commands such as /usr/bin/true.
	acceptancePath := filepath.Join(root, "acceptance-validator")
	if err := os.WriteFile(acceptancePath, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(runtimePath)
	if err != nil {
		t.Fatal(err)
	}
	binaryDigest := sha256.Sum256(binary)
	template := authority.Manifest{
		Repository: authority.RepositoryManifest{Remotes: map[string]string{"origin": "https://example.test/example/product.git"}, DefaultBranch: "main"},
		Ralphex: authority.RalphexManifest{
			BinaryPath: runtimePath, BinarySHA256: hex.EncodeToString(binaryDigest[:]), SourceSHA: strings.Repeat("c", 40),
			Mode: ralphex.ModeFull, Timeout: "5m", WaitOnLimit: "0s",
		},
		Executor: authority.ExecutorPolicy{Executor: "codex"}, Worktree: authority.WorktreePolicy{Enabled: true},
		Acceptance:    []authority.AcceptanceCommand{{Name: "test", Required: true, Timeout: "5m", Argv: []string{acceptancePath}}},
		PolicyVersion: "product-v1",
	}
	templatePath := filepath.Join(root, "manifest-template.json")
	writeProtectedJSON(t, templatePath, template)
	workflowAuthorityPath := filepath.Join(root, "workflow-authority.json")
	writeProtectedJSON(t, workflowAuthorityPath, map[string]any{
		"schema_version":          1,
		"connection_string":       "postgres://admission.test/abcp",
		"authority_domain_sha256": strings.Repeat("b", 64),
	})
	for _, directory := range []string{"ledger", "evidence", "cgroup"} {
		if err := os.Mkdir(filepath.Join(root, directory), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	productProfile := ProfileV1{
		ProfileID: "default", RepositoryPath: repository, RepositoryIdentity: "example/product",
		ManifestTemplatePath: templatePath, InputDirectory: ".abcp-input",
		LedgerRoot: filepath.Join(root, "ledger"), EvidenceRoot: filepath.Join(root, "evidence"), CgroupRoot: filepath.Join(root, "cgroup"),
		WorkflowAuthorityConfigPath: workflowAuthorityPath,
	}
	developmentProfile := productProfile
	developmentProfile.ProfileID = DevelopmentProfileID
	developmentProfileV2 := productProfile
	developmentProfileV2.ProfileID = DevelopmentProfileIDV2
	profile := ProfileFileV1{SchemaVersion: 1, Profiles: []ProfileV1{productProfile, developmentProfile, developmentProfileV2}}
	profilePath := filepath.Join(root, "admission-profiles.json")
	writeProtectedJSON(t, profilePath, profile)
	return profilePath, &admissionTestCatalog{records: make(map[string]runtimecatalog.RunRegistrationV1)}
}

func seedAdmissionPlan(t *testing.T, input, runID string, plan []byte) {
	t.Helper()
	runDirectory := filepath.Join(input, runID)
	if err := os.MkdirAll(runDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(runDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDirectory, "plan.md"), plan, 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertAdmissionPlanBytes(t *testing.T, input, runID string, expected []byte) {
	t.Helper()
	observed, err := os.ReadFile(filepath.Join(input, runID, "plan.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(observed, expected) {
		t.Fatalf("admission plan bytes changed\nobserved: %q\nexpected: %q", observed, expected)
	}
}

func readAdmissionMaterial(t *testing.T, input, runID string) map[string][]byte {
	t.Helper()
	result := make(map[string][]byte)
	for _, name := range []string{"plan.md", "context-capsule.json", "manifest.json"} {
		data, err := os.ReadFile(filepath.Join(input, runID, name))
		if err != nil {
			t.Fatal(err)
		}
		result[name] = data
	}
	return result
}

func assertAdmissionMaterialUnchanged(t *testing.T, input, runID string, expected map[string][]byte) {
	t.Helper()
	for name, want := range expected {
		got, err := os.ReadFile(filepath.Join(input, runID, name))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("%s changed across legacy registered replay", name)
		}
	}
}

func registerFixtureRun(t *testing.T, fixture *admissionFixture, runID string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(fixture.input, runID, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest authority.Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	root := filepath.Dir(filepath.Dir(fixture.input))
	fixture.catalog.mu.Lock()
	fixture.catalog.records[runID] = runtimecatalog.RunRegistrationV1{
		RunID: runID, RepositoryIdentityDigest: runtimecatalog.RepositoryIdentityDigest("example/product"), AuthorityDigest: digest(data),
		CanonicalLedgerPath: filepath.Join(root, "ledger", runID, "events.jsonl"), CanonicalEvidenceRoot: filepath.Join(root, "evidence", runID),
	}
	fixture.catalog.mu.Unlock()
}

func testAdmissionRequest(baseSHA string) serviceapi.RunAdmissionRequestV1 {
	return serviceapi.RunAdmissionRequestV1{
		SchemaVersion: 1, RequestID: "request-1", ProfileID: "default",
		ProductAuthorizationID: "authorization-1", ProductTaskID: "task-1", ProductVersionID: "version-1",
		ProductManifestSHA256: strings.Repeat("a", 64), RepositoryBaseSHA: baseSHA,
		TaskMarkdown:   "Implement the bounded product task.",
		DelegatedActor: serviceapi.DelegatedActorV1{SubjectID: "operator-1", SubjectType: serviceapi.PrincipalOperator},
	}
}

func testDevelopmentAdmissionRequest(baseSHA, markdown string) serviceapi.DevelopmentRunAdmissionRequestV1 {
	request := serviceapi.DevelopmentRunAdmissionRequestV1{
		SchemaVersion: 1, RequestID: "request-1", ProfileID: DevelopmentProfileID,
		DevelopmentCapsuleID: "capsule-004", DevelopmentSliceID: "slice-1", RepositoryBaseSHA: baseSHA,
		DelegatedActor: serviceapi.DelegatedActorV1{SubjectID: "operator-1", SubjectType: serviceapi.PrincipalOperator},
	}
	setDevelopmentMarkdown(&request, markdown)
	return request
}

func setDevelopmentMarkdown(request *serviceapi.DevelopmentRunAdmissionRequestV1, markdown string) {
	request.TaskMarkdown = markdown
	sum := sha256.Sum256([]byte(markdown))
	request.DevelopmentCapsuleSHA256 = hex.EncodeToString(sum[:])
}

func writeProtectedJSON(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func testExecutable(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("true")
	if err != nil {
		t.Fatal(err)
	}
	path, err = filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func git(t *testing.T, directory string, args ...string) string {
	t.Helper()
	command := exec.Command("git", args...)
	if directory != "" {
		command.Dir = directory
	}
	command.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, output)
	}
	return strings.TrimSpace(string(output))
}

// Parallel builds (design note docs/plans/parallel-builds.md): a service that
// lets runs of a repository execute at once tells each launched run how many.
func TestAdmissionTellsLaunchedRunsHowManyMayRunAtOnce(t *testing.T) {
	fixture := newAdmissionFixture(t, true)
	defer fixture.closeLocks()
	fixture.controller.parallelRuns = 3
	if _, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request); err != nil {
		t.Fatal(err)
	}
	fixture.mu.Lock()
	starts := append([][]string(nil), fixture.starts...)
	fixture.mu.Unlock()
	if len(starts) != 1 {
		t.Fatalf("launches = %d", len(starts))
	}
	argv := starts[0]
	if len(argv) < 2 || argv[len(argv)-2] != "--parallel-runs" || argv[len(argv)-1] != "3" {
		t.Fatalf("launch argv = %#v, want --parallel-runs 3 at the end", argv)
	}
	one := &Controller{parallelRuns: 1}
	if args := one.runArgs([]string{"run"}); !reflect.DeepEqual(args, []string{"run"}) {
		t.Fatalf("one run at a time adds %#v", args)
	}
	// With the builder pool's dispatch on, every launched run is given its socket; without it, nothing changes.
	one.SetBuilderDispatchSocket("/service/builders/dispatch.sock")
	if args := one.runArgs([]string{"run"}); !reflect.DeepEqual(args, []string{"run", "--builder-dispatch-socket", "/service/builders/dispatch.sock"}) {
		t.Fatalf("with the pool's dispatch: %#v", args)
	}
}

// accept_on_builders (PR 5): every run launched with the dispatch socket, a new run and its resumes alike, is given
// --builder-accept, so a run whose engine runs on a builder is accepted there; without the setting, or without the
// socket, nothing changes.
func TestRunsAreLaunchedAcceptingOnBuildersOnlyWithTheSettingAndTheSocket(t *testing.T) {
	plain := &Controller{parallelRuns: 1}
	plain.SetBuilderAcceptance()
	if args := plain.runArgs([]string{"run"}); !reflect.DeepEqual(args, []string{"run"}) {
		t.Fatalf("the setting without the pool's socket adds %#v", args)
	}
	fixture := newAdmissionFixture(t, true)
	fixture.controller.SetBuilderDispatchSocket("/service/builders/dispatch.sock")
	if args := fixture.controller.runArgs([]string{"run"}); containsArg(args, "--builder-accept") {
		t.Fatalf("without the setting: %#v", args)
	}
	fixture.controller.SetBuilderAcceptance()
	if _, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request); err != nil {
		t.Fatal(err)
	}
	fixture.closeLocks()
	if err := fixture.controller.ResumeRun(context.Background(), DeriveRunID(fixture.principal.PrincipalID, fixture.request.RequestID)); err != nil {
		t.Fatal(err)
	}
	fixture.mu.Lock()
	starts := append([][]string(nil), fixture.starts...)
	fixture.mu.Unlock()
	if len(starts) != 2 || !containsArg(starts[0], "--builder-accept") || !containsArg(starts[1], "--resume") || !containsArg(starts[1], "--builder-accept") {
		t.Fatalf("the launches' argv = %v", starts)
	}
	fixture.closeLocks()
	fixture.controller.Close()
}

// From PR 3's review: GET /v1/capacity's waiting_for_builder counted a run by its lane, actor and task alone, so runs
// abcp run never sends to a builder (no lane, an exact edit, V3, an open model, a sign-in) were counted and the pool
// would scale out for nothing. The admitted run's facts are read by abcp run's own rules: this run has no engine lane.
func TestARunsDispatchFactsAreAbcpRunsOwnRules(t *testing.T) {
	fixture := newAdmissionFixture(t, true)
	defer fixture.closeLocks()
	response, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := fixture.controller.RunDispatchFacts(response.RunID)
	if err == nil || !strings.Contains(err.Error(), "not dispatchable") {
		t.Fatalf("a run abcp run would not dispatch = %+v, %v", candidate, err)
	}
	if _, err := fixture.controller.RunDispatchFacts("admission-unknown"); err == nil {
		t.Fatal("a run with no admission had facts")
	}
}

// prefer_builder: serve gives --builder-prefer only to a new run its pool would take (by abcp run's own rules and the
// pool's lists); every other run is launched as before, local first.
func TestOnlyANewRunThePoolTakesIsLaunchedPreferringABuilder(t *testing.T) {
	launch := func(t *testing.T, takes bool, facts func(AdmissionBindingV1) (runctl.BuilderCandidate, error)) []string {
		t.Helper()
		real := dispatchFacts
		dispatchFacts = facts
		defer func() { dispatchFacts = real }()
		fixture := newAdmissionFixture(t, true)
		defer fixture.closeLocks()
		fixture.controller.SetBuilderDispatchSocket("/service/builders/dispatch.sock")
		fixture.controller.SetBuilderPreference(func(runctl.BuilderCandidate) bool { return takes })
		if _, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request); err != nil {
			t.Fatal(err)
		}
		fixture.mu.Lock()
		defer fixture.mu.Unlock()
		if len(fixture.starts) != 1 {
			t.Fatalf("launches = %d", len(fixture.starts))
		}
		return fixture.starts[0]
	}
	has := func(argv []string) bool { return strings.Contains(strings.Join(argv, " "), "--builder-prefer") }
	dispatchable := func(AdmissionBindingV1) (runctl.BuilderCandidate, error) {
		return runctl.BuilderCandidate{Lane: "codex-api", Task: "0f8e2c1a-6b7d-4e3f-9a1b-2c3d4e5f6a7b"}, nil
	}
	if argv := launch(t, true, dispatchable); !has(argv) {
		t.Fatalf("a run the pool takes = %v", argv)
	}
	if argv := launch(t, false, dispatchable); has(argv) {
		t.Fatalf("a run the pool's lists do not name = %v", argv)
	}
	// The fixture's own run has no engine lane: abcp run would keep it local, whatever the pool takes.
	if argv := launch(t, true, dispatchFactsOf); has(argv) || !strings.Contains(strings.Join(argv, " "), "--builder-dispatch-socket") {
		t.Fatalf("a run abcp run would keep local = %v", argv)
	}
}

// PR 4: a run resumed after a human decision is dispatched again by the same rules as at its launch: the pool's
// preference too.
func TestAResumedRunThePoolTakesIsLaunchedPreferringABuilder(t *testing.T) {
	real := dispatchFacts
	dispatchFacts = func(AdmissionBindingV1) (runctl.BuilderCandidate, error) {
		return runctl.BuilderCandidate{Lane: "codex-api", Task: "0f8e2c1a-6b7d-4e3f-9a1b-2c3d4e5f6a7b"}, nil
	}
	defer func() { dispatchFacts = real }()
	for _, takes := range []bool{true, false} {
		fixture := newAdmissionFixture(t, true)
		fixture.controller.SetBuilderDispatchSocket("/service/builders/dispatch.sock")
		fixture.controller.SetBuilderPreference(func(runctl.BuilderCandidate) bool { return takes })
		if _, err := fixture.controller.AdmitRun(context.Background(), fixture.principal, fixture.request); err != nil {
			t.Fatal(err)
		}
		fixture.closeLocks()
		if err := fixture.controller.ResumeRun(context.Background(), DeriveRunID(fixture.principal.PrincipalID, fixture.request.RequestID)); err != nil {
			t.Fatal(err)
		}
		fixture.mu.Lock()
		starts := append([][]string(nil), fixture.starts...)
		fixture.mu.Unlock()
		if len(starts) != 2 || !containsArg(starts[1], "--resume") || containsArg(starts[1], "--builder-prefer") != takes {
			t.Fatalf("takes %t: the resume's argv = %v", takes, starts)
		}
		fixture.closeLocks()
		fixture.controller.Close()
	}
}
