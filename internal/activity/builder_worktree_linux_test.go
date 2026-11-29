//go:build linux

package activity

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
)

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=T", "-c", "user.email=t@example.test"}, args...)...)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
	return strings.TrimSpace(string(output))
}

// remoteScope is a remote run's scope: its product repository with the branch brought back, its local folder with
// the builder's report in it, and its ledger saying its attempt runs on a builder.
func remoteScope(t *testing.T) (Scope, string, func(builderproto.WorktreeReport)) {
	t.Helper()
	root := t.TempDir()
	product := filepath.Join(root, "product")
	if err := os.MkdirAll(product, 0o700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, product, "init", "-q", "-b", "main")
	gitIn(t, product, "commit", "-q", "--allow-empty", "-m", "start")
	start := gitIn(t, product, "rev-parse", "HEAD")
	gitIn(t, product, "checkout", "-q", "-b", "abcp/run-remote")
	gitIn(t, product, "commit", "-q", "--allow-empty", "-m", "build: one")
	head := gitIn(t, product, "rev-parse", "HEAD")
	gitIn(t, product, "checkout", "-q", "main")
	folder := filepath.Join(root, "builds", "run-remote")
	if err := os.MkdirAll(filepath.Join(folder, "repo"), 0o700); err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(folder, "repo", ".ralphex", "worktrees", "abcp", "run-remote")
	write := func(report builderproto.WorktreeReport) {
		data, _ := json.Marshal(builderproto.WorktreeFileV1{Kind: builderproto.WorktreeFileKind, SchemaVersion: 1, RunID: "run-remote", Worktree: report})
		if err := os.WriteFile(filepath.Join(folder, builderproto.WorktreeFileName), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(builderproto.WorktreeReport{State: builderproto.WorktreePresent, Path: worktree, Branch: "refs/heads/abcp/run-remote", Head: head, Clean: true,
		Listed: []string{filepath.Join(folder, "repo"), worktree}, BranchHead: head})
	scope := Scope{RunID: "run-remote", Repository: product, RunFolder: folder, RunRepository: filepath.Join(folder, "repo"), Branch: "abcp/run-remote",
		Base: start, Worktree: worktree, OnBuilder: true}
	return scope, head, write
}

func TestTheCollectorTakesARemoteRunsWorktreeFromItsBuildersReport(t *testing.T) {
	scope, head, write := remoteScope(t)
	ctx := context.Background()
	if path, err := resolveWorktree(ctx, scope); err != nil || path != scope.Worktree {
		t.Fatalf("the worktree = %q %v", path, err)
	}
	event, ok := checkpoint(ctx, scope, time.Now())
	if !ok || event.CheckpointSHA != head || !event.CheckpointClean {
		t.Fatalf("the checkpoint = %+v %t", event, ok)
	}
	// Its ancestry is checked on the product repository: a head the branch there does not hold is no checkpoint.
	report := builderproto.WorktreeReport{State: builderproto.WorktreePresent, Path: scope.Worktree, Branch: "refs/heads/abcp/run-remote",
		Head: strings.Repeat("a", 40), Clean: true, Listed: []string{}}
	write(report)
	if _, ok := checkpoint(ctx, scope, time.Now()); ok {
		t.Fatal("a head not brought back was offered as a checkpoint")
	}
	// A worktree not clean at its head is no checkpoint either.
	report.Head, report.Clean = head, false
	write(report)
	if _, ok := checkpoint(ctx, scope, time.Now()); ok {
		t.Fatal("a worktree not clean was offered as a checkpoint")
	}
	// Missing on the builder: the worktree is missing here too, and off its branch when the bound path is still listed.
	write(builderproto.WorktreeReport{State: builderproto.WorktreeMissing, Listed: []string{scope.Worktree}, BranchHead: head})
	if _, err := resolveWorktree(ctx, scope); !errors.Is(err, errWorktreeMissing) {
		t.Fatalf("a missing worktree = %v", err)
	}
	if !worktreeOffBranch(ctx, scope, scope.Worktree) {
		t.Fatal("a listed worktree off its branch was not seen")
	}
	if kept, err := historyKept(ctx, scope, []string{head}); err != nil || !kept {
		t.Fatalf("history on the product repository = %t %v", kept, err)
	}
	// A report naming a worktree outside the run's repository breaks the binding.
	write(builderproto.WorktreeReport{State: builderproto.WorktreePresent, Path: "/elsewhere", Branch: "refs/heads/abcp/run-remote", Head: head, Clean: true, Listed: []string{}})
	if _, err := resolveWorktree(ctx, scope); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("a report outside the run's repository = %v", err)
	}
	// Before the first fetch there is no report: the worktree is missing.
	os.Remove(filepath.Join(scope.RunFolder, builderproto.WorktreeFileName))
	if _, err := resolveWorktree(ctx, scope); !errors.Is(err, errWorktreeMissing) {
		t.Fatalf("no report yet = %v", err)
	}
}

// A local build could write the report in its own folder: it is read only for a run whose attempt runs on a builder.
func TestALocalRunsFolderReportIsNeverRead(t *testing.T) {
	scope, _, _ := remoteScope(t)
	scope.OnBuilder = false
	if _, ok, err := scope.builderWorktree(); ok || err != nil {
		t.Fatalf("a local run's report was read: %t %v", ok, err)
	}
	ledger := filepath.Join(t.TempDir(), "events.jsonl")
	line := func(state string, runsOn string) string {
		payload := map[string]any{}
		if runsOn != "" {
			payload["isolation"] = map[string]any{"runs_on": map[string]any{"kind": runsOn}}
		}
		data, _ := json.Marshal(map[string]any{"state_to": state, "payload": payload})
		return string(data) + "\n"
	}
	write := func(lines ...string) {
		if err := os.WriteFile(ledger, []byte(strings.Join(lines, "")), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(line("RUN_CREATED", ""), line("EXECUTION_STARTING", "builder"), line("IMPLEMENTING", ""))
	if !attemptOnBuilder(ledger) {
		t.Fatal("a run on a builder was not seen")
	}
	// A later attempt here (a resume after a decision) reads its own folder again.
	write(line("EXECUTION_STARTING", "builder"), line("HUMAN_DECISION_REQUIRED", ""), line("EXECUTION_STARTING", ""))
	if attemptOnBuilder(ledger) {
		t.Fatal("a local attempt after a remote one was read as remote")
	}
	if attemptOnBuilder(filepath.Join(t.TempDir(), "missing.jsonl")) {
		t.Fatal("a ledger that does not read was read as remote")
	}
}
