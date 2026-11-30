package builderpool

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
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
			window: builderproto.NewLeaseWindow(builderproto.WindowBytes, answer.LeaseWindowBytes), events: make(chan builderproto.Message, 64),
			applies: make(chan pendingFetch, 4)}
		l.applyCtx, l.stopApplies = context.WithCancel(context.Background())
		go l.apply()
		go l.read()
		return l, nil
	default:
		raw.Close()
		return nil, fmt.Errorf("%w: serve answered a reservation with %s", builderproto.ErrFrame, builderproto.TypeOf(frame.Message))
	}
}

// NoteRecovery tells serve that the run starts its attempt again (PR 4), on a connection of its own, for serve's log.
// Best effort: a note that does not reach serve changes nothing of the run.
func (c *Client) NoteRecovery(ctx context.Context, recovery builderproto.Recovery) {
	recovery.OwnerLeaseID = c.ownerLeaseID
	header, err := builderproto.Encode(&recovery)
	if err != nil {
		return
	}
	dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var dialer net.Dialer
	raw, err := dialer.DialContext(dialCtx, "unix", c.socket)
	if err != nil {
		return
	}
	defer raw.Close()
	_ = raw.SetDeadline(time.Now().Add(5 * time.Second))
	_ = builderproto.WriteFrame(raw, header, nil)
	// serve closes the connection once it has logged the note.
	_, _ = builderproto.ReadFrame(raw)
}

type commandState struct {
	id string
	// phase is the acceptance phase the command is one of (PR 5), "" for the engine's.
	phase          string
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
	// accepting are the acceptance phases the builder prepared (PR 5), each with its wall's arguments up to "--".
	accepting map[string][]string

	// What the builder brings back (PR 3): the fetch whose bundle is arriving, the fetches waiting to be applied (one
	// at a time: the builder sends the next once the last is answered), and the folder the bundles arrive in.
	applies      chan pendingFetch
	applying     sync.WaitGroup
	applyCtx     context.Context
	stopApplies  context.CancelFunc
	inbound      *pendingFetch
	lastSeq      uint64
	fetchDir     string
	broughtBytes int64

	mu        sync.Mutex
	command   *commandState
	lost      error
	retired   bool
	output    [2]builderproto.StreamSummary
	bringBack builderproto.BringBack
	head      string
	refused   int
}

// pendingFetch is one fetch-back: its frame, and its bundle as it arrives.
type pendingFetch struct {
	fetch    builderproto.Fetch
	path     string
	file     *os.File
	receiver *builderproto.Receiver
}

func (l *clientLease) Reserved() builderproto.Reserved { return l.reserved }

// read takes every frame from serve: credit, output and what the builder brings back are acted on here, the rest go
// to the waiting call.
func (l *clientLease) read() {
	defer close(l.events)
	defer l.window.Close()
	defer func() {
		// The applier ends once the fetches queued are answered (refused stale: the lease no longer holds its epoch).
		l.stopApplies()
		if l.inbound != nil {
			l.inbound.file.Close()
			os.Remove(l.inbound.path)
			l.inbound = nil
		}
		close(l.applies)
	}()
	for {
		frame, err := l.conn.Receive()
		if err != nil {
			if builderproto.ConnectionEnded(err) {
				// serve's relay ended without a lost frame or its bye first: serve itself went (PR 4: recovered with
				// reason restart, counted).
				l.setLost(fmt.Errorf("%w: %w", builderproto.ErrBuilderLost, builderproto.ErrRelayEnded))
			} else {
				// A frame cut short, too large or that does not decode is the relay broken, not serve gone.
				l.setLost(fmt.Errorf("%w: the relay broke: %w", builderproto.ErrBuilderLost, err))
			}
			return
		}
		if bye, ok := frame.Message.(*builderproto.Bye); ok {
			// serve is stopping (its own SIGTERM, a planned restart) and says so before it closes the relay: the run
			// recovers, never charged a loss (PR 4).
			l.setLost(fmt.Errorf("%w: %w: %s", builderproto.ErrBuilderLost, builderproto.ErrServeStopping, bounded(bye.Reason, 64)))
			l.conn.Close()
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
		case *builderproto.Fetch, *builderproto.Data, *builderproto.End, *builderproto.Append:
			if err := l.takeBringBack(message, frame.Body); err != nil {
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

// SetBringBack names what the run does with what the builder brings back.
func (l *clientLease) SetBringBack(bringBack builderproto.BringBack) {
	l.mu.Lock()
	l.bringBack = bringBack
	l.mu.Unlock()
}

// Head answers the run's branch on the builder at the last command's exit.
func (l *clientLease) Head() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.head
}

// Refused answers how many appends the run refused to mirror.
func (l *clientLease) Refused() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.refused
}

// current reports whether the lease still holds its epoch: not lost, not stale, not retired. A fetch is applied only
// while it does, checked under the setup lease.
func (l *clientLease) current() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lost == nil && !l.retired
}

// takeBringBack takes a fetch, its bundle's chunks and end, and the appends of the progress files and session logs.
// A frame out of its order (a fetch while one is in flight, a chunk of no fetch's bundle) breaks the protocol and ends
// the lease; an append the run refuses to mirror is counted, and its credit given back as for any other.
func (l *clientLease) takeBringBack(message builderproto.DispatchMessage, body []byte) error {
	switch message := message.(type) {
	case *builderproto.Fetch:
		if message.Seq != l.lastSeq+1 || l.inbound != nil || !commitID(message.Head) || !commitID(message.Previous) || message.Bundle && message.Head == message.Previous {
			return fmt.Errorf("%w: fetch %d out of its order or naming no commits", builderproto.ErrFrame, message.Seq)
		}
		l.lastSeq = message.Seq
		pending := pendingFetch{fetch: *message}
		if !message.Bundle {
			l.queue(pending)
			return nil
		}
		if l.fetchDir == "" {
			dir, err := l.bundleDir()
			if err != nil {
				return err
			}
			l.fetchDir = dir
		}
		file, err := os.CreateTemp(l.fetchDir, "fetch-*.bundle")
		if err != nil {
			return err
		}
		pending.path, pending.file = file.Name(), file
		pending.receiver = builderproto.NewReceiver(builderproto.FetchStream(message.Seq), builderproto.MaxFetchBundleBytes)
		l.inbound = &pending
	case *builderproto.Data:
		if l.inbound == nil || message.Stream != l.inbound.receiver.Stream {
			return fmt.Errorf("%w: data on %q, which no fetch carries", builderproto.ErrFrame, message.Stream)
		}
		if err := l.spend(len(body)); err != nil {
			return err
		}
		if err := l.inbound.receiver.Take(message.Offset, body); err != nil {
			return err
		}
		if _, err := l.inbound.file.Write(body); err != nil {
			return err
		}
		return l.conn.Send(&builderproto.Credit{Ref: l.ref, Stream: message.Stream, Bytes: int64(len(body))}, nil)
	case *builderproto.End:
		if l.inbound == nil || message.Stream != l.inbound.receiver.Stream {
			return fmt.Errorf("%w: the end of %q, which no fetch carries", builderproto.ErrFrame, message.Stream)
		}
		pending := *l.inbound
		l.inbound = nil
		err := errors.Join(pending.receiver.End(message.Bytes, message.SHA256), pending.file.Sync(), pending.file.Close())
		if err != nil {
			os.Remove(pending.path)
			return fmt.Errorf("%w: %v", builderproto.ErrFrame, err)
		}
		pending.file = nil
		l.queue(pending)
	case *builderproto.Append:
		// An append with no body is the builder's notice that the file is no longer one to append to (shorter, or a byte
		// changed before its end): refused, and no credit is owed for it.
		if len(body) > builderproto.ChunkBytes {
			return fmt.Errorf("%w: an append of %d bytes", builderproto.ErrFrame, len(body))
		}
		if err := l.spend(len(body)); err != nil {
			return err
		}
		l.mu.Lock()
		bringBack := l.bringBack
		l.mu.Unlock()
		refused := bringBack == nil
		if !refused {
			err := bringBack.Append(*message, body)
			if errors.Is(err, builderproto.ErrMirrorRefusedOften) {
				return fmt.Errorf("%w: %v", builderproto.ErrBringBackFailed, err)
			}
			refused = err != nil
		}
		if refused {
			l.mu.Lock()
			l.refused++
			l.mu.Unlock()
		}
		if len(body) > 0 {
			return l.conn.Send(&builderproto.Credit{Ref: l.ref, Stream: builderproto.AppendStream(message.Kind, message.Name), Bytes: int64(len(body))}, nil)
		}
	}
	return nil
}

// spend counts n bytes brought back against the dispatch's budget: past it the lease ends, and the run stops as its
// bring-back failing.
func (l *clientLease) spend(n int) error {
	budget := l.reserved.BringBackBudgetBytes
	if budget <= 0 {
		budget = builderproto.DefaultBringBackBudgetBytes
	}
	l.broughtBytes += int64(n)
	if l.broughtBytes > budget {
		return fmt.Errorf("%w: the builder brought back more than the dispatch's budget of %d bytes", builderproto.ErrBringBackFailed, budget)
	}
	return nil
}

// bundleDir answers the folder the lease's bundles arrive in: the run's, on the product repository's filesystem, or a
// private temporary folder for a lease that brings nothing back.
func (l *clientLease) bundleDir() (string, error) {
	l.mu.Lock()
	bringBack := l.bringBack
	l.mu.Unlock()
	if bringBack != nil {
		return bringBack.BundleDir()
	}
	return os.MkdirTemp("", "abcp-fetch-back-")
}

func (l *clientLease) queue(pending pendingFetch) {
	l.applying.Add(1)
	select {
	case l.applies <- pending:
	default:
		// The builder sends a fetch only once the last is answered, so the queue never fills; one that would is refused.
		l.applying.Done()
		os.Remove(pending.path)
		_ = l.conn.Send(&builderproto.Fetched{Ref: l.ref, Seq: pending.fetch.Seq, Head: pending.fetch.Previous, Refused: builderproto.RefusedUnavailable}, nil)
	}
}

// apply applies each fetch in turn, apart from the reader, so a fetch waiting for the setup lease never holds a
// heartbeat, the output or a credit, then answers fetched and, when the review base moved, move_ref.
func (l *clientLease) apply() {
	for pending := range l.applies {
		l.mu.Lock()
		bringBack := l.bringBack
		l.mu.Unlock()
		head, refused, move := pending.fetch.Previous, builderproto.RefusedUnavailable, (*builderproto.MoveRef)(nil)
		if bringBack != nil && l.current() {
			head, refused, move = bringBack.Fetch(l.applyCtx, pending.fetch, pending.path, l.current)
		} else if !l.current() {
			refused = builderproto.RefusedStale
		}
		if pending.path != "" {
			os.Remove(pending.path)
		}
		_ = l.conn.Send(&builderproto.Fetched{Ref: l.ref, Seq: pending.fetch.Seq, Head: head, Refused: refused}, nil)
		if move != nil {
			move.Ref = l.ref
			_ = l.conn.Send(move, nil)
		}
		l.applying.Done()
	}
}

// waitApplied waits for the fetches being applied, or, once ctx has ended, CancelGrace at most before it ends them.
func (l *clientLease) waitApplied(ctx context.Context) {
	applied := make(chan struct{})
	go func() {
		l.applying.Wait()
		close(applied)
	}()
	select {
	case <-applied:
		return
	case <-ctx.Done():
	}
	timer := time.NewTimer(l.client.CancelGrace)
	defer timer.Stop()
	select {
	case <-applied:
	case <-timer.C:
		l.stopApplies()
		<-applied
	}
}

func commitID(value string) bool {
	return len(value) == 40 && strings.Trim(value, "0123456789abcdef") == ""
}

// takeOutput keeps a command's output in the same bounded buffer the supervisor keeps, and gives credit back.
func (l *clientLease) takeOutput(message *builderproto.Output, body []byte) error {
	l.mu.Lock()
	command := l.command
	l.mu.Unlock()
	if command == nil || message.CommandID != command.id || message.Phase != command.phase || len(body) == 0 {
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
	return l.prepare(ctx, &dispatch, streams)
}

// Attempt sends R3's fresh attempt and its files; the builder removes the run's worktree inside its wall, makes the
// attempt's files, builds its wall again and answers prepared.
func (l *clientLease) Attempt(ctx context.Context, attempt builderproto.Attempt, streams []builderproto.StreamSource) (builderproto.Prepared, error) {
	attempt.Ref = l.ref
	return l.prepare(ctx, &attempt, streams)
}

func (l *clientLease) prepare(ctx context.Context, message builderproto.Message, streams []builderproto.StreamSource) (builderproto.Prepared, error) {
	if err := l.conn.Send(message, nil); err != nil {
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
				if message.Stage == "prepare" && (message.Code == "draining" || message.Code == "busy") {
					return builderproto.Prepared{}, fmt.Errorf("%w: %s", builderproto.ErrBuilderBusy, message.Code)
				}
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
	return l.run(ctx, "", l.prefix, command)
}

// Accept asks the builder for an acceptance phase (PR 5) and waits for its accept_prepared: the phase's checkout at the
// candidate head and its wall. A builder that refuses it answers ErrPrepareFailed, or ErrBuilderMoved when its machine
// is going; a lost one ErrBuilderLost.
func (l *clientLease) Accept(ctx context.Context, accept builderproto.Accept) (builderproto.AcceptPrepared, error) {
	if !builderproto.AcceptancePhase(accept.Phase) || !commitID(accept.Head) {
		return builderproto.AcceptPrepared{}, errors.New("an acceptance phase and its candidate head are required")
	}
	accept.Ref = l.ref
	if err := l.conn.Send(&accept, nil); err != nil {
		return builderproto.AcceptPrepared{}, l.lostErr()
	}
	for {
		select {
		case message, ok := <-l.events:
			if !ok {
				return builderproto.AcceptPrepared{}, l.lostErr()
			}
			switch message := message.(type) {
			case *builderproto.AcceptPrepared:
				if message.Phase != accept.Phase || message.Checkout == "" || len(message.ArgvPrefix) > 0 && message.ArgvPrefix[len(message.ArgvPrefix)-1] != "--" {
					return builderproto.AcceptPrepared{}, fmt.Errorf("%w: the builder prepared another phase, no checkout or wall arguments that do not end with --", builderproto.ErrPrepareFailed)
				}
				l.mu.Lock()
				if l.accepting == nil {
					l.accepting = map[string][]string{}
				}
				l.accepting[message.Phase] = append([]string{}, message.ArgvPrefix...)
				l.mu.Unlock()
				return *message, nil
			case *builderproto.Failed:
				if message.Code == "draining" {
					// The builder's machine is going: the acceptance runs elsewhere.
					return builderproto.AcceptPrepared{}, fmt.Errorf("%w: %s at %s", builderproto.ErrBuilderMoved, message.Code, message.Stage)
				}
				return builderproto.AcceptPrepared{}, fmt.Errorf("%w: %s %s: %s", builderproto.ErrPrepareFailed, message.Stage, message.Code, message.Words)
			default:
				return builderproto.AcceptPrepared{}, fmt.Errorf("%w: a %s frame before accept_prepared", builderproto.ErrFrame, builderproto.TypeOf(message))
			}
		case <-ctx.Done():
			return builderproto.AcceptPrepared{}, context.Cause(ctx)
		}
	}
}

// RunPhase runs one command of an acceptance phase the builder prepared, as Run runs the engine's: its output kept and
// written to its sinks at exit, checked against the exit's counts.
func (l *clientLease) RunPhase(ctx context.Context, phase string, command supervisor.Command) (supervisor.Result, error) {
	l.mu.Lock()
	prefix, prepared := l.accepting[phase]
	l.mu.Unlock()
	if !builderproto.AcceptancePhase(phase) || !prepared {
		return supervisor.Result{}, fmt.Errorf("the acceptance phase %q is not prepared on the builder", phase)
	}
	return l.run(ctx, phase, prefix, command)
}

// run starts one command of the phase ("" for the engine's) after its wall's arguments.
func (l *clientLease) run(ctx context.Context, phase string, prefix []string, command supervisor.Command) (supervisor.Result, error) {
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
	state := &commandState{id: randomHex(8), phase: phase, limit: limit, stdout: &keptStream{}, stderr: &keptStream{}}
	l.mu.Lock()
	l.command = state
	l.mu.Unlock()
	result := supervisor.Result{ExitCode: -1, Argv: append(append([]string{}, prefix...), command.Argv...), Cwd: command.Cwd,
		Timeout: command.Timeout, WaitDelay: waitDelay, OutputLimitBytes: limit, StartedAt: time.Now().UTC()}
	if err := l.conn.Send(&builderproto.Start{Ref: l.ref, CommandID: state.id, Phase: phase, Argv: command.Argv, Cwd: command.Cwd, Env: command.Env,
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
				if message.CommandID != state.id || message.Phase != phase {
					return result, fmt.Errorf("%w: started for another command", builderproto.ErrFrame)
				}
				result.PID, result.ProcessGroupID = message.PID, message.PGID
				if at, err := builderproto.ParseTime(message.StartedAt); err == nil {
					result.StartedAt = at
				}
			case *builderproto.Exit:
				if message.CommandID != state.id || message.Phase != phase || message.Head != "" && (phase != "" || !commitID(message.Head)) ||
					message.Moved != "" && message.Moved != "spot_interruption" && message.Moved != "terminating" {
					return result, fmt.Errorf("%w: exit for another command", builderproto.ErrFrame)
				}
				if phase == "" {
					// The builder answers exit once its last fetch-back is answered; whatever is still being applied is waited
					// for, so the run goes on with all of it. A run being stopped waits at most CancelGrace more: then what is
					// left is given up (refused stale), so a cancel never waits behind another run's setup lease. An
					// acceptance's command brings nothing back, and names no head.
					l.waitApplied(ctx)
					l.mu.Lock()
					l.head = message.Head
					l.mu.Unlock()
				}
				exit = message
			case *builderproto.Failed:
				if message.Code == "draining" {
					// The builder's machine is going and the command never started there: the run goes on elsewhere.
					return result, fmt.Errorf("%w: %s at %s", builderproto.ErrBuilderMoved, message.Code, message.Stage)
				}
				what := "the engine's command"
				if phase != "" {
					what = "an acceptance command"
				}
				return result, fmt.Errorf("start %s on the builder: %s %s: %s", what, message.Stage, message.Code, message.Words)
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
	result, err := l.finish(command, state, result, exit)
	if err == nil && exit.Moved != "" && outcome == supervisor.OutcomeCanceled && !cancelled {
		// The builder stopped the command itself, its machine going, once its work came back (PR 4): the run goes on
		// elsewhere. A command that ended on its own first, or one the run cancelled, ends as it did.
		err = fmt.Errorf("%w: %s", builderproto.ErrBuilderMoved, exit.Moved)
	}
	return result, err
}

// finish writes the kept streams to their sinks and checks them against the exit's counts: a gap or a difference fails
// the command as builder_output_incomplete.
func (l *clientLease) finish(command supervisor.Command, state *commandState, result supervisor.Result, exit *builderproto.Exit) (supervisor.Result, error) {
	l.mu.Lock()
	l.command = nil
	stdout, stderr := append([]byte(nil), state.stdout.data.Bytes()...), append([]byte(nil), state.stderr.data.Bytes()...)
	output := [2]builderproto.StreamSummary{summary(stdout, state.stdout.truncated), summary(stderr, state.stderr.truncated)}
	if state.phase == "" {
		// Output answers the engine's command's streams; an acceptance's are its own evidence.
		l.output = output
	}
	l.mu.Unlock()
	if result.EndedAt.IsZero() {
		result.EndedAt = time.Now().UTC()
	}
	result.StdoutTruncated, result.StderrTruncated = state.stdout.truncated, state.stderr.truncated
	var incomplete error
	if exit != nil && (exit.Stdout.Bytes != int64(len(stdout)) || exit.Stdout.SHA256 != output[0].SHA256 ||
		exit.Stderr.Bytes != int64(len(stderr)) || exit.Stderr.SHA256 != output[1].SHA256) {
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

// removeFetchDir removes the folder the bundles arrived in, once the reader has ended.
func (l *clientLease) removeFetchDir() {
	l.conn.Close()
	<-l.events
	for range l.events {
	}
	l.applying.Wait()
	if l.fetchDir != "" {
		os.RemoveAll(l.fetchDir)
	}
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
func (l *clientLease) Release(ctx context.Context) error { return l.ReleaseBecause(ctx, "") }

// ReleaseBecause is Release with the reason serve logs (builderproto.ReleasePaused).
func (l *clientLease) ReleaseBecause(ctx context.Context, reason string) error {
	defer l.removeFetchDir()
	l.mu.Lock()
	retired := l.retired
	l.mu.Unlock()
	if retired {
		return nil
	}
	defer l.conn.Close()
	if err := l.conn.Send(&builderproto.Release{Ref: l.ref, Reason: reason}, nil); err != nil {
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
