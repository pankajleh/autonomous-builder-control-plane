//go:build linux

package run_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/authority"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builder"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderpool"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/domain"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/ledger"
	runctl "github.com/pankajleh/autonomous-builder-control-plane/internal/run"
)

// Acceptance on builders (builder pool PR 5, docs/plans/builder-pool-protocol.md §15), in one process: serve's pool and
// an abcp builder whose folders are a double (builder_pool_linux_test.go), and abcp run's Runner with the pool file's
// accept_on_builders (abcp run --builder-accept). Each acceptance command is a shell that says where it ran, in markers
// outside every folder the run or the builder removes.

// acceptanceOf is an edit that makes a run's acceptance the given shell commands, each required, the engine the pool's
// own Ralphex (the builder takes no other).
func acceptanceOf(f *runctl.DispatchFixture, scripts ...string) func(*authority.Manifest) {
	sum := ""
	if f != nil {
		data, _ := os.ReadFile(f.Ralphex)
		digest := sha256.Sum256(data)
		sum = hex.EncodeToString(digest[:])
	}
	return func(m *authority.Manifest) {
		if f != nil {
			m.Ralphex.BinaryPath, m.Ralphex.BinarySHA256 = f.Ralphex, sum
		}
		m.Acceptance = nil
		for index, script := range scripts {
			m.Acceptance = append(m.Acceptance, authority.AcceptanceCommand{Name: fmt.Sprintf("check-%d", index+1), Class: "unit", Required: true, Timeout: "30s",
				Argv: []string{"/usr/bin/sh", "-c", script}})
		}
	}
}

// acceptingRun runs f on the pool with its local slots held, so its engine goes to a builder; accept says abcp run was
// given --builder-accept.
func acceptingRun(t *testing.T, f *runctl.DispatchFixture, p *pool, accept bool) (runctl.Result, error) {
	t.Helper()
	release := runctl.HoldRunSlots(t, f.Repository())
	defer release()
	runner := f.Runner(t)
	if err := runner.SetBuilderDispatch(p.reserves); err != nil {
		t.Fatal(err)
	}
	if accept {
		if err := runner.SetBuilderAcceptance(); err != nil {
			t.Fatal(err)
		}
	}
	return runner.Run(context.Background())
}

// acceptanceEvidence answers the run's acceptance evidence files by name.
func acceptanceEvidence(t *testing.T, f *runctl.DispatchFixture) map[string]string {
	t.Helper()
	found := map[string]string{}
	filepath.Walk(f.Evidence(), func(path string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() && strings.HasPrefix(info.Name(), "acceptance-") {
			found[info.Name()] = path
		}
		return nil
	})
	return found
}

func namesOf(files map[string]string) []string {
	var names []string
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func lines(t *testing.T, path string) []string {
	t.Helper()
	data, _ := os.ReadFile(path)
	return strings.Fields(string(data))
}

func endingOf(t *testing.T, f *runctl.DispatchFixture) ledger.Event {
	t.Helper()
	return lastTransition(t, f.Events(t))
}

// PR 5, in one process: with accept_on_builders, a run whose engine ran on a builder is accepted from acceptance that
// ran on that builder: in a checkout of its own beside the run's folder there, while its lease was held; its evidence
// has a local acceptance's names, only each command's metadata naming the builder; the lane's key is in no acceptance
// evidence and in no acceptance command's environment. A failing required command makes the run FAILED. Without the
// setting, acceptance stays on df-live-1, exactly as before.
func TestARunOnABuilderIsAcceptedFromAcceptanceThatRanThere(t *testing.T) {
	markers := t.TempDir()
	where, environment := filepath.Join(markers, "where"), filepath.Join(markers, "env")
	check := fmt.Sprintf(`printf '%%s\n' "$PWD" >> %q; env | sort > %q.$$; test -f two.txt && git rev-parse HEAD`, where, environment)
	f := runctl.NewDispatchFixture(t, "", engineScript(committingEngine), acceptanceOf(nil, check))
	p := startPoolWith(t, f, func(c *builderpool.Config) { c.Pool.File.AcceptOnBuilders = true })
	if !strings.Contains(p.serveLog.String(), "accept_on_builders=true") {
		t.Fatalf("serve:\n%s", p.serveLog)
	}
	result, err := acceptingRun(t, f, p, true)
	if err != nil || !result.Accepted() {
		stderr, _ := os.ReadFile(result.Ralphex.StderrRef.URI)
		t.Fatalf("run = %s %q %v\n%s\nbuilder:\n%s", result.State, result.FailureReason, err, stderr, p.builderLog)
	}
	head := runGitOut(t, f.Repository(), "rev-parse", "refs/heads/abcp/run-fixture")
	acceptFolder := filepath.Join(p.builds, builder.AcceptFolderName(f.RunID(), builderproto.PhaseAccept))
	if got := lines(t, where); len(got) != 1 || got[0] != filepath.Join(acceptFolder, "checkout") {
		t.Fatalf("the acceptance ran in %v, not the builder's acceptance checkout %s", got, acceptFolder)
	}
	if strings.Count(p.builderLog.String(), "accepting run="+f.RunID()+" phase=accept") != 1 {
		t.Fatalf("builder:\n%s", p.builderLog)
	}
	accepted := endingOf(t, f)
	if accepted.StateTo != domain.StateBranchAccepted || accepted.Payload[runctl.AcceptanceLocalAfterKey] != nil {
		t.Fatalf("the ending = %s %v", accepted.StateTo, accepted.Payload)
	}
	// One reservation, held through the acceptance: the builder's folders went only at its release.
	if p.reserves.count() != 1 {
		t.Fatalf("%d reservations", p.reserves.count())
	}
	waitFor(t, func() bool { return p.server.Builders()[0].Used == 0 }, p.serveLog.String)
	if entries, _ := os.ReadDir(p.builds); len(entries) != 0 {
		t.Fatalf("the builder's folders were left: %v", entries)
	}
	evidence := acceptanceEvidence(t, f)
	stdout, _ := os.ReadFile(evidence["acceptance-command-001-stdout.log"])
	metadata, _ := os.ReadFile(evidence["acceptance-command-001.json"])
	if strings.TrimSpace(string(stdout)) != head || !bytes.Contains(metadata, []byte(`"runs_on":{"abcp_sha256":`)) ||
		!bytes.Contains(metadata, []byte(`"instance_id":"i-0123456789abcdef0"`)) || !bytes.Contains(metadata, []byte(`"phase":"accept"`)) ||
		!bytes.Contains(metadata, []byte(`"isolation":{"binds":0,"kind":"bwrap-v1","wall":"a test double"}`)) ||
		!bytes.Contains(metadata, []byte(`"Cwd":"`+filepath.Join(acceptFolder, "checkout")+`"`)) {
		t.Fatalf("the acceptance's evidence: stdout %q, metadata %s", stdout, metadata)
	}
	for _, name := range []string{"acceptance-final-git.json", "acceptance-git-head-stdout.log"} {
		if data, _ := os.ReadFile(evidence[name]); bytes.Contains(data, []byte("runs_on")) {
			t.Fatalf("%s names a placement: %s", name, data)
		}
	}
	// The lane's key: in no acceptance evidence, and in no acceptance command's environment.
	for name, path := range evidence {
		if data, _ := os.ReadFile(path); bytes.Contains(data, []byte(runctl.LaneKeyForTests)) {
			t.Errorf("%s records the lane's key", name)
		}
	}
	envs, _ := filepath.Glob(environment + ".*")
	if len(envs) != 1 {
		t.Fatalf("the acceptance's environment was not seen: %v", envs)
	}
	seen, _ := os.ReadFile(envs[0])
	for _, forbidden := range []string{runctl.LaneKeyForTests, "OPENAI_API_KEY", "CODEX_HOME", f.LaneHome} {
		if bytes.Contains(seen, []byte(forbidden)) {
			t.Fatalf("the acceptance's environment holds %q:\n%s", forbidden, seen)
		}
	}
	if !bytes.Contains(seen, []byte("HOME="+filepath.Join(acceptFolder, "home")+"\n")) || !bytes.Contains(seen, []byte("ABCP_REPOSITORY_BASE_SHA=")) {
		t.Fatalf("the acceptance's environment is not acceptance-env-v1 on the builder:\n%s", seen)
	}

	// The setting off: the same run's acceptance on df-live-1, its evidence under the same names, naming no builder.
	off := f.Another(t, "run-accept-off", "", acceptanceOf(f, check))
	result, err = acceptingRun(t, off, p, false)
	if err != nil || !result.Accepted() {
		t.Fatalf("a run without the setting = %s %q %v", result.State, result.FailureReason, err)
	}
	if got := lines(t, where); len(got) != 2 || strings.HasPrefix(got[1], p.builds) || strings.Contains(got[1], ".accept-") {
		t.Fatalf("without the setting the acceptance ran in %v", got)
	}
	if strings.Contains(p.builderLog.String(), "accepting run=run-accept-off") {
		t.Fatalf("without the setting the builder accepted:\n%s", p.builderLog)
	}
	here := acceptanceEvidence(t, off)
	if strings.Join(namesOf(here), " ") != strings.Join(namesOf(evidence), " ") {
		t.Fatalf("the evidence's names differ:\non the builder %v\nhere %v", namesOf(evidence), namesOf(here))
	}
	if data, _ := os.ReadFile(here["acceptance-command-001.json"]); bytes.Contains(data, []byte("runs_on")) {
		t.Fatalf("a local acceptance names a placement: %s", data)
	}

	// A failing required command on the builder: the run is FAILED, its acceptance's evidence from the builder.
	failing := f.Another(t, "run-accept-fails", "", acceptanceOf(f, fmt.Sprintf(`printf '%%s\n' "$PWD" >> %q; echo 'ACCEPTANCE_FAILED: not built' >&2; exit 3`, where)))
	result, err = acceptingRun(t, failing, p, true)
	ending := endingOf(t, failing)
	if err != nil || result.State != domain.StateFailed || ending.Payload["reason"] != "ACCEPTANCE_FAILED" || ending.Payload[runctl.AcceptanceLocalAfterKey] != nil {
		t.Fatalf("a failing acceptance on the builder = %s %q %v %v", result.State, result.FailureReason, err, ending.Payload)
	}
	if got := lines(t, where); len(got) != 3 || got[2] != filepath.Join(p.builds, builder.AcceptFolderName(failing.RunID(), builderproto.PhaseAccept), "checkout") {
		t.Fatalf("the failing acceptance ran in %v", got)
	}
	if stderr, _ := os.ReadFile(acceptanceEvidence(t, failing)["acceptance-command-001-stderr.log"]); string(stderr) != "ACCEPTANCE_FAILED: not built\n" {
		t.Fatalf("the failing command's stderr = %q", stderr)
	}
	if strings.Contains(p.serveLog.String(), runctl.LaneKeyForTests) || strings.Contains(p.builderLog.String(), runctl.LaneKeyForTests) {
		t.Fatal("a log holds the lane's key")
	}
}

// PR 5: a builder lost while the acceptance runs there makes the acceptance run again from its start here, in today's
// way, and the run is still accepted: the loss is not one of the run's builder losses (no RECOVERY_REQUIRED, no
// recovery line), the ending says why the acceptance ran here, and what the builder wrote before it was lost stays,
// with the acceptance here named beside it.
func TestABuilderLostMidAcceptanceIsAcceptedHereWithNoLossCounted(t *testing.T) {
	markers := t.TempDir()
	where, waiting := filepath.Join(markers, "where"), filepath.Join(markers, "waiting")
	f := runctl.NewDispatchFixture(t, "", engineScript(committingEngine), nil)
	p := startPoolWith(t, f, func(c *builderpool.Config) { c.Pool.File.AcceptOnBuilders = true })
	run := f.Another(t, "run-accept-lost", "", acceptanceOf(f,
		fmt.Sprintf(`printf '%%s\n' "$PWD" >> %q; echo first`, where),
		fmt.Sprintf(`case "$PWD" in %s/*) printf '%%s\n' "$PWD" > %q; exec sleep 60 ;; esac; echo second`, p.builds, waiting)))
	done := make(chan struct{})
	var result runctl.Result
	var runErr error
	go func() {
		defer close(done)
		result, runErr = acceptingRun(t, run, p, true)
	}()
	waitFor(t, func() bool {
		_, err := os.Stat(waiting)
		return err == nil
	}, func() string { return p.serveLog.String() + p.builderLog.String() })
	// The builder goes, mid-acceptance.
	p.builder()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("the run did not end")
	}
	if runErr != nil || !result.Accepted() {
		t.Fatalf("a run whose builder was lost mid-acceptance = %s %q %v\nserve:\n%s", result.State, result.FailureReason, runErr, p.serveLog)
	}
	ending := endingOf(t, run)
	if ending.Payload[runctl.AcceptanceLocalAfterKey] != runctl.AcceptanceLocalAfterLost {
		t.Fatalf("BRANCH_ACCEPTED = %v", ending.Payload)
	}
	got := lines(t, where)
	if len(got) != 2 || !strings.HasPrefix(got[0], p.builds+"/") || strings.HasPrefix(got[1], p.builds+"/") {
		t.Fatalf("the acceptance ran in %v: once on the builder, then here", got)
	}
	if facts := runctl.InterruptionOf(run.Events(t)); facts.BuilderLosses != 0 {
		t.Fatalf("the acceptance's lost builder counted: %+v", facts)
	}
	for _, event := range transitions(run.Events(t)) {
		if event.StateTo == domain.StateRecoveryRequired {
			t.Fatalf("a recovery was recorded: %v", event.Payload)
		}
	}
	if strings.Contains(p.serveLog.String(), "recovery starting run="+run.RunID()) {
		t.Fatalf("serve logged a recovery:\n%s", p.serveLog)
	}
	evidence := acceptanceEvidence(t, run)
	for _, name := range []string{"acceptance-command-001-stdout.log", "acceptance-command-001.json", "acceptance-command-001-stdout-local.log",
		"acceptance-command-002-stdout-local.log", "acceptance-final-git-local.json"} {
		if evidence[name] == "" {
			t.Fatalf("no %s among %v", name, namesOf(evidence))
		}
	}
	if evidence["acceptance-command-002-stdout.log"] != "" || evidence["acceptance-final-git.json"] != "" {
		t.Fatalf("the lost builder's acceptance finished: %v", namesOf(evidence))
	}
	refs := map[string]bool{}
	for _, ref := range ending.EvidenceRefs {
		refs[filepath.Base(ref.URI)] = true
	}
	if !refs["acceptance-command-001.json"] || !refs["acceptance-command-001-local.json"] || !refs["acceptance-final-git-local.json"] {
		t.Fatalf("BRANCH_ACCEPTED's evidence = %v", refs)
	}
	if first, _ := os.ReadFile(evidence["acceptance-command-001.json"]); !bytes.Contains(first, []byte(`"runs_on"`)) {
		t.Fatalf("the builder's command names no builder: %s", first)
	}
	if local, _ := os.ReadFile(evidence["acceptance-command-001-local.json"]); bytes.Contains(local, []byte(`"runs_on"`)) {
		t.Fatalf("the acceptance here names a builder: %s", local)
	}
}

// PR 5 with R5: a required command that fails by its exit on the builder, the run's own validation having passed, runs
// once more on the same builder, in a second folder of its own, and the run is accepted as flaky; both runs' evidence
// names the builder.
func TestAFlakyAcceptanceRunsAgainOnTheBuilderInAFolderOfItsOwn(t *testing.T) {
	markers := t.TempDir()
	where, counter := filepath.Join(markers, "where"), filepath.Join(markers, "runs")
	validated := `printf '[26-11-07 10:00:00] validation started: unit\n[26-11-07 10:00:01] validation completed successfully: unit (1s)\n'` + "\n" + committingEngine
	trueBinary, err := exec.LookPath("true")
	if err != nil {
		t.Fatal(err)
	}
	f := runctl.NewDispatchFixture(t, "", engineScript(validated), func(m *authority.Manifest) {
		acceptanceOf(nil, fmt.Sprintf(`printf '%%s\n' "$PWD" >> %q; n=$(cat %q 2>/dev/null || echo 0); n=$((n+1)); echo "$n" > %q
[ "$n" -ge 2 ] || { echo "NODE_CHECK_FAILED: tests: failed: not ok 3 (run $n)" >&2; exit 1; }
test -f two.txt`, where, counter, counter))(m)
		m.Acceptance[0].Name = "node-app-acceptance"
		m.AcceptanceReruns = 1
		m.Ralphex.LongRunningSubprocessMode = "orchestrator"
		m.Ralphex.Validation = []authority.RalphexValidationCommand{{ID: "unit", Argv: []string{trueBinary}, Timeout: "1m"}}
	})
	p := startPoolWith(t, f, func(c *builderpool.Config) { c.Pool.File.AcceptOnBuilders = true })
	result, err := acceptingRun(t, f, p, true)
	if err != nil || !result.Accepted() {
		t.Fatalf("run = %s %q %v\nbuilder:\n%s", result.State, result.FailureReason, err, p.builderLog)
	}
	ending := endingOf(t, f)
	if ending.Payload["acceptance_flaky"] != "node-app-acceptance" || ending.Payload["acceptance_runs"] != float64(2) {
		t.Fatalf("BRANCH_ACCEPTED = %v", ending.Payload)
	}
	got := lines(t, where)
	if len(got) != 2 || got[0] != filepath.Join(p.builds, builder.AcceptFolderName(f.RunID(), builderproto.PhaseAccept), "checkout") ||
		got[1] != filepath.Join(p.builds, builder.AcceptFolderName(f.RunID(), builderproto.PhaseAcceptAgain), "checkout") {
		t.Fatalf("the acceptance's two runs ran in %v", got)
	}
	evidence := acceptanceEvidence(t, f)
	again, _ := os.ReadFile(evidence["acceptance-command-001-again.json"])
	if !bytes.Contains(again, []byte(`"phase":"accept_again"`)) || evidence["acceptance-final-git-again.json"] == "" {
		t.Fatalf("the second run's evidence: %s %v", again, namesOf(evidence))
	}
	waitFor(t, func() bool {
		entries, _ := os.ReadDir(p.builds)
		return len(entries) == 0
	}, p.builderLog.String)
}
