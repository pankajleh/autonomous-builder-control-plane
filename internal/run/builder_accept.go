package run

// Acceptance on builders (builder pool PR 5, docs/plans/builder-pool-protocol.md §15). With the pool file's
// accept_on_builders (abcp run --builder-accept), a run whose engine's command ran on a builder keeps that builder's
// lease through its branch acceptance, and the acceptance's commands run there: each phase in a fresh checkout of its
// own at the candidate head (the head df-live-1 holds after the bring-back, whose checks stay here), in a wall of its
// own, with acceptance-env-v1 and no engine key. The evidence comes back into the same sinks under the same names; only
// each command's acceptance-command-NNN.json names the builder. abcp run here still decides BRANCH_ACCEPTED, FAILED or
// VALIDATION_UNAVAILABLE from it. A builder that could not prepare the acceptance, or was lost or moved partway, makes
// the acceptance run again from its start here, in today's way, and that is never counted among the run's builder
// losses. A run whose engine ran here keeps its acceptance here, as does every run without the setting.

import (
	"context"
	"errors"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/acceptance"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/ledger"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/supervisor"
)

const (
	// AcceptanceLocalAfterKey names, in the acceptance's ending, why an acceptance meant for the run's builder ran here
	// instead (PR 5): AcceptanceLocalAfterLost or AcceptanceLocalAfterRefused.
	AcceptanceLocalAfterKey = "acceptance_local_after"
	// AcceptanceLocalAfterLost: the builder was lost (its heartbeat, its connection, serve's relay) or its machine went
	// (Spot's notice, scale-in) before or while the acceptance ran there.
	AcceptanceLocalAfterLost = "BUILDER_LOST"
	// AcceptanceLocalAfterRefused: the builder could not prepare the acceptance (a head other than its own, a checkout or
	// wall it could not make).
	AcceptanceLocalAfterRefused = "BUILDER_PREPARE_FAILED"
)

// SetBuilderAcceptance makes a run whose engine's command runs on a builder run its branch acceptance on that builder
// too (abcp run --builder-accept, which serve gives the runs it launches when the pool file says accept_on_builders).
// It must be configured before Run starts; without it, acceptance runs here as before.
func (r *Runner) SetBuilderAcceptance() error {
	if r == nil {
		return errors.New("runner is required")
	}
	r.lifecycleMu.Lock()
	defer r.lifecycleMu.Unlock()
	if r.started {
		return errors.New("runner has already started")
	}
	r.acceptOnBuilders = true
	return nil
}

// builderAcceptance is one acceptance phase on the run's builder: an acceptance.PlacedRunner whose commands go through
// the builder's lease in the phase's checkout and wall there.
type builderAcceptance struct {
	lease    builderproto.Lease
	phase    string
	prepared builderproto.AcceptPrepared
	// lost says the builder was lost or moved while one of the phase's commands ran there.
	lost error
}

func (b *builderAcceptance) Run(ctx context.Context, command supervisor.Command) (supervisor.Result, error) {
	result, err := b.lease.RunPhase(ctx, b.phase, command)
	if acceptanceMovesHere(err) && b.lost == nil {
		b.lost = err
	}
	return result, err
}

// Folders answers acceptance-env-v1's folders in the phase's folder on the builder.
func (b *builderAcceptance) Folders() map[string]string { return b.prepared.Folders }

// RunsOn names the builder in each command's metadata, as the engine's start evidence names it, with the phase and the
// evidence of the acceptance's own wall there.
func (b *builderAcceptance) RunsOn() map[string]any {
	reserved := b.lease.Reserved()
	return map[string]any{"kind": "builder", "instance_id": reserved.InstanceID, "slot": reserved.Slot, "dispatch_id": reserved.DispatchID,
		"epoch": reserved.Epoch, "abcp_sha256": reserved.AbcpSHA256, "phase": b.phase, "isolation": b.prepared.Isolation}
}

// acceptanceMovesHere reports whether an acceptance on a builder ends for its builder: lost (its heartbeat, its
// connection, serve's relay ended or serve stopping) or moved off a machine that is going. It then runs again from its
// start here.
func acceptanceMovesHere(err error) bool {
	return errors.Is(err, builderproto.ErrBuilderLost) || errors.Is(err, builderproto.ErrBuilderMoved)
}

// acceptOn runs the acceptance of target with executor: on the run's builder when lease is one (PR 5), in the phase's
// own checkout there at the candidate head; here otherwise. An acceptance the builder could not prepare, or whose
// builder was lost or moved partway, runs again from its start here, its evidence named beside what the builder
// wrote (-local) when the builder wrote any. It answers the acceptance, the builder's evidence of an acceptance it did
// not finish, and why it ran here after its builder ("" when it ran where it was meant to).
func (r *Runner) acceptOn(ctx context.Context, executor *acceptance.Executor, lease builderproto.Lease, phase string, target acceptance.Target) (acceptance.Result, []ledger.EvidenceRef, string, error) {
	if lease == nil {
		accepted, err := executor.Run(ctx, r.governed, target)
		return accepted, nil, "", err
	}
	remote := &builderAcceptance{lease: lease, phase: phase}
	here, local := "", executor
	var partial []ledger.EvidenceRef
	prepared, err := lease.Accept(ctx, builderproto.Accept{Phase: phase, Head: target.HeadSHA})
	switch {
	case err == nil:
		remote.prepared = prepared
		onBuilder := target
		onBuilder.RepositoryPath = prepared.Checkout
		accepted, err := executor.On(remote).Run(ctx, r.governed, onBuilder)
		if remote.lost == nil || ctx.Err() != nil {
			return accepted, nil, "", err
		}
		partial, here = accepted.EvidenceRefs(), AcceptanceLocalAfterLost
		if len(partial) > 0 {
			// Evidence is never written twice under one name: what runs here goes beside what the builder wrote.
			local = executor.Local(r.processes)
		}
	case ctx.Err() != nil:
		return acceptance.UnavailableResult(err.Error()), nil, "", err
	case acceptanceMovesHere(err):
		here = AcceptanceLocalAfterLost
	default:
		here = AcceptanceLocalAfterRefused
	}
	accepted, err := local.On(r.processes).Run(ctx, r.governed, target)
	return accepted, partial, here, err
}

// withAcceptanceHere names, in an acceptance's ending, why it ran here after its builder.
func withAcceptanceHere(payload map[string]any, here string) map[string]any {
	if here != "" {
		payload[AcceptanceLocalAfterKey] = here
	}
	return payload
}
