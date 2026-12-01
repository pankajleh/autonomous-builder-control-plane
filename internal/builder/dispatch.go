package builder

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/gitexec"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/ledger"
	runctl "github.com/pankajleh/autonomous-builder-control-plane/internal/run"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/supervisor"
)

// Limits of one dispatch (§3.8).
const (
	MaxFiles         = 64
	MaxFileBytes     = 16 << 20
	MaxDispatchBytes = 2 << 30
	MaxOutputLimit   = 64 << 20
)

type inbound struct {
	receiver *builderproto.Receiver
	file     *os.File
	path     string
	spec     *builderproto.FileSpec
}

// dispatch is one run's slot on this builder: its staging, its folder, its command.
type dispatch struct {
	s        *session
	ref      builderproto.Ref
	spec     builderproto.Dispatch
	key      string
	staging  string
	secrets  string
	streams  map[string]*inbound
	pending  int
	received int64
	ctx      context.Context
	cancel   context.CancelFunc

	// window holds the streams the builder sends the run (its output, the fetch-back bundles, the appends), each to its
	// credit and all together to what one slot may queue on the connection.
	window *builderproto.Window
	// mirror brings the work back while the command runs (PR 3); attempt is R3's fresh attempt being staged, next the
	// dispatch as it becomes with the attempt's files.
	mirror  *mirror
	attempt *builderproto.Attempt
	next    builderproto.Dispatch

	mu          sync.Mutex
	state       string
	prefix      []string
	commandDone chan struct{}
	prepareDone chan struct{}
	cancelRun   context.CancelFunc
	// cancelAsked: a cancel came before the command's context was made, for that command (anyCommand: serve's, for
	// whatever runs); the command is cancelled as it starts.
	cancelAsked string
	// accepted are the acceptance phases asked for (PR 5), and phase the one prepared: one at a time, each once.
	accepted map[string]bool
	phase    *acceptPhase
	// moving is the notice's kind once the builder's machine is going (PR 4), moveBy when its work must have come
	// back: its command is stopped, its last bundle and appends sent, and its exit says Moved.
	moving     string
	moveBy     time.Time
	removeOnce sync.Once
	removed    chan struct{}
	// openModel is an open-model dispatch's relay and Codex home (PR 6, openmodel.go), nil for any other.
	openModel *openModelHome
}

// anyCommand is a cancel that names no command (serve's, when the run's socket closed): whatever runs or starts next.
const anyCommand = "*"

// emptySummary is an empty stream's.
var emptySummary = builderproto.StreamSummary{Bytes: 0, SHA256: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"}

func (d *dispatch) stage() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch d.state {
	case "running", "ended":
		return "run"
	case "accept_preparing", "accept_ready", "accept_running", "accept_failed":
		return "accept"
	default:
		return "prepare"
	}
}

func (s *session) startDispatch(ctx context.Context, spec *builderproto.Dispatch) {
	failed := func(code, words string) {
		_ = s.conn.Send(&builderproto.Failed{Ref: spec.Ref, Stage: "prepare", Code: code, Words: bounded(words)}, nil)
	}
	s.mu.Lock()
	draining, busy := s.draining || s.b.draining.Load(), len(s.dispatches) >= s.b.cfg.Slots
	_, known := s.dispatches[spec.DispatchID]
	for _, other := range s.dispatches {
		known = known || other.spec.RunID == spec.RunID || other.spec.Slot == spec.Slot
	}
	s.mu.Unlock()
	switch {
	case draining:
		failed("draining", "the builder takes no new dispatch")
		return
	case busy || known:
		failed("busy", "the builder holds this dispatch, this run or this slot already")
		return
	}
	if err := s.b.validate(spec); err != nil {
		s.logf("abcp builder dispatch %s refused: %v", shortID(spec.DispatchID), err)
		failed("spec", err.Error())
		return
	}
	d := &dispatch{s: s, ref: spec.Ref, spec: *spec, key: runKey(spec.RunID), streams: map[string]*inbound{}, state: "receiving", removed: make(chan struct{}),
		window: builderproto.NewLeaseWindow(builderproto.WindowBytes, int64(builderproto.DefaultMaxQueued/2/max(s.b.cfg.Slots, 1)))}
	d.ctx, d.cancel = context.WithCancel(context.Background())
	d.staging, d.secrets = filepath.Join(s.b.stateRun, d.key), filepath.Join(s.b.runtimeRun, d.key)
	if err := d.makeStaging(); err != nil {
		failed("staging", err.Error())
		_ = removeTree(d.staging)
		_ = removeTree(d.secrets)
		return
	}
	s.mu.Lock()
	moving := s.moveKind != ""
	if !moving {
		s.dispatches[spec.DispatchID] = d
	}
	s.mu.Unlock()
	if moving {
		// The machine started going while the dispatch was staged: it is refused as any after.
		_ = removeTree(d.staging)
		_ = removeTree(d.secrets)
		failed("draining", "the builder takes no new dispatch")
		return
	}
	s.changed()
	s.logf("abcp builder dispatch %s run=%s slot=%d epoch=%d", shortID(spec.DispatchID), spec.RunID, spec.Slot, spec.Epoch)
}

// move stops the dispatch because its machine is going (PR 4: Spot's notice, the termination hook): a running command
// is stopped as a cancel stops it, and its exit says Moved once its last bundle and appends came back, by moveBy; a
// dispatch not started yet is refused as draining when it would prepare or start. Logged once.
func (d *dispatch) move(kind string, by time.Time) {
	d.mu.Lock()
	if d.moving != "" {
		d.mu.Unlock()
		return
	}
	d.moving, d.moveBy = kind, by
	cancel := d.cancelRun
	d.mu.Unlock()
	d.s.logf("abcp builder dispatch %s moving run=%s reason=%s within=%s", shortID(d.ref.DispatchID), d.spec.RunID, kind, time.Until(by).Round(time.Second))
	if cancel != nil {
		cancel()
	} else {
		// No command runs, and none starts once the machine is going: an open-model dispatch's relay goes now (PR 6).
		d.closeRelay()
	}
}

// prepared answers the dispatch's prepared, or, once its machine is going, refuses it as draining: the run gives the
// slot back and waits for another.
func (d *dispatch) prepared(prefix []string, isolation map[string]any, next *builderproto.Dispatch) {
	d.mu.Lock()
	moving := d.moving
	if moving != "" {
		d.state = "failed"
	} else {
		if next != nil {
			d.spec = *next
		}
		d.state, d.prefix = "prepared", prefix
	}
	d.mu.Unlock()
	if moving != "" {
		d.closeRelay()
		_ = d.s.conn.Send(&builderproto.Failed{Ref: d.ref, Stage: "prepare", Code: "draining", Words: "the builder's machine is going"}, nil)
		return
	}
	_ = d.s.conn.Send(&builderproto.Prepared{Ref: d.ref, ArgvPrefix: prefix, Isolation: isolation, OpenModel: d.preparedOpenModel()}, nil)
}

// makeStaging makes the dispatch's staging outside its run folder (never bound into a wall), marked with the run, and
// the files its streams arrive in.
func (d *dispatch) makeStaging() error {
	if err := os.Mkdir(d.staging, 0o700); err != nil {
		return err
	}
	if err := writeNew(filepath.Join(d.staging, "run"), []byte(d.spec.RunID+"\n")); err != nil {
		return err
	}
	if err := os.Mkdir(d.secrets, 0o700); err != nil {
		return err
	}
	if err := os.Mkdir(filepath.Join(d.staging, "streams"), 0o700); err != nil {
		return err
	}
	open := d.openStream
	if err := open(builderproto.StreamBundle, MaxDispatchBytes, nil); err != nil {
		return err
	}
	for index := range d.spec.Files {
		file := &d.spec.Files[index]
		if err := open(builderproto.FileStream(file.ID), file.Size, file); err != nil {
			return err
		}
	}
	for _, read := range d.spec.ReadPaths {
		if err := open(builderproto.ReadStream(read.ID), MaxDispatchBytes, nil); err != nil {
			return err
		}
	}
	return nil
}

// openStream makes the staging file one of the dispatch's streams arrives in.
func (d *dispatch) openStream(name string, limit int64, spec *builderproto.FileSpec) error {
	if _, known := d.streams[name]; known {
		return fmt.Errorf("the stream %s is named twice", name)
	}
	path := filepath.Join(d.staging, "streams", strings.ReplaceAll(name, ":", "-"))
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	d.streams[name] = &inbound{receiver: builderproto.NewReceiver(name, limit), file: file, path: path, spec: spec}
	d.pending++
	return nil
}

func writeNew(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(data)
	return errors.Join(writeErr, file.Sync(), file.Close())
}

// handle acts on one of the dispatch's frames; an error refuses the dispatch.
func (d *dispatch) handle(ctx context.Context, frame builderproto.Frame) error {
	switch message := frame.Message.(type) {
	case *builderproto.Data:
		stream := d.streams[message.Stream]
		if stream == nil || stream.file == nil {
			return fmt.Errorf("data for %q, which this dispatch does not carry or has ended", message.Stream)
		}
		if d.received+int64(len(frame.Body)) > MaxDispatchBytes {
			return fmt.Errorf("the dispatch carries more than %d bytes", int64(MaxDispatchBytes))
		}
		if err := stream.receiver.Take(message.Offset, frame.Body); err != nil {
			return err
		}
		if _, err := stream.file.Write(frame.Body); err != nil {
			return err
		}
		d.received += int64(len(frame.Body))
		return d.s.conn.Send(&builderproto.Credit{Ref: d.ref, Stream: message.Stream, Bytes: int64(len(frame.Body))}, nil)
	case *builderproto.End:
		stream := d.streams[message.Stream]
		if stream == nil || stream.file == nil {
			return fmt.Errorf("the end of %q, which this dispatch does not carry or has ended", message.Stream)
		}
		if err := stream.receiver.End(message.Bytes, message.SHA256); err != nil {
			return err
		}
		if stream.spec != nil && (stream.receiver.Bytes() != stream.spec.Size || stream.receiver.SHA256() != stream.spec.SHA256) {
			return fmt.Errorf("%s is not the size and SHA-256 the dispatch names", message.Stream)
		}
		err := errors.Join(stream.file.Sync(), stream.file.Close())
		stream.file = nil
		if err != nil {
			return err
		}
		d.pending--
		if d.pending == 0 {
			d.mu.Lock()
			attempting := d.state == "attempting"
			d.state = "preparing"
			done := make(chan struct{})
			d.prepareDone = done
			d.mu.Unlock()
			d.s.wg.Add(1)
			go func() {
				defer d.s.wg.Done()
				defer close(done)
				if attempting {
					d.reprepare()
				} else {
					d.prepare()
				}
			}()
		}
		return nil
	case *builderproto.Credit:
		return d.window.Credit(message.Stream, message.Bytes)
	case *builderproto.Fetched:
		if d.mirror == nil {
			return errors.New("fetched before any fetch")
		}
		return d.mirror.fetched(message)
	case *builderproto.MoveRef:
		// The review base moved on df-live-1 after a fetch: the builder's own follows it.
		if d.spec.ReviewBase == nil || message.Branch != d.spec.ReviewBase.Branch || !commitSHA.MatchString(message.SHA) {
			return errors.New("move_ref names another branch than the dispatch's review base, or no commit")
		}
		if err := runctl.PointBuilderReviewBase(d.s.b.workspace.Folder(d.spec), message.Branch, message.SHA); err != nil {
			d.s.logf("abcp builder dispatch %s review base not moved: %v", shortID(d.ref.DispatchID), err)
		}
		return nil
	case *builderproto.Attempt:
		d.afterCommand()
		return d.takeAttempt(message)
	case *builderproto.Accept:
		d.afterCommand()
		return d.takeAccept(message)
	case *builderproto.Start:
		if message.Phase != "" || d.accepting() {
			// An acceptance's command (PR 5); once the acceptance has begun, the engine's command never starts again.
			return d.startAccept(message)
		}
		d.mu.Lock()
		ready := d.state == "prepared"
		if ready {
			d.state = "running"
			d.commandDone = make(chan struct{})
		}
		d.mu.Unlock()
		if !ready {
			return errors.New("start before prepared, or while a command runs")
		}
		d.s.wg.Add(1)
		go func() {
			defer d.s.wg.Done()
			d.run(message)
		}()
		return nil
	case *builderproto.Cancel:
		d.mu.Lock()
		cancel := d.cancelRun
		if cancel == nil {
			d.cancelAsked = message.CommandID
			if d.cancelAsked == "" {
				d.cancelAsked = anyCommand
			}
		}
		d.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return nil
	case *builderproto.Release:
		d.s.wg.Add(1)
		go func() {
			defer d.s.wg.Done()
			d.remove(true)
		}()
		return nil
	case *builderproto.Stale:
		// serve no longer holds this dispatch: its command stops and its folder goes.
		d.s.wg.Add(1)
		go func() {
			defer d.s.wg.Done()
			d.remove(false)
		}()
		return nil
	}
	return errors.New("not a dispatch frame")
}

func (d *dispatch) prepare() {
	staged := Staged{Spec: d.spec, Staging: d.staging, Secrets: d.secrets, Bundle: d.streams[builderproto.StreamBundle].path, Files: map[string]string{}, Reads: map[string]string{}}
	for _, file := range d.spec.Files {
		staged.Files[file.ID] = d.streams[builderproto.FileStream(file.ID)].path
	}
	for _, read := range d.spec.ReadPaths {
		staged.Reads[read.ID] = d.streams[builderproto.ReadStream(read.ID)].path
	}
	var err error
	if d.spec.OpenModel != nil {
		// An open-model dispatch (PR 6): its relay starts here, beside the wall, and its engine home's files name it.
		var files []builderproto.FileSpec
		var paths map[string]string
		if files, paths, err = d.startOpenModel(); err == nil {
			staged.Spec.Files = append(append([]builderproto.FileSpec{}, d.spec.Files...), files...)
			for id, path := range paths {
				staged.Files[id] = path
			}
		}
	}
	var prefix []string
	var isolation map[string]any
	if err == nil {
		prefix, isolation, err = d.s.b.workspace.Prepare(d.ctx, staged)
	}
	if err == nil {
		// The shadow repository the fetch-back bundles are made from, outside the run folder.
		d.mirror, err = newMirror(d.ctx, d)
	}
	if err != nil {
		d.s.logf("abcp builder dispatch %s did not prepare: %v", shortID(d.ref.DispatchID), err)
		d.closeRelay()
		d.mu.Lock()
		d.state = "failed"
		d.mu.Unlock()
		_ = d.s.conn.Send(&builderproto.Failed{Ref: d.ref, Stage: "prepare", Code: "prepare", Words: bounded(err.Error())}, nil)
		return
	}
	d.prepared(prefix, isolation, nil)
}

// checkStart refuses anything but the engine's command: argv[0] is the dispatch's Ralphex, the working folder the run's
// repository, and every PATH folder under a tool root is here; an open-model command carries its provider's key once
// and no OpenAI key (PR 6).
func (d *dispatch) checkStart(start *builderproto.Start) error {
	if err := d.checkOpenModelStart(start.Env); err != nil {
		return err
	}
	if len(start.Argv) == 0 || start.Argv[0] != d.spec.Ralphex.Path {
		return errors.New("the command is not the dispatch's Ralphex")
	}
	if start.Cwd != filepath.Join(d.spec.RunFolder, "repo") {
		return errors.New("the command's folder is not the run's repository")
	}
	if start.TimeoutMS < 0 || start.WaitDelayMS < 0 || start.OutputLimitBytes < 0 || start.OutputLimitBytes > MaxOutputLimit {
		return errors.New("the command's timeout, wait delay or output limit")
	}
	for _, entry := range start.Env {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			return errors.New("an environment entry is not KEY=VALUE")
		}
		if key != "PATH" {
			continue
		}
		for _, folder := range strings.Split(value, ":") {
			for _, tool := range d.s.b.wall.Tools() {
				if folder == tool || strings.HasPrefix(folder, tool+"/") {
					if info, err := os.Stat(folder); err != nil || !info.IsDir() {
						return fmt.Errorf("the PATH folder %s is not on this builder", folder)
					}
				}
			}
		}
	}
	return nil
}

// signIn makes the engine's sign-in file from the lane's key alone (a Codex auth.json in API-key form), in tmpfs.
func (d *dispatch) signIn(env []string) error {
	if d.spec.SignIn == nil {
		return nil
	}
	key := ""
	for _, entry := range env {
		if value, ok := strings.CutPrefix(entry, "OPENAI_API_KEY="); ok {
			key = value
		}
	}
	if key == "" {
		return errors.New("the lane's key is not in the command's environment")
	}
	content := map[string]string{"OPENAI_API_KEY": key}
	if d.spec.SignIn.AuthMode != "" {
		content["auth_mode"] = d.spec.SignIn.AuthMode
	}
	data, _ := json.Marshal(content)
	file, err := os.OpenFile(filepath.Join(d.secrets, "auth.json"), os.O_WRONLY|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(append(data, '\n'))
	return errors.Join(writeErr, file.Close())
}

func (d *dispatch) run(start *builderproto.Start) {
	defer func() {
		d.mu.Lock()
		d.state, d.cancelRun = "ended", nil
		close(d.commandDone)
		d.mu.Unlock()
	}()
	fail := func(code string, err error) {
		_ = d.s.conn.Send(&builderproto.Failed{Ref: d.ref, Stage: "start", Code: code, Words: bounded(err.Error())}, nil)
	}
	if err := d.checkStart(start); err != nil {
		fail("refused", err)
		return
	}
	if err := d.signIn(start.Env); err != nil {
		fail("sign_in", err)
		return
	}
	d.mu.Lock()
	argv := append(append([]string{}, d.prefix...), start.Argv...)
	ctx, cancel := context.WithCancel(d.ctx)
	d.cancelRun = cancel
	if d.cancelAsked == anyCommand || d.cancelAsked == start.CommandID {
		cancel()
	}
	movedBefore := d.moving != ""
	d.mu.Unlock()
	defer cancel()
	if movedBefore {
		// The machine is going: the command never starts here, and the run goes on elsewhere (PR 4).
		fail("draining", errors.New("the builder's machine is going"))
		return
	}
	argv, cwd, env := d.s.b.workspace.Command(d.spec, argv, start.Cwd, start.Env)
	sinks := &memorySink{data: map[string][]byte{}}
	command := supervisor.Command{
		Argv: argv, Cwd: cwd, Env: env,
		Timeout: time.Duration(start.TimeoutMS) * time.Millisecond, WaitDelay: time.Duration(start.WaitDelayMS) * time.Millisecond,
		OutputLimitBytes: start.OutputLimitBytes,
		Stdout:           supervisor.EvidenceSink{Writer: sinks, Name: "stdout", Kind: "ralphex-stdout"},
		Stderr:           supervisor.EvidenceSink{Writer: sinks, Name: "stderr", Kind: "ralphex-stderr"},
		Started: func(pid, group int, at time.Time) {
			_ = d.s.conn.Send(&builderproto.Started{Ref: d.ref, CommandID: start.CommandID, PID: pid, PGID: group, StartedAt: builderproto.FormatTime(at)}, nil)
		},
		Live: d.liveOutput(start),
	}
	stopMirror := d.mirror.watch(d.ctx)
	result, err := supervisor.New().Run(ctx, command)
	stopMirror()
	// An open-model dispatch's relay logs each request as it ends: its last line is in the log before the last pass reads
	// it (PR 6).
	d.relayQuiet()
	// The work comes back once more before exit, the last fetch answered, as a local walled run brings its branch back
	// once more after Ralphex exits; then the attempt's plan copy goes, as on df-live-1. A command stopped because the
	// machine is going (PR 4) brings it back by the notice's time, and its exit says Moved.
	d.mu.Lock()
	moving, by := d.moving, d.moveBy
	d.mu.Unlock()
	passCtx, stopPass := d.ctx, context.CancelFunc(func() {})
	if moving != "" {
		passCtx, stopPass = context.WithDeadline(d.ctx, by)
		// The engine never runs here again: its relay goes (PR 6); its log comes back in the last pass.
		d.closeRelay()
	}
	if d.ctx.Err() == nil {
		d.mirror.pass(passCtx, true)
	}
	stopPass()
	head := d.mirror.exitHead(d.ctx)
	d.removePlanCopy()
	moved := ""
	if moving != "" && (err != nil && ctx.Err() != nil || err == nil && result.Outcome == supervisor.OutcomeCanceled) {
		moved = moving
	}
	if err != nil && ctx.Err() != nil {
		// Cancelled before it could start: the command ends cancelled, as a local one cancelled then would.
		now := builderproto.FormatTime(time.Now())
		_ = d.s.conn.Send(&builderproto.Exit{Ref: d.ref, CommandID: start.CommandID, Outcome: string(supervisor.OutcomeCanceled), ExitCode: -1,
			StartedAt: now, EndedAt: now, Stdout: emptySummary, Stderr: emptySummary, Head: head, Moved: moved}, nil)
		return
	}
	if err != nil {
		fail("start", err)
		return
	}
	_ = d.s.conn.Send(&builderproto.Exit{Ref: d.ref, CommandID: start.CommandID, Outcome: string(result.Outcome), ExitCode: result.ExitCode,
		Signal: result.TerminatingSignal, StartedAt: builderproto.FormatTime(result.StartedAt), EndedAt: builderproto.FormatTime(result.EndedAt),
		Stdout: sinks.summary("stdout", result.StdoutTruncated), Stderr: sinks.summary("stderr", result.StderrTruncated), Head: head, Moved: moved}, nil)
}

// liveOutput streams a command's kept output as it comes, each stream from its own offset, under the dispatch's
// window, marked with the command's phase. Each stream's Live runs in that stream's own copy, so each keeps its own
// offset.
func (d *dispatch) liveOutput(start *builderproto.Start) func(stream string, kept []byte) {
	var stdoutOffset, stderrOffset int64
	return func(stream string, kept []byte) {
		offset := &stdoutOffset
		if stream == "stderr" {
			offset = &stderrOffset
		}
		for len(kept) > 0 {
			chunk := kept[:min(len(kept), builderproto.ChunkBytes)]
			kept = kept[len(chunk):]
			if d.window.Acquire(d.ctx, stream, int64(len(chunk))) != nil {
				return
			}
			_ = d.s.conn.Send(&builderproto.Output{Ref: d.ref, CommandID: start.CommandID, Phase: start.Phase, Stream: stream, Offset: *offset}, append([]byte(nil), chunk...))
			*offset += int64(len(chunk))
		}
	}
}

// remove kills what is left, removes the run's folder, its staging and its secrets, and, when answer, says released.
func (d *dispatch) remove(answer bool) {
	first := false
	d.removeOnce.Do(func() {
		first = true
		// The dispatch's context ends first, so a prepare under way stops (it makes no folder once it has ended) and a
		// command is killed; both are waited for before anything is removed.
		d.cancel()
		d.window.Close()
		d.mu.Lock()
		prepared, done := d.prepareDone, d.commandDone
		d.mu.Unlock()
		if prepared != nil {
			<-prepared
		}
		if done != nil {
			<-done
		}
		// An open-model dispatch's relay goes with it (PR 6).
		d.closeRelay()
		for _, stream := range d.streams {
			if stream.file != nil {
				stream.file.Close()
			}
		}
		// The acceptance's folders (PR 5) go with the run's.
		err := errors.Join(d.s.b.workspace.Remove(d.spec), d.removeAcceptFolders())
		if _, statErr := os.Lstat(d.s.b.workspace.Folder(d.spec)); err == nil && errors.Is(statErr, os.ErrNotExist) {
			// The marker in the staging goes only once the run's folder and its acceptance's are gone: a folder left keeps
			// its marker, so the next start removes it rather than refusing it as not its own.
			err = errors.Join(removeTree(d.staging), removeTree(d.secrets))
		} else {
			err = errors.Join(err, errors.New("the run's folder is still there; its staging and marker are kept"), removeTree(d.secrets))
		}
		d.s.mu.Lock()
		if d.s.dispatches[d.ref.DispatchID] == d {
			delete(d.s.dispatches, d.ref.DispatchID)
		}
		d.s.mu.Unlock()
		d.s.changed()
		if err != nil {
			d.s.logf("abcp builder dispatch %s not removed whole: %v", shortID(d.ref.DispatchID), err)
		}
		if answer {
			_ = d.s.conn.Send(&builderproto.Released{Ref: d.ref, Removed: err == nil}, nil)
		} else {
			d.s.forget(d.spec)
		}
		close(d.removed)
	})
	if !first {
		<-d.removed
		if answer {
			_ = d.s.conn.Send(&builderproto.Released{Ref: d.ref, Removed: true}, nil)
		}
	}
}

// memorySink keeps a command's kept output for its exit's counts; nothing of it is written on the builder.
type memorySink struct {
	mu   sync.Mutex
	data map[string][]byte
}

func (m *memorySink) WriteBytes(name, kind string, data []byte) (ledger.EvidenceRef, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[name] = append([]byte(nil), data...)
	sum := sha256.Sum256(data)
	return ledger.EvidenceRef{URI: "builder:" + name, SHA256: hex.EncodeToString(sum[:]), Kind: kind}, nil
}

// summary answers what an exit counts of the stream kept as name: its bytes and SHA-256.
func (m *memorySink) summary(name string, truncated bool) builderproto.StreamSummary {
	m.mu.Lock()
	defer m.mu.Unlock()
	sum := sha256.Sum256(m.data[name])
	return builderproto.StreamSummary{Bytes: int64(len(m.data[name])), SHA256: hex.EncodeToString(sum[:]), Truncated: truncated}
}

// exitSettles bounds how long an attempt or an accept waits for the command that ran last to have ended here (PR 6's
// tests found it): run sends the command's exit and only then marks the command ended, so a frame df-live-1 sends as
// soon as it reads that exit can arrive in between and was refused as "before the last command ended". A command still
// running once it has passed is the frame's handler's to refuse, as before.
const exitSettles = 5 * time.Second

// afterCommand waits, at most exitSettles, for the dispatch's last command to have ended; at once when none runs.
func (d *dispatch) afterCommand() {
	d.mu.Lock()
	done := d.commandDone
	d.mu.Unlock()
	if done == nil {
		return
	}
	timer := time.NewTimer(exitSettles)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	case <-d.ctx.Done():
	}
}

// takeAttempt stages R3's fresh attempt (§5.4): once the command has ended, the attempt's files are checked as a
// dispatch's are and their streams opened; when they have arrived, reprepare removes the worktree and builds the wall
// again.
func (d *dispatch) takeAttempt(attempt *builderproto.Attempt) error {
	d.mu.Lock()
	ready := d.state == "ended"
	if ready {
		d.state = "attempting"
	}
	d.mu.Unlock()
	if !ready {
		return errors.New("an attempt before the last command ended")
	}
	next := d.spec
	next.Files, next.Folders = nil, nil
	for _, file := range d.spec.Files {
		if file.Role != builderproto.RolePlanCopy && file.Role != builderproto.RoleRalphexConfig {
			next.Files = append(next.Files, file)
		}
	}
	for _, folder := range d.spec.Folders {
		if folder.Role != builderproto.RoleRalphexConfig {
			next.Folders = append(next.Folders, folder)
		}
	}
	for _, file := range attempt.Files {
		if file.Role != builderproto.RolePlanCopy && file.Role != builderproto.RoleRalphexConfig {
			return fmt.Errorf("an attempt's file of role %q", file.Role)
		}
		next.Files = append(next.Files, file)
	}
	for _, folder := range attempt.Folders {
		if folder.Role != builderproto.RoleRalphexConfig {
			return fmt.Errorf("an attempt's folder of role %q", folder.Role)
		}
		next.Folders = append(next.Folders, folder)
	}
	if attempt.Attempt < 2 || attempt.Attempt > 16 {
		return errors.New("an attempt's number")
	}
	if err := d.s.b.validateSpec(&next, false); err != nil {
		return err
	}
	for _, file := range attempt.Files {
		// The attempt's plan copy is new in the run's repository; its Ralphex settings are staged, shown at their /tmp path.
		if _, err := os.Lstat(d.local(file.Target)); file.Role == builderproto.RolePlanCopy && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("the attempt's %s is there already", file.Target)
		}
	}
	d.attempt, d.next = attempt, next
	for index := range attempt.Files {
		file := &attempt.Files[index]
		if err := d.openStream(builderproto.FileStream(file.ID), file.Size, file); err != nil {
			return err
		}
	}
	if len(attempt.Files) == 0 {
		return errors.New("an attempt carries its Ralphex settings and plan")
	}
	return nil
}

// local answers where a path of the dispatch's run folder is here.
func (d *dispatch) local(path string) string {
	folder := d.s.b.workspace.Folder(d.spec)
	if path == d.spec.RunFolder || strings.HasPrefix(path, d.spec.RunFolder+"/") {
		return folder + strings.TrimPrefix(path, d.spec.RunFolder)
	}
	return path
}

// reprepare removes the run's worktree inside the wall, as abcp run removes a local walled run's for its fresh
// attempt, then makes the attempt's files, builds the wall again and answers prepared.
func (d *dispatch) reprepare() {
	fail := func(code string, err error) {
		d.s.logf("abcp builder dispatch %s did not prepare its attempt: %v", shortID(d.ref.DispatchID), err)
		d.mu.Lock()
		d.state = "failed"
		d.mu.Unlock()
		_ = d.s.conn.Send(&builderproto.Failed{Ref: d.ref, Stage: "prepare", Code: code, Words: bounded(err.Error())}, nil)
	}
	if err := d.removeWorktree(d.ctx); err != nil {
		fail("worktree", err)
		return
	}
	staged := Staged{Spec: d.next, Attempt: d.attempt.Attempt, Staging: d.staging, Secrets: d.secrets, Bundle: d.streams[builderproto.StreamBundle].path,
		Files: map[string]string{}, Reads: map[string]string{}}
	for _, file := range d.next.Files {
		staged.Files[file.ID] = d.streams[builderproto.FileStream(file.ID)].path
	}
	prefix, isolation, err := d.s.b.workspace.Prepare(d.ctx, staged)
	if err != nil {
		fail("prepare", err)
		return
	}
	d.prepared(prefix, isolation, &d.next)
}

// removeWorktree removes the first attempt's worktree with Git's own "worktree remove --force" and "worktree prune",
// inside the wall: the run's repository is the build's to write. The branch keeps every commit.
func (d *dispatch) removeWorktree(ctx context.Context) error {
	repository := filepath.Join(d.spec.RunFolder, "repo")
	worktree := filepath.Join(repository, ".ralphex", "worktrees", filepath.FromSlash(d.spec.Repository.RunBranch))
	commands := [][]string{{"git", "worktree", "prune"}}
	if _, err := os.Lstat(d.local(worktree)); err == nil {
		commands = [][]string{{"git", "worktree", "remove", "--force", worktree}, {"git", "worktree", "prune"}}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	env := append(gitexec.Environment(), "HOME="+d.s.b.wall.Home(), "TMPDIR=/tmp")
	for _, args := range commands {
		d.mu.Lock()
		argv := append(append([]string{}, d.prefix...), args...)
		d.mu.Unlock()
		argv, cwd, env := d.s.b.workspace.Command(d.spec, argv, repository, env)
		sinks := &memorySink{data: map[string][]byte{}}
		result, err := supervisor.New().Run(ctx, supervisor.Command{Argv: argv, Cwd: cwd, Env: env, Timeout: 2 * time.Minute,
			Stdout: supervisor.EvidenceSink{Writer: sinks, Name: "stdout", Kind: "fresh-attempt-worktree-stdout"},
			Stderr: supervisor.EvidenceSink{Writer: sinks, Name: "stderr", Kind: "fresh-attempt-worktree-stderr"}})
		if err != nil || result.Outcome != supervisor.OutcomeSucceeded {
			return fmt.Errorf("remove the first attempt's worktree inside the wall: %s exit %d: %v: %s", result.Outcome, result.ExitCode, err, bounded(string(sinks.data["stderr"])))
		}
	}
	if _, err := os.Lstat(d.local(worktree)); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("the first attempt's worktree is still there after its removal: %v", err)
	}
	return nil
}

// removePlanCopy removes the attempt's plan copy from the run's repository once the command has ended, as abcp run
// removes a local walled run's; never through a link the build may have put in its place.
func (d *dispatch) removePlanCopy() {
	for _, file := range d.spec.Files {
		if file.Role != builderproto.RolePlanCopy {
			continue
		}
		if runctl.RealFolder(d.local(filepath.Join(d.spec.RunFolder, "repo"))) != nil {
			return
		}
		dir := d.local(filepath.Dir(file.Target))
		if filepath.Dir(dir) != d.local(filepath.Join(d.spec.RunFolder, "repo")) {
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			d.s.logf("abcp builder dispatch %s plan copy not removed: %v", shortID(d.ref.DispatchID), err)
		}
	}
}
