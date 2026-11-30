package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/accountlane"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/actionapi"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/actioncontrol"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/activity"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/appwatch"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/authority"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderpool"
	contextcapsule "github.com/pankajleh/autonomous-builder-control-plane/internal/context"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/domain"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/eviction"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/evidence"
	governancev3 "github.com/pankajleh/autonomous-builder-control-plane/internal/governance"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/housekeeping"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/lanekey"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/ledger"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/preview"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/readmodel"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/recovery"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/relocation"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/remotetarget"
	runctl "github.com/pankajleh/autonomous-builder-control-plane/internal/run"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runadmission"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/serviceapi"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/serviceapi/platformbridge"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/stackjob"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/supervisor"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/timeline"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/workflowauthoritypg"
)

const version = "0.1.0-dev"

type workflowAuthorityBackend interface {
	governancev3.WorkflowAuthorityBackendV1
	EnsureInitialized(context.Context, string, string) error
	Close()
}

var openWorkflowAuthorityBackend = func(ctx context.Context, path string) (workflowAuthorityBackend, error) {
	return workflowauthoritypg.Open(ctx, path)
}

func main() {
	if platformbridge.IsContainmentChildV1(os.Args[1:]) {
		os.Exit(platformbridge.RunContainmentChildV1(os.Args[1:]))
	}
	os.Exit(runCLI(os.Args[1:], os.Stdout, os.Stderr))
}

func runCLI(args []string, stdout, stderr io.Writer) int {
	if len(args) < 1 {
		usage(stderr)
		return 2
	}

	switch args[0] {
	case "version":
		if len(args) != 1 {
			usage(stderr)
			return 2
		}
		fmt.Fprintln(stdout, version)
		return 0
	case "validate-transition":
		if len(args) != 3 {
			fmt.Fprintln(stderr, "usage: abcp validate-transition <from> <to>")
			return 2
		}
		if err := domain.ValidateTransition(domain.State(args[1]), domain.State(args[2])); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintln(stdout, "VALID")
		return 0
	case "run":
		return runCommand(args[1:], stdout, stderr)
	case "serve":
		return serveCommand(args[1:], stderr)
	case "builder":
		return builderCommand(args[1:], stderr)
	case "build-wall-probe":
		return buildWallProbeCommand(args[1:], stdout, stderr)
	case "lane-keys":
		return laneKeysCommand(args[1:], stdout, stderr)
	case "stack-tool":
		// The change jobs' run tool (docs/plans/change-jobs.md): an MCP server over stdio for the agent.
		if len(args) != 3 || args[1] != "--socket" || !filepath.IsAbs(args[2]) {
			fmt.Fprintln(stderr, "usage: abcp stack-tool --socket <path>")
			return 2
		}
		if err := stackjob.ServeStackTool(os.Stdin, stdout, args[2]); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	case "context-build":
		return contextBuildCommand(args[1:], stdout, stderr)
	case "context-verify":
		return contextVerifyCommand(args[1:], stdout, stderr)
	case "governance-usage-validate", "governance-checkpoint-validate", "governance-grant-validate",
		"governance-derivation-validate", "governance-candidate-validate", "governance-review-validate",
		"governance-review-advance", "governance-lease-issue", "governance-lease-begin", "governance-receipt-validate",
		"governance-activation-validate", "governance-activation-install":
		return governanceCommand(args[0], args[1:], stdout, stderr)
	case "recovery-inspect":
		return recoveryInspectCommand(args[1:], stdout, stderr)
	case "recovery-resume":
		return recoveryResumeCommand(args[1:], stdout, stderr)
	case "relocate-manifest":
		return relocateManifestCommand(args[1:], stdout, stderr)
	case "relocate":
		return relocateCommand(args[1:], stdout, stderr)
	case "provider-proof-sheet":
		return providerProofSheetCommand(args[1:], stdout, stderr)
	case "relocate-provider-proofs":
		return relocateProviderProofsCommand(args[1:], stdout, stderr)
	default:
		usage(stderr)
		return 2
	}
}

type usageValidationRequest struct {
	Repository  string                       `json:"repository,omitempty"`
	Capsule     contextcapsule.Capsule       `json:"capsule"`
	Operation   contextcapsule.OperationKind `json:"operation"`
	Mutation    bool                         `json:"mutation"`
	LeaseSHA256 string                       `json:"lease_sha256,omitempty"`
}

type candidateValidationRequest struct {
	Repository   string                 `json:"repository"`
	Capsule      contextcapsule.Capsule `json:"capsule"`
	CandidateSHA string                 `json:"candidate_sha"`
}

type reviewValidationRequest struct {
	Repository        string                                   `json:"repository,omitempty"`
	Capsule           contextcapsule.Capsule                   `json:"capsule"`
	CapsuleFileSHA256 string                                   `json:"capsule_file_sha256"`
	Registry          governancev3.SemanticAuthorityRegistryV1 `json:"registry"`
	Evidence          []governancev3.FindingEvidenceV1         `json:"evidence"`
	Previous          *governancev3.ReviewScopeReportV1        `json:"previous,omitempty"`
	Report            governancev3.ReviewScopeReportV1         `json:"report"`
}

type leaseIssueRequest struct {
	Repository string                                   `json:"repository"`
	Capsule    contextcapsule.Capsule                   `json:"capsule"`
	Registry   governancev3.SemanticAuthorityRegistryV1 `json:"registry"`
	Report     governancev3.ReviewScopeReportV1         `json:"report"`
	Limits     governancev3.MutationLimitsV1            `json:"limits"`
}

type receiptValidationRequest struct {
	Repository   string                 `json:"repository"`
	Capsule      contextcapsule.Capsule `json:"capsule"`
	LeaseSHA256  string                 `json:"lease_sha256"`
	CandidateSHA string                 `json:"candidate_sha"`
}

type leaseBeginRequest struct {
	Repository  string `json:"repository"`
	LeaseSHA256 string `json:"lease_sha256"`
}

type activationInstallRequest struct {
	Repository         string                              `json:"repository"`
	RepositoryIdentity string                              `json:"repository_identity"`
	Activation         governancev3.GovernanceActivationV1 `json:"activation"`
}

func governanceCommand(name string, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(stderr)
	input := flags.String("input", "", "path to strict canonical governance JSON")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 || *input == "" {
		fmt.Fprintf(stderr, "usage: abcp %s --input <path>\n", name)
		return 2
	}
	var result any = struct {
		Valid bool `json:"valid"`
	}{Valid: true}
	var err error
	switch name {
	case "governance-usage-validate":
		request := usageValidationRequest{}
		err = loadCanonicalGovernance(*input, &request)
		if err == nil {
			if request.Operation == contextcapsule.OperationImplementationReview && request.Mutation {
				var controller *governancev3.ControllerV1
				controller, err = governancev3.OpenControllerV1(request.Repository)
				if err == nil {
					err = controller.ValidateCapsuleUsageV3(request.Capsule, request.Operation, request.Mutation, request.LeaseSHA256)
				}
			} else {
				err = governancev3.ValidateCapsuleUsageV3(request.Capsule, request.Operation, request.Mutation, request.LeaseSHA256)
			}
		}
	case "governance-checkpoint-validate":
		request := governancev3.CheckpointAdvanceV1{}
		err = loadCanonicalGovernance(*input, &request)
		if err == nil {
			var controller *governancev3.ControllerV1
			controller, err = governancev3.OpenControllerV1(request.Repository)
			if err == nil {
				err = controller.AdvanceCheckpointV1(request)
			}
		}
	case "governance-grant-validate":
		request := governancev3.NextStageGrantV1{}
		err = loadCanonicalGovernance(*input, &request)
		if err == nil {
			err = governancev3.ValidateNextStageGrantV1(request)
		}
	case "governance-derivation-validate":
		request := governancev3.DerivationV3{}
		err = loadCanonicalGovernance(*input, &request)
		if err == nil {
			err = governancev3.ValidateDerivationV3(request)
		}
	case "governance-candidate-validate":
		request := candidateValidationRequest{}
		err = loadCanonicalGovernance(*input, &request)
		if err == nil {
			result, err = governancev3.ValidateCandidateV1(request.Repository, request.Capsule, request.CandidateSHA)
		}
	case "governance-review-validate":
		request := reviewValidationRequest{}
		err = loadCanonicalGovernance(*input, &request)
		if err == nil {
			err = governancev3.ValidateReviewScopeReportV1(request.Capsule, request.CapsuleFileSHA256, request.Registry, request.Evidence, request.Previous, request.Report)
		}
	case "governance-review-advance":
		request := reviewValidationRequest{}
		err = loadCanonicalGovernance(*input, &request)
		if err == nil {
			var controller *governancev3.ControllerV1
			controller, err = governancev3.OpenControllerV1(request.Repository)
			if err == nil {
				err = controller.AdvanceReviewTipV1(request.Repository, request.Capsule, request.CapsuleFileSHA256, request.Registry, request.Report)
			}
		}
	case "governance-lease-issue":
		request := leaseIssueRequest{}
		err = loadCanonicalGovernance(*input, &request)
		if err == nil {
			var controller *governancev3.ControllerV1
			controller, err = governancev3.OpenControllerV1(request.Repository)
			if err == nil {
				result, err = controller.IssueMutationLeaseV1(request.Capsule, request.Registry, request.Report, request.Limits)
			}
		}
	case "governance-lease-begin":
		request := leaseBeginRequest{}
		err = loadCanonicalGovernance(*input, &request)
		if err == nil {
			var controller *governancev3.ControllerV1
			controller, err = governancev3.OpenControllerV1(request.Repository)
			if err == nil {
				err = controller.BeginMutationLeaseV1(request.LeaseSHA256)
			}
		}
	case "governance-receipt-validate":
		request := receiptValidationRequest{}
		err = loadCanonicalGovernance(*input, &request)
		if err == nil {
			var controller *governancev3.ControllerV1
			controller, err = governancev3.OpenControllerV1(request.Repository)
			if err == nil {
				result, err = controller.CompleteMutationReceiptV1(request.Repository, request.Capsule, request.LeaseSHA256, request.CandidateSHA)
			}
		}
	case "governance-activation-validate":
		request := governancev3.GovernanceActivationV1{}
		err = loadCanonicalGovernance(*input, &request)
		if err == nil {
			err = governancev3.ValidateGovernanceActivationV1(request)
		}
	case "governance-activation-install":
		request := activationInstallRequest{}
		err = loadCanonicalGovernance(*input, &request)
		if err == nil {
			var controller *governancev3.ControllerV1
			controller, err = governancev3.OpenControllerV1(request.Repository)
			if err == nil {
				err = controller.InstallActivationV1(request.Repository, request.RepositoryIdentity, request.Activation)
			}
		}
	default:
		err = errors.New("unsupported governance diagnostic")
	}
	if err != nil {
		class := governancev3.ClassOf(err)
		if class != "" {
			fmt.Fprintf(stderr, "%s\n", class)
		}
		fmt.Fprintln(stderr, err)
		return 1
	}
	if err := writeJSONOutput(stdout, result); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func loadCanonicalGovernance(path string, target any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read governance input: %w", err)
	}
	if err := governancev3.ParseCanonical(data, target); err != nil {
		return fmt.Errorf("decode strict canonical governance input: %w", err)
	}
	return nil
}

func contextBuildCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("context-build", flag.ContinueOnError)
	flags.SetOutput(stderr)
	repository := flags.String("repository", "", "path to the governed Git repository root")
	specPath := flags.String("spec", "", "path to the structured context capsule spec JSON")
	outputPath := flags.String("output", "", "path for canonical context capsule JSON")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 || *repository == "" || *specPath == "" || *outputPath == "" {
		fmt.Fprintln(stderr, "usage: abcp context-build --repository <path> --spec <path> --output <path>")
		return 2
	}
	spec, err := loadJSONFile[contextcapsule.Spec](*specPath, "context capsule spec")
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	capsule, data, err := contextcapsule.Build(*repository, spec)
	if err != nil {
		fmt.Fprintf(stderr, "build context capsule: %v\n", err)
		return 1
	}
	if err := writeAtomicFile(*outputPath, data, 0o600); err != nil {
		fmt.Fprintf(stderr, "write context capsule: %v\n", err)
		return 1
	}
	if err := writeJSONOutput(stdout, struct {
		Path          string `json:"path"`
		SHA256        string `json:"sha256"`
		CapsuleSHA256 string `json:"capsule_sha256"`
	}{Path: *outputPath, SHA256: fmt.Sprintf("%x", sha256.Sum256(data)), CapsuleSHA256: capsule.CapsuleSHA256}); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func contextVerifyCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("context-verify", flag.ContinueOnError)
	flags.SetOutput(stderr)
	repository := flags.String("repository", "", "path to the governed Git repository root")
	capsulePath := flags.String("capsule", "", "path to canonical context capsule JSON")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 || *repository == "" || *capsulePath == "" {
		fmt.Fprintln(stderr, "usage: abcp context-verify --repository <path> --capsule <path>")
		return 2
	}
	verified, err := contextcapsule.VerifyFile(*repository, *capsulePath)
	if err != nil {
		fmt.Fprintf(stderr, "verify context capsule: %v\n", err)
		return 1
	}
	if err := writeJSONOutput(stdout, verified); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func writeAtomicFile(path string, data []byte, mode os.FileMode) error {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	directory := filepath.Dir(absolute)
	temporary, err := os.CreateTemp(directory, ".abcp-context-*")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(mode); err != nil {
		temporary.Close()
		return err
	}
	if _, err := temporary.Write(data); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporaryPath, absolute)
}

func recoveryInspectCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("recovery-inspect", flag.ContinueOnError)
	flags.SetOutput(stderr)
	ownershipPath := flags.String("ownership", "", "path to governed recovery ownership JSON")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 || *ownershipPath == "" {
		fmt.Fprintln(stderr, "usage: abcp recovery-inspect --ownership <path>")
		return 2
	}
	ownership, err := loadJSONFile[recovery.Ownership](*ownershipPath, "recovery ownership")
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	inspection := recovery.Inspect(context.Background(), ownership)
	if err := writeJSONOutput(stdout, inspection); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func recoveryResumeCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("recovery-resume", flag.ContinueOnError)
	flags.SetOutput(stderr)
	requestPath := flags.String("request", "", "path to an explicitly authorized recovery request")
	ledgerPath := flags.String("ledger", "", "path to the append-only JSONL ledger")
	evidenceRoot := flags.String("evidence-root", "", "root directory for immutable recovery evidence")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 || *requestPath == "" || *ledgerPath == "" || *evidenceRoot == "" {
		fmt.Fprintln(stderr, "usage: abcp recovery-resume --request <path> --ledger <path> --evidence-root <path>")
		return 2
	}

	request, err := loadJSONFile[recovery.WorkflowRequest](*requestPath, "recovery request")
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	canonicalLedger, err := canonicalLedgerDestination(*ledgerPath, *evidenceRoot)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	artifacts, err := evidence.NewStore(*evidenceRoot, request.Ownership.Attempt.RunID)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	events, err := ledger.NewJSONLLedger(canonicalLedger)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	workflow, err := recovery.NewWorkflow(events, artifacts, recovery.GovernedCleaner{})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	result, err := workflow.Recover(ctx, request)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if err := writeJSONOutput(stdout, result); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func loadJSONFile[T any](path, description string) (T, error) {
	var value T
	file, err := os.Open(path)
	if err != nil {
		return value, fmt.Errorf("open %s: %w", description, err)
	}
	defer file.Close()

	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return value, fmt.Errorf("decode %s: %w", description, err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return value, fmt.Errorf("decode %s: multiple JSON values", description)
		}
		return value, fmt.Errorf("decode %s: %w", description, err)
	}
	return value, nil
}

func writeJSONOutput(writer io.Writer, value any) error {
	encoder := json.NewEncoder(writer)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return fmt.Errorf("encode output: %w", err)
	}
	return nil
}

func runCommand(args []string, stdout, stderr io.Writer) int {
	// Nothing this run starts inherits a file it was given (abcp serve's launch lock is file 3): a build must not reach
	// one from inside its wall. abcp run keeps its own copies.
	if err := runctl.CloseInheritedFilesOnExec(); err != nil {
		fmt.Fprintf(stderr, "build_wall_unavailable: mark inherited files close-on-exec: %v\n", err)
		return 1
	}
	flags := flag.NewFlagSet("run", flag.ContinueOnError)
	flags.SetOutput(stderr)
	manifestPath := flags.String("manifest", "", "path to the governed authority manifest")
	ledgerPath := flags.String("ledger", "", "path to the append-only JSONL ledger")
	evidenceRoot := flags.String("evidence-root", "", "root directory for immutable run evidence")
	cgroupRoot := flags.String("cgroup-root", "/sys/fs/cgroup", "controller cgroup v2 root")
	serviceRoot := flags.String("service-root", "", "optional EP-006 service root for runtime registration")
	workflowAuthorityConfigFile := flags.String("workflow-authority-config-file", "", "optional protected PostgreSQL workflow-authority config file")
	resume := flags.Bool("resume", false, "re-enter a run paused at HUMAN_DECISION_REQUIRED from its recorded human decision")
	resumeInterrupted := flags.Bool("resume-interrupted", false, "go on with a registered run whose builder was interrupted and whose owner is gone, once (abcp serve launches it; docs/plans/build-recovery.md §6.2); needs --service-root")
	parallelRuns := flags.Int("parallel-runs", 1, "how many runs of the repository may execute at once (1 to 8)")
	buildWallFile := flags.String("build-wall-file", "", "protected build wall file every Ralphex run starts in (Repo C design note BUILD_ISOLATION.md); required")
	buildWallSHA256 := flags.String("build-wall-sha256", "", "the SHA-256 of the wall file abcp serve probed; a run whose wall file is another is refused; required")
	builderDispatchSocket := flags.String("builder-dispatch-socket", "", "optional: abcp serve's builder pool socket; a dispatchable run takes a builder slot there when no local one is free (docs/plans/builder-pool-protocol.md); needs --service-root")
	builderPrefer := flags.Bool("builder-prefer", false, "optional, with --builder-dispatch-socket: ask for a builder slot before a local one (the pool file's prefer_builder; abcp serve gives it a new run its pool takes)")
	builderAccept := flags.Bool("builder-accept", false, "optional, with --builder-dispatch-socket: run the branch acceptance of a run whose engine ran on a builder on that builder (the pool file's accept_on_builders; abcp serve gives it the runs it launches)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *parallelRuns < 1 || *parallelRuns > runctl.MaxParallelRuns {
		fmt.Fprintf(stderr, "parallel runs must be between 1 and %d\n", runctl.MaxParallelRuns)
		return 2
	}
	if flags.NArg() != 0 || *manifestPath == "" || *ledgerPath == "" || *evidenceRoot == "" || (*resume && *resumeInterrupted) {
		fmt.Fprintln(stderr, "usage: abcp run --manifest <path> --ledger <path> --evidence-root <path> --build-wall-file <protected-file> --build-wall-sha256 <hex> [--workflow-authority-config-file <protected-file>] [--resume | --resume-interrupted]")
		return 2
	}
	if *resumeInterrupted && *serviceRoot == "" {
		fmt.Fprintln(stderr, "abcp run --resume-interrupted takes the run's catalog ownership over: --service-root is required")
		return 2
	}
	if *builderDispatchSocket != "" && *serviceRoot == "" {
		fmt.Fprintln(stderr, "abcp run --builder-dispatch-socket reserves a builder slot as the run's owner: --service-root is required")
		return 2
	}
	if *builderPrefer && *builderDispatchSocket == "" {
		fmt.Fprintln(stderr, "abcp run --builder-prefer asks for a builder slot first: --builder-dispatch-socket is required")
		return 2
	}
	if *builderAccept && *builderDispatchSocket == "" {
		fmt.Fprintln(stderr, "abcp run --builder-accept accepts a run on the builder its engine ran on: --builder-dispatch-socket is required")
		return 2
	}
	// Before anything is written: a run's owner lease, its takeover and its ledger are the root's and its ledgers'.
	if *serviceRoot != "" && refusedUnfinished(stderr, "run", *serviceRoot) {
		return 1
	}

	manifest, err := loadManifest(*manifestPath)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	var controller *governancev3.ControllerV1
	var workflowBackend workflowAuthorityBackend
	if *workflowAuthorityConfigFile != "" {
		workflowBackend, err = openWorkflowAuthorityBackend(context.Background(), *workflowAuthorityConfigFile)
		if err != nil {
			fmt.Fprintln(stderr, "open workflow authority backend")
			return 1
		}
		defer workflowBackend.Close()
		controller, err = governancev3.OpenControllerWithAuthorityBackendV1(manifest.Repository.Path, workflowBackend)
		if err == nil {
			err = workflowBackend.EnsureInitialized(context.Background(), controller.ControllerIdentity(), controller.RepositoryIdentity())
		}
	} else {
		controller, err = governancev3.OpenControllerV1(manifest.Repository.Path)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	governed, err := authority.NewWithGovernanceController(manifest, controller)
	if err != nil {
		fmt.Fprintf(stderr, "validate authority: %v\n", err)
		return 1
	}
	canonicalLedger, err := canonicalLedgerDestination(*ledgerPath, *evidenceRoot)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	artifacts, err := evidence.NewStore(*evidenceRoot, governed.RunID())
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	events, err := ledger.NewJSONLLedger(canonicalLedger)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer events.Close()
	processes, err := platformbridge.NewContainedCommandRunner(supervisor.New(), *cgroupRoot)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	// Every build runs inside its wall; there is no setting that runs one without it (Repo C design note
	// BUILD_ISOLATION.md, decision 3A).
	if *buildWallFile == "" || *buildWallSHA256 == "" {
		fmt.Fprintln(stderr, "build_wall_unavailable: abcp run starts builds only inside a build wall abcp serve probed (--build-wall-file, --build-wall-sha256)")
		return 1
	}
	runner, err := runctl.NewWithController(governed, events, artifacts, processes, controller)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if err := runner.SetBuildWallFile(*buildWallFile, *buildWallSHA256); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if err := runner.SetParallelRuns(*parallelRuns); err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	// R6: SIGTERM ends the run with a cause of its own, so a run that may be resumed stops at RECOVERY_REQUIRED.
	signalCtx, stopSignals := runSignals(context.Background())
	defer stopSignals()
	ctx, cancelAPI := context.WithCancelCause(signalCtx)
	defer cancelAPI(nil)
	var catalog *runtimecatalog.Catalog
	var owner runtimecatalog.ActiveOwnerLeaseV1
	var watcher *actioncontrol.CancelWatcher
	var actionJournal *actioncontrol.Journal
	var runnerSnapshots *actioncontrol.RunnerSnapshotCoordinator
	if *serviceRoot != "" {
		// R6: a resume after an interruption first retires the owner its last abcp run left.
		if *resumeInterrupted {
			if err := takeOverInterruptedOwner(ctx, *serviceRoot, governed.RunID()); err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
		}
		catalog, owner, err = registerRuntimeOwner(*serviceRoot, governed, events, artifacts.RunDir())
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		defer catalog.Close()
		if *builderDispatchSocket != "" {
			client, err := builderpool.NewClient(*builderDispatchSocket, owner.LeaseID)
			if err == nil {
				err = runner.SetBuilderDispatch(client)
			}
			if err == nil && *builderPrefer {
				err = runner.SetBuilderPreferred()
			}
			if err == nil && *builderAccept {
				err = runner.SetBuilderAcceptance()
			}
			if err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
		}
		runnerSnapshots, err = actioncontrol.NewRunnerSnapshotCoordinator(*serviceRoot)
		if err != nil {
			fmt.Fprintln(stderr, "initialize service runner snapshot authority")
			return 1
		}
		defer runnerSnapshots.Close()
		if err := runner.SetSnapshotCoordinator(runnerSnapshots); err != nil {
			fmt.Fprintln(stderr, "initialize service runner snapshot authority")
			return 1
		}
		actionJournal, err = actioncontrol.Open(*serviceRoot)
		if err != nil {
			fmt.Fprintf(stderr, "open service action journal safely: %v\n", err)
			return 1
		}
		defer actionJournal.Close()
		var watcherKey [32]byte
		if _, err = rand.Read(watcherKey[:]); err != nil {
			fmt.Fprintln(stderr, "initialize service owner watcher")
			return 1
		}
		watcherSigner, signerErr := serviceapi.NewCursorSigner("owner-watcher", watcherKey[:])
		if signerErr != nil {
			fmt.Fprintln(stderr, "initialize service owner watcher")
			return 1
		}
		localWatcherModel, modelErr := readmodel.New(catalog, watcherSigner)
		if modelErr != nil {
			fmt.Fprintln(stderr, "initialize service owner watcher")
			return 1
		}
		watcherModel, modelErr := actioncontrol.NewGuardedReadModel(*serviceRoot, localWatcherModel)
		if modelErr != nil {
			fmt.Fprintln(stderr, "initialize service owner watcher")
			return 1
		}
		defer watcherModel.Close()
		watcher, err = actioncontrol.NewCancelWatcher(actioncontrol.CancelWatcherConfig{
			Journal: actionJournal, Catalog: catalog, ReadModel: watcherModel, Owner: owner, CancelCause: cancelAPI,
		})
		if err != nil {
			fmt.Fprintln(stderr, "initialize service owner watcher")
			return 1
		}
		if err := runner.SetFinalizationHook(watcher); err != nil {
			fmt.Fprintln(stderr, "initialize service owner finalization")
			return 1
		}
		watcher.Start()
	}
	var runResult runctl.Result
	switch {
	case *resume:
		runResult, err = runner.RunResume(ctx)
	case *resumeInterrupted:
		runResult, err = runner.RunResumeInterrupted(ctx)
	default:
		runResult, err = runner.Run(ctx)
	}
	result := runResult
	if watcher != nil {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		retireErr := watcher.Close(closeCtx)
		closeCancel()
		if retireErr != nil {
			fmt.Fprintln(stderr, retireErr)
			return 1
		}
	}
	if runnerSnapshots != nil {
		if closeErr := runnerSnapshots.Close(); closeErr != nil {
			fmt.Fprintln(stderr, "close service runner snapshot authority safely")
			return 1
		}
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		if result.State != "" {
			fmt.Fprintln(stderr, result.State)
		}
		return 1
	}
	if result.State == domain.StateImplementationCompleted {
		fmt.Fprintln(stdout, result.State)
		return 0
	}
	if !result.Accepted() {
		fmt.Fprintln(stderr, result.State)
		if result.FailureReason != "" {
			fmt.Fprintln(stderr, result.FailureReason)
		}
		return 1
	}
	fmt.Fprintln(stdout, result.State)
	return 0
}

func registerRuntimeOwner(serviceRoot string, governed authority.Authority, events *ledger.JSONLLedger, evidenceRoot string) (*runtimecatalog.Catalog, runtimecatalog.ActiveOwnerLeaseV1, error) {
	catalog, err := runtimecatalog.Open(serviceRoot)
	if err != nil {
		return nil, runtimecatalog.ActiveOwnerLeaseV1{}, errors.New("open service runtime catalog safely")
	}
	fail := func(message string, _ error) (*runtimecatalog.Catalog, runtimecatalog.ActiveOwnerLeaseV1, error) {
		catalog.Close()
		return nil, runtimecatalog.ActiveOwnerLeaseV1{}, errors.New(message)
	}
	canonicalEvidence, err := canonicalFuturePath(evidenceRoot)
	if err != nil {
		return fail("canonicalize registered evidence root", err)
	}
	if events == nil {
		return fail("identify exact registered ledger generation", errors.New("ledger is required"))
	}
	exactGeneration, err := events.PhysicalGeneration()
	if err != nil {
		return fail("identify exact registered ledger generation", err)
	}
	ledgerPath := events.Path()
	now := time.Now().UTC()
	runRegistration, err := runtimecatalog.NewRunRegistrationV1(governed.RunID(), governed.Repository().Identity, governed.SHA256(), ledgerPath, canonicalEvidence, now)
	if err != nil {
		return fail("construct run registration", err)
	}
	registeredGeneration := runRegistration.LedgerGeneration
	if exactGeneration.ParentDevice != registeredGeneration.ParentDevice || exactGeneration.ParentInode != registeredGeneration.ParentInode ||
		exactGeneration.FileDevice != registeredGeneration.FileDevice || exactGeneration.FileInode != registeredGeneration.FileInode {
		return fail("bind exact registered ledger generation", runtimecatalog.ErrIntegrity)
	}
	if existing, readErr := catalog.ReadRun(governed.RunID()); readErr == nil {
		runRegistration.InitialRegistrationTimestamp = existing.InitialRegistrationTimestamp
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return fail("read existing run registration", readErr)
	}
	if err := catalog.RegisterRun(runRegistration); err != nil {
		return fail("register service run", err)
	}
	attemptID := runctl.DerivedTransitionProvenance(governed).AttemptID
	attemptRegistration, err := runtimecatalog.NewAttemptRegistrationV1(governed.RunID(), attemptID, governed.SHA256(), now)
	if err != nil {
		return fail("construct attempt registration", err)
	}
	if existing, readErr := catalog.ReadAttempt(governed.RunID(), attemptID); readErr == nil {
		attemptRegistration.RegistrationTimestamp = existing.RegistrationTimestamp
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return fail("read existing attempt registration", readErr)
	}
	if err := catalog.RegisterAttempt(attemptRegistration); err != nil {
		return fail("register service attempt", err)
	}
	process, err := recovery.CaptureProcessIdentity(os.Getpid())
	if err != nil {
		return fail("capture exact service owner process identity", err)
	}
	owner, err := catalog.InstallOwnerLease(governed.RunID(), attemptID, process)
	if err != nil {
		return fail("install active service owner", err)
	}
	return catalog, owner, nil
}

func retireRuntimeOwner(catalog *runtimecatalog.Catalog, owner runtimecatalog.ActiveOwnerLeaseV1) error {
	guard, err := catalog.AcquireOwnerLeaseGuard(owner.RunID)
	if err != nil {
		return errors.New("acquire owner shutdown guard")
	}
	defer guard.Close()
	if _, err := guard.MarkClosing(owner.LeaseID, 0); err != nil {
		return errors.New("close active service owner")
	}
	if _, err := guard.Retire(owner.LeaseID); err != nil {
		return errors.New("retire active service owner")
	}
	return nil
}

func serveCommand(args []string, stderr io.Writer) int {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	flags.SetOutput(stderr)
	serviceRoot := flags.String("service-root", "", "canonical EP-006 service root")
	listen := flags.String("listen", "127.0.0.1:8080", "loopback IP listener")
	tokenFile := flags.String("token-file", "", "protected bearer token file")
	principalID := flags.String("principal-id", "", "stable service principal identifier")
	cursorKeyFile := flags.String("cursor-key-file", "", "protected cursor key file")
	grantsFile := flags.String("authority-grants-file", "", "protected exact authority grant file")
	previewProfileFile := flags.String("preview-profile-file", "", "optional protected preview profile file")
	admissionProfileFile := flags.String("admission-profile-file", "", "optional protected run admission profile file")
	accountLanesFile := flags.String("account-lanes-file", "", "optional protected account lanes file (administrators' own Codex and Claude accounts)")
	laneKeyEngineLanes := flags.String("lane-key-engine-lanes", "", "optional comma-separated API-key engine lanes (claude-api,codex-api, and the change engine's lane: change-api) whose key setting PUT /v1/lanes/{lane}/key writes (docs/plans/lane-keys.md); never an account lane")
	accountLaneAskModel := flags.String("account-lane-ask-model", accountlane.DefaultAskModel, "model a signed-in Claude account lane answers an administrator's own app with (docs/plans/account-lane-ask.md)")
	accountLaneAskTimeout := flags.Duration("account-lane-ask-timeout", accountlane.DefaultAskTimeout, "time one question to an account lane may take, its wait for the lane included (at most 1m)")
	targetsDir := flags.String("targets-dir", "", "optional private folder (mode 0700) for remote targets: their SSH keys and preflights")
	siteRelayHost := flags.String("site-relay-host", "", "optional host that remote sites with a relay credential send Autobuild's paths (/__autobuild/*) to (BF-08a)")
	appRelayURL := flags.String("app-relay-url", "", "optional loopback http origin of the app relay (the preview gateway) that previews' apps ask Autobuild through (BF-08b)")
	appRelayTokenFile := flags.String("app-relay-token-file", "", "protected file holding the token the app relay knows this controller by (BF-08b)")
	hostedOffsiteFile := flags.String("hosted-offsite-file", "", "optional private file (mode 0600) naming the bucket and the key that copy each hosted backup off the host (BF-10b)")
	serverBackupsFile := flags.String("server-backups-file", "", "optional private file (mode 0600) naming each legal area's bucket for bought servers' backups and each region's legal area (Repo C HOSTING_REGIONS_AND_DATA_LAWS R2); without it a bought server is refused")
	hostedMaxRunning := flags.Int("hosted-max-running", preview.MaxHostedRunning, "the most hosted instances running at once (1 to 200)")
	evictionInterval := flags.Duration("worktree-eviction-interval", eviction.DefaultInterval, "how often to evict retained governed worktrees (0 disables eviction)")
	evictionIdle := flags.Duration("worktree-eviction-idle", eviction.DefaultIdle, "evict a finished run's worktree after this long without a live activity stream (0 disables the rule)")
	evictionMaxAge := flags.Duration("worktree-eviction-max-age", eviction.DefaultMaxAge, "evict a finished run's worktree this long after it finished (0 disables the rule)")
	evictionQuota := flags.Int64("worktree-eviction-quota-bytes", eviction.DefaultQuotaBytes, "per-repository retained worktree quota; least recently used evicted first (0 disables the rule)")
	parallelRuns := flags.Int("parallel-runs", 1, "how many admitted runs of a repository may execute at once (1 to 8)")
	stackProfilesFile := flags.String("stack-profiles-file", "", "optional protected stack profile file (stack jobs, docs/plans/stack-jobs.md)")
	stackSourceRoot := flags.String("stack-source-root", "", "folder where Repo C leaves the code a stack job checks")
	stackRoot := flags.String("stack-root", "", "private folder (mode 0700) for stack jobs: their records, work and dependency caches")
	stackOSVRoot := flags.String("stack-osv-root", "", "folder of OSV's vulnerability data, bound read-only at /osv in scan jobs (docs/plans/stack-jobs.md, Scan jobs); without it scans are refused")
	changeRoot := flags.String("change-root", "", "private folder (mode 0700) for change jobs: their records, patches, work and caches")
	changeSourceRoot := flags.String("change-source-root", "", "folder where Repo C leaves the code a change job changes")
	changeEngineFile := flags.String("change-engine-file", "", "protected file naming the change jobs' engine and its lane (docs/plans/change-jobs.md)")
	buildWallFile := flags.String("build-wall-file", "", "protected build wall file (Repo C design note BUILD_ISOLATION.md): every build runs inside bubblewrap as it says; without it, or while its probe fails, no build is admitted (503 build_wall_unavailable)")
	builderPoolFile := flags.String("builder-pool-file", "", "optional protected builder pool file (docs/plans/builder-pool-protocol.md §8): builders register on its listener; without it there is no listener, no socket and no builders/ folder")
	var gcRepositories, sessionLogs, laneSessionLogs stringList
	flags.Var(&gcRepositories, "git-gc-repository", "a product repository to git gc --prune=14.days.ago nightly, under nice, ionice and its execution lock, so a forgotten run's objects go (Repo C APP_DELETION.md §4; repeatable; none by default)")
	flags.Var(&sessionLogs, "session-logs-dir", "an engine session folder (named sessions or projects) people use too, such as ~/.codex/sessions or ~/.claude/projects: only finished builds' logs older than 30 days are removed nightly (runs/<run>/, build-named project folders, codex exec logs of a build's working folder), never a person's own sessions or memory/ (Repo C APP_DELETION.md decision 11; repeatable; none by default)")
	flags.Var(&laneSessionLogs, "lane-session-logs-dir", "a build lane's own engine session folder (named sessions or projects): everything in it older than 30 days is removed nightly, a change job's sessions included, but an unfinished build's logs and memory/ (Repo C APP_DELETION.md decision 11; repeatable; none by default)")
	nightlyAt := flags.String("nightly-at", housekeeping.DefaultAt, "UTC time of day (HH:MM) of the nightly git gc and session-log sweep")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *parallelRuns < 1 || *parallelRuns > runctl.MaxParallelRuns {
		fmt.Fprintf(stderr, "parallel runs must be between 1 and %d\n", runctl.MaxParallelRuns)
		return 2
	}
	if flags.NArg() != 0 || *serviceRoot == "" || *tokenFile == "" || *principalID == "" || *cursorKeyFile == "" || *grantsFile == "" {
		fmt.Fprintln(stderr, "usage: abcp serve --service-root <path> --listen <loopback-ip:port> --token-file <path> --principal-id <id> --cursor-key-file <path> --authority-grants-file <path> [--admission-profile-file <protected-file>] [--preview-profile-file <protected-file>] [--account-lanes-file <protected-file> [--account-lane-ask-model <model>] [--account-lane-ask-timeout <duration>]] [--targets-dir <private-folder>] [--site-relay-host <host>] [--app-relay-url <loopback-origin> --app-relay-token-file <protected-file>] [--hosted-offsite-file <private-file>] [--server-backups-file <private-file>] [--hosted-max-running <n>] [--stack-profiles-file <protected-file> --stack-source-root <folder> --stack-root <private-folder> [--stack-osv-root <folder>]] [--change-root <private-folder> --change-source-root <folder> --change-engine-file <protected-file>] [--build-wall-file <protected-file>] [--builder-pool-file <protected-file>] [--git-gc-repository <repository>]... [--session-logs-dir <sessions-folder>]... [--lane-session-logs-dir <sessions-folder>]... [--nightly-at <HH:MM>]")
		return 2
	}
	if *evictionInterval < 0 || *evictionIdle < 0 || *evictionMaxAge < 0 || *evictionQuota < 0 {
		fmt.Fprintln(stderr, "worktree eviction settings must not be negative")
		return 2
	}
	nightly := &housekeeping.Nightly{Repositories: gcRepositories, SessionLogs: sessionLogs, LaneSessionLogs: laneSessionLogs, Lock: runctl.LockRepository, Now: time.Now, Log: stderr}
	at, err := housekeeping.ParseAt(*nightlyAt)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	nightly.At = at
	for _, repository := range gcRepositories {
		if err := housekeeping.ValidateRepository(repository); err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
	}
	named := map[string]bool{}
	for _, folder := range append(append([]string{}, sessionLogs...), laneSessionLogs...) {
		if err := housekeeping.ValidateSessionLogs(folder); err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		if named[folder] {
			fmt.Fprintln(stderr, "a session folder is named twice: name it with --session-logs-dir or --lane-session-logs-dir, once")
			return 2
		}
		named[folder] = true
	}
	if err := serviceapi.ValidateLoopbackAddress(*listen); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	authenticator, err := serviceapi.LoadBearerAuthenticator(*tokenFile, *principalID)
	if err != nil {
		fmt.Fprintln(stderr, "load bearer authentication configuration")
		return 1
	}
	cursors, err := serviceapi.LoadCursorSigner(*cursorKeyFile)
	if err != nil {
		fmt.Fprintln(stderr, "load cursor signing configuration")
		return 1
	}
	authorityMatcher, err := serviceapi.LoadAuthorityMatcher(*grantsFile)
	if err != nil {
		fmt.Fprintln(stderr, "load authority grant configuration")
		return 1
	}
	if refusedUnfinished(stderr, "serve", *serviceRoot) {
		return 1
	}
	catalog, err := runtimecatalog.Open(*serviceRoot)
	if err != nil {
		fmt.Fprintln(stderr, "open service runtime catalog safely")
		return 1
	}
	defer catalog.Close()
	// The build wall (Repo C design note BUILD_ISOLATION.md, phase 1). A missing or refused wall file leaves the service
	// running and refuses every build; it never builds unwalled.
	var wall *runctl.Wall
	if *buildWallFile != "" {
		if wall, err = runctl.LoadBuildWall(*buildWallFile); err != nil {
			fmt.Fprintf(stderr, "abcp build wall ready=false reason=%q\n", err.Error())
			wall = nil
		}
	} else {
		fmt.Fprintln(stderr, "abcp build wall ready=false reason=\"no --build-wall-file: no build is admitted\"")
	}
	if wall != nil {
		activity.UseObserverWall(wall)
	}
	var admissions *runadmission.Controller
	var admissionQueue serviceapi.AdmissionQueue
	if *admissionProfileFile != "" {
		admissions, err = runadmission.NewController(runadmission.Config{
			ProfileFile: *admissionProfileFile, ServiceRoot: *serviceRoot, Catalog: catalog, ParallelRuns: *parallelRuns, Wall: wall,
		})
		if err != nil {
			fmt.Fprintln(stderr, "load run admission configuration")
			return 1
		}
		defer admissions.Close()
		admissionQueue = admissions
		if wall != nil {
			if wallErr := admissions.BuildWallStatus(context.Background()); wallErr != nil {
				fmt.Fprintf(stderr, "abcp build wall ready=false reason=%q\n", wallErr.Error())
			} else {
				fmt.Fprintf(stderr, "abcp build wall ready=true kind=%s bwrap=%q wall_file_sha256=%s\n", runctl.BuildIsolationKindV1, wall.Version(), wall.SHA256())
			}
		}
	}
	localReadService, err := readmodel.New(catalog, cursors)
	if err != nil {
		fmt.Fprintln(stderr, "construct authoritative read service")
		return 1
	}
	readService, err := actioncontrol.NewGuardedReadModel(*serviceRoot, localReadService)
	if err != nil {
		fmt.Fprintln(stderr, "construct authoritative read service")
		return 1
	}
	defer readService.Close()
	timelineService, err := timeline.New(readService, catalog, cursors)
	if err != nil {
		fmt.Fprintln(stderr, "construct timeline service")
		return 1
	}
	journal, err := actioncontrol.Open(*serviceRoot)
	if err != nil {
		fmt.Fprintf(stderr, "open service action journal safely: %v\n", err)
		return 1
	}
	defer journal.Close()
	actions, err := actionapi.NewController(actionapi.ControllerConfig{
		Catalog: catalog, ReadModel: readService, Journal: journal, Authority: authorityMatcher,
		// A "proceed" human decision re-launches the paused run from its durable
		// admission binding. A nil admissions controller simply records.
		ResumeHook: func(ctx context.Context, runID, decisionRequestID string) error {
			if admissions == nil {
				return nil
			}
			return admissions.ResumeRun(ctx, runID)
		},
	})
	if err != nil {
		fmt.Fprintln(stderr, "construct governed action controller")
		return 1
	}
	defer actions.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	activityService, err := activity.New(ctx, *serviceRoot, catalog, readService, cursors)
	if err != nil {
		fmt.Fprintln(stderr, "construct activity extension")
		return 1
	}
	defer activityService.Close()
	evictions, err := eviction.OpenStore(*serviceRoot)
	if err != nil {
		fmt.Fprintln(stderr, "open worktree eviction store safely")
		return 1
	}
	activityService.SetEvictions(evictions.Fact)
	// A run whose provider proofs relocate-provider-proofs translated records a later provider-integrity failure as a
	// marker of its own (docs/plans/relocate-provider-proofs.md); a relocation ledger that does not check counts every run
	// so. No ABCP runs while the ledger changes, so it is read once here.
	translated, err := relocation.TranslatedRuns(*serviceRoot)
	if err != nil {
		fmt.Fprintln(stderr, "abcp relocation ledger does not check: every provider-integrity failure is recorded as after a translation")
	}
	activityService.SetTranslatedRuns(translated)
	forgets, err := eviction.OpenForgetStore(*serviceRoot)
	if err != nil {
		fmt.Fprintln(stderr, "open run forget store safely")
		return 1
	}
	// One line per preview profile whose proof failed at start, saying which step and how long it took.
	previewOptions := []preview.Option{preview.WithProofLog(stderr)}
	if *appRelayURL != "" || *appRelayTokenFile != "" {
		token, tokenErr := serviceapi.ReadProtectedToken(*appRelayTokenFile)
		relay := preview.AppRelay{URL: *appRelayURL, Token: token}
		if tokenErr != nil || !relay.Valid() {
			fmt.Fprintln(stderr, "app relay: needs a loopback http origin and a protected token file")
			return 1
		}
		previewOptions = append(previewOptions, preview.WithAppRelay(relay))
	}
	previewService, err := preview.New(ctx, *serviceRoot, *previewProfileFile, catalog, activityService, evictions, previewOptions...)
	if err != nil {
		fmt.Fprintln(stderr, "construct preview extension")
		return 1
	}
	defer previewService.Close()
	// An app's kept Try it data goes after 90 days without a Try it of it (the owner, 2026-10-26): a first sweep after 15
	// minutes, then every 6 hours, one line each.
	previewService.SweepKeptDataEvery(preview.KeptDataIdle, 15*time.Minute, 6*time.Hour, func(format string, args ...any) {
		fmt.Fprintf(stderr, format+"\n", args...)
	})
	// One line per preview profile, so a profile whose startup probe failed shows in the log, not only as refused previews.
	availability := previewService.ProfileAvailability()
	profileIDs := make([]string, 0, len(availability))
	for id := range availability {
		profileIDs = append(profileIDs, id)
	}
	sort.Strings(profileIDs)
	for _, id := range profileIDs {
		fmt.Fprintf(stderr, "abcp preview profile id=%s available=%t\n", id, availability[id])
	}
	// Hosted instances (B9.2.1) run on the preview runtime after its restart cleanup, and stop before it closes.
	// Without them the rest of the service still runs, and the hosted API answers that the capability is missing.
	var hosting serviceapi.HostingController
	if h, err := preview.NewHosting(ctx, previewService); err != nil {
		fmt.Fprintln(stderr, "hosted instances unavailable")
	} else {
		defer h.Close()
		// Read afresh at each backup; one that cannot be read copies nothing and never stops a backup.
		h.SetOffsiteFile(*hostedOffsiteFile)
		h.SetMaxRunning(*hostedMaxRunning)
		h.SetLog(stderr)
		fmt.Fprintf(stderr, "abcp hosted instances limit=%d\n", *hostedMaxRunning)
		hosting = h
	}
	// The sweeper also serves product-requested releases, so it exists even when
	// periodic eviction is disabled.
	sweeper := &eviction.Sweeper{
		Policy: eviction.Policy{Idle: *evictionIdle, MaxAge: *evictionMaxAge, QuotaBytes: *evictionQuota},
		Store:  evictions, Runs: catalog, Binder: activity.Resolver{Root: *serviceRoot, Catalog: catalog},
		States: readService, Activity: activityService, Previews: previewService,
		Forgets: forgets, Ledgers: readService,
		Now: time.Now, Started: time.Now(), Log: stderr,
	}
	if *evictionInterval > 0 {
		go sweeper.Run(ctx, *evictionInterval)
	}
	nightly.Finished = sweeper.RunFinished
	// The nightly clean-up (Repo C APP_DELETION.md §4, decision 11): git gc of the product repositories named, and engine
	// session logs older than 30 days in the session folders named. Nothing is named by default.
	if nightly.Enabled() {
		fmt.Fprintf(stderr, "abcp nightly clean-up at=%s UTC repositories=%d session-folders=%d lane-session-folders=%d\n", *nightlyAt, len(gcRepositories), len(sessionLogs), len(laneSessionLogs))
		go nightly.Run(ctx)
	}
	// Account lanes (docs/plans/account-lanes.md): without the file the routes say they are unsupported. A signed-in Claude
	// lane answers an administrator's own app one question at a time (docs/plans/account-lane-ask.md).
	var accountLanes serviceapi.AccountLaneController
	var accountLaneNames []string
	if *accountLanesFile != "" {
		file, err := accountlane.ReadFile(*accountLanesFile)
		if err != nil {
			fmt.Fprintln(stderr, "load account lanes configuration:", err)
			return 1
		}
		for _, lane := range file.Lanes {
			accountLaneNames = append(accountLaneNames, lane.Lane)
		}
		manager, err := accountlane.New(file, accountlane.CodexDeviceLogin, time.Now,
			accountlane.WithAsk(accountlane.AskConfig{Model: *accountLaneAskModel, Timeout: *accountLaneAskTimeout}))
		if err != nil {
			fmt.Fprintln(stderr, "load account lanes configuration:", err)
			return 1
		}
		defer manager.Close()
		accountLanes = manager
	}
	// Remote targets (docs/plans/remote-targets.md): without the folder the routes say they are unsupported.
	// The same folder keeps their releases, plans and operations (BF-14.2a); the targets' Node apps are
	// backed up and their backups checked every night at 02:30 India time (docs/plans/remote-restore.md).
	var targets serviceapi.TargetController
	var deployments serviceapi.DeploymentController
	var targetManager *remotetarget.Manager
	if *targetsDir != "" {
		manager, err := remotetarget.New(*targetsDir, time.Now)
		if err != nil {
			fmt.Fprintln(stderr, "load remote targets:", err)
			return 1
		}
		if err := manager.SetRelayHost(*siteRelayHost); err != nil {
			fmt.Fprintln(stderr, "site relay host: not a host name")
			return 1
		}
		// The hosted backups' key also signs the upload addresses of servers bought for people (Repo C BF-14.4d d1).
		manager.SetUploadsFile(*hostedOffsiteFile)
		// Each bought server's copies go to its region's legal area's bucket, and nowhere else (docs/plans/server-backups-areas.md).
		manager.SetAreasFile(*serverBackupsFile)
		fmt.Fprintf(stderr, "abcp server backups areas=%s\n", manager.AreasWithBuckets())
		targets, deployments, targetManager = manager, manager, manager
		go manager.Nightly(ctx)
	}
	// App health (Repo C BF-07e, docs/plans/app-health-events.md): share links and apps on servers that stop answering
	// for ten minutes, and answer again, as events Repo C reads. Without the watch the route says it is unsupported.
	var appHealth serviceapi.AppHealthFeed
	if watch, err := appwatch.Open(filepath.Join(*serviceRoot, "appwatch"), time.Now); err != nil {
		fmt.Fprintln(stderr, "app health watch unavailable")
	} else {
		var sources []appwatch.Source
		if h, ok := hosting.(*preview.Hosting); ok {
			sources = append(sources, appwatch.Source{Kind: appwatch.KindHosted, Every: 30 * time.Second, Look: h.HealthObservations})
		}
		if targetManager != nil {
			sources = append(sources, appwatch.Source{Kind: appwatch.KindSite, Every: 2 * time.Minute, Look: targetManager.HealthObservations})
		}
		go watch.Run(ctx, sources...)
		appHealth = watch
	}
	// Stack jobs (docs/plans/stack-jobs.md) run on the preview runtime's sandbox; without all three settings, or with a
	// profile file that does not check, the route says they are not configured and the rest of the service runs.
	var stackJobs serviceapi.StackJobController
	if *stackProfilesFile != "" || *stackSourceRoot != "" || *stackRoot != "" {
		profiles, err := stackjob.LoadProfiles(*stackProfilesFile)
		if err != nil {
			fmt.Fprintln(stderr, "stack jobs unavailable: their profiles do not check")
		} else if manager, err := stackjob.New(*stackRoot, *stackSourceRoot, profiles, stackjob.PreviewSandbox{Service: previewService}, time.Now); err != nil {
			fmt.Fprintln(stderr, "stack jobs unavailable")
		} else {
			defer manager.Close()
			stackJobs = manager
			fmt.Fprintf(stderr, "abcp stack jobs profiles=%d\n", len(profiles.Profiles))
			if *stackOSVRoot != "" {
				if manager.EnableScans(*stackOSVRoot) != nil {
					fmt.Fprintln(stderr, "stack scans unavailable: the vulnerability data's folder does not check")
				} else {
					fmt.Fprintln(stderr, "abcp stack scans ready")
				}
			}
		}
	}
	// Change jobs (docs/plans/change-jobs.md) need the stack profiles too; without all their settings, or with one that does
	// not check, the route says they are not configured and the rest of the service runs.
	var changeJobs serviceapi.ChangeJobController
	// The change engine's lane, which takes a key once --lane-key-engine-lanes names it (docs/plans/lane-keys.md).
	var changeLane lanekey.ChangeLane
	if *changeRoot != "" || *changeSourceRoot != "" || *changeEngineFile != "" {
		profiles, profilesErr := stackjob.LoadProfiles(*stackProfilesFile)
		engine, engineErr := stackjob.LoadEngine(*changeEngineFile)
		self, selfErr := os.Executable()
		if engineErr == nil {
			changeLane = lanekey.ChangeLane{Name: engine.LaneName, LaneFile: engine.LaneFile}
		}
		switch {
		case profilesErr != nil:
			fmt.Fprintln(stderr, "change jobs unavailable: the stack profiles do not check")
		case engineErr != nil:
			fmt.Fprintln(stderr, "change jobs unavailable: the engine file does not check")
		case selfErr != nil:
			fmt.Fprintln(stderr, "change jobs unavailable")
		default:
			if manager, err := stackjob.NewChangeManager(*changeRoot, *changeSourceRoot, self, profiles, stackjob.PreviewSandbox{Service: previewService}, engine, time.Now); err != nil {
				fmt.Fprintln(stderr, "change jobs unavailable")
			} else {
				defer manager.Close()
				changeJobs = manager
				fmt.Fprintln(stderr, "abcp change jobs ready")
			}
		}
	}
	// Lane keys (docs/plans/lane-keys.md; Repo C BUILD_ENGINE_RULES.md §9, slice 5): the key lanes the admission profiles
	// name take a key from Repo C, written to the key file their builds read when they start. Without the profile file,
	// or with lanes that do not check, the routes say they are unsupported and the rest of the service runs.
	// The engine lanes named by --lane-key-engine-lanes take a key too (their API-key setting), the change engine's lane
	// among them once named; an account lane never does.
	var laneKeys serviceapi.LaneKeyController
	if admissions != nil {
		engineLanes, err := lanekey.EngineLaneNames(*laneKeyEngineLanes, accountLaneNames)
		if err != nil {
			fmt.Fprintf(stderr, "abcp lane keys ready=false reason=%q\n", err.Error())
		} else if lanes, err := lanekey.LoadWithChange(*admissionProfileFile, changeLane, engineLanes...); err != nil {
			fmt.Fprintf(stderr, "abcp lane keys ready=false reason=%q\n", err.Error())
		} else if manager, err := lanekey.New(lanes, stderr, time.Now); err != nil {
			fmt.Fprintf(stderr, "abcp lane keys ready=false reason=%q\n", err.Error())
		} else {
			names := strings.Join(manager.Names(), ",")
			if names == "" {
				names = "none"
			}
			fmt.Fprintf(stderr, "abcp lane keys ready=true lanes=%s engine-lanes=%d other-lanes=%d\n", names, len(lanes.Engine), len(lanes.Other))
			laneKeys = manager
		}
	}
	// Only a controller with its profiles answers GET /v1/engines; without one the route says it is unsupported.
	var engines serviceapi.EngineCatalog
	var buildIsolation serviceapi.BuildIsolationReporter
	if admissions != nil {
		engines, buildIsolation = admissions, admissions
	}
	// GET /v1/capacity (docs/plans/capacity-read.md): run slots taken and builds waiting, for a gauge. Only a controller
	// that launches builds answers it; without one the route says it is unsupported. Nothing here runs Git: a
	// repository's slots are found at the first count, and until they are the route answers 503.
	// The builder pool (docs/plans/builder-pool-protocol.md): without --builder-pool-file nothing of it starts. It
	// starts before the capacity read, which counts its builders and the builds waiting for one.
	var pool *builderpool.Server
	if *builderPoolFile != "" {
		if pool = startBuilderPool(ctx, *builderPoolFile, *serviceRoot, wall, admissions, accountLaneNames, catalog, stderr); pool != nil {
			defer pool.Close()
		}
	}
	// What launches runs starts only now, after the pool, which gives every run launched its dispatch socket (Stream B's
	// review of PR 3: a run launched at a restart before it was set never asked serve for a builder):
	// - R7: admissions a profile queued are launched once their passing cause clears (docs/plans/build-recovery.md §6.3);
	// - R6's resume (§6.2): at start and every 5 minutes, a registered run whose builder was interrupted and whose owner is
	//   gone is launched once more, as abcp run --resume-interrupted.
	if admissions != nil {
		startLaunchers(ctx, admissions.RunQueue, admissions.Resumer(interruptedRuns{catalog: catalog, states: readService}, stderr).Run)
	}
	var capacityReader serviceapi.CapacityReader
	if admissions != nil {
		if reader, err := newCapacity(*parallelRuns, admissions.Repositories(), catalog, cursors, admissions, pool); err != nil {
			fmt.Fprintf(stderr, "abcp capacity read ready=false reason=%q\n", err.Error())
		} else {
			capacityReader = reader
		}
	}
	server, err := serviceapi.NewServer(serviceapi.ServerConfig{
		RequestLog:    stderr,
		Activity:      activityService,
		Preview:       previewService,
		Worktrees:     eviction.API{Sweeper: sweeper},
		Forget:        eviction.API{Sweeper: sweeper},
		Hosting:       hosting,
		Authenticator: authenticator, Authority: authorityMatcher, Catalog: catalog, CursorSigner: cursors,
		RunProjections: readService, Events: readService, Timeline: timelineService, Evidence: timelineService, Failures: timelineService, Actions: actions,
		RunAdmission: admissions, DevelopmentRunAdmission: admissions, AdmissionQueue: admissionQueue, Engines: engines, AccountLanes: accountLanes, LaneKeys: laneKeys, Targets: targets,
		Deployments: deployments, AppHealth: appHealth, StackJobs: stackJobs, ChangeJobs: changeJobs,
		BuildIsolation: buildIsolation, Capacity: capacityReader,
	})
	if err != nil {
		fmt.Fprintln(stderr, "construct service API")
		return 1
	}

	if err := server.ListenAndServe(ctx, *listen); err != nil {
		fmt.Fprintln(stderr, "serve loopback API")
		return 1
	}
	return 0
}

func canonicalLedgerDestination(path, evidenceRoot string) (string, error) {
	canonical, err := canonicalFuturePath(path)
	if err != nil {
		return "", fmt.Errorf("resolve ledger path: %w", err)
	}
	evidenceRoot, err = canonicalFuturePath(evidenceRoot)
	if err != nil {
		return "", fmt.Errorf("canonicalize evidence root: %w", err)
	}
	relative, err := filepath.Rel(evidenceRoot, canonical)
	if err != nil {
		return "", fmt.Errorf("compare ledger and evidence paths: %w", err)
	}
	if relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", errors.New("ledger path must be outside the evidence root")
	}
	return canonical, nil
}

func canonicalFuturePath(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return resolveFuturePath(filepath.Clean(absolute), 0)
}

func resolveFuturePath(path string, symlinkDepth int) (string, error) {
	if symlinkDepth > 255 {
		return "", errors.New("too many symlinks while resolving path")
	}
	volume := filepath.VolumeName(path)
	root := volume + string(filepath.Separator)
	relative := strings.TrimPrefix(path, root)
	components := strings.Split(relative, string(filepath.Separator))
	cursor := root
	for index, component := range components {
		if component == "" {
			continue
		}
		candidate := filepath.Join(cursor, component)
		info, err := os.Lstat(candidate)
		if errors.Is(err, os.ErrNotExist) {
			return filepath.Join(append([]string{candidate}, components[index+1:]...)...), nil
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			cursor = candidate
			continue
		}
		target, err := os.Readlink(candidate)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(cursor, target)
		}
		return resolveFuturePath(filepath.Join(append([]string{target}, components[index+1:]...)...), symlinkDepth+1)
	}
	return filepath.Clean(cursor), nil
}

func loadManifest(path string) (authority.Manifest, error) {
	file, err := os.Open(path)
	if err != nil {
		return authority.Manifest{}, fmt.Errorf("open manifest: %w", err)
	}
	defer file.Close()

	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	var manifest authority.Manifest
	if err := decoder.Decode(&manifest); err != nil {
		return authority.Manifest{}, fmt.Errorf("decode manifest: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return authority.Manifest{}, fmt.Errorf("decode manifest: multiple JSON values")
		}
		return authority.Manifest{}, fmt.Errorf("decode manifest: %w", err)
	}
	return manifest, nil
}

func usage(writer io.Writer) {
	fmt.Fprintln(writer, "usage: abcp <version|validate-transition|context-build|context-verify|governance-*-validate|governance-lease-issue|run|serve|builder|build-wall-probe|lane-keys|recovery-inspect|recovery-resume|relocate-manifest|relocate|provider-proof-sheet|relocate-provider-proofs>")
}

// stringList is a repeatable flag: --canary, --git-gc-repository, --session-logs-dir, --lane-session-logs-dir.
type stringList []string

func (c *stringList) String() string     { return strings.Join(*c, ",") }
func (c *stringList) Set(v string) error { *c = append(*c, v); return nil }

// buildWallProbeCommand loads a wall file and runs its start probe once, as abcp serve does at start, so a wall file can
// be checked on the host before a restart (Repo C design note BUILD_ISOLATION.md, phase 1). It starts no build.
func buildWallProbeCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("build-wall-probe", flag.ContinueOnError)
	flags.SetOutput(stderr)
	wallFile := flags.String("build-wall-file", "", "protected build wall file")
	var canaries stringList
	flags.Var(&canaries, "canary", "a further path the probe must not find inside the wall (repeatable)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 || *wallFile == "" {
		fmt.Fprintln(stderr, "usage: abcp build-wall-probe --build-wall-file <protected-file> [--canary <path>]...")
		return 2
	}
	wall, err := runctl.LoadBuildWall(*wallFile)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if err := wall.Probe(context.Background(), canaries); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintf(stdout, "build wall ready kind=%s bwrap=%q wall_file_sha256=%s\n", runctl.BuildIsolationKindV1, wall.Version(), wall.SHA256())
	return 0
}

// laneKeysCommand reads the key lanes an admission profile file names, as abcp serve does at start, and each lane's key
// state as GET /v1/lanes answers it, so a profile file can be checked on the host before a restart
// (docs/plans/lane-keys.md). It prints no key and no fingerprint, and writes nothing.
func laneKeysCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("lane-keys", flag.ContinueOnError)
	flags.SetOutput(stderr)
	profileFile := flags.String("admission-profile-file", "", "protected run admission profile file")
	engineLaneList := flags.String("lane-key-engine-lanes", "", "comma-separated API-key engine lanes, as abcp serve takes them")
	accountLanesFile := flags.String("account-lanes-file", "", "protected account lanes file, as abcp serve takes it")
	changeEngineFile := flags.String("change-engine-file", "", "protected change engine file, as abcp serve takes it, for its lane")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 || *profileFile == "" {
		fmt.Fprintln(stderr, "usage: abcp lane-keys --admission-profile-file <protected-file> [--lane-key-engine-lanes <lanes> --account-lanes-file <protected-file> [--change-engine-file <protected-file>]]")
		return 2
	}
	var accountLaneNames []string
	if *accountLanesFile != "" {
		file, err := accountlane.ReadFile(*accountLanesFile)
		if err != nil {
			fmt.Fprintln(stderr, "load account lanes configuration:", err)
			return 1
		}
		for _, lane := range file.Lanes {
			accountLaneNames = append(accountLaneNames, lane.Lane)
		}
	}
	var changeLane lanekey.ChangeLane
	if *changeEngineFile != "" {
		engine, err := stackjob.LoadEngine(*changeEngineFile)
		if err != nil {
			fmt.Fprintln(stderr, "load change engine:", err)
			return 1
		}
		changeLane = lanekey.ChangeLane{Name: engine.LaneName, LaneFile: engine.LaneFile}
	}
	engineLanes, err := lanekey.EngineLaneNames(*engineLaneList, accountLaneNames)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	lanes, err := lanekey.LoadWithChange(*profileFile, changeLane, engineLanes...)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	manager, err := lanekey.New(lanes, io.Discard, time.Now)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	answer, _ := manager.Lanes(context.Background())
	for _, lane := range answer.Lanes {
		uses := ""
		if len(lane.Uses) > 0 {
			uses = " uses=" + strings.Join(lane.Uses, ",")
		}
		fmt.Fprintf(stdout, "lane %s kind=%s provider=%s state=%s profiles=%s%s\n", lane.Lane, lane.Kind, lane.Provider, lane.State, strings.Join(lane.Profiles, ","), uses)
	}
	fmt.Fprintf(stdout, "lane keys ready lanes=%d other-lanes=%s\n", len(answer.Lanes), strings.Join(lanes.Other, ","))
	return 0
}
