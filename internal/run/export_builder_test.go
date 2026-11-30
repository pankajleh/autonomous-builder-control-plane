//go:build linux

package run

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/authority"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/domain"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/ledger"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/recovery"
)

// The builder pool's tests (package run_test, which may import internal/builder and internal/builderpool) reach the
// run fixtures through these.

// LaneKeyForTests is the dispatch fixture's lane key.
const LaneKeyForTests = "sk-builder-pool-lane-key-never-recorded"

// DispatchFixture is a walled, dispatchable run: a worktree run on the codex-api lane (its own home and key), with one
// read path, an untracked plan (so a plan copy) and a wall file whose bubblewrap is the one given (a fake when empty).
type DispatchFixture struct {
	fixture  runFixture
	Wall     *Wall
	WallFile string
	Home     string
	Builds   string
	Ralphex  string
	LaneHome string
	ReadPath string
	Root     string
}

// NewDispatchFixture makes the fixture; script is its Ralphex, and edit changes the manifest last.
func NewDispatchFixture(t *testing.T, bwrap, script string, edit func(*authority.Manifest)) *DispatchFixture {
	t.Helper()
	wall, dirs, err := writeTestWall(t, bwrap, nil)
	if err != nil {
		t.Fatal(err)
	}
	version := filepath.Join(dirs.reads, testApp, "v1", "files")
	if err := os.MkdirAll(version, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(version, "index.html"), []byte("<p>the app's earlier version</p>\n"), 0o600)
	return newDispatchFixture(t, wall, dirs, version, "run-fixture", script, edit)
}

// Another answers another run, runID, on the same wall (so the same builder can take it).
func (f *DispatchFixture) Another(t *testing.T, runID, script string, edit func(*authority.Manifest)) *DispatchFixture {
	t.Helper()
	dirs := wallDirs{root: f.Root, builds: f.Builds, home: f.Home, file: f.WallFile}
	return newDispatchFixture(t, f.Wall, dirs, f.ReadPath, runID, script, edit)
}

func newDispatchFixture(t *testing.T, wall *Wall, dirs wallDirs, version, runID, script string, edit func(*authority.Manifest)) *DispatchFixture {
	t.Helper()
	fixture := newRunFixtureWithScript(t, script, authority.WorktreePolicy{Enabled: true, Branch: "abcp/run-fixture"}, commandPath(t, "true"))
	configureIgnoredAuthorityPlan(t, &fixture, []byte("### Task 1: walled work\n\n- [ ] implement it\n"))
	laneHome := filepath.Join(t.TempDir(), "codex-api")
	if err := os.MkdirAll(laneHome, 0o700); err != nil {
		t.Fatal(err)
	}
	laneFile := filepath.Join(t.TempDir(), "codex-api.env")
	writeTestFile(t, laneFile, []byte("CODEX_HOME="+laneHome+"\nOPENAI_API_KEY="+LaneKeyForTests+"\n"), 0o600)
	manifest := fixture.authority.Manifest()
	manifest.RunID = runID
	manifest.Isolation = &authority.IsolationManifest{RunFolder: wall.RunFolder(manifest.RunID), ReadPaths: []string{version}, ProductTaskID: testApp}
	manifest.Executor.Lane, manifest.Executor.LaneFile = "codex-api", laneFile
	if edit != nil {
		edit(&manifest)
	}
	fixture.authority = fixture.admit(t, manifest)
	return &DispatchFixture{fixture: fixture, Wall: wall, WallFile: dirs.file, Home: dirs.home, Builds: dirs.builds, Ralphex: manifest.Ralphex.BinaryPath,
		LaneHome: laneHome, ReadPath: version, Root: dirs.root}
}

// Runner answers a runner for the fixture, walled.
func (f *DispatchFixture) Runner(t *testing.T) *Runner {
	t.Helper()
	runner := f.fixture.runner(t)
	if err := runner.SetBuildWall(f.Wall); err != nil {
		t.Fatal(err)
	}
	return runner
}

// Events answers the run's ledger; RunID its run; Repository the product repository.
func (f *DispatchFixture) Events(t *testing.T) []ledger.Event {
	if _, err := os.Stat(f.fixture.ledgerPath); err != nil {
		return nil
	}
	return readEvents(t, f.fixture.ledgerPath)
}
func (f *DispatchFixture) RunID() string      { return f.fixture.authority.RunID() }
func (f *DispatchFixture) Repository() string { return f.fixture.authority.Repository().Path }
func (f *DispatchFixture) Evidence() string   { return f.fixture.evidence }

// RecordAPICancel records the stop a person asked for in the run's ledger, as the cancel watcher does, and answers the
// cause the run's context ends with.
func (f *DispatchFixture) RecordAPICancel(t *testing.T, runner *Runner) error {
	t.Helper()
	events, err := ledger.NewJSONLLedger(f.fixture.ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()
	owner := digestForRunTest("owner-lease")
	implementing := transitionTo(t, readEvents(t, f.fixture.ledgerPath), domain.StateExecutionStarting, domain.StateImplementing)
	if err := events.Append(apiCancelRequestForRunner(t, runner, "op-stop", owner, implementing.EventID, domain.StateImplementing)); err != nil {
		t.Fatal(err)
	}
	return NewAPICancelCause("op-stop", owner)
}

// HoldRunSlots takes every one of repository's slots (one) until the answered release.
func HoldRunSlots(t *testing.T, repository string) func() {
	t.Helper()
	slots, err := acquireExecutionSlots(context.Background(), repository, 1, true)
	if err != nil {
		t.Fatal(err)
	}
	return func() { _ = slots.Close() }
}

// RecordDecision records a person's answer to the run's open blocker decision, as the action controller does.
func (f *DispatchFixture) RecordDecision(t *testing.T, answer string) {
	t.Helper()
	blocker := findEventByType(t, readEvents(t, f.fixture.ledgerPath), recovery.EventBlockerDecision)
	events, err := ledger.NewJSONLLedger(f.fixture.ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()
	event, err := ledger.NewEvent(f.RunID(), "API_HUMAN_DECISION_RECORDED", "control-plane", "service-action-controller")
	if err != nil {
		t.Fatal(err)
	}
	event.Payload = map[string]any{"record_schema_version": 1, "decision_request_id": blocker.EventID, "answer": answer}
	if err := events.Append(event); err != nil {
		t.Fatal(err)
	}
}

// SetMaxBuilderMovesForTests sets the moves a run may make on builders (MaxBuilderMoves) until the answered restore.
func SetMaxBuilderMovesForTests(moves int) func() {
	old := maxBuilderMoves
	maxBuilderMoves = moves
	return func() { maxBuilderMoves = old }
}

// SetRelayEndGraceForTests sets how long a run whose relay ended waits for its own stop, until the answered restore.
func SetRelayEndGraceForTests(grace time.Duration) func() {
	old := relayEndGrace
	relayEndGrace = grace
	return func() { relayEndGrace = old }
}

// FailAttemptLedgerReadsForTests makes the ledger read that says where a run's attempts ran fail, until the answered
// restore.
func FailAttemptLedgerReadsForTests() func() {
	old := readAttemptEvents
	readAttemptEvents = func(eventSnapshotter) ([]ledger.Event, error) { return nil, errors.New("the ledger does not read") }
	return func() { readAttemptEvents = old }
}

// LedgerPath answers the run's ledger file.
func (f *DispatchFixture) LedgerPath() string { return f.fixture.ledgerPath }
