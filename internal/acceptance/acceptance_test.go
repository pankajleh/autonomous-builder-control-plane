package acceptance_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/acceptance"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/authority"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/evidence"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/ledger"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/ralphex"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/supervisor"
)

func TestExecutorPassesAllRequiredCommandsAndCapturesEvidence(t *testing.T) {
	repository := newGitRepository(t)

	commands := []authority.AcceptanceCommand{
		{
			Name:     "unit tests",
			Class:    "unit",
			Required: true,
			Timeout:  "5s",
			Argv:     helperArgv("pass", "unit output"),
		},
		{
			Name:     "smoke test",
			Class:    "smoke",
			Required: true,
			Timeout:  "5s",
			Argv:     helperArgv("pass", "smoke output"),
		},
	}
	governed := newAuthority(t, repository, commands)
	store := newEvidenceStore(t)
	t.Setenv("GO_WANT_ACCEPTANCE_HELPER", "1")

	target := acceptanceTarget(t, repository)
	result, err := acceptance.New(supervisor.New(), store).Run(context.Background(), governed, target)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status() != acceptance.StatusPass || !result.Passed() {
		t.Fatalf("acceptance result = %s (%s), want PASS", result.Status(), result.FailureReason())
	}

	records := result.Commands()
	if len(records) != len(commands) {
		t.Fatalf("command records = %d, want %d", len(records), len(commands))
	}
	for index, record := range records {
		if record.Index != index+1 || record.Name != commands[index].Name || record.Class != commands[index].Class ||
			!record.Required || record.PolicyVersion != "acceptance-policy-v1" || record.EnvironmentPolicy != acceptance.EnvironmentPolicy {
			t.Fatalf("command %d metadata = %#v", index+1, record)
		}
		if record.Process.Outcome != supervisor.OutcomeSucceeded || record.Process.ExitCode != 0 {
			t.Fatalf("command %d process = %#v, want success", index+1, record.Process)
		}
		if record.Process.Timeout != 5*time.Second {
			t.Fatalf("command %d timeout = %s, want 5s", index+1, record.Process.Timeout)
		}
		if !reflect.DeepEqual(record.Process.Argv, commands[index].Argv) || record.Process.Cwd != repository {
			t.Fatalf("command %d identity = %#v in %q", index+1, record.Process.Argv, record.Process.Cwd)
		}
		assertEvidenceContains(t, record.Process.StdoutRef.URI, commands[index].Argv[len(commands[index].Argv)-1]+"\n")
		assertMetadata(t, record.MetadataRef.URI, commands[index].Class, "acceptance-policy-v1")
	}

	gitEvidence, ok := result.FinalGit()
	if !ok {
		t.Fatal("final Git evidence was not captured")
	}
	if gitEvidence.HeadSHA != gitOutput(t, repository, "rev-parse", "HEAD") {
		t.Fatalf("final HEAD = %q, want repository HEAD", gitEvidence.HeadSHA)
	}
	if gitEvidence.Branch != target.Branch {
		t.Fatalf("final branch = %q, want %q", gitEvidence.Branch, target.Branch)
	}
	if gitEvidence.Dirty {
		t.Fatal("final Git status unexpectedly recorded a dirty checkout")
	}
	if !reflect.DeepEqual(gitEvidence.HeadProcess.Argv, []string{"git", "rev-parse", "--verify", "HEAD"}) {
		t.Fatalf("HEAD argv = %#v", gitEvidence.HeadProcess.Argv)
	}
	if !reflect.DeepEqual(gitEvidence.StatusProcess.Argv, []string{"git", "status", "--porcelain=v1", "--untracked-files=normal"}) {
		t.Fatalf("status argv = %#v", gitEvidence.StatusProcess.Argv)
	}
	if !reflect.DeepEqual(gitEvidence.BranchProcess.Argv, []string{"git", "show-ref", "--verify", "--hash", "refs/heads/" + target.Branch}) {
		t.Fatalf("branch argv = %#v", gitEvidence.BranchProcess.Argv)
	}
	assertEvidenceContains(t, gitEvidence.HeadProcess.StdoutRef.URI, gitEvidence.HeadSHA+"\n")
	assertEvidenceContains(t, gitEvidence.StatusProcess.StdoutRef.URI, "")
	assertMetadata(t, gitEvidence.MetadataRef.URI, "\"dirty\":false", "acceptance-policy-v1")
}

// R5: the second run on the same candidate writes its evidence beside the first run's, in the same store: every name
// carries "-again", and nothing of the first is replaced.
func TestASecondRunNamesItsEvidenceBesideTheFirst(t *testing.T) {
	repository := newGitRepository(t)
	commands := []authority.AcceptanceCommand{{Name: "unit tests", Class: "unit", Required: true, Timeout: "5s", Argv: helperArgv("pass", "unit output")}}
	governed := newAuthority(t, repository, commands)
	store := newEvidenceStore(t)
	t.Setenv("GO_WANT_ACCEPTANCE_HELPER", "1")
	target := acceptanceTarget(t, repository)
	executor := acceptance.New(supervisor.New(), store)
	first, err := executor.Run(context.Background(), governed, target)
	if err != nil || !first.Passed() {
		t.Fatal(err, first.FailureReason())
	}
	again, err := executor.Again().Run(context.Background(), governed, target)
	if err != nil || !again.Passed() {
		t.Fatalf("the second run on the same store: %v %s", err, again.FailureReason())
	}
	firstNames, againNames := map[string]bool{}, map[string]bool{}
	for _, ref := range first.EvidenceRefs() {
		firstNames[filepath.Base(ref.URI)] = true
	}
	for _, ref := range again.EvidenceRefs() {
		name := filepath.Base(ref.URI)
		if firstNames[name] || !strings.Contains(name, "-again.") {
			t.Fatalf("the second run's evidence %q is not named beside the first's", name)
		}
		againNames[name] = true
	}
	for _, name := range []string{"acceptance-command-001-stdout-again.log", "acceptance-command-001-again.json", "acceptance-final-git-again.json"} {
		if !againNames[name] {
			t.Fatalf("no %s among %v", name, againNames)
		}
	}
}

// placedRunner runs the commands here as a builder's lease runs them there (builder pool PR 5), keeping each command.
type placedRunner struct {
	folders map[string]string
	seen    []supervisor.Command
}

func (p *placedRunner) Run(ctx context.Context, command supervisor.Command) (supervisor.Result, error) {
	p.seen = append(p.seen, command)
	return supervisor.New().Run(ctx, command)
}

func (p *placedRunner) Folders() map[string]string { return p.folders }

func (p *placedRunner) RunsOn() map[string]any {
	return map[string]any{"kind": "builder", "instance_id": "i-0123456789abcdef0", "phase": "accept"}
}

// PR 5: an acceptance whose commands run on a builder gives them acceptance-env-v1 with the builder's own folders, its
// Git reads that TMPDIR too, and names the builder in each command's metadata; its evidence has a local acceptance's
// names. Run again here after its builder was lost, its evidence is named beside the builder's (-local) and names no
// builder. A placed runner without acceptance-env-v1's folders is refused.
func TestAnAcceptanceOnAnotherMachineUsesItsFoldersAndNamesItInEachCommand(t *testing.T) {
	repository := newGitRepository(t)
	t.Setenv("ABCP_TEST_SECRET", "must-not-reach-acceptance")
	commands := []authority.AcceptanceCommand{{Name: "unit tests", Class: "unit", Required: true, Timeout: "5s", Argv: helperArgv("pass", "placed output")}}
	governed := newAuthority(t, repository, commands)
	store := newEvidenceStore(t)
	root := t.TempDir()
	folders := map[string]string{}
	for _, key := range acceptance.EnvironmentFolders {
		folders[key] = filepath.Join(root, strings.ToLower(key))
	}
	runner := &placedRunner{folders: folders}
	target := acceptanceTarget(t, repository)
	placed, err := acceptance.New(runner, store).Run(context.Background(), governed, target)
	if err != nil || !placed.Passed() {
		t.Fatalf("a placed acceptance = %v %s", err, placed.FailureReason())
	}
	if len(runner.seen) != 4 {
		t.Fatalf("%d commands ran where the acceptance is placed, want the command and the three Git reads", len(runner.seen))
	}
	values := map[string]string{}
	for _, entry := range runner.seen[0].Env {
		key, value, _ := strings.Cut(entry, "=")
		if !acceptance.EnvironmentKey(key) {
			t.Fatalf("the command's environment holds %s", key)
		}
		values[key] = value
	}
	for key, folder := range folders {
		if values[key] != folder {
			t.Fatalf("the command's %s = %q, not the placed runner's %q", key, values[key], folder)
		}
	}
	if values[acceptance.BaseSHAKey] != governed.Repository().StartSHA {
		t.Fatalf("the base commit = %q", values[acceptance.BaseSHAKey])
	}
	for _, git := range runner.seen[1:] {
		if !containsEntry(git.Env, "TMPDIR="+folders["TMPDIR"]) || git.Cwd != repository {
			t.Fatalf("a Git read's environment = %q in %s", git.Env, git.Cwd)
		}
	}
	record := placed.Commands()[0]
	assertMetadata(t, record.MetadataRef.URI, `"runs_on":{"instance_id":"i-0123456789abcdef0","kind":"builder","phase":"accept"}`)
	names := map[string]bool{}
	for _, ref := range placed.EvidenceRefs() {
		names[filepath.Base(ref.URI)] = true
	}
	for _, name := range []string{"acceptance-command-001-stdout.log", "acceptance-command-001-stderr.log", "acceptance-command-001.json", "acceptance-final-git.json"} {
		if !names[name] {
			t.Fatalf("no %s among %v", name, names)
		}
	}
	gitMetadata, _ := placed.FinalGit()
	if data, _ := os.ReadFile(gitMetadata.MetadataRef.URI); strings.Contains(string(data), "runs_on") {
		t.Fatalf("the final Git metadata names a placement: %s", data)
	}

	// Run again here after the builder was lost: beside the builder's evidence, never over it.
	local, err := acceptance.New(runner, store).Local(supervisor.New()).Run(context.Background(), governed, target)
	if err != nil || !local.Passed() {
		t.Fatalf("the local run after a lost builder = %v %s", err, local.FailureReason())
	}
	if len(runner.seen) != 4 {
		t.Fatal("the local run ran on the placed runner")
	}
	for _, ref := range local.EvidenceRefs() {
		if name := filepath.Base(ref.URI); names[name] || !strings.Contains(name, "-local.") {
			t.Fatalf("the local run's evidence %q is not named beside the builder's", name)
		}
	}
	if data, _ := os.ReadFile(local.Commands()[0].MetadataRef.URI); strings.Contains(string(data), "runs_on") {
		t.Fatalf("the local run's metadata names a placement: %s", data)
	}
	again, err := acceptance.New(supervisor.New(), store).Again().Local(supervisor.New()).Run(context.Background(), governed, target)
	if err != nil || !again.Passed() || filepath.Base(again.Commands()[0].MetadataRef.URI) != "acceptance-command-001-again-local.json" {
		t.Fatalf("R5's second run here after a lost builder = %v %v", err, again.Commands())
	}

	delete(folders, "GOCACHE")
	if _, err := acceptance.New(&placedRunner{folders: folders}, newEvidenceStore(t)).Run(context.Background(), governed, target); err == nil {
		t.Fatal("a placed runner without acceptance-env-v1's folders ran the acceptance")
	}
}

func containsEntry(entries []string, want string) bool {
	for _, entry := range entries {
		if entry == want {
			return true
		}
	}
	return false
}

func TestExecutorRejectsDirtyCheckoutAfterCommands(t *testing.T) {
	repository := newGitRepository(t)
	commands := []authority.AcceptanceCommand{{
		Name: "mutating check", Required: true, Timeout: "5s", Argv: helperArgv("write", "plan.md"),
	}}
	governed := newAuthority(t, repository, commands)
	store := newEvidenceStore(t)

	result, err := acceptance.New(supervisor.New(), store).Run(context.Background(), governed, acceptanceTarget(t, repository))
	if err != nil {
		t.Fatal(err)
	}
	if result.Status() != acceptance.StatusFail || result.Passed() || !strings.Contains(result.FailureReason(), "dirty") {
		t.Fatalf("dirty acceptance result = %s, passed=%t, reason=%q", result.Status(), result.Passed(), result.FailureReason())
	}
	gitEvidence, ok := result.FinalGit()
	if !ok || !gitEvidence.Dirty {
		t.Fatalf("dirty final Git evidence = %#v, captured=%t", gitEvidence, ok)
	}
}

func TestExecutorUsesAllowlistedIsolatedEnvironment(t *testing.T) {
	repository := newGitRepository(t)
	t.Setenv("ABCP_TEST_SECRET", "must-not-reach-acceptance")
	commands := []authority.AcceptanceCommand{{
		Name: "environment check", Required: true, Timeout: "5s", Argv: helperArgv("environment"),
	}}
	governed := newAuthority(t, repository, commands)
	store := newEvidenceStore(t)

	result, err := acceptance.New(supervisor.New(), store).Run(context.Background(), governed, acceptanceTarget(t, repository))
	if err != nil {
		t.Fatal(err)
	}
	if !result.Passed() {
		t.Fatalf("isolated environment check failed: %s", result.FailureReason())
	}
	record := result.Commands()[0]
	if record.EnvironmentPolicy != acceptance.EnvironmentPolicy {
		t.Fatalf("environment policy = %q, want %q", record.EnvironmentPolicy, acceptance.EnvironmentPolicy)
	}
	assertMetadata(t, record.MetadataRef.URI, acceptance.EnvironmentPolicy)
}

func TestExecutorRejectsCandidateBranchMovedAwayFromTestedCommit(t *testing.T) {
	repository := newGitRepository(t)
	firstSHA := gitOutput(t, repository, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(repository, "second.txt"), []byte("second\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, repository, "add", "second.txt")
	commit := exec.Command("git", "-c", "user.name=Acceptance Test", "-c", "user.email=acceptance@example.invalid", "commit", "-qm", "second")
	commit.Dir = repository
	if output, err := commit.CombinedOutput(); err != nil {
		t.Fatalf("git commit failed: %v: %s", err, output)
	}
	testedSHA := gitOutput(t, repository, "rev-parse", "HEAD")
	branch := gitOutput(t, repository, "symbolic-ref", "--quiet", "--short", "HEAD")
	checkout := filepath.Join(t.TempDir(), "candidate")
	runGit(t, repository, "worktree", "add", "--detach", checkout, testedSHA)
	t.Cleanup(func() {
		command := exec.Command("git", "worktree", "remove", "--force", checkout)
		command.Dir = repository
		_ = command.Run()
	})

	commands := []authority.AcceptanceCommand{{
		Name: "move branch", Required: true, Timeout: "5s",
		Argv: []string{"git", "update-ref", "refs/heads/" + branch, firstSHA},
	}}
	governed := newAuthority(t, repository, commands)
	store := newEvidenceStore(t)
	result, err := acceptance.New(supervisor.New(), store).Run(context.Background(), governed, acceptance.Target{
		RepositoryPath: checkout,
		Branch:         branch,
		HeadSHA:        testedSHA,
	})
	if err == nil || !strings.Contains(err.Error(), "candidate branch") {
		t.Fatalf("expected moved-branch rejection, got %v", err)
	}
	if result.Passed() {
		t.Fatal("acceptance passed after candidate branch moved")
	}
}

func TestExecutorStopsAtFirstRequiredFailureAndCannotAcceptBranch(t *testing.T) {
	repository := newGitRepository(t)
	marker := filepath.Join(t.TempDir(), "second-command-ran")
	commands := []authority.AcceptanceCommand{
		{
			Name:     "failing test",
			Class:    "unit",
			Required: true,
			Timeout:  "5s",
			Argv:     helperArgv("fail"),
		},
		{
			Name:     "must not run",
			Class:    "smoke",
			Required: true,
			Timeout:  "5s",
			Argv:     helperArgv("mark", marker),
		},
	}
	governed := newAuthority(t, repository, commands)
	store := newEvidenceStore(t)
	t.Setenv("GO_WANT_ACCEPTANCE_HELPER", "1")

	result, err := acceptance.New(supervisor.New(), store).Run(context.Background(), governed, acceptanceTarget(t, repository))
	if err != nil {
		t.Fatal(err)
	}
	if result.Status() != acceptance.StatusFail || result.Passed() {
		t.Fatalf("acceptance result = %s, passed=%t; want FAIL", result.Status(), result.Passed())
	}
	if records := result.Commands(); len(records) != 1 || records[0].Process.ExitCode != 17 {
		t.Fatalf("executed command records = %#v, want only exit 17", records)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("second command ran or marker inspection failed: %v", err)
	}
	if _, ok := result.FinalGit(); ok {
		t.Fatal("final Git capture ran after a required command failure")
	}
	if _, err := os.Stat(filepath.Join(store.RunDir(), "acceptance-git-head-stdout.log")); !os.IsNotExist(err) {
		t.Fatalf("Git HEAD command ran after required failure: %v", err)
	}
}

func TestExecutorContinuesAfterOptionalFailure(t *testing.T) {
	repository := newGitRepository(t)
	marker := filepath.Join(t.TempDir(), "required-command-ran")
	commands := []authority.AcceptanceCommand{
		{Name: "advisory", Class: "static", Required: false, Timeout: "5s", Argv: helperArgv("fail")},
		{Name: "required", Class: "unit", Required: true, Timeout: "5s", Argv: helperArgv("mark", marker)},
	}
	governed := newAuthority(t, repository, commands)
	store := newEvidenceStore(t)
	t.Setenv("GO_WANT_ACCEPTANCE_HELPER", "1")

	result, err := acceptance.New(supervisor.New(), store).Run(context.Background(), governed, acceptanceTarget(t, repository))
	if err != nil {
		t.Fatal(err)
	}
	if !result.Passed() || result.Status() != acceptance.StatusPass {
		t.Fatalf("optional failure prevented acceptance: %s (%s)", result.Status(), result.FailureReason())
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("required command did not run after optional failure: %v", err)
	}
	if records := result.Commands(); len(records) != 2 || records[0].Process.ExitCode != 17 || records[1].Process.ExitCode != 0 {
		t.Fatalf("command outcomes = %#v", records)
	}
}

func TestExecutorAppliesGovernedCommandTimeout(t *testing.T) {
	repository := newGitRepository(t)
	commands := []authority.AcceptanceCommand{{
		Name: "bounded check", Required: true, Timeout: "50ms", Argv: helperArgv("wait"),
	}}
	governed := newAuthority(t, repository, commands)
	store := newEvidenceStore(t)
	t.Setenv("GO_WANT_ACCEPTANCE_HELPER", "1")

	result, err := acceptance.New(supervisor.New(), store).Run(context.Background(), governed, acceptanceTarget(t, repository))
	if err != nil {
		t.Fatal(err)
	}
	records := result.Commands()
	if result.Passed() || len(records) != 1 || records[0].Process.Outcome != supervisor.OutcomeTimedOut {
		t.Fatalf("timed acceptance result = %#v, records=%#v", result, records)
	}
}

func TestExecutorRejectsMissingDependencies(t *testing.T) {
	repository := newGitRepository(t)
	governed := newAuthority(t, repository, []authority.AcceptanceCommand{{Required: true, Timeout: "5s", Argv: helperArgv("pass", "ok")}})
	store := newEvidenceStore(t)

	target := acceptanceTarget(t, repository)
	if _, err := acceptance.New(nil, store).Run(context.Background(), governed, target); err == nil {
		t.Fatal("executor accepted a nil command runner")
	}
	if _, err := acceptance.New(supervisor.New(), nil).Run(context.Background(), governed, target); err == nil {
		t.Fatal("executor accepted a nil evidence writer")
	}
	if _, err := acceptance.New(supervisor.New(), store).Run(nil, governed, target); err == nil {
		t.Fatal("executor accepted a nil context")
	}
}

func TestExecutorPreservesProcessEvidenceWhenMetadataPublicationFails(t *testing.T) {
	repository := newGitRepository(t)
	governed := newAuthority(t, repository, []authority.AcceptanceCommand{{Required: true, Timeout: "5s", Argv: helperArgv("pass", "partial")}})
	store := newEvidenceStore(t)
	t.Setenv("GO_WANT_ACCEPTANCE_HELPER", "1")
	writer := failingArtifactWriter{delegate: store, failName: "acceptance-command-001.json"}

	result, err := acceptance.New(supervisor.New(), writer).Run(context.Background(), governed, acceptanceTarget(t, repository))
	if err == nil {
		t.Fatal("expected metadata publication failure")
	}
	refs := result.EvidenceRefs()
	if len(refs) != 2 {
		t.Fatalf("partial evidence refs = %#v, want stdout and stderr", refs)
	}
	for _, ref := range refs {
		if _, statErr := os.Stat(ref.URI); statErr != nil {
			t.Fatalf("partial evidence %q is unavailable: %v", ref.URI, statErr)
		}
	}
}

type failingArtifactWriter struct {
	delegate supervisor.ArtifactWriter
	failName string
}

func (w failingArtifactWriter) WriteBytes(name, kind string, data []byte) (ledger.EvidenceRef, error) {
	if name == w.failName {
		return ledger.EvidenceRef{}, errors.New("injected artifact failure")
	}
	return w.delegate.WriteBytes(name, kind, data)
}

func TestAcceptanceHelperProcess(t *testing.T) {
	separator := -1
	for index, argument := range os.Args {
		if argument == "--" {
			separator = index
			break
		}
	}
	if separator < 0 {
		return
	}
	if separator+1 >= len(os.Args) {
		os.Exit(90)
	}

	switch os.Args[separator+1] {
	case "pass":
		if separator+2 >= len(os.Args) {
			os.Exit(91)
		}
		fmt.Fprintln(os.Stdout, os.Args[separator+2])
		fmt.Fprintln(os.Stderr, "acceptance helper stderr")
		os.Exit(0)
	case "fail":
		fmt.Fprintln(os.Stdout, "output before failure")
		fmt.Fprintln(os.Stderr, "acceptance helper failure")
		os.Exit(17)
	case "mark":
		if separator+2 >= len(os.Args) {
			os.Exit(92)
		}
		if err := os.WriteFile(os.Args[separator+2], []byte("ran\n"), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(93)
		}
		os.Exit(0)
	case "wait":
		for {
			time.Sleep(time.Hour)
		}
	case "write":
		if separator+2 >= len(os.Args) {
			os.Exit(95)
		}
		if err := os.WriteFile(os.Args[separator+2], []byte("modified by acceptance\n"), 0o600); err != nil {
			os.Exit(96)
		}
		os.Exit(0)
	case "environment":
		if os.Getenv("ABCP_TEST_SECRET") != "" || os.Getenv("HOME") == "" || os.Getenv("GOCACHE") == "" {
			os.Exit(97)
		}
		os.Exit(0)
	default:
		os.Exit(94)
	}
}

func helperArgv(arguments ...string) []string {
	argv := []string{os.Args[0], "-test.run=^TestAcceptanceHelperProcess$", "--"}
	return append(argv, arguments...)
}

func newGitRepository(t *testing.T) string {
	t.Helper()
	repository := t.TempDir()
	planPath := filepath.Join(repository, "plan.md")
	if err := os.WriteFile(planPath, []byte("governed plan\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, repository, "init", "-q")
	runGit(t, repository, "remote", "add", "origin", "https://example.test/example/project.git")
	runGit(t, repository, "add", "plan.md")
	command := exec.Command("git", "-c", "user.name=Acceptance Test", "-c", "user.email=acceptance@example.invalid", "commit", "-qm", "initial")
	command.Dir = repository
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git commit failed: %v: %s", err, output)
	}
	return repository
}

func newAuthority(t *testing.T, repository string, commands []authority.AcceptanceCommand) authority.Authority {
	t.Helper()
	planPath := filepath.Join(repository, "plan.md")
	governed, err := authority.New(authority.Manifest{
		RunID: "acceptance-test",
		Repository: authority.RepositoryManifest{
			Path:          repository,
			Identity:      "example/project",
			Remotes:       map[string]string{"origin": "https://example.test/example/project.git"},
			DefaultBranch: gitOutput(t, repository, "symbolic-ref", "--quiet", "--short", "HEAD"),
			StartSHA:      gitOutput(t, repository, "rev-parse", "HEAD"),
		},
		Plan: authority.PlanManifest{
			Path:   planPath,
			SHA256: fileSHA256(t, planPath),
		},
		Ralphex: authority.RalphexManifest{
			BinaryPath:   os.Args[0],
			BinarySHA256: fileSHA256(t, os.Args[0]),
			Mode:         ralphex.ModeFull,
			Timeout:      "5s",
			WaitOnLimit:  "0s",
		},
		Acceptance:    commands,
		PolicyVersion: "acceptance-policy-v1",
	})
	if err != nil {
		t.Fatal(err)
	}
	return governed
}

func newEvidenceStore(t *testing.T) *evidence.Store {
	t.Helper()
	store, err := evidence.NewStore(t.TempDir(), "acceptance-test")
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func runGit(t *testing.T, repository string, arguments ...string) {
	t.Helper()
	command := exec.Command("git", arguments...)
	command.Dir = repository
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git %s failed: %v: %s", strings.Join(arguments, " "), err, output)
	}
}

func gitOutput(t *testing.T, repository string, arguments ...string) string {
	t.Helper()
	command := exec.Command("git", arguments...)
	command.Dir = repository
	output, err := command.Output()
	if err != nil {
		t.Fatalf("git %s failed: %v", strings.Join(arguments, " "), err)
	}
	return strings.TrimSpace(string(output))
}

func acceptanceTarget(t *testing.T, repository string) acceptance.Target {
	t.Helper()
	return acceptance.Target{
		RepositoryPath: repository,
		Branch:         gitOutput(t, repository, "symbolic-ref", "--quiet", "--short", "HEAD"),
		HeadSHA:        gitOutput(t, repository, "rev-parse", "--verify", "HEAD"),
	}
}

func fileSHA256(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func assertEvidenceContains(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != want {
		t.Fatalf("evidence %q = %q, want %q", path, data, want)
	}
}

func assertMetadata(t *testing.T, path string, values ...string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(data) {
		t.Fatalf("metadata %q is not valid JSON: %q", path, data)
	}
	for _, value := range values {
		if !strings.Contains(string(data), value) {
			t.Fatalf("metadata %q does not contain %q: %s", path, value, data)
		}
	}
}
