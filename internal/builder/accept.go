package builder

// Acceptance on builders (builder pool PR 5, docs/plans/builder-pool-protocol.md §15). Once the engine's command has
// ended and its work came back, the run may ask this builder for its branch acceptance: each phase (the acceptance, and
// R5's second run) gets a folder of its own beside the run's folder, never in it, holding a fresh clone of the run's
// repository at the candidate head (made from the dispatch's shadow repository, ABCP's own, which holds exactly what
// was brought back), its home, tmp and acceptance-env-v1's other folders, and a wall of its own: the checkout writable,
// its home and tmp, the wall file's system, tools and libraries read-only (exactly as the engine's wall binds them), and
// none of the engine's sign-in, sessions, Ralphex settings or key. A command that writes into a tool folder (pnpm into
// its shared store) fails there, visibly. Its commands go through start, output and exit marked with the phase, one
// phase at a time.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/acceptance"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/gitexec"
	runctl "github.com/pankajleh/autonomous-builder-control-plane/internal/run"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/supervisor"
)

// acceptPhase is one acceptance phase on this builder: its folder, its checkout, acceptance-env-v1's folders in it,
// and its wall's arguments up to "--".
type acceptPhase struct {
	name     string
	folder   string
	checkout string
	folders  map[string]string
	prefix   []string
}

// acceptFolderPrefixes name an acceptance phase's folder in the builds root: a dot, so never a run's own folder (a run
// ID starts with a letter or digit), then the phase, then the run's key, whose staging holds the run's mark.
var acceptFolderPrefixes = map[string]string{builderproto.PhaseAccept: ".accept-", builderproto.PhaseAcceptAgain: ".accept-again-"}

// AcceptFolderName answers the name of an acceptance phase's folder beside the run's folder.
func AcceptFolderName(runID, phase string) string {
	return acceptFolderPrefixes[phase] + runKey(runID)
}

// acceptFolderKey answers the run key an acceptance folder's name holds, "" when name is none.
func acceptFolderKey(name string) string {
	for _, prefix := range []string{acceptFolderPrefixes[builderproto.PhaseAcceptAgain], acceptFolderPrefixes[builderproto.PhaseAccept]} {
		if key, ok := strings.CutPrefix(name, prefix); ok && builderproto.ValidDigest(key) {
			return key
		}
	}
	return ""
}

// acceptFolderNames are acceptance-env-v1's folders in a phase's folder.
var acceptFolderNames = map[string]string{"HOME": "home", "TMPDIR": "tmp", "XDG_CACHE_HOME": "cache", "XDG_CONFIG_HOME": "config", "GOCACHE": "go-build"}

// takeAccept starts an acceptance phase: the acceptance once the engine's command has ended, R5's second run once the
// first's folder is made. Anything else breaks the protocol. A builder whose machine is going refuses it as draining.
func (d *dispatch) takeAccept(accept *builderproto.Accept) error {
	if !builderproto.AcceptancePhase(accept.Phase) || !commitSHA.MatchString(accept.Head) {
		return errors.New("an accept of no acceptance phase, or of no commit")
	}
	d.mu.Lock()
	ready := !d.accepted[accept.Phase] && d.mirror != nil &&
		(accept.Phase == builderproto.PhaseAccept && d.state == "ended" ||
			accept.Phase == builderproto.PhaseAcceptAgain && d.state == "accept_ready" && d.accepted[builderproto.PhaseAccept])
	moving := d.moving
	if ready && moving == "" {
		if d.accepted == nil {
			d.accepted = map[string]bool{}
		}
		d.accepted[accept.Phase] = true
		d.state = "accept_preparing"
		d.prepareDone = make(chan struct{})
	}
	done := d.prepareDone
	d.mu.Unlock()
	switch {
	case !ready:
		return fmt.Errorf("an accept of %s before the engine's command ended, or its phase again", accept.Phase)
	case moving != "":
		_ = d.s.conn.Send(&builderproto.Failed{Ref: d.ref, Stage: "accept", Code: "draining", Words: "the builder's machine is going"}, nil)
		return nil
	}
	// The acceptance takes the lease: the engine never runs here again, so an open-model dispatch's relay goes (PR 6).
	d.closeRelay()
	d.s.wg.Add(1)
	go func() {
		defer d.s.wg.Done()
		defer close(done)
		d.prepareAccept(accept.Phase, accept.Head)
	}()
	return nil
}

// prepareAccept makes the phase's folder, its checkout at head and its wall, and answers accept_prepared; or failed,
// at stage accept, with nothing of the phase left to run.
func (d *dispatch) prepareAccept(phase, head string) {
	fail := func(code string, err error) {
		d.s.logf("abcp builder dispatch %s did not prepare its %s: %v", shortID(d.ref.DispatchID), phase, err)
		d.mu.Lock()
		d.state = "accept_failed"
		d.mu.Unlock()
		_ = d.s.conn.Send(&builderproto.Failed{Ref: d.ref, Stage: "accept", Code: code, Words: bounded(err.Error())}, nil)
	}
	// The candidate is the head df-live-1 applied last: what this builder brought back. Any other is refused.
	d.mirror.mu.Lock()
	applied := d.mirror.applied
	d.mirror.mu.Unlock()
	if head != applied {
		fail("head", fmt.Errorf("the candidate head %s is not the head this builder brought back (%s)", head, applied))
		return
	}
	folder := d.s.b.workspace.AcceptFolder(d.spec, phase)
	checkout, folders, err := makeAcceptFolder(d.ctx, folder, d.mirror.shadow, d.spec.Repository.RunBranch, head)
	if err != nil {
		fail("checkout", err)
		return
	}
	prefix, isolation, err := d.s.b.workspace.AcceptWall(d.ctx, folder)
	if err != nil {
		fail("wall", err)
		return
	}
	d.mu.Lock()
	moving := d.moving
	if moving == "" {
		d.state = "accept_ready"
		d.phase = &acceptPhase{name: phase, folder: folder, checkout: checkout, folders: folders, prefix: prefix}
	} else {
		d.state = "accept_failed"
	}
	d.mu.Unlock()
	if moving != "" {
		_ = d.s.conn.Send(&builderproto.Failed{Ref: d.ref, Stage: "accept", Code: "draining", Words: "the builder's machine is going"}, nil)
		return
	}
	d.s.logf("abcp builder dispatch %s accepting run=%s phase=%s", shortID(d.ref.DispatchID), d.spec.RunID, phase)
	_ = d.s.conn.Send(&builderproto.AcceptPrepared{Ref: d.ref, Phase: phase, Checkout: checkout, Folders: folders, ArgvPrefix: prefix, Isolation: isolation}, nil)
}

// makeAcceptFolder makes an acceptance phase's folder (0700, not there before) with acceptance-env-v1's folders in it,
// and its checkout: a clone of the dispatch's shadow repository through Git's transport (--no-local, objects checked),
// the run's branch at head and HEAD detached there, as a local acceptance's checkout is, with no remote and no
// borrowed objects. The shadow is ABCP's own: Git never runs in the build's repository outside a wall.
func makeAcceptFolder(ctx context.Context, folder, shadow, branch, head string) (string, map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return "", nil, fmt.Errorf("the dispatch ended before the acceptance's folder was made: %v", err)
	}
	if err := os.Mkdir(folder, 0o700); err != nil {
		return "", nil, fmt.Errorf("make the acceptance's folder: %v", err)
	}
	folders := map[string]string{}
	for key, name := range acceptFolderNames {
		path := filepath.Join(folder, name)
		if err := os.Mkdir(path, 0o700); err != nil {
			return "", nil, fmt.Errorf("make the acceptance's %s: %v", name, err)
		}
		folders[key] = path
	}
	checkout := filepath.Join(folder, "checkout")
	git := func(dir string, args ...string) (string, error) {
		command := exec.CommandContext(ctx, "git", append([]string{"-c", "protocol.file.allow=always"}, args...)...)
		command.Dir = dir
		command.Env = gitexec.Environment()
		output, err := command.CombinedOutput()
		if err != nil {
			verb := args[0]
			for index := 0; index+2 < len(args) && args[index] == "-c"; index += 2 {
				verb = args[index+2]
			}
			return "", fmt.Errorf("git %s: %v: %s", verb, err, bounded(strings.TrimSpace(string(output))))
		}
		return strings.TrimSpace(string(output)), nil
	}
	if _, err := git(folder, "-c", "transfer.fsckObjects=true", "clone", "--quiet", "--no-local", "--no-hardlinks", "--no-tags", "--no-checkout", "--", shadow, checkout); err != nil {
		return "", nil, err
	}
	for _, args := range [][]string{{"update-ref", "refs/heads/" + branch, head}, {"checkout", "--quiet", "--detach", head}, {"remote", "remove", "origin"}} {
		if _, err := git(checkout, args...); err != nil {
			return "", nil, err
		}
	}
	if got, err := git(checkout, "rev-parse", "--verify", "HEAD^{commit}"); err != nil || got != head {
		return "", nil, fmt.Errorf("the acceptance's checkout is at %q, not %s", got, head)
	}
	if got, err := git(checkout, "show-ref", "--verify", "--hash", "refs/heads/"+branch); err != nil || got != head {
		return "", nil, fmt.Errorf("the acceptance's checkout holds the run's branch at %q, not %s", got, head)
	}
	if _, err := os.Lstat(filepath.Join(checkout, ".git", "objects", "info", "alternates")); !errors.Is(err, os.ErrNotExist) {
		return "", nil, errors.New("the acceptance's checkout borrows objects")
	}
	return checkout, folders, nil
}

// accepting reports whether the dispatch's acceptance has begun: from then on the engine's command never starts again.
func (d *dispatch) accepting() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.accepted) > 0
}

// startAccept runs one of the acceptance phase's commands, once the phase is prepared and no command runs.
func (d *dispatch) startAccept(start *builderproto.Start) error {
	d.mu.Lock()
	ready := d.state == "accept_ready"
	if ready {
		d.state = "accept_running"
		d.commandDone = make(chan struct{})
	}
	d.mu.Unlock()
	if !ready {
		return errors.New("an acceptance's start before accept_prepared, or while a command runs")
	}
	d.s.wg.Add(1)
	go func() {
		defer d.s.wg.Done()
		d.runAccept(start)
	}()
	return nil
}

// checkAcceptStart refuses anything but one of the phase's commands: of the phase under way, its working folder in the
// phase's checkout, its argv[0] a path the phase's wall shows (never a Ralphex), and its environment acceptance-env-v1's
// keys only (its folders the phase's own) or its Git reads', so no engine key reaches it.
func (d *dispatch) checkAcceptStart(start *builderproto.Start, phase *acceptPhase) error {
	if start.Phase != phase.name {
		return fmt.Errorf("the command is not of the acceptance phase under way (%s)", phase.name)
	}
	if len(start.Argv) == 0 || start.Argv[0] == "" || strings.ContainsRune(start.Argv[0], 0) {
		return errors.New("the command has no argv[0]")
	}
	if !clean(start.Cwd) || !within(phase.checkout, start.Cwd) {
		return errors.New("the command's folder is not in the phase's checkout")
	}
	if start.TimeoutMS < 0 || start.WaitDelayMS < 0 || start.OutputLimitBytes < 0 || start.OutputLimitBytes > MaxOutputLimit {
		return errors.New("the command's timeout, wait delay or output limit")
	}
	path := ""
	for _, entry := range start.Env {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			return errors.New("an environment entry is not KEY=VALUE")
		}
		if !acceptance.EnvironmentKey(key) && !gitexec.Key(key) {
			return fmt.Errorf("the environment holds %s, which acceptance-env-v1 never gives", key)
		}
		if _, folder := acceptFolderNames[key]; folder && (!clean(value) || !within(phase.folder, value)) {
			return fmt.Errorf("the command's %s is not in the phase's folder", key)
		}
		if key == "PATH" {
			path = value
			if err := d.pathHere(value); err != nil {
				return err
			}
		}
	}
	argv0 := start.Argv[0]
	if d.isRalphex(argv0) {
		return errors.New("the engine's Ralphex never runs in an acceptance")
	}
	if !strings.Contains(argv0, "/") {
		// A bare name is found on PATH inside the wall: the first folder that holds it must be one the wall shows.
		for _, folder := range strings.Split(path, ":") {
			candidate := filepath.Join(folder, argv0)
			if !filepath.IsAbs(folder) || !d.acceptShows(candidate, phase) {
				continue
			}
			if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
				if d.isRalphex(candidate) {
					return errors.New("the engine's Ralphex never runs in an acceptance")
				}
				return nil
			}
		}
		return fmt.Errorf("%s is on no PATH folder the acceptance's wall shows", argv0)
	}
	if !filepath.IsAbs(argv0) {
		argv0 = filepath.Join(start.Cwd, argv0)
	}
	if !d.acceptShows(argv0, phase) {
		return fmt.Errorf("the acceptance's wall does not show %s", start.Argv[0])
	}
	if d.isRalphex(argv0) {
		return errors.New("the engine's Ralphex never runs in an acceptance")
	}
	return nil
}

// isRalphex reports whether path is one of this builder's Ralphex binaries, by its own path or the path it leads to.
func (d *dispatch) isRalphex(path string) bool {
	resolved, err := filepath.EvalSymlinks(path)
	for ralphex := range d.s.b.ralphex {
		if path == ralphex || err == nil && resolved == ralphex {
			return true
		}
	}
	return path == d.spec.Ralphex.Path || err == nil && resolved == d.spec.Ralphex.Path
}

// acceptShows reports whether an acceptance phase's wall shows path: in the phase's own folder, in the system, the tools
// or the libraries, or behind one of the system's links (/bin to usr/bin).
func (d *dispatch) acceptShows(path string, phase *acceptPhase) bool {
	if !clean(path) {
		return false
	}
	if within(phase.folder, path) {
		return true
	}
	shown := func(path string) bool {
		for _, root := range d.s.b.wall.Bound() {
			if within(root, path) {
				return true
			}
		}
		return false
	}
	if shown(path) {
		return true
	}
	for _, link := range d.s.b.wall.Links() {
		if rest, ok := strings.CutPrefix(path, link[1]); ok && (rest == "" || strings.HasPrefix(rest, "/")) {
			return shown(filepath.Join(filepath.Dir(link[1]), link[0]) + rest)
		}
	}
	return false
}

// pathHere refuses a PATH whose folder under a tool root is not on this builder, as the engine's start does.
func (d *dispatch) pathHere(path string) error {
	for _, folder := range strings.Split(path, ":") {
		for _, tool := range d.s.b.wall.Tools() {
			if folder == tool || strings.HasPrefix(folder, tool+"/") {
				if info, err := os.Stat(folder); err != nil || !info.IsDir() {
					return fmt.Errorf("the PATH folder %s is not on this builder", folder)
				}
			}
		}
	}
	return nil
}

// runAccept runs one acceptance command in the phase's wall with the same supervisor as the engine's: its output
// streamed as it comes, its exit counting each stream's kept bytes and SHA-256. It brings nothing back and names no
// head. A command stopped because the machine is going says Moved: the run accepts again from the start elsewhere.
func (d *dispatch) runAccept(start *builderproto.Start) {
	defer func() {
		d.mu.Lock()
		if d.state == "accept_running" {
			d.state = "accept_ready"
		}
		d.cancelRun = nil
		close(d.commandDone)
		d.mu.Unlock()
	}()
	fail := func(code string, err error) {
		_ = d.s.conn.Send(&builderproto.Failed{Ref: d.ref, Stage: "start", Code: code, Words: bounded(err.Error())}, nil)
	}
	d.mu.Lock()
	phase := d.phase
	d.mu.Unlock()
	if err := d.checkAcceptStart(start, phase); err != nil {
		d.s.logf("abcp builder dispatch %s refused an acceptance command: %v", shortID(d.ref.DispatchID), err)
		fail("refused", err)
		return
	}
	d.mu.Lock()
	argv := append(append([]string{}, phase.prefix...), start.Argv...)
	ctx, cancel := context.WithCancel(d.ctx)
	d.cancelRun = cancel
	if d.cancelAsked == anyCommand || d.cancelAsked == start.CommandID {
		cancel()
	}
	movedBefore := d.moving != ""
	d.mu.Unlock()
	defer cancel()
	if movedBefore {
		fail("draining", errors.New("the builder's machine is going"))
		return
	}
	argv, cwd, env := d.s.b.workspace.Command(d.spec, argv, start.Cwd, start.Env)
	sinks := &memorySink{data: map[string][]byte{}}
	command := supervisor.Command{
		Argv: argv, Cwd: cwd, Env: env,
		Timeout: time.Duration(start.TimeoutMS) * time.Millisecond, WaitDelay: time.Duration(start.WaitDelayMS) * time.Millisecond,
		OutputLimitBytes: start.OutputLimitBytes,
		Stdout:           supervisor.EvidenceSink{Writer: sinks, Name: "stdout", Kind: "acceptance-stdout"},
		Stderr:           supervisor.EvidenceSink{Writer: sinks, Name: "stderr", Kind: "acceptance-stderr"},
		Started: func(pid, group int, at time.Time) {
			_ = d.s.conn.Send(&builderproto.Started{Ref: d.ref, CommandID: start.CommandID, Phase: start.Phase, PID: pid, PGID: group, StartedAt: builderproto.FormatTime(at)}, nil)
		},
		Live: d.liveOutput(start),
	}
	result, err := supervisor.New().Run(ctx, command)
	d.mu.Lock()
	moving := d.moving
	d.mu.Unlock()
	moved := ""
	if moving != "" && (err != nil && ctx.Err() != nil || err == nil && result.Outcome == supervisor.OutcomeCanceled) {
		moved = moving
	}
	if err != nil && ctx.Err() != nil {
		now := builderproto.FormatTime(time.Now())
		_ = d.s.conn.Send(&builderproto.Exit{Ref: d.ref, CommandID: start.CommandID, Phase: start.Phase, Outcome: string(supervisor.OutcomeCanceled), ExitCode: -1,
			StartedAt: now, EndedAt: now, Stdout: emptySummary, Stderr: emptySummary, Moved: moved}, nil)
		return
	}
	if err != nil {
		fail("start", err)
		return
	}
	_ = d.s.conn.Send(&builderproto.Exit{Ref: d.ref, CommandID: start.CommandID, Phase: start.Phase, Outcome: string(result.Outcome), ExitCode: result.ExitCode,
		Signal: result.TerminatingSignal, StartedAt: builderproto.FormatTime(result.StartedAt), EndedAt: builderproto.FormatTime(result.EndedAt),
		Stdout: sinks.summary("stdout", result.StdoutTruncated), Stderr: sinks.summary("stderr", result.StderrTruncated), Moved: moved}, nil)
}

// removeAcceptFolders removes the dispatch's acceptance folders, when there.
func (d *dispatch) removeAcceptFolders() error {
	var err error
	for phase := range acceptFolderPrefixes {
		folder := d.s.b.workspace.AcceptFolder(d.spec, phase)
		if _, statErr := os.Lstat(folder); errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		err = errors.Join(err, removeTree(folder))
	}
	return err
}

// AcceptWall is the wall of an acceptance phase whose folder is made: its own folder (the checkout writable, its home
// and tmp), the wall file's system, tools and libraries read-only as in the engine's wall, and nothing of the engine's.
// It is started once, and answers its arguments up to "--" and its evidence.
func (w WallWorkspace) AcceptWall(ctx context.Context, folder string) ([]string, map[string]any, error) {
	args, err := w.Wall.Args(runctl.WallSpec{RunFolder: folder, Home: filepath.Join(folder, "home"), Tmp: filepath.Join(folder, "tmp"),
		Chdir: filepath.Join(folder, "checkout")})
	if err != nil {
		return nil, nil, err
	}
	if err := w.Wall.Check(ctx, args); err != nil {
		return nil, nil, err
	}
	return args, w.Wall.Evidence(args), nil
}

// AcceptFolder answers an acceptance phase's folder: in the builds root, beside the run's folder.
func (w WallWorkspace) AcceptFolder(spec builderproto.Dispatch, phase string) string {
	return filepath.Join(w.Wall.BuildsRoot(), AcceptFolderName(spec.RunID, phase))
}
