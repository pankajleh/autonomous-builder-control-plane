package builderpool

import (
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/openmodel"
)

// Builder pool PR 6 (docs/plans/builder-pool-protocol.md §16): open-model runs on builders.

// The pool file's open_models are read strictly: each <provider id>/<model name> once, at most MaxOpenModels; empty
// (the default) takes none.
func TestThePoolFilesOpenModelsAreReadStrictly(t *testing.T) {
	path, _ := writePoolFile(t, func(f map[string]any) {
		f["dispatch"], f["open_models"] = true, []string{"deepseek/deepseek-flash", "deepseek/deepseek-v4-pro"}
	})
	pool, err := Load(path, nil)
	if err != nil || strings.Join(pool.File.OpenModels, " ") != "deepseek/deepseek-flash deepseek/deepseek-v4-pro" {
		t.Fatalf("open_models: %+v %v", pool.File.OpenModels, err)
	}
	if !pool.File.pooled("", "deepseek", "deepseek-flash") || pool.File.pooled("", "deepseek", "deepseek-v4") || pool.File.pooled("codex-api", "deepseek", "deepseek-flash") ||
		!pool.File.pooled("codex-api", "", "") || pool.File.pooled("", "", "") {
		t.Fatal("which engines the pool file takes")
	}
	plain, _ := writePoolFile(t, nil)
	if pool, err := Load(plain, nil); err != nil || len(pool.File.OpenModels) != 0 || pool.File.pooled("", "deepseek", "deepseek-flash") {
		t.Fatalf("a pool file without open_models: %+v %v", pool.File.OpenModels, err)
	}
	many := make([]string, MaxOpenModels+1)
	for index := range many {
		many[index] = fmt.Sprintf("p%d/m", index)
	}
	for name, models := range map[string]any{
		"no slash":            []string{"deepseek-flash"},
		"two slashes":         []string{"deepseek/deepseek/flash"},
		"an upper-case id":    []string{"DeepSeek/deepseek-flash"},
		"an upper-case model": []string{"deepseek/DeepSeek-Flash"},
		"an empty model":      []string{"deepseek/"},
		"a pair twice":        []string{"deepseek/deepseek-flash", "deepseek/deepseek-flash"},
		"too many":            many,
		"not a list":          "deepseek/deepseek-flash",
	} {
		path, _ := writePoolFile(t, func(f map[string]any) { f["open_models"] = models })
		if _, err := Load(path, nil); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// reserveOpenModel asks for a builder slot for an open-model run.
func (h *harness) reserveOpenModel(runID, provider, model string) (builderproto.Lease, error) {
	h.t.Helper()
	client, err := NewClient(h.socket(), strings.Repeat("1", 64))
	if err != nil {
		h.t.Fatal(err)
	}
	client.ReleaseWait = 2 * time.Second
	return client.Reserve(context.Background(), builderproto.Reserve{RunID: runID, Provider: provider, Model: model, RepositoryIdentityDigest: strings.Repeat("2", 64)})
}

// An open-model run takes a builder slot only for a pair open_models names (else open_model, for good), only on a
// builder that said it takes open models (else all_busy, as a busy pool: it waits or goes local, and counts as waiting
// for a builder, Stream B's scaling signal); a lane run takes any builder as before. A reserve naming a lane and an open
// model, or an open model that is no name, is closed unanswered.
func TestAnOpenModelRunTakesOnlyABuilderThatTakesOpenModels(t *testing.T) {
	h := start(t, func(c *Config) { c.Pool.File.OpenModels = []string{"deepseek/deepseek-flash"} })
	if !strings.Contains(h.log.String(), " open_models=1 ") {
		t.Fatalf("serve's ready line:\n%s", h.log)
	}
	older, _ := h.connect(goodHello("i-0123456789abcdef0"))
	if older == nil {
		t.Fatal("refused")
	}
	if _, err := h.reserveOpenModel("run-other-model", "deepseek", "deepseek-v4-pro"); noBuilderReason(err) != ReasonOpenModel || !builderproto.PermanentNoBuilder[ReasonOpenModel] {
		t.Fatalf("a pair open_models does not name: %v", err)
	}
	// The only builder is on an older abcp: it never says it takes open models.
	if _, err := h.reserveOpenModel("run-open", "deepseek", "deepseek-flash"); noBuilderReason(err) != ReasonAllBusy {
		t.Fatalf("no builder that takes open models: %v", err)
	}
	if asking := h.server.Capacity().Asking; !asking["run-open"] || asking["run-other-model"] {
		t.Fatalf("asking = %v", asking)
	}
	hello := goodHello("i-0123456789abcdef1")
	hello.OpenModels = true
	capable, _ := h.connect(hello)
	if capable == nil {
		t.Fatal("refused")
	}
	waitFor(t, func() bool { return strings.Contains(h.log.String(), "instance=i-0123456789abcdef1 slots=2 session=") })
	if !strings.Contains(h.log.String(), "open_models=true") || strings.Count(h.log.String(), "open_models=true") != 1 {
		t.Fatalf("serve's registration lines:\n%s", h.log)
	}
	lease, err := h.reserveOpenModel("run-open", "deepseek", "deepseek-flash")
	if err != nil || lease.Reserved().InstanceID != "i-0123456789abcdef1" {
		t.Fatalf("an open-model run's slot: %v", err)
	}
	// A lane run still packs the busiest builder, the capable one now.
	if lane, err := h.reserve("run-lane"); err != nil || lane.Reserved().InstanceID != "i-0123456789abcdef1" {
		t.Fatalf("a lane run's slot: %v", err)
	}
	if _, err := h.reserveOpenModel("run-open-2", "deepseek", "deepseek-flash"); noBuilderReason(err) != ReasonAllBusy {
		t.Fatalf("the capable builder full: %v", err)
	}
	for name, reserve := range map[string]builderproto.Reserve{
		"a lane and an open model": {RunID: "run-x", Lane: "codex-api", Provider: "deepseek", Model: "deepseek-flash"},
		"a model without provider": {RunID: "run-x", Model: "deepseek-flash"},
		"a provider of no name":    {RunID: "run-x", Provider: "Deep Seek", Model: "deepseek-flash"},
	} {
		client, _ := NewClient(h.socket(), strings.Repeat("1", 64))
		reserve.RepositoryIdentityDigest = strings.Repeat("2", 64)
		if _, err := client.Reserve(context.Background(), reserve); err == nil || noBuilderReason(err) == ReasonAllBusy || noBuilderReason(err) == ReasonOpenModel {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Who a builder could take, for prefer_builder and GET /v1/capacity.
	if !h.server.Dispatches(Candidate{Provider: "deepseek", Model: "deepseek-flash"}) || h.server.Dispatches(Candidate{Provider: "deepseek", Model: "deepseek-v4-pro"}) ||
		!h.server.Dispatches(Candidate{Lane: "codex-api"}) || h.server.Dispatches(Candidate{Lane: "codex-api", Provider: "deepseek", Model: "deepseek-flash"}) {
		t.Fatal("Dispatches")
	}
	limited := start(t, func(c *Config) {
		c.Pool.File.OpenModels, c.Pool.File.DispatchTasks = []string{"deepseek/deepseek-flash"}, []string{qaTask}
	})
	if limited.server.Dispatches(Candidate{Provider: "deepseek", Model: "deepseek-flash"}) || !limited.server.Dispatches(Candidate{Provider: "deepseek", Model: "deepseek-flash", Task: qaTask}) {
		t.Fatal("an open-model run is limited by dispatch_tasks as a lane run is")
	}
}

// An open-model run's dispatch names the engine it reserved with (a lane run's none): serve closes the run's relay
// on any other, and nothing reaches the builder.
func TestADispatchNamingAnotherEngineThanItsReserveIsNotRelayed(t *testing.T) {
	h := start(t, func(c *Config) {
		c.Pool.File.OpenModels = []string{"deepseek/deepseek-flash", "deepseek/deepseek-v4-pro"}
	})
	hello := goodHello("i-0123456789abcdef0")
	hello.OpenModels = true
	b, _ := h.connect(hello)
	provider := openmodel.Provider{ID: "deepseek", BaseURL: "https://api.deepseek.com/v1", WireAPI: openmodel.WireResponses,
		Models: []openmodel.Model{{Name: "deepseek-flash", ID: "deepseek-v4.1-flash", Origin: "CN", ContextWindow: 131072},
			{Name: "deepseek-v4-pro", ID: "deepseek-v4-pro", Origin: "CN", ContextWindow: 131072}}}
	flash := builderproto.OpenModelOf(provider, "deepseek-flash", strings.Repeat("a", 64), "")
	pro := builderproto.OpenModelOf(provider, "deepseek-v4-pro", strings.Repeat("a", 64), "")
	cases := []struct {
		name            string
		provider, model string
		lane            string
		open            *builderproto.OpenModelSpec
	}{
		{name: "a lane run's dispatch naming an open model", lane: "codex-api", open: flash},
		{name: "an open-model run's dispatch naming none", provider: "deepseek", model: "deepseek-flash"},
		{name: "an open-model run's dispatch naming another model", provider: "deepseek", model: "deepseek-flash", open: pro},
	}
	for index, c := range cases {
		runID := fmt.Sprintf("run-%d", index)
		raw, err := net.Dial("unix", h.socket())
		if err != nil {
			t.Fatal(err)
		}
		header, _ := builderproto.Encode(&builderproto.Reserve{RunID: runID, OwnerLeaseID: strings.Repeat("1", 64), Lane: c.lane, Provider: c.provider, Model: c.model,
			RepositoryIdentityDigest: strings.Repeat("2", 64)})
		if err := builderproto.WriteFrame(raw, header, nil); err != nil {
			t.Fatal(err)
		}
		frame, err := builderproto.ReadFrame(raw)
		reserved, ok := frame.Message.(*builderproto.Reserved)
		if err != nil || !ok {
			t.Fatalf("%s: %#v %v", c.name, frame.Message, err)
		}
		conn := builderproto.NewConn(raw)
		_ = conn.Send(&builderproto.Dispatch{Ref: reserved.Ref, RunID: runID, Slot: reserved.Slot, OpenModel: c.open}, nil)
		if _, err := conn.Receive(); err == nil {
			t.Fatalf("%s: the run's relay stayed open", c.name)
		}
		conn.Close()
		b.quiet(t)
		waitFor(t, func() bool { return len(h.server.Capacity().Leased) == 0 })
	}
	if strings.Count(h.log.String(), "its dispatch names another engine than it reserved with") != len(cases) {
		t.Fatalf("serve's log:\n%s", h.log)
	}
}
