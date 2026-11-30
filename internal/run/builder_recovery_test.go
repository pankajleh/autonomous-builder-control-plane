package run

import (
	"testing"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/domain"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/ledger"
)

// recoveryEvents is a run's ledger: RUN_CREATED, then each transition with its payload.
func recoveryEvents(t *testing.T, steps ...struct {
	to      domain.State
	payload map[string]any
}) []ledger.Event {
	t.Helper()
	created, err := ledger.NewEvent("run-fixture", string(domain.StateRunCreated), "abcp", "governed-runner")
	if err != nil {
		t.Fatal(err)
	}
	events := []ledger.Event{created}
	from := domain.StateRunCreated
	for _, step := range steps {
		event, err := ledger.NewEvent("run-fixture", "STATE_TRANSITION", "abcp", "ralphex-adapter")
		if err != nil {
			t.Fatal(err)
		}
		event.StateFrom, event.StateTo, event.Payload = from, step.to, step.payload
		if err := event.Validate(); err != nil {
			t.Fatal(err)
		}
		events = append(events, event)
		from = step.to
	}
	return events
}

type step = struct {
	to      domain.State
	payload map[string]any
}

// PR 4: the ledger counts a run's builder losses (a lost builder, a relay ended at a restart; never a move), and an
// attempt the run started itself after one is not its one resume after an interruption, which R6 keeps for SIGTERM.
func TestTheLedgerCountsBuilderLossesAndKeepsTheOneResume(t *testing.T) {
	builderRun := map[string]any{"isolation": map[string]any{"runs_on": map[string]any{"kind": "builder"}}}
	recovered := func(interruption string) map[string]any {
		return map[string]any{"isolation": map[string]any{"runs_on": map[string]any{"kind": "builder"}}, RecoveryOfKey: interruption}
	}
	steps := []step{
		{domain.StateAuthorityValidated, nil}, {domain.StateExecutionStarting, builderRun}, {domain.StateImplementing, nil},
		{domain.StateRecoveryRequired, map[string]any{"interruption": InterruptionBuilderLost, "recovery": RecoveryResume}},
		{domain.StateExecutionStarting, recovered(InterruptionBuilderLost)}, {domain.StateImplementing, nil},
		{domain.StateRecoveryRequired, map[string]any{"interruption": InterruptionBuilderMoved, "recovery": RecoveryResume}},
	}
	facts := InterruptionOf(recoveryEvents(t, steps...))
	if facts.BuilderLosses != 1 || facts.BuilderMoves != 1 || facts.Resumed || facts.Attempts != 2 || !facts.Resumable() || facts.Settled() {
		t.Fatalf("waiting at a move's RECOVERY_REQUIRED: %+v", facts)
	}
	steps = append(steps, step{domain.StateExecutionStarting, recovered(InterruptionBuilderMoved)}, step{domain.StateImplementing, nil},
		step{domain.StateRecoveryRequired, map[string]any{"interruption": InterruptionServeStopping, "recovery": RecoveryResume}},
		step{domain.StateExecutionStarting, recovered(InterruptionServeStopping)}, step{domain.StateImplementing, nil},
		step{domain.StateRecoveryRequired, map[string]any{"interruption": InterruptionBuilderRestart, "recovery": RecoveryResume}})
	// A planned restart (SERVE_STOPPING) is no loss; an unannounced one (BUILDER_RESTART) is.
	if facts := InterruptionOf(recoveryEvents(t, steps...)); facts.BuilderLosses != 2 || facts.BuilderMoves != 1 || facts.Resumed {
		t.Fatalf("after a restart: %+v", facts)
	}
	// R6's own resume, from a SIGTERM's RECOVERY_REQUIRED, is the run's one.
	steps = append(steps, step{domain.StateExecutionStarting, recovered(InterruptionBuilderRestart)}, step{domain.StateImplementing, nil},
		step{domain.StateRecoveryRequired, map[string]any{"interruption": InterruptionSIGTERM, "recovery": RecoveryResume}},
		step{domain.StateExecutionStarting, builderRun}, step{domain.StateImplementing, nil})
	if facts := InterruptionOf(recoveryEvents(t, steps...)); !facts.Resumed || facts.Resumable() || facts.BuilderLosses != 2 {
		t.Fatalf("after R6's resume: %+v", facts)
	}
}

// PR 4: a resumed run goes to a builder afresh only while no attempt of it ran on df-live-1: its local folder's
// repository is then ABCP's own mirror of its branch. One whose attempt ran here stays here, and one whose ledger does
// not read is asked about again (not a final answer).
func TestAResumedRunGoesToABuilderOnlyWhileNoAttemptRanHere(t *testing.T) {
	for name, want := range map[string]bool{"on builders": true, "here": false, "no ledger": false, "moved too often": false} {
		t.Run(name, func(t *testing.T) {
			f := NewDispatchFixture(t, "", "#!/bin/sh\nexit 0\n", nil)
			if name != "no ledger" {
				start := map[string]any{"isolation": map[string]any{"runs_on": map[string]any{"kind": "builder"}}}
				if name == "here" {
					start = map[string]any{"isolation": map[string]any{"kind": BuildIsolationKindV1}}
				}
				events, err := ledger.NewJSONLLedger(f.fixture.ledgerPath)
				if err != nil {
					t.Fatal(err)
				}
				steps := []step{{domain.StateAuthorityValidated, nil}, {domain.StateExecutionStarting, start}, {domain.StateImplementing, nil}}
				if name == "moved too often" {
					// One move more than a run may make on builders (MaxBuilderMoves): it goes on here.
					for move := 0; move <= MaxBuilderMoves; move++ {
						steps = append(steps, step{domain.StateRecoveryRequired, map[string]any{"interruption": InterruptionBuilderMoved, "recovery": RecoveryResume}},
							step{domain.StateExecutionStarting, start}, step{domain.StateImplementing, nil})
					}
				}
				for _, event := range recoveryEvents(t, append(steps, step{domain.StateHumanDecisionRequired, nil})...) {
					if err := events.Append(event); err != nil {
						t.Fatal(err)
					}
				}
				events.Close()
			}
			runner := dispatchRunner(t, f, &countingDispatcher{})
			runner.resume = true
			_, err := runner.dispatchable()
			if (err == nil) != want || name == "no ledger" && NotDispatchable(err) {
				t.Fatalf("a resumed run whose attempts ran %s: %v", name, err)
			}
		})
	}
}
