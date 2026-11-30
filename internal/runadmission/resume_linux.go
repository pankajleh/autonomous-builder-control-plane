package runadmission

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/authority"
	contextcapsule "github.com/pankajleh/autonomous-builder-control-plane/internal/context"
	runctl "github.com/pankajleh/autonomous-builder-control-plane/internal/run"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/serviceapi"
)

// bindingForRunID locates the single durable admission binding whose RunID
// matches, by enumerating the protected admissions directory. A missing or
// duplicated match fails closed: resume must re-launch the exact original run,
// never a best-effort guess.
func (c *Controller) bindingForRunID(runID string) (AdmissionBindingV1, error) {
	if runtimecatalog.ValidateIdentifier(runID) != nil {
		return AdmissionBindingV1{}, serviceapi.ErrActionStatusNotFound
	}
	names, err := readDirAt(c.admissionsFD)
	if err != nil {
		return AdmissionBindingV1{}, serviceapi.ErrUnsafeAdmissionMaterialization
	}
	var found AdmissionBindingV1
	matched := false
	for _, name := range names {
		if !strings.HasSuffix(name, ".binding.json") {
			continue
		}
		data, present, err := readRegularAt(c.admissionsFD, name, MaxBindingBytes)
		if err != nil {
			return AdmissionBindingV1{}, serviceapi.ErrUnsafeAdmissionMaterialization
		}
		if !present {
			continue
		}
		var binding AdmissionBindingV1
		if strictJSON(data, &binding) != nil {
			return AdmissionBindingV1{}, serviceapi.ErrUnsafeAdmissionMaterialization
		}
		if binding.RunID != runID {
			continue
		}
		if matched {
			return AdmissionBindingV1{}, serviceapi.ErrUnsafeAdmissionMaterialization
		}
		found, matched = binding, true
	}
	if !matched {
		return AdmissionBindingV1{}, serviceapi.ErrActionStatusNotFound
	}
	if err := validateAdmissionBinding(found, AdmissionReceiptV1{
		AdmissionKind:          found.AdmissionKind,
		Principal:              serviceapi.Principal{PrincipalID: found.PrincipalID},
		RequestID:              found.RequestID,
		CanonicalRequestSHA256: found.CanonicalRequestSHA256,
		RunID:                  found.RunID,
		ProfileID:              found.ProfileID,
		ProfileBindingSHA256:   found.ProfileBindingSHA256,
	}); err != nil {
		return AdmissionBindingV1{}, serviceapi.ErrUnsafeAdmissionMaterialization
	}
	return found, nil
}

// ResumeRun re-launches the exact run subprocess with --resume after a human
// decision was durably recorded. It re-derives the launch from the durable
// admission binding, so it never synthesizes authority the original admission
// did not already carry.
//
// Resume is intentionally separate from first admission: the first-admission
// launch intent stays as durable evidence of the original launch, and resume is
// guarded only by the non-blocking launch lock plus the resume subprocess's own
// idempotency (it fails closed if the run is no longer paused). This allows the
// legitimate sequence pause -> resume -> re-implement -> pause -> resume.
func (c *Controller) ResumeRun(ctx context.Context, runID string) error {
	if c == nil || c.start == nil {
		return serviceapi.ErrAdmissionUnavailable
	}
	binding, err := c.bindingForRunID(runID)
	if err != nil {
		return err
	}
	if err := c.requireWall(ctx); err != nil {
		return err
	}
	lock, acquired, err := acquireLaunchLock(c.launchesFD, runID)
	if err != nil {
		return serviceapi.ErrAdmissionUnavailable
	}
	if !acquired {
		// A resume launch is already in flight for this run.
		lock.Close()
		return nil
	}
	args := c.runArgs([]string{
		"run", "--resume", "--manifest", binding.ManifestPath, "--ledger", binding.CanonicalLedgerPath,
		"--evidence-root", binding.EvidenceRoot, "--cgroup-root", binding.CgroupRoot,
		"--service-root", c.serviceRoot,
		"--workflow-authority-config-file", binding.WorkflowAuthorityConfigPath,
	})
	if c.prefersBuilder(binding) {
		// prefer_builder (PR 4): a resumed run the pool takes is dispatched again by the same rules as at its launch.
		args = append(args, "--builder-prefer")
	}
	if err := c.start(c.executable, args, lock); err != nil {
		lock.Close()
		return serviceapi.ErrAdmissionUnavailable
	}
	if err := lock.Close(); err != nil {
		return serviceapi.ErrAdmissionUnavailable
	}
	return nil
}

// maxDispatchFactsBytes bounds the manifest and the plan read for a run's dispatch facts.
const maxDispatchFactsBytes = 4 << 20

// RunDispatchFacts answers whether a run could go to a builder, and as what (builder pool PR 3, GET /v1/capacity's
// waiting_for_builder), by the same rules abcp run dispatches by (runctl.BuilderCandidateOf): from its admitted
// manifest, its context capsule's policy and its plan's header. They never change for a run. A run that could not go
// answers the reason.
func (c *Controller) RunDispatchFacts(runID string) (runctl.BuilderCandidate, error) {
	binding, err := c.bindingForRunID(runID)
	if err != nil {
		return runctl.BuilderCandidate{}, err
	}
	return dispatchFactsOf(binding)
}

// dispatchFactsOf is RunDispatchFacts for the run binding binds.
func dispatchFactsOf(binding AdmissionBindingV1) (runctl.BuilderCandidate, error) {
	read := func(path string) ([]byte, error) {
		file, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		data, err := io.ReadAll(io.LimitReader(file, maxDispatchFactsBytes+1))
		if err == nil && len(data) > maxDispatchFactsBytes {
			err = errors.New("larger than its limit")
		}
		return data, err
	}
	manifestData, err := read(binding.ManifestPath)
	if err != nil {
		return runctl.BuilderCandidate{}, err
	}
	var manifest authority.Manifest
	if err := json.Unmarshal(manifestData, &manifest); err != nil {
		return runctl.BuilderCandidate{}, err
	}
	policy := ""
	if binding.ContextCapsulePath != "" {
		data, err := read(binding.ContextCapsulePath)
		if err != nil {
			return runctl.BuilderCandidate{}, err
		}
		capsule, err := contextcapsule.Parse(data)
		if err != nil {
			return runctl.BuilderCandidate{}, err
		}
		policy = capsule.PolicyVersion
	}
	plan, err := read(binding.PlanPath)
	if err != nil {
		return runctl.BuilderCandidate{}, err
	}
	return runctl.BuilderCandidateOf(manifest, policy, plan)
}
