package activity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/strictjson"
)

// A remote run's worktree (builder pool PR 3, docs/plans/builder-pool-protocol.md §5.3). The build's worktree is on
// its builder, so the collector cannot list or check it here. abcp builder runs the collector's own checks
// (resolveWorktree and checkpointClean, below) inside an observer wall there and sends the result with each fetch;
// abcp run writes it in the run's local folder (builderproto.WorktreeFileName). For a run whose attempt runs on a
// builder, the collector takes the worktree, its HEAD and whether it is clean from that report, and runs its ancestry
// checks on the product repository, where the branch is brought back. A worktree ABCP would check out itself in the
// mirror was rejected: it would always be clean, and so offer a checkpoint the build's own worktree never had.

// maxBuilderWorktreeBytes bounds a worktree report.
const maxBuilderWorktreeBytes = 64 << 10

// ReportWorktree answers the run's worktree as the collector's checks find it in the run's folder (folder, its
// repository folder/repo) for its branch, each Git read inside wall's observer wall: abcp builder's report.
func ReportWorktree(ctx context.Context, wall ObserverWall, folder, branch string) builderproto.WorktreeReport {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	scope := Scope{RunFolder: folder, RunRepository: filepath.Join(folder, "repo"), Branch: branch, observer: wall}
	report := builderproto.WorktreeReport{State: builderproto.WorktreeUnavailable, Listed: []string{}}
	text, err := scope.git(ctx, scope.RunRepository, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return report
	}
	for _, field := range strings.Split(text, "\x00") {
		if path, ok := strings.CutPrefix(field, "worktree "); ok && len(report.Listed) < builderproto.MaxListedWorktrees {
			report.Listed = append(report.Listed, path)
		}
	}
	if head, err := scope.git(ctx, scope.RunRepository, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch+"^{commit}"); err == nil && gitSHA.MatchString(head) {
		report.BranchHead = head
	}
	path, err := resolveWorktree(ctx, scope)
	switch {
	case errors.Is(err, errWorktreeMissing):
		report.State = builderproto.WorktreeMissing
		return report
	case errors.Is(err, ErrIntegrity):
		report.State = builderproto.WorktreeIntegrity
		return report
	case err != nil:
		return report
	}
	head, err := scope.git(ctx, path, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || !gitSHA.MatchString(head) {
		return report
	}
	report.State, report.Path, report.Branch, report.Head = builderproto.WorktreePresent, path, "refs/heads/"+branch, head
	report.Clean = checkpointClean(ctx, scope, path, head)
	return report
}

// builderWorktree answers a remote run's worktree report, and whether the run has one: only a run whose attempt runs
// on a builder (OnBuilder) has, since a local build could write that file in its own folder. Before the first fetch
// it has no file yet: its worktree is missing, as a local run's is before Ralphex makes it. A report that does not read
// or check is ErrIntegrity.
func (s Scope) builderWorktree() (builderproto.WorktreeReport, bool, error) {
	if !s.OnBuilder || s.RunFolder == "" || s.RunRepository == "" {
		return builderproto.WorktreeReport{}, false, nil
	}
	data, err := readFile(filepath.Join(s.RunFolder, builderproto.WorktreeFileName), maxBuilderWorktreeBytes, true)
	if errors.Is(err, os.ErrNotExist) {
		return builderproto.WorktreeReport{State: builderproto.WorktreeMissing, Listed: []string{}}, true, nil
	}
	if err != nil {
		return builderproto.WorktreeReport{}, true, atStep("builder-worktree-read", ErrIntegrity)
	}
	var file builderproto.WorktreeFileV1
	if strictjson.Decode(data, &file) != nil || file.Kind != builderproto.WorktreeFileKind || file.SchemaVersion != 1 || file.RunID != s.RunID {
		return builderproto.WorktreeReport{}, true, atStep("builder-worktree-decode", ErrIntegrity)
	}
	if err := CheckWorktreeReport(file.Worktree, s.RunRepository, s.Branch); err != nil {
		return builderproto.WorktreeReport{}, true, atStep("builder-worktree-check", ErrIntegrity)
	}
	return file.Worktree, true, nil
}

// CheckWorktreeReport checks a builder's report of the run whose repository is repository and whose branch is
// branch: a known state; a present worktree in the run's repository holding the branch at a commit; every listed
// worktree a clean path, at most MaxListedWorktrees; the branch's commit, when named, a commit ID.
func CheckWorktreeReport(report builderproto.WorktreeReport, repository, branch string) error {
	clean := func(path string) bool {
		return filepath.IsAbs(path) && filepath.Clean(path) == path && !strings.ContainsRune(path, 0)
	}
	switch report.State {
	case builderproto.WorktreePresent:
		if !clean(report.Path) || !inside(repository, report.Path) || report.Branch != "refs/heads/"+branch || !gitSHA.MatchString(report.Head) {
			return ErrIntegrity
		}
	case builderproto.WorktreeMissing, builderproto.WorktreeIntegrity, builderproto.WorktreeUnavailable:
		if report.Path != "" || report.Branch != "" || report.Head != "" || report.Clean {
			return ErrIntegrity
		}
	default:
		return ErrIntegrity
	}
	if len(report.Listed) > builderproto.MaxListedWorktrees || report.BranchHead != "" && !gitSHA.MatchString(report.BranchHead) {
		return ErrIntegrity
	}
	for _, path := range report.Listed {
		if !clean(path) {
			return ErrIntegrity
		}
	}
	return nil
}

// builderCheckpoint is checkpoint for a remote run: its worktree, HEAD and clean state from the builder's report, its
// ancestry checked on the product repository, and the report read again after, so a report written meanwhile cannot
// lend its checkpoint to the one sampled before it.
func builderCheckpoint(ctx context.Context, scope Scope, report builderproto.WorktreeReport, now time.Time) (Event, bool) {
	head := report.Head
	if report.State != builderproto.WorktreePresent || report.Path != scope.Worktree || !gitSHA.MatchString(head) || head == scope.Base || !report.Clean {
		return Event{}, false
	}
	if _, err := git(ctx, scope.Repository, "merge-base", "--is-ancestor", scope.Base, head); err != nil {
		return Event{}, false
	}
	if _, err := git(ctx, scope.Repository, "merge-base", "--is-ancestor", head, "refs/heads/"+scope.Branch); err != nil {
		return Event{}, false
	}
	again, ok, err := scope.builderWorktree()
	if err != nil || !ok || again.State != report.State || again.Path != report.Path || again.Head != head || !again.Clean {
		return Event{}, false
	}
	e := baseEvent(scope.RunID, now)
	e.AuthorityLevel, e.Category, e.Status, e.Title = "ABCP_STATE", "CHECKPOINT", "AVAILABLE", "Source checkpoint available"
	e.SourceKind, e.SourceDigest = "ABCP_CHECKPOINT_OBSERVER", identity(scope.RunID, head)
	e.CheckpointSHA, e.CheckpointClean = head, true
	e.ActivityID = identity(scope.RunID, "checkpoint", head)
	return e, true
}

// attemptOnBuilder reports whether the run's last EXECUTION_STARTING, in its ledger, names runs_on builder: its
// current attempt runs on a builder. A ledger that does not read answers false, so the run's own folder is read as a
// local run's.
func attemptOnBuilder(ledgerPath string) bool {
	data, err := readFile(ledgerPath, MaxBytes, false)
	if err != nil {
		return false
	}
	onBuilder := false
	for _, line := range bytes.Split(data, []byte("\n")) {
		if !bytes.Contains(line, []byte(`"EXECUTION_STARTING"`)) {
			continue
		}
		var event struct {
			StateTo string `json:"state_to"`
			Payload struct {
				Isolation struct {
					RunsOn struct {
						Kind string `json:"kind"`
					} `json:"runs_on"`
				} `json:"isolation"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &event) != nil || event.StateTo != "EXECUTION_STARTING" {
			continue
		}
		onBuilder = event.Payload.Isolation.RunsOn.Kind == "builder"
	}
	return onBuilder
}
