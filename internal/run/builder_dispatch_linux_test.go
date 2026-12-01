//go:build linux

package run

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/authority"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/domain"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/openmodel"
)

// countingDispatcher answers no builder and counts the reservations.
type countingDispatcher struct {
	mu sync.Mutex
	n  int
}

func (c *countingDispatcher) Reserve(context.Context, builderproto.Reserve) (builderproto.Lease, error) {
	c.mu.Lock()
	c.n++
	c.mu.Unlock()
	return nil, &builderproto.ErrNoBuilder{Reason: "all_busy"}
}

func (c *countingDispatcher) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

func dispatchRunner(t *testing.T, f *DispatchFixture, dispatcher builderproto.Dispatcher) *Runner {
	t.Helper()
	runner := f.Runner(t)
	if err := runner.SetBuilderDispatch(dispatcher); err != nil {
		t.Fatal(err)
	}
	return runner
}

func laneFileOf(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "lane.env")
	writeTestFile(t, path, []byte(content), 0o600)
	return path
}

func TestWhichRunsMayGoToABuilder(t *testing.T) {
	claudeHome := filepath.Join(t.TempDir(), "claude-api")
	os.MkdirAll(claudeHome, 0o700)
	cases := []struct {
		name       string
		edit       func(*authority.Manifest)
		laneHome   func(home string)
		runner     func(*Runner)
		dispatched bool
		signIn     bool
		openModel  string
	}{
		{name: "an API-key Codex lane with no sign-in", dispatched: true},
		{name: "a Codex lane whose auth.json is in API-key form", dispatched: true, signIn: true, laneHome: func(home string) {
			writeTestFile(t, filepath.Join(home, "auth.json"), []byte(`{"auth_mode":"apikey","OPENAI_API_KEY":"`+LaneKeyForTests+`","tokens":null}`), 0o600)
		}},
		{name: "a Codex sign-in with tokens", laneHome: func(home string) {
			writeTestFile(t, filepath.Join(home, "auth.json"), []byte(`{"tokens":{"refresh_token":"r"},"OPENAI_API_KEY":null}`), 0o600)
		}},
		{name: "an auth.json holding another key", laneHome: func(home string) {
			writeTestFile(t, filepath.Join(home, "auth.json"), []byte(`{"auth_mode":"apikey","OPENAI_API_KEY":"sk-another"}`), 0o600)
		}},
		{name: "a Claude API-key lane", dispatched: true, edit: func(m *authority.Manifest) {
			m.Executor.Executor, m.Executor.Lane = "claude", "claude-api"
			m.Executor.LaneFile = laneFileOf(t, "CLAUDE_CONFIG_DIR="+claudeHome+"\nANTHROPIC_API_KEY=sk-ant-test\n")
		}},
		{name: "a Claude lane whose home holds a sign-in", edit: func(m *authority.Manifest) {
			home := filepath.Join(t.TempDir(), "claude")
			os.MkdirAll(home, 0o700)
			writeTestFile(t, filepath.Join(home, ".credentials.json"), []byte("{}"), 0o600)
			m.Executor.Executor, m.Executor.Lane = "claude", "claude-api"
			m.Executor.LaneFile = laneFileOf(t, "CLAUDE_CONFIG_DIR="+home+"\nANTHROPIC_API_KEY=sk-ant-test\n")
		}},
		{name: "an account lane", edit: func(m *authority.Manifest) {
			m.Executor.Executor, m.Executor.Lane = "claude", "claude-own"
			m.Executor.LaneFile = laneFileOf(t, "CLAUDE_CONFIG_DIR="+claudeHome+"\nCLAUDE_CODE_OAUTH_TOKEN=sk-ant-oat-test\n")
		}},
		{name: "the server's own sign-in (no lane)", edit: func(m *authority.Manifest) { m.Executor.Lane, m.Executor.LaneFile = "", "" }},
		{name: "a lane naming no home of its own", edit: func(m *authority.Manifest) {
			m.Executor.LaneFile = laneFileOf(t, "OPENAI_API_KEY=sk-test\n")
		}},
		// PR 6: an open-model run may go, on its provider's model; serve's open_models decides whether its pool takes it.
		{name: "an open-model engine", dispatched: true, openModel: "groq/gpt-oss-120b", edit: func(m *authority.Manifest) {
			keyFile := filepath.Join(t.TempDir(), "groq-api-key")
			writeTestFile(t, keyFile, []byte(openModelKey+"\n"), 0o600)
			m.Executor = authority.ExecutorPolicy{Executor: "codex", TaskModel: "gpt-oss-120b", TaskEffort: "high", ReviewEffort: "high",
				Provider: &openmodel.Provider{ID: "groq", BaseURL: "https://api.groq.com/openai/v1", KeyFile: keyFile, WireAPI: "responses",
					CodexHome: filepath.Join(t.TempDir(), "lanes-groq"), QueueTimeout: "1s",
					Models: []openmodel.Model{{Name: "gpt-oss-120b", ID: "openai/gpt-oss-120b", Origin: "US", ContextWindow: 131072, Efforts: []string{"low", "medium", "high"}, DefaultEffort: "medium"}}}}
		}},
		// PR 4: a resumed run goes afresh only while no attempt of it ran here, which its ledger says
		// (TestAResumedRunGoesToABuilderOnlyWhileNoAttemptRanHere); one whose ledger does not read stays local.
		{name: "a resumed run whose ledger does not read", runner: func(r *Runner) { r.resume = true }},
		{name: "an interrupted run whose ledger does not read", runner: func(r *Runner) { r.interrupted = true }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := NewDispatchFixture(t, "", "#!/bin/sh\nexit 0\n", c.edit)
			if c.laneHome != nil {
				c.laneHome(f.LaneHome)
			}
			runner := dispatchRunner(t, f, &countingDispatcher{})
			if c.runner != nil {
				c.runner(runner)
			}
			candidate, err := runner.dispatchable()
			signIn := candidate.SignIn
			if (err == nil) != c.dispatched || (signIn != nil) != c.signIn {
				t.Fatalf("dispatchable = %+v, %v", candidate, err)
			}
			if signIn != nil && (signIn.Kind != builderproto.SignInKindCodexAPIKey || signIn.AuthMode != "apikey") {
				t.Fatalf("sign-in = %+v", signIn)
			}
			if c.dispatched && (c.openModel != "") != (candidate.Lane == "") || c.openModel != "" && candidate.Provider+"/"+candidate.Model != c.openModel ||
				c.openModel == "" && (candidate.Provider != "" || candidate.Model != "") {
				t.Fatalf("candidate = %+v", candidate)
			}
			// From PR 3's review: serve's capacity read decides by the same rules, from the admitted files alone, so a run
			// it counts as one a builder could take is one abcp run would send to one.
			if c.runner == nil {
				data, err := json.Marshal(f.fixture.authority.Manifest())
				var manifest authority.Manifest
				if err != nil || json.Unmarshal(data, &manifest) != nil {
					t.Fatalf("the admitted manifest: %v", err)
				}
				plan, _ := os.ReadFile(manifest.Plan.Path)
				_, readErr := BuilderCandidateOf(manifest, runner.parsedCapsule.PolicyVersion, plan)
				if (readErr == nil) != c.dispatched {
					t.Fatalf("from the admitted files: %v, abcp run: %v", readErr, err)
				}
			}
		})
	}
	// An unwalled run and one without a worktree never go.
	f := NewDispatchFixture(t, "", "#!/bin/sh\nexit 0\n", nil)
	unwalled := f.fixture.runner(t)
	unwalled.SetBuilderDispatch(&countingDispatcher{})
	if _, err := unwalled.dispatchable(); err == nil {
		t.Fatal("an unwalled run is dispatchable")
	}
}

func TestARunThatMayNotGoToABuilderNeverReserves(t *testing.T) {
	for name, laneHome := range map[string]func(string, *testing.T){
		"a sign-in": func(home string, t *testing.T) {
			writeTestFile(t, filepath.Join(home, "auth.json"), []byte(`{"tokens":{"refresh_token":"r"}}`), 0o600)
		},
		"dispatchable": nil,
	} {
		t.Run(name, func(t *testing.T) {
			f := NewDispatchFixture(t, "", "#!/bin/sh\nexit 0\n", nil)
			if laneHome != nil {
				laneHome(f.LaneHome, t)
			}
			release := HoldRunSlots(t, f.Repository())
			defer release()
			dispatcher := &countingDispatcher{}
			runner := dispatchRunner(t, f, dispatcher)
			ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
			defer cancel()
			result, err := runner.Run(ctx)
			if result.State != domain.StateCancelled || !errors.Is(err, context.DeadlineExceeded) && err != nil && !strings.Contains(err.Error(), "deadline") {
				t.Fatalf("waiting for a slot = %s, %v", result.State, err)
			}
			// A run that may go asks serve at each poll while every local slot is taken; one that may not never asks.
			if laneHome != nil && dispatcher.count() != 0 {
				t.Fatalf("a run with a sign-in reserved %d times", dispatcher.count())
			}
			if laneHome == nil && dispatcher.count() < 2 {
				t.Fatalf("a dispatchable run asked %d times", dispatcher.count())
			}
		})
	}
}

func TestWithoutBuilderDispatchARunsProcessMetadataIsAsBefore(t *testing.T) {
	fixture := newRunFixture(t, 0, commandPath(t, "true"))
	result := fixture.execute(t)
	data, err := os.ReadFile(result.RalphexMetadataRef.URI)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"builder"`) || !strings.HasPrefix(string(data), `{"process":`) || !strings.Contains(string(data), `"environment_policy":"ralphex-env-v2","evidence_refs":[`) {
		t.Fatalf("a local run's process metadata changed: %s", data)
	}
	for _, event := range readEvents(t, fixture.ledgerPath) {
		if _, ok := event.Payload["runs_on"]; ok {
			t.Fatal("a local run's ledger names a builder")
		}
	}
}
