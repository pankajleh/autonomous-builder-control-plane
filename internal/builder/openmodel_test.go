//go:build linux

package builder

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/openmodel"
)

// Builder pool PR 6 (docs/plans/builder-pool-protocol.md §16): an open-model dispatch on the builder.

const providerKey = "dsk-provider-key-never-written-on-a-builder-7Hq"

// fakeProvider is an OpenAI-compatible provider on loopback: it answers POST /v1/responses with one completed event,
// and keeps each request's body and Authorization header.
type fakeProvider struct {
	mu     sync.Mutex
	bodies []string
	keys   []string
}

func (p *fakeProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	p.mu.Lock()
	p.bodies, p.keys = append(p.bodies, r.URL.Path+" "+string(body)), append(p.keys, r.Header.Get("Authorization"))
	p.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\"}\n\n")
}

func (p *fakeProvider) seen() ([]string, []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.bodies...), append([]string(nil), p.keys...)
}

// deepseek is a relay provider on the fake, with one compat fix and a catalog entry, as its public settings travel.
func deepseek(baseURL string) openmodel.Provider {
	return openmodel.Provider{ID: "deepseek", BaseURL: baseURL, WireAPI: openmodel.WireResponses, Relay: true,
		Models: []openmodel.Model{{Name: "deepseek-flash", ID: "deepseek-v4.1-flash", Origin: "CN", ContextWindow: 131072, MaxConcurrentBuilds: 20,
			Compat: []string{openmodel.CompatDropNullReasoningContent}, CodexCatalog: &openmodel.CodexCatalog{ApplyPatch: true}}}}
}

// openModelJob is newJob for an open-model run: no engine settings file and no sign-in, the provider's public
// settings and the digests of the Codex home df-live-1 wrote with the provider's own base_url.
func openModelJob(t *testing.T, w *world, runID string, provider openmodel.Provider) job {
	t.Helper()
	j := newJob(t, w, runID)
	files := []builderproto.FileSpec{}
	for _, file := range j.spec.Files {
		if file.Role == builderproto.RoleEngineSettings {
			delete(j.streams, builderproto.FileStream(file.ID))
			continue
		}
		files = append(files, file)
	}
	j.spec.Files, j.spec.SignIn = files, nil
	model := provider.Models[0]
	config, catalog := homeDigests(openmodel.CodexHomeFiles(provider, model, filepath.Join(j.spec.RunFolder, "engine-home"), provider.BaseURL))
	j.spec.OpenModel = builderproto.OpenModelOf(provider, model.Name, config, catalog)
	return j
}

// openModelStart is the engine's command as abcp run sends it for an open-model run: the provider's key in its
// environment, as DEEPSEEK_API_KEY, and no OpenAI key.
func openModelStart(w *world, spec builderproto.Dispatch, argv ...string) *builderproto.Start {
	start := w.start(spec, argv...)
	start.Env = []string{"PATH=/usr/bin:/bin:" + w.tools, "HOME=" + w.home, "DEEPSEEK_API_KEY=" + providerKey,
		"CODEX_HOME=" + filepath.Join(spec.RunFolder, "engine-home")}
	return start
}

// relayRalphex is a stand-in Ralphex that goes through the relay its Codex home names, as Codex would: the key in
// its Authorization header, a request the model's fix applies to.
const relayRalphex = `#!/bin/sh
base=$(sed -n 's/^base_url = "\(.*\)"$/\1/p' "$CODEX_HOME/config.toml")
echo "base=$base"
catalog=$(sed -n 's/^model_catalog_json = "\(.*\)"$/\1/p' "$CODEX_HOME/config.toml")
[ "$catalog" = "$CODEX_HOME/model-catalog.json" ] || exit 51
grep -q '"apply_patch_tool_type":"freeform"' "$catalog" || exit 52
[ -z "$OPENAI_API_KEY" ] || exit 53
status=$(curl --noproxy '*' -sS -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $DEEPSEEK_API_KEY" -H 'Content-Type: application/json' \
  --data '{"model":"deepseek-v4.1-flash","input":[{"type":"reasoning","id":"rs_1","summary":[],"content":null}],"stream":true}' "$base/responses") || exit 54
echo "status=$status"
[ "$status" = 200 ] || exit 55
`

// The builder serves the dispatch's relay on its own 127.0.0.1 under a token, writes the engine home's config.toml
// and catalog naming it (UseHome's bytes but for the relay's address), answers what it made in prepared, applies the
// model's fix, passes the key Codex sent, sends the relay's log back as appends of kind relay without the token, keeps
// the key off its disk and out of its log, and closes the relay at release.
func TestAnOpenModelDispatchServesItsOwnRelayAndWritesItsCodexHome(t *testing.T) {
	if _, err := os.Stat("/usr/bin/curl"); err != nil {
		t.Skip("the stand-in Ralphex needs curl")
	}
	upstream := &fakeProvider{}
	server := httptest.NewServer(upstream)
	defer server.Close()
	w := newWorld(t, "", relayRalphex)
	config := bringBackConfig(w)
	s := serveBuilder(t, config, nil)
	f := s.next(t)
	if !f.hello.OpenModels {
		t.Fatal("the builder's hello does not say it takes open models")
	}
	provider := deepseek(server.URL + "/v1")
	j := openModelJob(t, w, "run-open", provider)
	f.send(j)
	prepared := expect[*builderproto.Prepared](f)
	made := prepared.OpenModel
	if made == nil {
		t.Fatalf("prepared = %#v\n%s", prepared, s.log)
	}
	host, port, err := net.SplitHostPort(made.RelayAddress)
	if err != nil || host != "127.0.0.1" || port == "0" {
		t.Fatalf("the relay listens at %q", made.RelayAddress)
	}
	home := filepath.Join(j.spec.RunFolder, "engine-home")
	written, _ := os.ReadFile(filepath.Join(home, "config.toml"))
	catalog, _ := os.ReadFile(filepath.Join(home, openmodel.CatalogFile))
	if digest(written) != made.ConfigSHA256 || digest(catalog) != made.CatalogSHA256 || made.CatalogSHA256 != j.spec.OpenModel.CatalogSHA256 ||
		made.ConfigSHA256 == j.spec.OpenModel.ConfigSHA256 {
		t.Fatalf("prepared %+v for config.toml\n%s", made, written)
	}
	base := ""
	for _, line := range strings.Split(string(written), "\n") {
		if value, ok := strings.CutPrefix(line, `base_url = "`); ok {
			base = strings.TrimSuffix(value, `"`)
		}
	}
	token := strings.TrimSuffix(strings.TrimPrefix(base, "http://"+made.RelayAddress+"/"), "/v1")
	if len(token) != 32 || strings.Contains(token, "/") {
		t.Fatalf("base_url %q names no token of the relay's own", base)
	}
	// The same bytes df-live-1 writes, but for the relay's address.
	model := provider.Models[0]
	if want := openmodel.CodexHomeFiles(provider, model, home, base); string(want[1].Data) != string(written) || string(want[0].Data) != string(catalog) {
		t.Fatalf("config.toml is not UseHome's:\n%s", written)
	}
	_ = f.conn.Send(openModelStart(w, j.spec), nil)
	out, exit := f.output()
	if exit.Outcome != "succeeded" || !strings.Contains(out["stdout"].String(), "status=200") {
		t.Fatalf("the engine through its relay: %#v\n%s\n%s\n%s", exit, out["stdout"], out["stderr"], s.log)
	}
	bodies, keys := upstream.seen()
	if len(bodies) != 1 || bodies[0] != `/v1/responses {"model":"deepseek-v4.1-flash","input":[{"type":"reasoning","id":"rs_1","summary":[]}],"stream":true}` ||
		keys[0] != "Bearer "+providerKey {
		t.Fatalf("the provider got %q with %q", bodies, keys)
	}
	relayLog := &bytes.Buffer{}
	for _, frame := range f.broughtBack() {
		if message, ok := frame.Message.(*builderproto.Append); ok && message.Kind == builderproto.AppendRelay {
			if message.Name != builderproto.RelayLogName || message.Offset != int64(relayLog.Len()) {
				t.Fatalf("a relay append %+v after %d bytes", message, relayLog.Len())
			}
			relayLog.Write(frame.Body)
		}
	}
	if !strings.Contains(relayLog.String(), " abcp open-model relay run=run-open deepseek/deepseek-flash POST /v1/responses model=deepseek-v4.1-flash status=200 fixes=drop_null_reasoning_content:1 ") ||
		strings.Contains(relayLog.String(), token) {
		t.Fatalf("the relay's log that came back = %q", relayLog)
	}
	for _, root := range []string{w.root, w.runtime} {
		if found := searchFor(t, root, []byte(providerKey)); len(found) != 0 {
			t.Fatalf("the provider's key is on the builder's disk: %v", found)
		}
	}
	if strings.Contains(s.log.String(), providerKey) || strings.Contains(s.log.String(), token) {
		t.Fatalf("the builder's log names the key or the relay's token:\n%s", s.log)
	}
	_ = f.conn.Send(&builderproto.Release{Ref: j.spec.Ref}, nil)
	expect[*builderproto.Released](f)
	if connection, err := net.DialTimeout("tcp", made.RelayAddress, time.Second); err == nil {
		connection.Close()
		t.Fatal("the relay outlived its dispatch's release")
	}
}

// An open-model dispatch is refused for anything a builder must not take: a sign-in beside it, a model its provider
// does not offer, an engine settings file (the builder writes the engine home itself), a provider a manifest could not
// name, a Codex home of other bytes than this builder makes, or Claude's session folder. A provider's key file or
// Codex home never decodes (builderproto's strict decoding).
func TestAnOpenModelDispatchTheBuilderMustNotTakeIsRefused(t *testing.T) {
	w := newWorld(t, "", "#!/bin/sh\nexit 0\n")
	config := w.config(&syncBuffer{})
	config.Workspace = stubWorkspace{}
	s := serveBuilder(t, config, nil)
	f := s.next(t)
	provider := deepseek("https://api.deepseek.com/v1")
	cases := map[string]func(*builderproto.Dispatch){
		"a sign-in beside it": func(d *builderproto.Dispatch) {
			d.SignIn = &builderproto.SignInSpec{Kind: builderproto.SignInKindCodexAPIKey, Target: filepath.Join(d.RunFolder, "engine-home", "auth.json")}
		},
		"an unknown model":             func(d *builderproto.Dispatch) { d.OpenModel.Model = "deepseek-pro" },
		"a config digest that is none": func(d *builderproto.Dispatch) { d.OpenModel.ConfigSHA256 = "nothing" },
		"no catalog digest":            func(d *builderproto.Dispatch) { d.OpenModel.CatalogSHA256 = "" },
		"plain http elsewhere":         func(d *builderproto.Dispatch) { d.OpenModel.Provider.BaseURL = "http://api.deepseek.com/v1" },
		"an engine settings file": func(d *builderproto.Dispatch) {
			d.Files = append(d.Files, builderproto.FileSpec{ID: "f9", Role: builderproto.RoleEngineSettings, Target: filepath.Join(d.RunFolder, "engine-home", "config.toml"),
				Size: 1, SHA256: strings.Repeat("1", 64)})
		},
		"a catalog file from df-live-1": func(d *builderproto.Dispatch) {
			d.Files = append(d.Files, builderproto.FileSpec{ID: "f9", Role: builderproto.RoleEngineSettings, Target: filepath.Join(d.RunFolder, "engine-home", openmodel.CatalogFile),
				Size: 1, SHA256: strings.Repeat("1", 64)})
		},
		"Claude's session folder": func(d *builderproto.Dispatch) {
			d.Folders[0].Target = filepath.Join(d.RunFolder, "engine-home", "projects")
		},
	}
	index := 0
	for name, edit := range cases {
		index++
		j := openModelJob(t, w, fmt.Sprintf("run-%d", index), provider)
		edit(&j.spec)
		_ = f.conn.Send(&j.spec, nil)
		if failed := expect[*builderproto.Failed](f); failed.Stage != "prepare" || failed.Code != "spec" {
			t.Errorf("%s: %#v", name, failed)
		}
	}
	// A config.toml digest of another binary's bytes passes the spec's checks and is refused at prepare.
	j := openModelJob(t, w, "run-other-bytes", provider)
	j.spec.OpenModel.Provider.RequestMaxRetries = 3
	f.send(j)
	if failed := expect[*builderproto.Failed](f); failed.Stage != "prepare" || failed.Code != "prepare" || !strings.Contains(failed.Words, "Codex home") {
		t.Fatalf("a Codex home this builder would not make: %#v", failed)
	}
	_ = f.conn.Send(&builderproto.Release{Ref: j.spec.Ref}, nil)
	expect[*builderproto.Released](f)
	header, _ := builderproto.Encode(&j.spec)
	for _, field := range []string{`"key_file":"/home/devagent/.codex/deepseek-api-key",`, `"codex_home":"/home/devagent/.codex/lanes/deepseek",`} {
		forged := bytes.Replace(header, []byte(`"provider":{`), []byte(`"provider":{`+field), 1)
		if _, err := builderproto.Decode(forged, nil); err == nil {
			t.Errorf("a dispatch naming the provider's %s decoded", field)
		}
	}
}

// An open-model command carries its provider's key once and no OpenAI key; anything else is refused before it starts,
// the key never named in the refusal.
func TestAnOpenModelStartNeedsItsKeyAndNoOpenAIKey(t *testing.T) {
	w := newWorld(t, "", "#!/bin/sh\necho engine\n")
	config := w.config(&syncBuffer{})
	config.Workspace = stubWorkspace{}
	s := serveBuilder(t, config, nil)
	f := s.next(t)
	provider := deepseek("https://api.deepseek.com/v1")
	cases := map[string]func(*builderproto.Start){
		"no provider key":    func(s *builderproto.Start) { s.Env[2] = "OTHER=x" },
		"an empty key":       func(s *builderproto.Start) { s.Env[2] = "DEEPSEEK_API_KEY=" },
		"the key twice":      func(s *builderproto.Start) { s.Env = append(s.Env, "DEEPSEEK_API_KEY="+providerKey) },
		"an OpenAI key also": func(s *builderproto.Start) { s.Env = append(s.Env, "OPENAI_API_KEY="+laneKey) },
	}
	index := 0
	for name, edit := range cases {
		index++
		j := openModelJob(t, w, fmt.Sprintf("run-%d", index), provider)
		j.spec.DispatchID = strings.Repeat(fmt.Sprint(index), 32)
		f.send(j)
		expect[*builderproto.Prepared](f)
		start := openModelStart(w, j.spec)
		edit(start)
		_ = f.conn.Send(start, nil)
		if failed := expect[*builderproto.Failed](f); failed.Stage != "start" || failed.Code != "refused" || strings.Contains(failed.Words, providerKey) {
			t.Errorf("%s: %#v", name, failed)
		}
		_ = f.conn.Send(&builderproto.Release{Ref: j.spec.Ref}, nil)
		expect[*builderproto.Released](f)
	}
	if strings.Contains(s.log.String(), providerKey) {
		t.Fatal("the builder's log names the key")
	}
}

// relayUp reports whether something answers at address.
func relayUp(address string) bool {
	connection, err := net.DialTimeout("tcp", address, time.Second)
	if err == nil {
		connection.Close()
	}
	return err == nil
}

// The relay goes once the engine can never run again: on a stale lease, on a move (Spot's notice) once the command has
// stopped, and when the acceptance takes the lease; R3's attempt keeps it, as its prepared says.
func TestAnOpenModelDispatchsRelayClosesWhenTheEngineCanNoLongerRun(t *testing.T) {
	provider := deepseek("https://api.deepseek.com/v1")
	t.Run("stale", func(t *testing.T) {
		w := newWorld(t, "", "#!/bin/sh\nexit 0\n")
		s := serveBuilder(t, bringBackConfig(w), nil)
		f := s.next(t)
		j := openModelJob(t, w, "run-stale", provider)
		f.send(j)
		address := expect[*builderproto.Prepared](f).OpenModel.RelayAddress
		if !relayUp(address) {
			t.Fatal("the relay does not answer once prepared")
		}
		_ = f.conn.Send(&builderproto.Stale{Ref: j.spec.Ref}, nil)
		waitFor(t, func() bool { return !relayUp(address) })
	})
	t.Run("move", func(t *testing.T) {
		w := newWorld(t, "", movingRalphex)
		config := bringBackConfig(w)
		config.Timing.FetchEvery, config.Timing.ReportEvery = time.Hour, time.Hour
		s := serveBuilder(t, config, nil)
		f := s.next(t)
		j := openModelJob(t, w, "run-move", provider)
		f.send(j)
		address := expect[*builderproto.Prepared](f).OpenModel.RelayAddress
		_ = f.conn.Send(openModelStart(w, j.spec, "--branch", j.spec.Repository.RunBranch), nil)
		waitFor(t, func() bool {
			data, _ := os.ReadFile(filepath.Join(j.spec.RunFolder, "repo", ".ralphex", "progress", "progress-plan.txt"))
			return strings.Contains(string(data), "one done")
		})
		if !relayUp(address) {
			t.Fatal("the relay does not answer while the engine runs")
		}
		writeSmall(t, filepath.Join(w.runtime, "notice.json"), `{"kind":"spot_interruption","action_at":"`+time.Now().Add(2*time.Minute).UTC().Format(time.RFC3339)+`"}`, 0o644)
		if _, exit := f.output(); exit.Moved != "spot_interruption" {
			t.Fatalf("the moved exit = %#v", exit)
		}
		if relayUp(address) {
			t.Fatal("the relay outlived its dispatch's move")
		}
	})
	// engineEnded dispatches a committing engine on the builder and answers its exit once it ended.
	engineEnded := func(t *testing.T, runID string) (*fakeServe, job, *builderproto.PreparedOpenModel, *builderproto.Exit) {
		w := newWorld(t, "", committingRalphex)
		s := serveBuilder(t, bringBackConfig(w), nil)
		f := s.next(t)
		j := openModelJob(t, w, runID, provider)
		f.send(j)
		made := expect[*builderproto.Prepared](f).OpenModel
		start := openModelStart(w, j.spec, "--branch", j.spec.Repository.RunBranch)
		start.Env = append(start.Env, "SESSIONS="+filepath.Join(w.state, "runs", runKey(j.spec.RunID), "folders", builderproto.RoleSessions))
		_ = f.conn.Send(start, nil)
		_, exit := f.output()
		if exit.Outcome != "succeeded" || made == nil || !relayUp(made.RelayAddress) {
			t.Fatalf("the engine's exit = %#v, prepared %+v\n%s", exit, made, s.log)
		}
		return f, j, made, exit
	}
	t.Run("acceptance", func(t *testing.T) {
		f, j, made, exit := engineEnded(t, "run-accept")
		_ = f.conn.Send(&builderproto.Accept{Ref: j.spec.Ref, Phase: builderproto.PhaseAccept, Head: exit.Head}, nil)
		expect[*builderproto.AcceptPrepared](f)
		if relayUp(made.RelayAddress) {
			t.Fatal("the relay outlived the acceptance taking its lease")
		}
	})
	t.Run("R3 keeps it", func(t *testing.T) {
		f, j, made, _ := engineEnded(t, "run-again")
		config := []byte("task_retry_count = 1\n")
		attempt := &builderproto.Attempt{Ref: j.spec.Ref, Attempt: 2, Files: []builderproto.FileSpec{
			{ID: "a2-f0", Role: builderproto.RolePlanCopy, Target: filepath.Join(j.spec.RunFolder, "repo", "abcp-ralphex-plan-x-fresh-2", "plan.md"), Size: 1, SHA256: digest([]byte("x"))},
			{ID: "a2-f3", Role: builderproto.RoleRalphexConfig, Target: "/tmp/abcp-ralphex-config-run-again-2/config", Size: int64(len(config)), SHA256: digest(config)},
		}, Folders: []builderproto.FolderSpec{{Role: builderproto.RoleRalphexConfig, Target: "/tmp/abcp-ralphex-config-run-again-2"}}}
		_ = f.conn.Send(attempt, nil)
		for _, file := range []struct {
			id   string
			data []byte
		}{{"a2-f0", []byte("x")}, {"a2-f3", config}} {
			if _, _, err := builderproto.SendStream(context.Background(), f.conn, f.window, j.spec.Ref, builderproto.FileStream(file.id), bytes.NewReader(file.data), 1<<20); err != nil {
				t.Fatal(err)
			}
		}
		again := expect[*builderproto.Prepared](f).OpenModel
		if again == nil || *again != *made || !relayUp(made.RelayAddress) {
			t.Fatalf("R3's prepared = %+v, the first %+v", again, made)
		}
	})
}
