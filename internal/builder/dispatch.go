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
	"github.com/pankajleh/autonomous-builder-control-plane/internal/ledger"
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

	mu          sync.Mutex
	state       string
	prefix      []string
	commandDone chan struct{}
	prepareDone chan struct{}
	cancelRun   context.CancelFunc
	// cancelAsked: a cancel came before the command's context was made; the command is cancelled as it starts.
	cancelAsked bool
	removeOnce  sync.Once
	removed     chan struct{}
}

func (d *dispatch) stage() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch d.state {
	case "running", "ended":
		return "run"
	default:
		return "prepare"
	}
}

func (s *session) startDispatch(ctx context.Context, spec *builderproto.Dispatch) {
	failed := func(code, words string) {
		_ = s.conn.Send(&builderproto.Failed{Ref: spec.Ref, Stage: "prepare", Code: code, Words: bounded(words)}, nil)
	}
	s.mu.Lock()
	draining, busy := s.draining, len(s.dispatches) >= s.b.cfg.Slots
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
	d := &dispatch{s: s, ref: spec.Ref, spec: *spec, key: runKey(spec.RunID), streams: map[string]*inbound{}, state: "receiving", removed: make(chan struct{})}
	d.ctx, d.cancel = context.WithCancel(context.Background())
	d.staging, d.secrets = filepath.Join(s.b.stateRun, d.key), filepath.Join(s.b.runtimeRun, d.key)
	if err := d.makeStaging(); err != nil {
		failed("staging", err.Error())
		_ = removeTree(d.staging)
		_ = removeTree(d.secrets)
		return
	}
	s.mu.Lock()
	s.dispatches[spec.DispatchID] = d
	s.mu.Unlock()
	s.changed()
	s.logf("abcp builder dispatch %s run=%s slot=%d epoch=%d", shortID(spec.DispatchID), spec.RunID, spec.Slot, spec.Epoch)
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
	streams := filepath.Join(d.staging, "streams")
	if err := os.Mkdir(streams, 0o700); err != nil {
		return err
	}
	open := func(name string, limit int64, spec *builderproto.FileSpec) error {
		path := filepath.Join(streams, strings.ReplaceAll(name, ":", "-"))
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
		if err != nil {
			return err
		}
		d.streams[name] = &inbound{receiver: builderproto.NewReceiver(name, limit), file: file, path: path, spec: spec}
		d.pending++
		return nil
	}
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
			d.state = "preparing"
			done := make(chan struct{})
			d.prepareDone = done
			d.mu.Unlock()
			d.s.wg.Add(1)
			go func() {
				defer d.s.wg.Done()
				defer close(done)
				d.prepare()
			}()
		}
		return nil
	case *builderproto.Credit:
		return d.s.window.Credit(d.ref.DispatchID+"/"+message.Stream, message.Bytes)
	case *builderproto.Start:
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
			d.cancelAsked = true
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
	prefix, isolation, err := d.s.b.workspace.Prepare(d.ctx, staged)
	if err != nil {
		d.s.logf("abcp builder dispatch %s did not prepare: %v", shortID(d.ref.DispatchID), err)
		d.mu.Lock()
		d.state = "failed"
		d.mu.Unlock()
		_ = d.s.conn.Send(&builderproto.Failed{Ref: d.ref, Stage: "prepare", Code: "prepare", Words: bounded(err.Error())}, nil)
		return
	}
	d.mu.Lock()
	d.state, d.prefix = "prepared", prefix
	d.mu.Unlock()
	_ = d.s.conn.Send(&builderproto.Prepared{Ref: d.ref, ArgvPrefix: prefix, Isolation: isolation}, nil)
}

// checkStart refuses anything but the engine's command: argv[0] is the dispatch's Ralphex, the working folder the run's
// repository, and every PATH folder under a tool root is here.
func (d *dispatch) checkStart(start *builderproto.Start) error {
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
	if d.cancelAsked {
		cancel()
	}
	d.mu.Unlock()
	defer cancel()
	argv, cwd := d.s.b.workspace.Command(d.spec, argv, start.Cwd)
	// Each stream's Live runs in that stream's own copy, so each keeps its own offset.
	var stdoutOffset, stderrOffset int64
	sinks := &memorySink{data: map[string][]byte{}}
	command := supervisor.Command{
		Argv: argv, Cwd: cwd, Env: start.Env,
		Timeout: time.Duration(start.TimeoutMS) * time.Millisecond, WaitDelay: time.Duration(start.WaitDelayMS) * time.Millisecond,
		OutputLimitBytes: start.OutputLimitBytes,
		Stdout:           supervisor.EvidenceSink{Writer: sinks, Name: "stdout", Kind: "ralphex-stdout"},
		Stderr:           supervisor.EvidenceSink{Writer: sinks, Name: "stderr", Kind: "ralphex-stderr"},
		Started: func(pid, group int, at time.Time) {
			_ = d.s.conn.Send(&builderproto.Started{Ref: d.ref, CommandID: start.CommandID, PID: pid, PGID: group, StartedAt: builderproto.FormatTime(at)}, nil)
		},
		Live: func(stream string, kept []byte) {
			offset := &stdoutOffset
			if stream == "stderr" {
				offset = &stderrOffset
			}
			for len(kept) > 0 {
				chunk := kept[:min(len(kept), builderproto.ChunkBytes)]
				kept = kept[len(chunk):]
				if d.s.window.Acquire(d.ctx, d.ref.DispatchID+"/"+stream, int64(len(chunk))) != nil {
					return
				}
				_ = d.s.conn.Send(&builderproto.Output{Ref: d.ref, CommandID: start.CommandID, Stream: stream, Offset: *offset}, append([]byte(nil), chunk...))
				*offset += int64(len(chunk))
			}
		},
	}
	result, err := supervisor.New().Run(ctx, command)
	if err != nil && ctx.Err() != nil {
		// Cancelled before it could start: the command ends cancelled, as a local one cancelled then would.
		now := builderproto.FormatTime(time.Now())
		empty := builderproto.StreamSummary{Bytes: 0, SHA256: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"}
		_ = d.s.conn.Send(&builderproto.Exit{Ref: d.ref, CommandID: start.CommandID, Outcome: string(supervisor.OutcomeCanceled), ExitCode: -1,
			StartedAt: now, EndedAt: now, Stdout: empty, Stderr: empty}, nil)
		return
	}
	if err != nil {
		fail("start", err)
		return
	}
	summary := func(name string, truncated bool) builderproto.StreamSummary {
		sum := sha256.Sum256(sinks.data[name])
		return builderproto.StreamSummary{Bytes: int64(len(sinks.data[name])), SHA256: hex.EncodeToString(sum[:]), Truncated: truncated}
	}
	_ = d.s.conn.Send(&builderproto.Exit{Ref: d.ref, CommandID: start.CommandID, Outcome: string(result.Outcome), ExitCode: result.ExitCode,
		Signal: result.TerminatingSignal, StartedAt: builderproto.FormatTime(result.StartedAt), EndedAt: builderproto.FormatTime(result.EndedAt),
		Stdout: summary("stdout", result.StdoutTruncated), Stderr: summary("stderr", result.StderrTruncated)}, nil)
}

// remove kills what is left, removes the run's folder, its staging and its secrets, and, when answer, says released.
func (d *dispatch) remove(answer bool) {
	first := false
	d.removeOnce.Do(func() {
		first = true
		// The dispatch's context ends first, so a prepare under way stops (it makes no folder once it has ended) and a
		// command is killed; both are waited for before anything is removed.
		d.cancel()
		d.mu.Lock()
		prepared, done := d.prepareDone, d.commandDone
		d.mu.Unlock()
		if prepared != nil {
			<-prepared
		}
		if done != nil {
			<-done
		}
		for _, stream := range d.streams {
			if stream.file != nil {
				stream.file.Close()
			}
		}
		err := d.s.b.workspace.Remove(d.spec)
		if _, statErr := os.Lstat(d.s.b.workspace.Folder(d.spec)); err == nil && errors.Is(statErr, os.ErrNotExist) {
			// The marker in the staging goes only once the run's folder is gone: a folder left keeps its marker, so the
			// next start removes it rather than refusing it as not its own.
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
