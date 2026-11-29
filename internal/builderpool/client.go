package builderpool

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/supervisor"
)

// Client is abcp run's side of the dispatch socket (abcp run --builder-dispatch-socket): it reserves a builder slot
// for its run and drives the dispatch through serve's relay. It checks the dispatch and epoch of every frame it acts
// on, as serve does.
type Client struct {
	socket       string
	ownerLeaseID string
	// Timing: how long the run waits past a command's timeout for its exit, and past a cancel.
	ExitGrace, CancelGrace, ReleaseWait time.Duration
}

// NewClient answers a client for the run whose active owner lease is ownerLeaseID.
func NewClient(socket, ownerLeaseID string) (*Client, error) {
	if socket == "" || !builderproto.ValidDigest(ownerLeaseID) {
		return nil, errors.New("the dispatch socket and the run's owner lease are required")
	}
	return &Client{socket: socket, ownerLeaseID: ownerLeaseID, ExitGrace: 2 * time.Minute, CancelGrace: 10 * time.Second, ReleaseWait: 30 * time.Second}, nil
}

// Reserve asks serve for a builder slot; serve answers at once. ErrNoBuilder says there is none now.
func (c *Client) Reserve(ctx context.Context, reserve builderproto.Reserve) (builderproto.Lease, error) {
	reserve.OwnerLeaseID = c.ownerLeaseID
	var dialer net.Dialer
	raw, err := dialer.DialContext(ctx, "unix", c.socket)
	if err != nil {
		return nil, &builderproto.ErrNoBuilder{Reason: "socket"}
	}
	header, err := builderproto.Encode(&reserve)
	if err != nil {
		raw.Close()
		return nil, err
	}
	_ = raw.SetDeadline(time.Now().Add(10 * time.Second))
	if err := builderproto.WriteFrame(raw, header, nil); err != nil {
		raw.Close()
		return nil, &builderproto.ErrNoBuilder{Reason: "socket"}
	}
	frame, err := builderproto.ReadFrame(raw)
	if err != nil {
		raw.Close()
		return nil, &builderproto.ErrNoBuilder{Reason: "socket"}
	}
	_ = raw.SetDeadline(time.Time{})
	switch answer := frame.Message.(type) {
	case *builderproto.NoBuilder:
		raw.Close()
		return nil, &builderproto.ErrNoBuilder{Reason: answer.Reason}
	case *builderproto.Reserved:
		if answer.LeaseWindowBytes < builderproto.ChunkBytes {
			raw.Close()
			return nil, fmt.Errorf("%w: serve reserved a lease with a window of %d bytes", builderproto.ErrFrame, answer.LeaseWindowBytes)
		}
		// Every stream the run sends is held to its own window and, together, to what serve lets the lease owe.
		l := &clientLease{client: c, reserved: *answer, ref: answer.Ref, conn: builderproto.NewConn(raw),
			window: builderproto.NewLeaseWindow(builderproto.WindowBytes, answer.LeaseWindowBytes), events: make(chan builderproto.Message, 64)}
		go l.read()
		return l, nil
	default:
		raw.Close()
		return nil, fmt.Errorf("%w: serve answered a reservation with %s", builderproto.ErrFrame, builderproto.TypeOf(frame.Message))
	}
}

type commandState struct {
	id             string
	limit          int64
	stdout, stderr *keptStream
}

type keptStream struct {
	data      bytes.Buffer
	truncated bool
}

type clientLease struct {
	client   *Client
	reserved builderproto.Reserved
	ref      builderproto.Ref
	conn     *builderproto.Conn
	window   *builderproto.Window
	events   chan builderproto.Message
	prefix   []string

	mu      sync.Mutex
	command *commandState
	lost    error
	retired bool
	output  [2]builderproto.StreamSummary
}

func (l *clientLease) Reserved() builderproto.Reserved { return l.reserved }

// read takes every frame from serve: credit and output are acted on here, the rest go to the waiting call.
func (l *clientLease) read() {
	defer close(l.events)
	defer l.window.Close()
	for {
		frame, err := l.conn.Receive()
		if err != nil {
			l.setLost(builderproto.ErrBuilderLost)
			return
		}
		message, ok := frame.Message.(builderproto.DispatchMessage)
		if !ok {
			l.setLost(fmt.Errorf("%w: serve relayed a %s frame", builderproto.ErrBuilderLost, builderproto.TypeOf(frame.Message)))
			l.conn.Close()
			return
		}
		if message.DispatchRef() != l.ref {
			_ = l.conn.Send(&builderproto.Stale{Ref: message.DispatchRef()}, nil)
			continue
		}
		switch message := message.(type) {
		case *builderproto.Credit:
			if l.window.Credit(message.Stream, message.Bytes) != nil {
				l.setLost(fmt.Errorf("%w: credit past what was sent", builderproto.ErrBuilderLost))
				l.conn.Close()
				return
			}
		case *builderproto.Output:
			if err := l.takeOutput(message, frame.Body); err != nil {
				l.setLost(err)
				l.conn.Close()
				return
			}
		case *builderproto.Lost:
			l.setLost(fmt.Errorf("%w: %s", builderproto.ErrBuilderLost, message.Reason))
			l.conn.Close()
			return
		case *builderproto.Stale:
			l.setLost(fmt.Errorf("%w: serve no longer holds this dispatch", builderproto.ErrBuilderLost))
			l.conn.Close()
			return
		default:
			select {
			case l.events <- message:
			default:
				l.setLost(fmt.Errorf("%w: the builder sent more than the run reads", builderproto.ErrFrame))
				l.conn.Close()
				return
			}
		}
	}
}

func (l *clientLease) setLost(err error) {
	l.mu.Lock()
	if l.lost == nil {
		l.lost = err
	}
	l.mu.Unlock()
}

func (l *clientLease) lostErr() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.lost == nil {
		return builderproto.ErrBuilderLost
	}
	return l.lost
}

// takeOutput keeps a command's output in the same bounded buffer the supervisor keeps, and gives credit back.
func (l *clientLease) takeOutput(message *builderproto.Output, body []byte) error {
	l.mu.Lock()
	command := l.command
	l.mu.Unlock()
	if command == nil || message.CommandID != command.id || len(body) == 0 {
		return fmt.Errorf("%w: output for no running command", builderproto.ErrFrame)
	}
	stream := command.stdout
	if message.Stream == "stderr" {
		stream = command.stderr
	} else if message.Stream != "stdout" {
		return fmt.Errorf("%w: output stream %q", builderproto.ErrFrame, message.Stream)
	}
	if message.Offset != int64(stream.data.Len()) || int64(stream.data.Len()+len(body)) > command.limit {
		return fmt.Errorf("%w: output of %s at %d, past what was kept", builderproto.ErrOutputIncomplete, message.Stream, message.Offset)
	}
	stream.data.Write(body)
	return l.conn.Send(&builderproto.Credit{Ref: l.ref, Stream: message.Stream, Bytes: int64(len(body))}, nil)
}

// wait answers the next event, or the lease's loss.
func (l *clientLease) wait(ctx context.Context) (builderproto.Message, error) {
	select {
	case message, ok := <-l.events:
		if !ok {
			return nil, l.lostErr()
		}
		return message, nil
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

func (l *clientLease) Prepare(ctx context.Context, dispatch builderproto.Dispatch, streams []builderproto.StreamSource) (builderproto.Prepared, error) {
	dispatch.Ref, dispatch.Slot = l.ref, l.reserved.Slot
	if err := l.conn.Send(&dispatch, nil); err != nil {
		return builderproto.Prepared{}, l.lostErr()
	}
	sending, stopSending := context.WithCancel(ctx)
	defer stopSending()
	sent := make(chan error, 1)
	go func() {
		for _, stream := range streams {
			reader, err := stream.Open(sending)
			if err != nil {
				sent <- fmt.Errorf("open the dispatch's %s: %w", stream.Name, err)
				return
			}
			_, _, err = builderproto.SendStream(sending, l.conn, l.window, l.ref, stream.Name, reader, stream.Limit)
			err = errors.Join(err, reader.Close())
			if err != nil {
				sent <- fmt.Errorf("send the dispatch's %s: %w", stream.Name, err)
				return
			}
		}
		sent <- nil
	}()
	for {
		select {
		case err := <-sent:
			if err != nil {
				return builderproto.Prepared{}, err
			}
			sent = nil
		case message, ok := <-l.events:
			if !ok {
				return builderproto.Prepared{}, l.lostErr()
			}
			switch message := message.(type) {
			case *builderproto.Prepared:
				if len(message.ArgvPrefix) > 0 && message.ArgvPrefix[len(message.ArgvPrefix)-1] != "--" {
					return builderproto.Prepared{}, fmt.Errorf("%w: the builder's wall arguments do not end with --", builderproto.ErrPrepareFailed)
				}
				l.prefix = append([]string{}, message.ArgvPrefix...)
				return *message, nil
			case *builderproto.Failed:
				return builderproto.Prepared{}, fmt.Errorf("%w: %s %s: %s", builderproto.ErrPrepareFailed, message.Stage, message.Code, message.Words)
			default:
				return builderproto.Prepared{}, fmt.Errorf("%w: a %s frame before prepared", builderproto.ErrFrame, builderproto.TypeOf(message))
			}
		case <-ctx.Done():
			return builderproto.Prepared{}, context.Cause(ctx)
		}
	}
}

var outcomes = map[supervisor.Outcome]bool{
	supervisor.OutcomeSucceeded: true, supervisor.OutcomeExited: true, supervisor.OutcomeSignaled: true, supervisor.OutcomeCanceled: true,
	supervisor.OutcomeTimedOut: true, supervisor.OutcomeOutputLimit: true, supervisor.OutcomeWaitDelay: true,
}

// Run starts the engine's command on the builder and keeps its output; at its exit, each stream goes to its evidence
// sink once, as supervisor.Runner.Run writes it. A context that ends sends cancel; an exit that does not come within
// the command's timeout and ExitGrace, or within the wait delay and CancelGrace of a cancel, ends the command here and
// retires the epoch.
func (l *clientLease) Run(ctx context.Context, command supervisor.Command) (supervisor.Result, error) {
	if len(command.Argv) == 0 || command.Cwd == "" || command.Stdout.Writer == nil || command.Stderr.Writer == nil {
		return supervisor.Result{}, errors.New("command argv, cwd and evidence sinks are required")
	}
	limit := command.OutputLimitBytes
	if limit == 0 {
		limit = supervisor.DefaultOutputLimitBytes
	}
	waitDelay := command.WaitDelay
	if waitDelay == 0 {
		waitDelay = supervisor.DefaultWaitDelay
	}
	state := &commandState{id: randomHex(8), limit: limit, stdout: &keptStream{}, stderr: &keptStream{}}
	l.mu.Lock()
	l.command = state
	l.mu.Unlock()
	result := supervisor.Result{ExitCode: -1, Argv: append(append([]string{}, l.prefix...), command.Argv...), Cwd: command.Cwd,
		Timeout: command.Timeout, WaitDelay: waitDelay, OutputLimitBytes: limit, StartedAt: time.Now().UTC()}
	if err := l.conn.Send(&builderproto.Start{Ref: l.ref, CommandID: state.id, Argv: command.Argv, Cwd: command.Cwd, Env: command.Env,
		TimeoutMS: command.Timeout.Milliseconds(), WaitDelayMS: waitDelay.Milliseconds(), OutputLimitBytes: limit}, nil); err != nil {
		return result, l.lostErr()
	}
	var deadline <-chan time.Time
	if command.Timeout > 0 {
		timer := time.NewTimer(command.Timeout + l.client.ExitGrace)
		defer timer.Stop()
		deadline = timer.C
	}
	var exit *builderproto.Exit
	cancelled := false
	var cancelWait <-chan time.Time
	done := ctx.Done()
	for exit == nil {
		select {
		case message, ok := <-l.events:
			if !ok {
				return result, l.lostErr()
			}
			switch message := message.(type) {
			case *builderproto.Started:
				if message.CommandID != state.id {
					return result, fmt.Errorf("%w: started for another command", builderproto.ErrFrame)
				}
				result.PID, result.ProcessGroupID = message.PID, message.PGID
				if at, err := builderproto.ParseTime(message.StartedAt); err == nil {
					result.StartedAt = at
				}
			case *builderproto.Exit:
				if message.CommandID != state.id {
					return result, fmt.Errorf("%w: exit for another command", builderproto.ErrFrame)
				}
				exit = message
			case *builderproto.Failed:
				return result, fmt.Errorf("start the engine's command on the builder: %s %s: %s", message.Stage, message.Code, message.Words)
			default:
				return result, fmt.Errorf("%w: a %s frame while the command runs", builderproto.ErrFrame, builderproto.TypeOf(message))
			}
		case <-done:
			done, cancelled = nil, true
			_ = l.conn.Send(&builderproto.Cancel{Ref: l.ref, CommandID: state.id, Reason: "cancelled"}, nil)
			timer := time.NewTimer(waitDelay + l.client.CancelGrace)
			defer timer.Stop()
			cancelWait = timer.C
		case <-cancelWait:
			l.retire()
			result.Outcome = supervisor.OutcomeCanceled
			return l.finish(command, state, result, nil)
		case <-deadline:
			_ = l.conn.Send(&builderproto.Cancel{Ref: l.ref, CommandID: state.id, Reason: "deadline"}, nil)
			l.retire()
			result.Outcome = supervisor.OutcomeTimedOut
			return l.finish(command, state, result, nil)
		}
	}
	outcome := supervisor.Outcome(exit.Outcome)
	if !outcomes[outcome] {
		return result, fmt.Errorf("%w: outcome %q", builderproto.ErrFrame, exit.Outcome)
	}
	if cancelled && outcome != supervisor.OutcomeCanceled && outcome != supervisor.OutcomeSucceeded {
		outcome = supervisor.OutcomeCanceled
	}
	result.Outcome, result.ExitCode, result.TerminatingSignal = outcome, exit.ExitCode, exit.Signal
	if at, err := builderproto.ParseTime(exit.StartedAt); err == nil {
		result.StartedAt = at
	}
	if at, err := builderproto.ParseTime(exit.EndedAt); err == nil {
		result.EndedAt = at
	}
	state.stdout.truncated, state.stderr.truncated = exit.Stdout.Truncated, exit.Stderr.Truncated
	return l.finish(command, state, result, exit)
}

// finish writes the kept streams to their sinks and checks them against the exit's counts: a gap or a difference fails
// the command as builder_output_incomplete.
func (l *clientLease) finish(command supervisor.Command, state *commandState, result supervisor.Result, exit *builderproto.Exit) (supervisor.Result, error) {
	l.mu.Lock()
	l.command = nil
	stdout, stderr := append([]byte(nil), state.stdout.data.Bytes()...), append([]byte(nil), state.stderr.data.Bytes()...)
	l.output = [2]builderproto.StreamSummary{summary(stdout, state.stdout.truncated), summary(stderr, state.stderr.truncated)}
	l.mu.Unlock()
	if result.EndedAt.IsZero() {
		result.EndedAt = time.Now().UTC()
	}
	result.StdoutTruncated, result.StderrTruncated = state.stdout.truncated, state.stderr.truncated
	var incomplete error
	if exit != nil && (exit.Stdout.Bytes != int64(len(stdout)) || exit.Stdout.SHA256 != l.output[0].SHA256 ||
		exit.Stderr.Bytes != int64(len(stderr)) || exit.Stderr.SHA256 != l.output[1].SHA256) {
		incomplete = fmt.Errorf("%w: the output that arrived is not what the builder's exit counted", builderproto.ErrOutputIncomplete)
	}
	stdoutRef, err := command.Stdout.Writer.WriteBytes(command.Stdout.Name, command.Stdout.Kind, stdout)
	if err != nil {
		return result, errors.Join(incomplete, fmt.Errorf("publish stdout evidence: %w", err))
	}
	result.StdoutRef = stdoutRef
	stderrRef, err := command.Stderr.Writer.WriteBytes(command.Stderr.Name, command.Stderr.Kind, stderr)
	if err != nil {
		return result, errors.Join(incomplete, fmt.Errorf("publish stderr evidence: %w", err))
	}
	result.StderrRef = stderrRef
	return result, incomplete
}

func summary(data []byte, truncated bool) builderproto.StreamSummary {
	sum := sha256.Sum256(data)
	return builderproto.StreamSummary{Bytes: int64(len(data)), SHA256: hex.EncodeToString(sum[:]), Truncated: truncated}
}

func (l *clientLease) Output() (builderproto.StreamSummary, builderproto.StreamSummary) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.output[0], l.output[1]
}

// retire ends the epoch from the run's side: the connection closes, serve cancels and releases the slot, and anything
// the builder sends later is stale.
func (l *clientLease) retire() {
	l.mu.Lock()
	l.retired = true
	l.mu.Unlock()
	l.conn.Close()
}

// Release asks the builder to remove the run's folder, staging and secrets, and waits for released or the loss.
func (l *clientLease) Release(ctx context.Context) error {
	l.mu.Lock()
	retired := l.retired
	l.mu.Unlock()
	if retired {
		return nil
	}
	defer l.conn.Close()
	if err := l.conn.Send(&builderproto.Release{Ref: l.ref}, nil); err != nil {
		return nil
	}
	wait, cancel := context.WithTimeout(context.WithoutCancel(ctx), l.client.ReleaseWait)
	defer cancel()
	for {
		message, err := l.wait(wait)
		if err != nil {
			// A lost builder or a closed relay: serve frees the lease, and the builder removes its folders on its own.
			return nil
		}
		if released, ok := message.(*builderproto.Released); ok {
			if !released.Removed {
				return errors.New("the builder did not remove the run's folder")
			}
			return nil
		}
	}
}
