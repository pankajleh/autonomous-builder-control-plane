package builder

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
)

var commitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)
var branchName = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)

func clean(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && !strings.ContainsRune(path, 0) && len(path) <= 4096
}

func inside(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, "../") && !filepath.IsAbs(rel)
}

func within(root, path string) bool { return path == root || inside(root, path) }

// validate checks a dispatch against §4.3: its folder is <builds_root>/<run> and not there, every target is in the run
// folder, the governed plan's or capsule's place, Ralphex's settings folder in /tmp or one of the app's read paths, its
// Ralphex and wall file are this builder's, and its sizes are within the limits.
func (b *Builder) validate(spec *builderproto.Dispatch) error {
	return b.validateSpec(spec, true)
}

// validateSpec is validate; a fresh dispatch's folder must not be there yet, an attempt's (fresh false) is its own.
func (b *Builder) validateSpec(spec *builderproto.Dispatch, fresh bool) error {
	if runtimecatalog.ValidateIdentifier(spec.RunID) != nil || strings.ContainsAny(spec.RunID, "/\x00") || spec.RunID == "." || spec.RunID == ".." {
		return errors.New("the run ID")
	}
	if spec.RunFolder != b.wall.RunFolder(spec.RunID) {
		return fmt.Errorf("the run folder %s is not <builds_root>/<run>", spec.RunFolder)
	}
	if _, err := os.Lstat(b.workspace.Folder(*spec)); fresh && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("the run folder %s is there already; a run starts in a folder of its own", spec.RunFolder)
	}
	if spec.Slot < 0 || spec.Slot >= b.cfg.Slots {
		return fmt.Errorf("slot %d is not one of this builder's", spec.Slot)
	}
	if spec.WallFileSHA256 != b.wall.SHA256() {
		return errors.New("the dispatch's wall file is not this builder's")
	}
	if sum, ok := b.ralphex[spec.Ralphex.Path]; !ok || sum != spec.Ralphex.SHA256 {
		return fmt.Errorf("Ralphex %s with that digest is not on this builder", spec.Ralphex.Path)
	}
	repository := spec.Repository
	if !commitSHA.MatchString(repository.StartSHA) || !builderproto.ValidDigest(repository.HistorySHA256) ||
		!branchName.MatchString(repository.Branch) || !branchName.MatchString(repository.RunBranch) ||
		strings.HasPrefix(repository.Branch, "-") || strings.HasPrefix(repository.RunBranch, "-") {
		return errors.New("the dispatch's repository")
	}
	if len(repository.UserName) > 256 || len(repository.UserEmail) > 256 || strings.ContainsAny(repository.UserName+repository.UserEmail, "\n\x00") {
		return errors.New("the dispatch's git identity")
	}
	resume := repository.ResumeHead != ""
	if resume && (!commitSHA.MatchString(repository.ResumeHead) || !builderproto.ValidDigest(repository.ResumeHistorySHA256) || repository.RunBranch == repository.Branch) ||
		!resume && repository.ResumeHistorySHA256 != "" {
		return errors.New("the dispatch's run branch to go on with")
	}
	if base := spec.ReviewBase; base != nil && (!branchName.MatchString(base.Branch) || !commitSHA.MatchString(base.At)) {
		return errors.New("the dispatch's review base")
	}
	repo, engineHome := filepath.Join(spec.RunFolder, "repo"), filepath.Join(spec.RunFolder, "engine-home")
	forbidden := append(append([]string{b.wall.BuildsRoot(), "/proc", "/dev", b.cfg.RuntimeDir, b.cfg.StateDir}, b.wall.Bound()...), b.wall.ReadRoots()...)
	config := ""
	folders := map[string]bool{}
	for _, folder := range spec.Folders {
		if folders[folder.Role] || !clean(folder.Target) {
			return fmt.Errorf("the folder %s is named twice or is not a clean path", folder.Role)
		}
		folders[folder.Role] = true
		switch folder.Role {
		case builderproto.RoleRalphexConfig:
			if filepath.Dir(folder.Target) != "/tmp" || !strings.HasPrefix(filepath.Base(folder.Target), "abcp-ralphex-config-") {
				return fmt.Errorf("Ralphex's settings folder %s is not directly in /tmp", folder.Target)
			}
			config = folder.Target
		case builderproto.RoleSessions:
			if folder.Target != filepath.Join(engineHome, "sessions") && folder.Target != filepath.Join(engineHome, "projects") {
				return fmt.Errorf("the session folder %s is not the engine home's", folder.Target)
			}
		default:
			return fmt.Errorf("a folder of role %q", folder.Role)
		}
	}
	progress := 0
	for _, file := range spec.Files {
		if file.Role == builderproto.RoleProgress {
			progress++
		}
	}
	if len(spec.Files)-progress > MaxFiles || progress > builderproto.MaxProgressFiles {
		return fmt.Errorf("more than %d files, or %d progress files", MaxFiles, builderproto.MaxProgressFiles)
	}
	ids, targets, roles := map[string]bool{}, map[string]bool{}, map[string]int{}
	for _, file := range spec.Files {
		limit := int64(MaxFileBytes)
		if file.Role == builderproto.RoleProgress {
			limit = builderproto.MaxProgressBytes
		}
		if !builderproto.ValidID(file.ID) || ids[file.ID] || !clean(file.Target) || targets[file.Target] || file.Size < 0 || file.Size > limit || !builderproto.ValidDigest(file.SHA256) {
			return fmt.Errorf("the file %q: its ID, target, size or digest", file.ID)
		}
		ids[file.ID], targets[file.Target] = true, true
		roles[file.Role]++
		switch file.Role {
		case builderproto.RolePlanCopy:
			if !inside(repo, file.Target) || strings.HasPrefix(file.Target, filepath.Join(repo, ".git")+"/") {
				return fmt.Errorf("the plan copy %s is not in the run's repository", file.Target)
			}
		case builderproto.RoleEngineSettings:
			if spec.OpenModel != nil {
				// An open-model dispatch's engine home is this builder's to write (PR 6): config.toml and the model's catalog,
				// naming its own relay.
				return fmt.Errorf("an open-model dispatch carries no engine settings: %s", file.Target)
			}
			if filepath.Dir(file.Target) != engineHome || filepath.Base(file.Target) != "config.toml" && filepath.Base(file.Target) != "settings.json" {
				return fmt.Errorf("the engine's settings %s are not in the engine home", file.Target)
			}
		case builderproto.RolePlan, builderproto.RoleCapsule:
			if roles[file.Role] > 1 {
				return fmt.Errorf("more than one %s", file.Role)
			}
			for _, place := range forbidden {
				if within(place, file.Target) || within(file.Target, place) {
					return fmt.Errorf("the %s's target %s is in or over %s", file.Role, file.Target, place)
				}
			}
		case builderproto.RoleRalphexConfig:
			if config == "" || !inside(config, file.Target) {
				return fmt.Errorf("Ralphex's settings file %s is not in its settings folder", file.Target)
			}
		case builderproto.RoleProgress:
			// A mirrored progress file of a dispatch that goes on with the run: a plain name in the repository's
			// .ralphex/progress, nowhere else.
			if !resume || filepath.Dir(file.Target) != filepath.Join(repo, ".ralphex", "progress") ||
				!builderproto.ValidAppendName(builderproto.AppendProgress, filepath.Base(file.Target)) {
				return fmt.Errorf("the progress file %s is not a plain name in the run's progress folder", file.Target)
			}
		default:
			return fmt.Errorf("a file of role %q", file.Role)
		}
	}
	if len(spec.ReadPaths) > 16 {
		return errors.New("more than 16 read paths")
	}
	for _, read := range spec.ReadPaths {
		if !builderproto.ValidID(read.ID) || ids["read:"+read.ID] || targets[read.Target] {
			return fmt.Errorf("the read path %q: its ID or target", read.ID)
		}
		ids["read:"+read.ID], targets[read.Target] = true, true
		if err := b.wall.ValidateReadPathTarget(read.Target, read.App); err != nil {
			return err
		}
	}
	if signIn := spec.SignIn; signIn != nil {
		if signIn.Kind != builderproto.SignInKindCodexAPIKey || signIn.Target != filepath.Join(engineHome, "auth.json") || len(signIn.AuthMode) > 64 {
			return errors.New("the sign-in: only a Codex auth.json in API-key form, in the engine home")
		}
	}
	if spec.OpenModel != nil {
		return validateOpenModel(spec)
	}
	return nil
}
