package run

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/gitexec"
)

// BuilderFolderSpec is what abcp builder makes a run's folder from (builder pool, docs/plans/builder-pool-protocol.md
// §4.3): the base bundle of the run's own repository, its branch and start commit, the digest of the start commit's
// history, the git identity, the run's branch the rewrite guard names, and the review base.
type BuilderFolderSpec struct {
	RunID, Folder       string
	Branch, RunBranch   string
	StartSHA            string
	HistorySHA256       string
	UserName, UserEmail string
	ReviewBase          string
	ReviewBaseAt        string
	// ResumeHead, for a dispatch that goes on with a run whose branch has come back already (builder pool PR 4), is the
	// run's branch: the bundle is that branch's (from the product repository), the run's repository is made with it at
	// ResumeHead and the start branch at StartSHA, and ResumeHistorySHA256 is its whole history's (HistorySetSHA256).
	ResumeHead          string
	ResumeHistorySHA256 string
}

// HistorySHA256 answers the digest of a history as `git rev-list` lists it, the same on df-live-1 and on a builder.
func HistorySHA256(revList string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(revList)))
	return hex.EncodeToString(sum[:])
}

// HistorySetSHA256 answers the digest of a history's commits in sorted order: a history of several tips (the start
// branch and the run's), whose listing order may differ between repositories walked from other tips, has one digest.
func HistorySetSHA256(revList string) string {
	lines := strings.Fields(revList)
	sort.Strings(lines)
	return HistorySHA256(strings.Join(lines, "\n"))
}

// MakeBuilderFolder makes a run's folder on a builder as prepareWalledRun and cloneRepository make it on df-live-1, from
// the bundle: the folder (0700, not there before), its repository through Git's transport (--no-local, so no object
// is borrowed) at the start commit with the start commit's history only and no remote, the git identity, the rewrite
// guard with its mark at the start commit, the review base, and home, tmp and engine-home (0700). Git runs here only
// on the repository fresh from the bundle.
func MakeBuilderFolder(ctx context.Context, spec BuilderFolderSpec, bundle string) error {
	if !canonicalWallPath(spec.Folder) || filepath.Base(spec.Folder) != spec.RunID {
		return fmt.Errorf("%w: the run folder %s is not the run's", ErrBuildWallPath, spec.Folder)
	}
	if !fullCommitSHA.MatchString(spec.StartSHA) || !guardedBranch.MatchString(spec.Branch) || strings.HasPrefix(spec.Branch, "-") {
		return fmt.Errorf("%w: the dispatch's branch or start commit", ErrBuildWallUnavailable)
	}
	resume := spec.ResumeHead != ""
	if resume && (!fullCommitSHA.MatchString(spec.ResumeHead) || !guardedBranch.MatchString(spec.RunBranch) || strings.HasPrefix(spec.RunBranch, "-") ||
		spec.RunBranch == spec.Branch) {
		return fmt.Errorf("%w: the dispatch's run branch or its head", ErrBuildWallUnavailable)
	}
	// A dispatch released while it prepares makes no folder.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: the dispatch ended before its folder was made: %v", ErrBuildWallUnavailable, err)
	}
	if err := os.Mkdir(spec.Folder, 0o700); err != nil {
		return fmt.Errorf("%w: make the run's folder: %v", ErrBuildWallUnavailable, err)
	}
	w := &walledRun{runID: spec.RunID, folder: spec.Folder, repository: filepath.Join(spec.Folder, "repo"), branch: spec.RunBranch, startSHA: spec.StartSHA}
	// A resumed run's bundle is its own branch's: it is cloned at its head, and the start branch then made at the start
	// commit and checked out, as the run's repository on df-live-1 has them.
	cloned, at := spec.Branch, spec.StartSHA
	if resume {
		cloned, at = spec.RunBranch, spec.ResumeHead
	}
	clone := exec.CommandContext(ctx, "git", "clone", "--quiet", "--no-local", "--no-hardlinks", "--no-tags",
		"--single-branch", "--branch", cloned, "--", bundle, w.repository)
	clone.Env = gitexec.Environment()
	if output, err := clone.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: make the run's repository from its bundle: %v: %s", ErrBuildWallUnavailable, err, bounded(output))
	}
	head, err := gitOutput(ctx, w.repository, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || head != at {
		return fmt.Errorf("%w: the run's repository starts at %q, not %s", ErrBuildWallUnavailable, head, at)
	}
	if resume {
		if _, err := gitOutput(ctx, w.repository, "checkout", "--quiet", "-b", spec.Branch, spec.StartSHA); err != nil {
			return fmt.Errorf("%w: make the start branch at the start commit: %v", ErrBuildWallUnavailable, err)
		}
		head, err := gitOutput(ctx, w.repository, "rev-parse", "--verify", "HEAD^{commit}")
		if err != nil || head != spec.StartSHA {
			return fmt.Errorf("%w: the run's repository is at %q, not the start commit %s", ErrBuildWallUnavailable, head, spec.StartSHA)
		}
	}
	if _, err := gitOutput(ctx, w.repository, "remote", "remove", "origin"); err != nil {
		return fmt.Errorf("%w: leave the run's repository without a remote: %v", ErrBuildWallUnavailable, err)
	}
	if _, err := os.Lstat(filepath.Join(w.repository, ".git", "objects", "info", "alternates")); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: the run's repository borrows objects", ErrBuildWallUnavailable)
	}
	own, err := gitOutput(ctx, w.repository, "rev-list", "--all")
	if err != nil {
		return fmt.Errorf("%w: list the run's repository: %v", ErrBuildWallUnavailable, err)
	}
	if resume {
		// The start commit's history, and nothing in all but it and the run's branch on it.
		start, err := gitOutput(ctx, w.repository, "rev-list", spec.StartSHA)
		if err != nil || HistorySHA256(start) != spec.HistorySHA256 || HistorySetSHA256(own) != spec.ResumeHistorySHA256 {
			return fmt.Errorf("%w: the run's repository holds another history than the start commit's and the run's branch", ErrBuildWallUnavailable)
		}
		if _, err := gitOutput(ctx, w.repository, "merge-base", "--is-ancestor", spec.StartSHA, spec.ResumeHead); err != nil {
			return fmt.Errorf("%w: the run's branch does not start at the start commit", ErrBuildWallUnavailable)
		}
	} else if HistorySHA256(own) != spec.HistorySHA256 {
		return fmt.Errorf("%w: the run's repository holds another history than the start commit's", ErrBuildWallUnavailable)
	}
	for key, value := range map[string]string{"user.name": spec.UserName, "user.email": spec.UserEmail} {
		if value == "" {
			continue
		}
		if _, err := gitOutput(ctx, w.repository, "config", "--local", key, value); err != nil {
			return fmt.Errorf("%w: set the run's %s: %v", ErrBuildWallUnavailable, key, err)
		}
	}
	if err := w.guardRewrites(); err != nil {
		return err
	}
	// What df-live-1 holds of the branch: the rewrite guard refuses dropping it.
	w.markBroughtBack(at)
	if spec.ReviewBase != "" {
		if !fullCommitSHA.MatchString(spec.ReviewBaseAt) {
			return fmt.Errorf("%w: the review base's commit", ErrBuildWallUnavailable)
		}
		if err := pointRunBranch(spec.Folder, spec.ReviewBase, spec.ReviewBaseAt); err != nil {
			return fmt.Errorf("%w: the review base: %v", ErrBuildWallUnavailable, err)
		}
	}
	for _, dir := range []string{"home", "tmp", "engine-home"} {
		if err := os.Mkdir(filepath.Join(spec.Folder, dir), 0o700); err != nil {
			return fmt.Errorf("%w: make %s: %v", ErrBuildWallUnavailable, dir, err)
		}
	}
	return nil
}

// MarkBuilderBroughtBack records, in the run's repository in folder on a builder, the last commit of its branch that
// abcp run applied on df-live-1, so the rewrite guard there refuses dropping it, as on df-live-1 (builder pool PR 3).
func MarkBuilderBroughtBack(folder, runBranch, sha string) {
	if !fullCommitSHA.MatchString(sha) {
		return
	}
	w := &walledRun{folder: folder, repository: filepath.Join(folder, "repo"), branch: runBranch}
	w.markBroughtBack(sha)
}

// PointBuilderReviewBase points the review base of the run's repository in folder at sha, as abcp run moved its own on
// df-live-1 (move_ref): the loose reference file is written without following a link and without running Git there.
func PointBuilderReviewBase(folder, name, sha string) error {
	return pointRunBranch(folder, name, sha)
}

// RealFolder reports whether path is a real folder: no link in its path.
func RealFolder(path string) error { return realDirectory(path) }
