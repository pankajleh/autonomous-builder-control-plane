package builder

import (
	"context"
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
	wg         sync.WaitGroup
}

func newSession(b *Builder, conn *builderproto.Conn, welcome builderproto.Welcome) *session {
	return &session{b: b, conn: conn, welcome: welcome, window: builderproto.NewWindow(builderproto.WindowBytes), lastAck: time.Now(), dispatches: map[string]*dispatch{}}
}

func (s *session) logf(format string, args ...any) { fmt.Fprintf(s.b.cfg.Log, format+"\n", args...) }

// run reads serve's frames until the connection ends or the controller is gone; then every command is cancelled and
// every run folder removed (PR 2 resumes nothing).
func (s *session) run(ctx context.Context) {
	s.b.writeState(func(state *StateV1) {
		state.SessionID, state.Registered, state.Dispatches, state.Draining = s.welcome.SessionID, true, 0, false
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
		case <-stop:
		}
	}()
	for {
		frame, err := s.conn.Receive()
		if err != nil {
			if ctx.Err() == nil {
				s.logf("abcp builder lost the controller: %v", err)
			}
			return
		}
		switch message := frame.Message.(type) {
		case *builderproto.HeartbeatAck:
			s.mu.Lock()
			s.lastAck = time.Now()
			s.mu.Unlock()
		case *builderproto.Drain:
			s.mu.Lock()
			s.draining = true
			s.mu.Unlock()
			s.b.writeState(func(state *StateV1) { state.Draining = true })
		case *builderproto.Bye:
			return
		case *builderproto.Dispatch:
			s.startDispatch(ctx, message)
		case *builderproto.Data, *builderproto.End, *builderproto.Credit, *builderproto.Start, *builderproto.Cancel, *builderproto.Release, *builderproto.Stale:
			ref := frame.Message.(builderproto.DispatchMessage).DispatchRef()
			s.mu.Lock()
			d := s.dispatches[ref.DispatchID]
			s.mu.Unlock()
			if d == nil && isRelease(message) {
				// A release of a dispatch this builder does not hold (it refused it, or dropped it after a bad frame):
				// nothing of it is here, so it is released.
				_ = s.conn.Send(&builderproto.Released{Ref: ref, Removed: true}, nil)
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
		heartbeat := &builderproto.Heartbeat{Seq: s.seq, Draining: s.draining, Dispatches: []builderproto.DispatchState{}}
		for _, d := range s.dispatches {
			heartbeat.Dispatches = append(heartbeat.Dispatches, builderproto.DispatchState{DispatchID: d.ref.DispatchID, Epoch: d.ref.Epoch, State: d.stage()})
		}
		heartbeat.FreeSlots = s.b.cfg.Slots - len(s.dispatches)
		s.mu.Unlock()
		if silent > s.b.cfg.Timing.ControllerGone {
			// The controller is gone (§3.5): every command stops and every run folder goes when the session ends.
			s.logf("abcp builder controller gone after %s without an ack", silent.Round(time.Second))
			s.conn.Close()
			return
		}
		heartbeat.Load1, heartbeat.MemAvailableBytes, heartbeat.BuildsFreeBytes = load1(), memAvailable(), freeBytes(s.b.wall.BuildsRoot())
		_ = s.conn.Send(heartbeat, nil)
	}
}

// notices turns root's helper's notice file into a notice frame, once per notice (PR 4 acts on it).
func (s *session) notices(stop <-chan struct{}) {
	ticker := time.NewTicker(s.b.cfg.Timing.NoticeEvery)
	defer ticker.Stop()
	sent := NoticeV1{}
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
		var notice NoticeV1
		if readSmall(s.b.cfg.NoticeFile, &notice) != nil || notice == sent {
			continue
		}
		if notice.Kind != "spot_interruption" && notice.Kind != "rebalance" && notice.Kind != "terminating" {
			continue
		}
		sent = notice
		_ = s.conn.Send(&builderproto.Notice{Kind: notice.Kind, ActionAt: notice.ActionAt}, nil)
	}
}

func (s *session) changed() {
	s.mu.Lock()
	count := len(s.dispatches)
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
