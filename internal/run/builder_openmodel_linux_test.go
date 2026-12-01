//go:build linux

package run_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/authority"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builder"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderpool"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/domain"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/ledger"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/openmodel"
	runctl "github.com/pankajleh/autonomous-builder-control-plane/internal/run"
)

// Builder pool PR 6 (docs/plans/builder-pool-protocol.md §16), in one process: an open-model run's key, model slot,
// preflight, fallback and evidence stay with abcp run; its relay and Codex home are the builder's.

const deepseekKey = "dsk-deepseek-key-never-recorded-on-a-builder-4Rt"

// deepseekFake is an OpenAI-compatible provider on loopback: GET /v1/models lists the model (or answers 503 from its
// unavailableFrom-th ask on), and POST /v1/responses answers one completed event, keeping each body and key.
type deepseekFake struct {
	mu              sync.Mutex
	bodies, keys    []string
	models          int
	unavailableFrom int
	onModels        func(n int)
}

func (d *deepseekFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models") {
		d.mu.Lock()
		d.models++
		n, unavailable, on := d.models, d.unavailableFrom != 0 && d.models >= d.unavailableFrom, d.onModels
		d.mu.Unlock()
		if on != nil {
			on(n)
		}
		if unavailable {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"deepseek-v4.1-flash"}]}`)
		return
	}
	d.mu.Lock()
	d.bodies, d.keys = append(d.bodies, string(body)), append(d.keys, r.Header.Get("Authorization"))
	d.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\"}\n\n")
}

func (d *deepseekFake) preflights() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.models
}

// openModelRun answers a manifest edit that makes a fixture's run one on DeepSeek through Codex, its provider on the
// fake at baseURL with its relay, one fix and a catalog entry, and the provider (its key file and Codex home here).
func openModelRun(t *testing.T, baseURL string, edit func(*openmodel.Provider), more ...func(*authority.Manifest)) (func(*authority.Manifest), *openmodel.Provider) {
	t.Helper()
	keyFile := filepath.Join(t.TempDir(), "deepseek-api-key")
	writePrivate(t, keyFile, deepseekKey+"\n", 0o600)
	provider := &openmodel.Provider{ID: "deepseek", BaseURL: baseURL, KeyFile: keyFile, WireAPI: openmodel.WireResponses, Relay: true,
		CodexHome: filepath.Join(t.TempDir(), "lanes-deepseek"), QueueTimeout: "1m",
		Models: []openmodel.Model{{Name: "deepseek-flash", ID: "deepseek-v4.1-flash", Origin: "CN", ContextWindow: 131072,
			Compat: []string{openmodel.CompatDropNullReasoningContent}, CodexCatalog: &openmodel.CodexCatalog{ApplyPatch: true}}}}
	if edit != nil {
		edit(provider)
	}
	return func(m *authority.Manifest) {
		m.Executor = authority.ExecutorPolicy{Executor: "codex", TaskModel: "deepseek-flash", Provider: provider.Clone()}
		for _, edit := range more {
			edit(m)
		}
	}, provider
}

// openModelsPooled is a pool whose open_models names DeepSeek Flash.
func openModelsPooled(c *builderpool.Config) {
	c.Pool.File.OpenModels = []string{"deepseek/deepseek-flash"}
}

// throughTheRelay is the engine's check of what Codex is given on the builder, then one request through the relay its
// Codex home names, as Codex sends it; gate, when not empty, holds the engine until the file is there.
func throughTheRelay(gate string) string {
	script := `
[ -z "$OPENAI_API_KEY" ] || exit 60
[ -n "$DEEPSEEK_API_KEY" ] || exit 61
[ ! -e "$CODEX_HOME/auth.json" ] || exit 62
base=$(sed -n 's/^base_url = "\(.*\)"$/\1/p' "$CODEX_HOME/config.toml")
echo "base=$base"
case "$base" in http://127.0.0.1:*/*/v1) ;; *) exit 63 ;; esac
grep -q '"apply_patch_tool_type":"freeform"' "$CODEX_HOME/model-catalog.json" || exit 64
status=$(curl --noproxy '*' -sS -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $DEEPSEEK_API_KEY" -H 'Content-Type: application/json' \
  --data '{"model":"deepseek-v4.1-flash","input":[{"type":"reasoning","id":"rs_1","summary":[],"content":null}],"stream":true}' "$base/responses") || exit 65
[ "$status" = 200 ] || exit 66
`
	if gate != "" {
		script += "while [ ! -e " + gate + " ]; do sleep 0.05; done\n"
	}
	return script
}

func needCurl(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("the stand-in Ralphex needs curl")
	}
}

// openModelOf answers an EXECUTION_STARTING's open_model and its relay.
func openModelOf(event ledger.Event) (map[string]any, map[string]any) {
	open, _ := event.Payload["open_model"].(map[string]any)
	relay, _ := open["relay"].(map[string]any)
	return open, relay
}

// noSecretIn fails when a file under any root, or any log, holds secret.
func noSecretIn(t *testing.T, secret string, logs []string, roots ...string) {
	t.Helper()
	for _, root := range roots {
		filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err == nil && info.Mode().IsRegular() {
				if data, _ := os.ReadFile(path); strings.Contains(string(data), secret) {
					t.Errorf("%s holds %.8s...", path, secret)
				}
			}
			return nil
		})
	}
	for index, log := range logs {
		if strings.Contains(log, secret) {
			t.Errorf("log %d holds %.8s...", index, secret)
		}
	}
}

// An open-model run on a builder: its model's slot is taken here before the builder is reserved and held while the
// command runs there; the key reaches the builder only in the start frame's environment (no file of either machine,
// no log holds it); Codex's base_url names the builder's own relay under its token; the model's fix is applied and
// Codex's key passed on; the relay's log and the session log come back to df-live-1; the start evidence names the
// builder's relay and config.toml; the run is accepted, and the slot is given back.
func TestAnOpenModelRunOnABuilderUsesTheBuildersRelayWithTheKeyOnlyInItsStart(t *testing.T) {
	needCurl(t)
	fake := &deepseekFake{}
	server := httptest.NewServer(fake)
	defer server.Close()
	gate := filepath.Join(t.TempDir(), "go")
	edit, provider := openModelRun(t, server.URL+"/v1", nil)
	f := runctl.NewDispatchFixture(t, "", engineScript(throughTheRelay(gate)+committingEngine), edit)
	p := startPoolWith(t, f, openModelsPooled)
	release := runctl.HoldRunSlots(t, f.Repository())
	defer release()
	done := make(chan struct{})
	var result runctl.Result
	var runErr error
	go func() {
		defer close(done)
		result, runErr = run(t, f, p, context.Background())
	}()
	implementingAgain(t, f, p, 1)
	// The model's one slot is held here while the build runs on the builder.
	slots := openmodel.SlotDir(*provider, provider.Models[0])
	if _, err := openmodel.AcquireSlot(context.Background(), slots, 1, time.Now(), 0); !errors.Is(err, openmodel.ErrNoSlot) {
		t.Fatalf("the model's slot is free while its build runs: %v", err)
	}
	writePrivate(t, gate, "", 0o600)
	<-done
	stdout, _ := os.ReadFile(result.Ralphex.StdoutRef.URI)
	if runErr != nil || !result.Accepted() {
		stderr, _ := os.ReadFile(result.Ralphex.StderrRef.URI)
		t.Fatalf("run = %s %q %v\n%s\n%s\nserve:\n%s\nbuilder:\n%s", result.State, result.FailureReason, runErr, stdout, stderr, p.serveLog, p.builderLog)
	}
	if p.reserves.count() != 1 {
		t.Fatalf("%d reservations", p.reserves.count())
	}
	releaseSlot, err := openmodel.AcquireSlot(context.Background(), slots, 1, time.Now(), 0)
	if err != nil {
		t.Fatalf("the run kept its model's slot: %v", err)
	}
	releaseSlot()
	// Through the builder's relay: the fix applied, Codex's key passed on.
	fake.mu.Lock()
	bodies, keys := append([]string(nil), fake.bodies...), append([]string(nil), fake.keys...)
	fake.mu.Unlock()
	if len(bodies) != 1 || bodies[0] != `{"model":"deepseek-v4.1-flash","input":[{"type":"reasoning","id":"rs_1","summary":[]}],"stream":true}` || keys[0] != "Bearer "+deepseekKey {
		t.Fatalf("the provider got %q with %q", bodies, keys)
	}
	_, after, _ := strings.Cut(string(stdout), "base=")
	base, _, _ := strings.Cut(after, "\n")
	starts := startsOf(f.Events(t))
	if len(starts) != 1 || runsOn(starts[0])["kind"] != "builder" {
		t.Fatalf("starts = %v", starts)
	}
	open, relay := openModelOf(starts[0])
	address, _ := relay["address"].(string)
	relayLog := filepath.Join(provider.CodexHome, "relay-logs", f.RunID()+".log")
	if host, _, err := net.SplitHostPort(address); err != nil || host != "127.0.0.1" || !strings.HasPrefix(base, "http://"+address+"/") ||
		relay["on"] != "builder" || relay["log"] != relayLog || open["engine_used"] != "provider" || open["key_env"] != "DEEPSEEK_API_KEY" ||
		len(fmt.Sprint(open["codex_config_sha256"])) != 64 || open["codex_home"] != filepath.Join(f.Wall.RunFolder(f.RunID()), "engine-home") {
		t.Fatalf("the start's open model = %v (base %q)", open, base)
	}
	token := strings.TrimSuffix(strings.TrimPrefix(base, "http://"+address+"/"), "/v1")
	if len(token) != 32 {
		t.Fatalf("base_url %q names no token", base)
	}
	// The relay's log and the session log came back.
	logged, err := os.ReadFile(relayLog)
	if err != nil || !strings.Contains(string(logged), " abcp open-model relay run="+f.RunID()+" deepseek/deepseek-flash POST /v1/responses model=deepseek-v4.1-flash status=200 fixes=drop_null_reasoning_content:1 ") ||
		strings.Contains(string(logged), token) {
		t.Fatalf("the mirrored relay log = %q %v", logged, err)
	}
	if info, _ := os.Stat(filepath.Dir(relayLog)); info == nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("relay-logs: %v", info)
	}
	if data, _ := os.ReadFile(filepath.Join(provider.CodexHome, "runs", f.RunID(), "2026", "11", "29", "rollout-1.jsonl")); string(data) != "{\"turn\":1}\n" {
		t.Fatalf("the mirrored session log = %q", data)
	}
	// The key is in no file of either machine and no log; the token in no log.
	var builderRoots []string
	for _, b := range p.started {
		builderRoots = append(builderRoots, b.runtime)
	}
	logs := []string{p.serveLog.String(), p.builderLog.String()}
	noSecretIn(t, deepseekKey, logs, append(builderRoots, f.Root, p.root, provider.CodexHome, f.Evidence(), filepath.Dir(f.LedgerPath()), f.Repository())...)
	noSecretIn(t, token, logs, provider.CodexHome, filepath.Dir(f.LedgerPath()))
	if !strings.Contains(p.serveLog.String(), " open_models=1 ") || !strings.Contains(p.serveLog.String(), "open_models=true") {
		t.Fatalf("serve's log:\n%s", p.serveLog)
	}
}

// A run on an open model the pool file does not name asks once (open_model, for good) and waits for a local slot only;
// one whose provider is unavailable starts on its fallback, the controller's own sign-in, and never asks: it stays
// here even preferring a builder.
func TestAnOpenModelRunNotPooledOrOnItsFallbackStaysLocal(t *testing.T) {
	t.Run("not in open_models", func(t *testing.T) {
		fake := &deepseekFake{}
		server := httptest.NewServer(fake)
		defer server.Close()
		edit, _ := openModelRun(t, server.URL+"/v1", nil)
		f := runctl.NewDispatchFixture(t, "", engineScript("exit 0"), edit)
		p := startPool(t, f)
		release := runctl.HoldRunSlots(t, f.Repository())
		done := make(chan runctl.Result, 1)
		go func() {
			result, _ := run(t, f, p, context.Background())
			done <- result
		}()
		waitFor(t, func() bool { return strings.Contains(p.serveLog.String(), "reason=open_model") }, p.serveLog.String)
		time.Sleep(600 * time.Millisecond)
		if p.reserves.count() != 1 {
			t.Fatalf("a run on an open model the pool does not take asked %d times", p.reserves.count())
		}
		release()
		result := <-done
		// The fake bubblewrap refuses every local wall: the run took the local path.
		if result.State != domain.StateFailed || lastTransition(t, f.Events(t)).Payload["reason"] != "BUILD_WALL_FAILED" {
			t.Fatalf("result %s %v", result.State, lastTransition(t, f.Events(t)).Payload)
		}
	})
	t.Run("fallback", func(t *testing.T) {
		fake := &deepseekFake{unavailableFrom: 1}
		server := httptest.NewServer(fake)
		defer server.Close()
		edit, _ := openModelRun(t, server.URL+"/v1", func(p *openmodel.Provider) {
			p.Preflight, p.QueueTimeout = true, "1s"
			p.OnUnavailable, p.Fallback = openmodel.UnavailableFallback, &openmodel.Fallback{TaskModel: "gpt-6-astra", TaskEffort: "xhigh", ReviewEffort: "xhigh"}
		})
		f := runctl.NewDispatchFixture(t, "", engineScript("exit 0"), edit)
		p := startPoolWith(t, f, func(c *builderpool.Config) { openModelsPooled(c); c.Pool.File.PreferBuilder = true })
		runner := f.Runner(t)
		runner.SetBuilderDispatch(p.reserves)
		runner.SetBuilderPreferred()
		result, _ := runner.Run(context.Background())
		if fake.preflights() == 0 || p.reserves.count() != 0 || result.State != domain.StateFailed || lastTransition(t, f.Events(t)).Payload["reason"] != "BUILD_WALL_FAILED" {
			t.Fatalf("a run on its fallback: %d preflights, %d reservations, %s %v", fake.preflights(), p.reserves.count(), result.State, lastTransition(t, f.Events(t)).Payload)
		}
	})
}

// R3 on a builder: the fresh attempt takes the model's slot again (a second preflight) before it goes on through the
// same dispatch, whose relay the builder kept; one reservation.
func TestAnOpenModelRunsFreshAttemptOnItsBuilderTakesTheModelAgain(t *testing.T) {
	needCurl(t)
	fake := &deepseekFake{}
	server := httptest.NewServer(fake)
	defer server.Close()
	edit, _ := openModelRun(t, server.URL+"/v1", func(p *openmodel.Provider) { p.Preflight = true }, recoverable)
	f := runctl.NewDispatchFixture(t, "", engineScript(throughTheRelay("")+freshEngine), edit)
	p := startPoolWith(t, f, openModelsPooled)
	release := runctl.HoldRunSlots(t, f.Repository())
	defer release()
	result, err := run(t, f, p, context.Background())
	if err != nil || !result.Accepted() {
		stderr, _ := os.ReadFile(result.Ralphex.StderrRef.URI)
		t.Fatalf("a fresh attempt = %s %q %v\n%s\nserve:\n%s", result.State, result.FailureReason, err, stderr, p.serveLog)
	}
	starts := startsOf(f.Events(t))
	if p.reserves.count() != 1 || fake.preflights() != 2 || len(starts) != 2 {
		t.Fatalf("%d reservations, %d preflights, %d starts", p.reserves.count(), fake.preflights(), len(starts))
	}
	_, first := openModelOf(starts[0])
	_, second := openModelOf(starts[1])
	if first["address"] == nil || first["address"] != second["address"] || second["on"] != "builder" {
		t.Fatalf("the attempts' relays: %v, %v", first, second)
	}
}

// R3 on a builder whose provider is unavailable when the fresh attempt takes its model again: the attempt starts on
// the fallback, here, and the builder is given back.
func TestAFallbackDecidedWhileABuilderIsHeldGivesItBack(t *testing.T) {
	fake := &deepseekFake{unavailableFrom: 2}
	server := httptest.NewServer(fake)
	defer server.Close()
	edit, _ := openModelRun(t, server.URL+"/v1", func(p *openmodel.Provider) {
		p.Preflight, p.QueueTimeout = true, "1s"
		p.OnUnavailable, p.Fallback = openmodel.UnavailableFallback, &openmodel.Fallback{TaskModel: "gpt-6-astra", TaskEffort: "xhigh", ReviewEffort: "xhigh"}
	}, recoverable)
	f := runctl.NewDispatchFixture(t, "", engineScript(freshEngine), edit)
	p := startPoolWith(t, f, openModelsPooled)
	release := runctl.HoldRunSlots(t, f.Repository())
	var once sync.Once
	fake.onModels = func(n int) {
		if n == 2 {
			// The fresh attempt's preflight: its local slot comes free for the fallback.
			once.Do(release)
		}
	}
	defer once.Do(release)
	result, _ := run(t, f, p, context.Background())
	starts := startsOf(f.Events(t))
	// The fake bubblewrap refuses every local wall: the fresh attempt took the local path, on the fallback.
	if result.State != domain.StateFailed || lastTransition(t, f.Events(t)).Payload["reason"] != "BUILD_WALL_FAILED" || len(starts) != 1 || runsOn(starts[0])["kind"] != "builder" {
		t.Fatalf("result %s %v, %d starts\nserve:\n%s", result.State, lastTransition(t, f.Events(t)).Payload, len(starts), p.serveLog)
	}
	waitFor(t, func() bool { return p.server.Builders()[0].Used == 0 }, p.serveLog.String)
	if p.reserves.count() != 1 {
		t.Fatalf("%d reservations", p.reserves.count())
	}
}

// PR 4's recovery of an open-model run takes the model's slot again (a second preflight) before it reserves the next
// builder, whose own relay the second attempt runs through.
func TestAnOpenModelRunsRecoveryTakesTheModelAgainBeforeTheNextBuilder(t *testing.T) {
	needCurl(t)
	fake := &deepseekFake{}
	server := httptest.NewServer(fake)
	defer server.Close()
	edit, provider := openModelRun(t, server.URL+"/v1", func(p *openmodel.Provider) { p.Preflight = true }, recoverable)
	f := runctl.NewDispatchFixture(t, "", engineScript(throughTheRelay("")+resumingEngine("echo waiting; exec sleep 60")), edit)
	// As in PR 4's test: the second builder's one slot is held by another run's reservation until the first builder is
	// lost, and the first's other slot by another, so the run goes to the first.
	p := startPoolWith(t, f, openModelsPooled)
	second := p.addBuilder(t, f, secondBuilder, func(c *builder.Config) { c.Slots = 1 })
	other, err := builderpool.NewClient(p.socket, strings.Repeat("1", 64))
	if err != nil {
		t.Fatal(err)
	}
	hold := func(runID string) builderproto.Lease {
		lease, err := other.Reserve(context.Background(), builderproto.Reserve{RunID: runID, Lane: "codex-api", RepositoryIdentityDigest: strings.Repeat("2", 64)})
		if err != nil {
			t.Fatal(err)
		}
		return lease
	}
	hold("run-other-1")
	release := runctl.HoldRunSlots(t, f.Repository())
	defer release()
	done := make(chan struct{})
	var result runctl.Result
	var runErr error
	go func() {
		defer close(done)
		result, runErr = run(t, f, p, context.Background())
	}()
	implementingAgain(t, f, p, 1)
	broughtBack(t, f, p, "build: one")
	// The first builder's relay log came back before it goes.
	relayLog := filepath.Join(provider.CodexHome, "relay-logs", f.RunID()+".log")
	waitFor(t, func() bool {
		logged, _ := os.ReadFile(relayLog)
		return strings.Contains(string(logged), " POST /v1/responses ")
	}, p.serveLog.String)
	busy := hold("run-other-2")
	if busy.Reserved().InstanceID != secondBuilder {
		t.Fatalf("the second builder's slot was not the one held: %+v", busy.Reserved())
	}
	p.builder()
	waitFor(t, func() bool { return p.server.Capacity().Asking[f.RunID()] }, p.serveLog.String)
	if fake.preflights() != 2 {
		t.Fatalf("the recovery asked serve before it took its model again: %d preflights", fake.preflights())
	}
	busy.Release(context.Background())
	<-done
	if runErr != nil || !result.Accepted() {
		stderr, _ := os.ReadFile(result.Ralphex.StderrRef.URI)
		t.Fatalf("the recovered run = %s %q %v\n%s\nserve:\n%s", result.State, result.FailureReason, runErr, stderr, p.serveLog)
	}
	starts := startsOf(f.Events(t))
	if len(starts) != 2 || runsOn(starts[1])["instance_id"] != secondBuilder {
		t.Fatalf("starts = %v", starts)
	}
	_, first := openModelOf(starts[0])
	_, again := openModelOf(starts[1])
	if again["on"] != "builder" || again["address"] == first["address"] {
		t.Fatalf("the attempts' relays: %v, %v", first, again)
	}
	// Both builders' relay logs came back to the run's one file, the second's after the first's.
	if logged, _ := os.ReadFile(fmt.Sprint(again["log"])); strings.Count(string(logged), " POST /v1/responses model=deepseek-v4.1-flash status=200 ") != 2 || again["log"] != first["log"] {
		t.Fatalf("the run's relay log = %q", logged)
	}
	waitFor(t, func() bool { return second.stateOf(t).Dispatches == 0 }, p.serveLog.String)
}

// With a model's cap of 1, a second run waits for the model here before it reserves a builder: it never holds a builder
// slot, never asks serve and never counts as waiting for a builder (Stream B's scaling signal) while it waits; once the
// first gives the model back, it reserves and runs.
func TestASecondRunWaitsForTheModelBeforeItReservesABuilder(t *testing.T) {
	needCurl(t)
	fake := &deepseekFake{}
	server := httptest.NewServer(fake)
	defer server.Close()
	gate := filepath.Join(t.TempDir(), "go")
	edit, provider := openModelRun(t, server.URL+"/v1", nil)
	f := runctl.NewDispatchFixture(t, "", engineScript(throughTheRelay(gate)+committingEngine), edit)
	p := startPoolWith(t, f, openModelsPooled)
	// The same Ralphex (the builder holds the one): its gate is open by the time the second run's engine starts.
	sum := digestOf(t, f.Ralphex)
	g := f.Another(t, "run-second", "", func(m *authority.Manifest) {
		m.Executor = authority.ExecutorPolicy{Executor: "codex", TaskModel: "deepseek-flash", Provider: provider.Clone()}
		m.Ralphex.BinaryPath, m.Ralphex.BinarySHA256 = f.Ralphex, sum
	})
	releaseF, releaseG := runctl.HoldRunSlots(t, f.Repository()), runctl.HoldRunSlots(t, g.Repository())
	defer releaseF()
	defer releaseG()
	firstDone := make(chan runctl.Result, 1)
	go func() {
		result, _ := run(t, f, p, context.Background())
		firstDone <- result
	}()
	implementingAgain(t, f, p, 1)
	client, err := builderpool.NewClient(p.socket, strings.Repeat("1", 64))
	if err != nil {
		t.Fatal(err)
	}
	second := &counting{inner: client}
	secondDone := make(chan runctl.Result, 1)
	go func() {
		runner := g.Runner(t)
		runner.SetBuilderDispatch(second)
		result, _ := runner.Run(context.Background())
		secondDone <- result
	}()
	for deadline := time.Now().Add(1500 * time.Millisecond); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if second.count() != 0 || p.server.Capacity().Asking[g.RunID()] || p.server.Builders()[0].Used != 1 {
			t.Fatalf("the second run, waiting for its model: %d asks, asking %t, %d builder slots used", second.count(), p.server.Capacity().Asking[g.RunID()], p.server.Builders()[0].Used)
		}
	}
	writePrivate(t, gate, "", 0o600)
	for _, done := range []chan runctl.Result{firstDone, secondDone} {
		select {
		case result := <-done:
			if !result.Accepted() {
				t.Fatalf("a run = %s %q\nserve:\n%s", result.State, result.FailureReason, p.serveLog)
			}
		case <-time.After(60 * time.Second):
			t.Fatal("a run did not end")
		}
	}
	if second.count() != 1 {
		t.Fatalf("the second run asked %d times", second.count())
	}
}
