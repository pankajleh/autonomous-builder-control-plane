package builder

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/activity"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
	runctl "github.com/pankajleh/autonomous-builder-control-plane/internal/run"
)

// Staged is a dispatch whose streams have all arrived, each checked against its end: where each one is. Attempt is 1
// for the dispatch, and R3's fresh attempt's number for an attempt (the folder is there: only the attempt's own files
// are made, and the wall built again).
type Staged struct {
	Spec    builderproto.Dispatch
	Attempt int
	Staging string
	Secrets string
	Bundle  string
	Files   map[string]string
	Reads   map[string]string
}

// Workspace makes a run's folder and its wall. WallWorkspace is the builder's; a test builder in one process (whose
// builds root is df-live-1's own) uses a double rooted in a temporary folder.
type Workspace interface {
	// Folder answers where the run's folder is made; it must not be there before.
	Folder(spec builderproto.Dispatch) string
	// Prepare makes the run's folder from the staged streams, builds the wall from the builder's own wall file and
	// starts it once, and answers the wall's arguments up to "--" and its evidence.
	Prepare(ctx context.Context, staged Staged) ([]string, map[string]any, error)
	// Command answers the command as it runs here; the wall's workspace runs it as it came.
	Command(spec builderproto.Dispatch, argv []string, cwd string, env []string) ([]string, string, []string)
	// Remove removes the run's folder.
	Remove(spec builderproto.Dispatch) error
	// Observer walls the builder's own reads of the run's folder (the worktree report's Git reads).
	Observer() activity.ObserverWall
	// AcceptFolder answers where an acceptance phase's folder is made (PR 5): beside the run's folder, never in it; it
	// must not be there before, and it goes with the run's folder.
	AcceptFolder(spec builderproto.Dispatch, phase string) string
	// AcceptWall builds the wall of an acceptance phase whose folder is made (its checkout, home and tmp in it) from the
	// builder's own wall file, starts it once, and answers its arguments up to "--" and its evidence.
	AcceptWall(ctx context.Context, folder string) ([]string, map[string]any, error)
}

// WallWorkspace makes the run's folder at its own path, <builds_root>/<run>, and walls the build with the builder's
// wall file: every path at the same target as on df-live-1, only the sources differ, and a build never sees a source.
type WallWorkspace struct {
	Wall *runctl.Wall
}

func (w WallWorkspace) Folder(spec builderproto.Dispatch) string { return spec.RunFolder }

func (w WallWorkspace) Prepare(ctx context.Context, staged Staged) ([]string, map[string]any, error) {
	spec := staged.Spec
	if err := PrepareFolder(ctx, spec.RunFolder, staged); err != nil {
		return nil, nil, err
	}
	mounts, err := StageMounts(staged)
	if err != nil {
		return nil, nil, err
	}
	args, err := w.Wall.Args(runctl.WallSpec{RunFolder: spec.RunFolder, Home: filepath.Join(spec.RunFolder, "home"), Tmp: filepath.Join(spec.RunFolder, "tmp"),
		Chdir: filepath.Join(spec.RunFolder, "repo"), ReadOnly: []string{spec.Ralphex.Path}, Mounts: mounts})
	if err != nil {
		return nil, nil, err
	}
	if err := w.Wall.Check(ctx, args); err != nil {
		return nil, nil, err
	}
	return args, w.Wall.Evidence(args), nil
}

func (w WallWorkspace) Command(_ builderproto.Dispatch, argv []string, cwd string, env []string) ([]string, string, []string) {
	return argv, cwd, env
}

func (w WallWorkspace) Observer() activity.ObserverWall { return w.Wall }

// PrepareFolder makes the run's folder for the dispatch (MakeFolder), or, for R3's fresh attempt, writes the attempt's
// plan copy in the folder that is there, new and never through a link.
func PrepareFolder(ctx context.Context, folder string, staged Staged) error {
	if staged.Attempt <= 1 {
		return MakeFolder(ctx, folder, staged)
	}
	spec := staged.Spec
	if err := runctl.RealFolder(filepath.Join(folder, "repo")); err != nil {
		return fmt.Errorf("%w: the run's repository: %v", runctl.ErrBuildWallUnavailable, err)
	}
	for _, file := range spec.Files {
		if file.Role != builderproto.RolePlanCopy {
			continue
		}
		rel, err := filepath.Rel(spec.RunFolder, file.Target)
		if err != nil {
			return err
		}
		if err := copyNew(staged.Files[file.ID], folder, rel); err != nil {
			return fmt.Errorf("%w: write the attempt's plan copy: %v", runctl.ErrBuildWallUnavailable, err)
		}
	}
	return nil
}

func (w WallWorkspace) Remove(spec builderproto.Dispatch) error {
	if filepath.Dir(spec.RunFolder) != w.Wall.BuildsRoot() {
		return errors.New("the run folder is not in the builds root")
	}
	return removeTree(spec.RunFolder)
}

// MakeFolder makes the run's folder at folder from the staged bundle (run.MakeBuilderFolder), then writes the plan
// copy, the engine's settings and, for a dispatch that goes on with the run (PR 4), its mirrored progress files in it,
// each new and never through a link.
func MakeFolder(ctx context.Context, folder string, staged Staged) error {
	spec := staged.Spec
	folderSpec := runctl.BuilderFolderSpec{RunID: spec.RunID, Folder: folder, Branch: spec.Repository.Branch, RunBranch: spec.Repository.RunBranch,
		StartSHA: spec.Repository.StartSHA, HistorySHA256: spec.Repository.HistorySHA256, UserName: spec.Repository.UserName, UserEmail: spec.Repository.UserEmail,
		ResumeHead: spec.Repository.ResumeHead, ResumeHistorySHA256: spec.Repository.ResumeHistorySHA256}
	if spec.ReviewBase != nil {
		folderSpec.ReviewBase, folderSpec.ReviewBaseAt = spec.ReviewBase.Branch, spec.ReviewBase.At
	}
	if err := runctl.MakeBuilderFolder(ctx, folderSpec, staged.Bundle); err != nil {
		return err
	}
	for _, file := range spec.Files {
		if file.Role != builderproto.RolePlanCopy && file.Role != builderproto.RoleEngineSettings && file.Role != builderproto.RoleProgress {
			continue
		}
		rel, err := filepath.Rel(spec.RunFolder, file.Target)
		if err != nil {
			return err
		}
		if err := copyNew(staged.Files[file.ID], folder, rel); err != nil {
			return fmt.Errorf("%w: write the run's %s: %v", runctl.ErrBuildWallUnavailable, file.Role, err)
		}
	}
	return nil
}

// StageMounts prepares what the wall shows besides the run's folder, in args's order on df-live-1: the plan and the
// capsule read-only, the app's read paths read-only (extracted from their streams), the sign-in writable from tmpfs,
// the session folder writable, Ralphex's settings folder writable and each of its files read-only over itself.
func StageMounts(staged Staged) ([]runctl.WallMount, error) {
	spec := staged.Spec
	var mounts []runctl.WallMount
	for _, file := range spec.Files {
		if file.Role == builderproto.RolePlan || file.Role == builderproto.RoleCapsule {
			mounts = append(mounts, runctl.WallMount{Source: staged.Files[file.ID], Target: file.Target})
		}
	}
	// An attempt shows what the dispatch showed (its read paths extracted once, its sign-in, its session folder) and
	// Ralphex's settings folder of its own, staged beside the first's.
	again := staged.Attempt > 1
	reads := filepath.Join(staged.Staging, "reads")
	if err := os.Mkdir(reads, 0o700); err != nil && !(again && errors.Is(err, os.ErrExist)) {
		return nil, err
	}
	for _, read := range spec.ReadPaths {
		tree := filepath.Join(reads, read.ID)
		if again {
			if err := runctl.RealFolder(tree); err != nil {
				return nil, err
			}
			mounts = append(mounts, runctl.WallMount{Source: tree, Target: read.Target})
			continue
		}
		if err := os.Mkdir(tree, 0o700); err != nil {
			return nil, err
		}
		stream, err := os.Open(staged.Reads[read.ID])
		if err != nil {
			return nil, err
		}
		_, err = builderproto.ExtractTree(stream, tree)
		stream.Close()
		if err != nil {
			return nil, fmt.Errorf("%w: the read path %s: %v", runctl.ErrBuildWallUnavailable, read.Target, err)
		}
		if err := os.Remove(staged.Reads[read.ID]); err != nil {
			return nil, err
		}
		mounts = append(mounts, runctl.WallMount{Source: tree, Target: read.Target})
	}
	if signIn := spec.SignIn; signIn != nil {
		path := filepath.Join(staged.Secrets, "auth.json")
		if err := writeNew(path, nil); err != nil && !(again && errors.Is(err, os.ErrExist)) {
			return nil, err
		}
		mounts = append(mounts, runctl.WallMount{Source: path, Target: signIn.Target, Writable: true})
	}
	folders := filepath.Join(staged.Staging, "folders")
	if err := os.Mkdir(folders, 0o700); err != nil && !(again && errors.Is(err, os.ErrExist)) {
		return nil, err
	}
	configName := builderproto.RoleRalphexConfig
	if again {
		configName = fmt.Sprintf("%s-%d", builderproto.RoleRalphexConfig, staged.Attempt)
	}
	config := ""
	for _, folder := range spec.Folders {
		source := filepath.Join(folders, folder.Role)
		if folder.Role == builderproto.RoleRalphexConfig {
			source = filepath.Join(folders, configName)
		}
		if err := os.Mkdir(source, 0o700); err != nil && !(again && folder.Role != builderproto.RoleRalphexConfig && errors.Is(err, os.ErrExist)) {
			return nil, err
		}
		if folder.Role == builderproto.RoleRalphexConfig {
			config = folder.Target
			continue
		}
		mounts = append(mounts, runctl.WallMount{Source: source, Target: folder.Target, Writable: true})
	}
	if config != "" {
		source := filepath.Join(folders, configName)
		mounts = append(mounts, runctl.WallMount{Source: source, Target: config, Writable: true})
		for _, file := range spec.Files {
			if file.Role != builderproto.RoleRalphexConfig {
				continue
			}
			rel, err := filepath.Rel(config, file.Target)
			if err != nil {
				return nil, err
			}
			if err := copyNew(staged.Files[file.ID], source, rel); err != nil {
				return nil, err
			}
			mounts = append(mounts, runctl.WallMount{Source: filepath.Join(source, rel), Target: file.Target})
		}
	}
	return mounts, nil
}

// copyNew copies the staged file from into root/rel, making rel's folders (0700) and the file (0600) new, never
// through a link.
func copyNew(from, root, rel string) error {
	if rel == "." || filepath.IsAbs(rel) || rel == ".." || len(rel) > 3 && rel[:3] == "../" {
		return errors.New("the file is not inside its folder")
	}
	dir := root
	for _, part := range splitPath(filepath.Dir(rel)) {
		dir = filepath.Join(dir, part)
		if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
			return fmt.Errorf("%s is not a folder", dir)
		}
	}
	source, err := os.Open(from)
	if err != nil {
		return err
	}
	defer source.Close()
	target, err := os.OpenFile(filepath.Join(root, rel), os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(target, source)
	return errors.Join(copyErr, target.Sync(), target.Close())
}

func splitPath(path string) []string {
	if path == "." || path == "" {
		return nil
	}
	return append(splitPath(filepath.Dir(path)), filepath.Base(path))
}
