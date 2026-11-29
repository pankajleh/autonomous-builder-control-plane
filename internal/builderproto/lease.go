package builderproto

import (
	"context"
	"errors"
	"io"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/supervisor"
)

// ErrNoBuilder says serve has no builder slot for the run now; its reason is the no_builder frame's.
type ErrNoBuilder struct{ Reason string }

func (e *ErrNoBuilder) Error() string { return "no builder slot: " + e.Reason }

// PermanentNoBuilder are the no_builder reasons that hold for a run's whole life: the pool is off, its lane is not
// pooled, neither its product task nor its delegated actor is one the pool file's dispatch_tasks and dispatch_accounts
// name, it is not the caller's, or it holds a lease already. The run then waits for a local slot only, and asks serve no more.
var PermanentNoBuilder = map[string]bool{"off": true, "lane": true, "account": true, "task": true, "not_owner": true, "held": true}

// ErrBuilderLost says the dispatch's builder was lost (no frame for its lost-after time, or its connection closed), or
// the relay to it was: the run fails as builder_lost (PR 2; PR 4 dispatches it again).
var ErrBuilderLost = errors.New("builder_lost")

// ErrOutputIncomplete says the output that arrived is not what the builder's exit counted: the command fails.
var ErrOutputIncomplete = errors.New("builder_output_incomplete")

// ErrPrepareFailed says the builder could not make the run's folder or start its wall.
var ErrPrepareFailed = errors.New("builder_prepare_failed")

// StreamSource is one of a dispatch's data streams, opened when it is sent.
type StreamSource struct {
	Name  string
	Limit int64
	Open  func(context.Context) (io.ReadCloser, error)
}

// Dispatcher reserves builder slots for one run (abcp run's side of the local socket).
type Dispatcher interface {
	Reserve(ctx context.Context, reserve Reserve) (Lease, error)
}

// Lease is one builder slot for one run, with its epoch. It runs the engine's command only (a run.CommandRunner).
type Lease interface {
	Reserved() Reserved
	// Prepare sends the dispatch and its streams, and answers the builder's prepared.
	Prepare(ctx context.Context, dispatch Dispatch, streams []StreamSource) (Prepared, error)
	// Run runs the engine's command on the builder: command.Argv is the engine's argv after the wall.
	Run(ctx context.Context, command supervisor.Command) (supervisor.Result, error)
	// Output answers the last command's streams as they arrived.
	Output() (stdout, stderr StreamSummary)
	// Release gives the slot back: the builder removes the run's folder, its staging and the secrets.
	Release(ctx context.Context) error
}
