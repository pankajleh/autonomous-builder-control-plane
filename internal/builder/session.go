package builder

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
)

// session is one connection to serve, from welcome until it ends.
type session struct {
	b       *Builder
	conn    *builderproto.Conn
	welcome builderproto.Welcome
	window  *builderproto.Window

	mu         sync.Mutex
	lastAck    time.Time
	seq        uint64
	draining   bool
	dispatches map[string]*dispatch
	// gone are the last dispatches removed without a release (dropped after a bad frame, or stale), so a later release
	// can say whether the run's folder is gone.
	gone      map[string]builderproto.Dispatch
	goneOrder []string
	wg        sync.WaitGroup
	// lostReason is why the session closed its connection itself (controller_gone), for the connection lost line.
	lostReason string
	// leased is how many of this builder's slots serve holds leases on (its leases frame).
	leased int
	// moveKind is the notice's kind once the machine is going (PR 4): every dispatch is moved, and none more taken.
	moveKind string
}

const maxGone = 64

// forget records a dispatch removed without a release.
func (s *session) forget(spec builderproto.Dispatch) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, known := s.gone[spec.DispatchID]; !known {
		s.goneOrder = append(s.goneOrder, spec.DispatchID)
	}
	s.gone[spec.DispatchID] = spec
	for len(s.goneOrder) > maxGone {
		delete(s.gone, s.goneOrder[0])
		s.goneOrder = s.goneOrder[1:]
	}
}

// releasedGone answers whether nothing of a dispatch this builder does not hold is left: one it refused never had a
// folder; one it dropped is removed only once its run's folder is gone.
func (s *session) releasedGone(id string) bool {
	s.mu.Lock()
	spec, dropped := s.gone[id]
	s.mu.Unlock()
	if !dropped {
		return true
	}
	_, err := os.Lstat(s.b.workspace.Folder(spec))
	return os.IsNotExist(err)
}

func newSession(b *Builder, conn *builderproto.Conn, welcome builderproto.Welcome) *session {
	return &session{b: b, conn: conn, welcome: welcome, window: builderproto.NewWindow(builderproto.WindowBytes), lastAck: time.Now(),
		dispatches: map[string]*dispatch{}, gone: map[string]builderproto.Dispatch{}}
}

func (s *session) logf(format string, args ...any) { fmt.Fprintf(s.b.cfg.Log, format+"\n", args...) }

// run reads serve's frames until the connection ends or the controller is gone; then every command is cancelled and
// every run folder removed at once: the next serve's generation fences them, and each run goes on afresh (PR 4).
func (s *session) run(ctx context.Context) {
	s.b.writeState(func(state *StateV1) {
		state.SessionID, state.Registered, state.Dispatches, state.Draining = s.welcome.SessionID, true, 0, s.b.draining.Load()
	})
	stop := make(chan struct{})
	var loops sync.WaitGroup
	loops.Add(2)
	go func() { defer loops.Done(); s.heartbeats(ctx, stop) }()
	go func() { defer loops.Done(); s.notices(stop) }()
	defer func() {
		close(stop)
		s.conn.Close()
		s.window.Close()
		loops.Wait()
		s.mu.Lock()
		all := make([]*dispatch, 0, len(s.dispatches))
		for _, d := range s.dispatches {
			all = append(all, d)
		}
		s.mu.Unlock()
		for _, d := range all {
			d.remove(false)
		}
		s.wg.Wait()
		s.b.writeState(func(state *StateV1) { state.SessionID, state.Registered, state.Dispatches = "", false, 0 })
	}()
	go func() {
		select {
		case <-ctx.Done():
			s.conn.CloseAfter(&builderproto.Bye{Reason: "stopping"}, 2*time.Second)
			s.logf("abcp builder bye sent reason=stopping")
		case <-stop:
		}
	}()
	for {
		frame, err := s.conn.Receive()
		if err != nil {
			if ctx.Err() == nil {
				s.mu.Lock()
				reason := s.lostReason
				s.mu.Unlock()
				if reason == "" {
					reason = "connection"
				}
				s.logf("abcp builder connection lost reason=%s detail=%q", reason, bounded(err.Error()))
			}
			return
		}
		switch message := frame.Message.(type) {
		case *builderproto.HeartbeatAck:
			s.mu.Lock()
			s.lastAck = time.Now()
			s.mu.Unlock()
		case *builderproto.Leases:
			if message.Count < 0 || message.Count > s.b.cfg.Slots {
				s.logf("abcp builder closes: serve said %d leases on %d slots", message.Count, s.b.cfg.Slots)
				return
			}
			s.mu.Lock()
			s.leased = message.Count
			s.mu.Unlock()
			s.changed()
		case *builderproto.Drain:
			s.mu.Lock()
			s.draining = true
			s.mu.Unlock()
			s.b.startDraining("serve")
		case *builderproto.Bye:
			s.logf("abcp builder connection lost reason=bye_from_serve")
			return
		case *builderproto.Dispatch:
			s.startDispatch(ctx, message)
		case *builderproto.Data, *builderproto.End, *builderproto.Credit, *builderproto.Start, *builderproto.Cancel, *builderproto.Release, *builderproto.Stale,
			*builderproto.Fetched, *builderproto.MoveRef, *builderproto.Attempt, *builderproto.Accept:
			ref := frame.Message.(builderproto.DispatchMessage).DispatchRef()
			s.mu.Lock()
			d := s.dispatches[ref.DispatchID]
			s.mu.Unlock()
			if d == nil && isRelease(message) {
				// A release of a dispatch this builder does not hold (it refused it, or dropped it after a bad frame):
				// released, removed when nothing of it is left here.
				_ = s.conn.Send(&builderproto.Released{Ref: ref, Removed: s.releasedGone(ref.DispatchID)}, nil)
				continue
			}
			if d == nil || d.ref != ref {
				if _, stale := message.(*builderproto.Stale); !stale {
					_ = s.conn.Send(&builderproto.Stale{Ref: ref}, nil)
				}
				continue
			}
			if err := d.handle(ctx, frame); err != nil {
				s.logf("abcp builder dispatch %s refused a frame: %v", shortID(ref.DispatchID), err)
				_ = s.conn.Send(&builderproto.Failed{Ref: ref, Stage: d.stage(), Code: "protocol", Words: bounded(err.Error())}, nil)
				d.remove(false)
			}
		default:
			s.logf("abcp builder closes: serve sent a %s frame", builderproto.TypeOf(frame.Message))
			return
		}
	}
}

func shortID(id string) string { return id[:min(8, len(id))] }

func isRelease(message builderproto.Message) bool {
	_, ok := message.(*builderproto.Release)
	return ok
}

func bounded(words string) string {
	if len(words) > 1024 {
		return words[:1024]
	}
	return words
}

func (s *session) heartbeats(ctx context.Context, stop <-chan struct{}) {
	every := time.Duration(s.welcome.HeartbeatSeconds) * time.Second
	if s.b.cfg.Timing.Heartbeat > 0 {
		every = s.b.cfg.Timing.Heartbeat
	}
	if every <= 0 {
		every = 10 * time.Second
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		s.mu.Lock()
		silent := time.Since(s.lastAck)
		s.seq++
		heartbeat := &builderproto.Heartbeat{Seq: s.seq, Draining: s.draining || s.b.draining.Load(), Dispatches: []builderproto.DispatchState{}}
		for _, d := range s.dispatches {
			heartbeat.Dispatches = append(heartbeat.Dispatches, builderproto.DispatchState{DispatchID: d.ref.DispatchID, Epoch: d.ref.Epoch, State: d.stage()})
		}
		heartbeat.FreeSlots = s.b.cfg.Slots - len(s.dispatches)
		s.mu.Unlock()
		if silent > s.b.cfg.Timing.ControllerGone {
			// The controller is gone (§3.5): every command stops and every run folder goes when the session ends.
			s.logf("abcp builder controller gone after %s without an ack", silent.Round(time.Second))
			s.mu.Lock()
			s.lostReason = "controller_gone"
			s.mu.Unlock()
			s.conn.Close()
			return
		}
		heartbeat.Load1, heartbeat.MemAvailableBytes, heartbeat.BuildsFreeBytes = load1(), memAvailable(), freeBytes(s.b.wall.BuildsRoot())
		_ = s.conn.Send(heartbeat, nil)
	}
}

// notices turns root's helper's notice file into a notice frame, once per notice; a notice of termination or Spot's
// interruption drains the builder and moves its dispatches (PR 4).
func (s *session) notices(stop <-chan struct{}) {
	ticker := time.NewTicker(s.b.cfg.Timing.NoticeEvery)
	defer ticker.Stop()
	sent, refused := NoticeV1{}, "-"
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
		notice, digest, err := readNotice(s.b.cfg.NoticeFile)
		if err != nil {
			// A notice file that does not read is said once per change of the file, never at every look.
			if !errors.Is(err, errNoFile) && digest != refused {
				refused = digest
				s.logf("abcp builder notice refused: %s %v", s.b.cfg.NoticeFile, err)
			}
			continue
		}
		if notice == sent {
			continue
		}
		sent = notice
		if s.conn.Send(&builderproto.Notice{Kind: notice.Kind, ActionAt: notice.ActionAt}, nil) == nil {
			s.logf("abcp builder notice sent kind=%q action_at=%q", notice.Kind, bounded(notice.ActionAt))
		}
		// The machine is going: it takes no new dispatch from now until it exits, and its dispatches move (PR 4).
		if notice.Kind == "terminating" || notice.Kind == "spot_interruption" {
			s.b.startDraining(notice.Kind)
			s.moveAll(notice)
		}
	}
}

// moveAll moves every dispatch off this builder, its machine going (PR 4): each running command stops as a cancel stops
// it, once its last bundle and appends have come back, well before the notice's action_at; a dispatch not started is
// refused as draining. The runs go on elsewhere, nothing lost, and the move never counts as a loss.
func (s *session) moveAll(notice NoticeV1) {
	by := s.b.moveBy(notice.ActionAt, time.Now())
	s.mu.Lock()
	if s.moveKind == "" {
		s.moveKind = notice.Kind
	}
	all := make([]*dispatch, 0, len(s.dispatches))
	for _, d := range s.dispatches {
		all = append(all, d)
	}
	s.mu.Unlock()
	for _, d := range all {
		d.move(notice.Kind, by)
	}
}

// changed writes the dispatches in the state file: the ones running here or the slots serve holds leases on, whichever
// is more, so a slot reserved before its dispatch arrives keeps scale-in protection on.
func (s *session) changed() {
	s.mu.Lock()
	count := max(len(s.dispatches), s.leased)
	s.mu.Unlock()
	s.b.writeState(func(state *StateV1) { state.Dispatches = count })
}

func load1() float64 {
	data, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return 0
	}
	value, _ := strconv.ParseFloat(fields[0], 64)
	return value
}

func memAvailable() uint64 {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if fields := strings.Fields(line); len(fields) >= 2 && fields[0] == "MemAvailable:" {
			value, _ := strconv.ParseUint(fields[1], 10, 64)
			return value * 1024
		}
	}
	return 0
}

func freeBytes(path string) uint64 {
	var stat syscall.Statfs_t
	if syscall.Statfs(path, &stat) != nil {
		return 0
	}
	return uint64(stat.Bavail) * uint64(stat.Bsize)
}
