package runadmission

import (
	"strings"
	"testing"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/authority"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/openmodel"
)

// A builder must hold the Ralphex of every profile the pool may send it (builder pool §3.4): the profiles on a pooled
// engine lane, and (PR 6) those whose open-model provider offers a model the pool file's open_models names, since a
// run of the profile may pick any of its provider's models its choices allow. A profile on its server's own sign-in,
// or on an open model the pool does not name, adds nothing.
func TestThePooledRalphexAreTheLanesAndTheOpenModelsProfiles(t *testing.T) {
	deepseek := &openmodel.Provider{ID: "deepseek", Models: []openmodel.Model{{Name: "deepseek-flash"}, {Name: "deepseek-v4-pro"}}}
	together := &openmodel.Provider{ID: "together", Models: []openmodel.Model{{Name: "gpt-oss-120b"}}}
	profile := func(path string, executor authority.ExecutorPolicy) loadedProfile {
		var template authority.Manifest
		template.Executor = executor
		template.Ralphex.BinaryPath, template.Ralphex.BinarySHA256 = path, strings.Repeat("a", 64)
		return loadedProfile{template: template}
	}
	c := &Controller{profiles: map[string]loadedProfile{
		"lane":         profile("/r/lane", authority.ExecutorPolicy{Executor: "codex", Lane: "codex-api"}),
		"sign-in":      profile("/r/sign-in", authority.ExecutorPolicy{Executor: "codex"}),
		"deepseek-pro": profile("/r/deepseek", authority.ExecutorPolicy{Executor: "codex", TaskModel: "deepseek-v4-pro", Provider: deepseek}),
		"together":     profile("/r/together", authority.ExecutorPolicy{Executor: "codex", TaskModel: "gpt-oss-120b", Provider: together}),
	}}
	paths := func(binaries []RalphexBinary) string {
		var out []string
		for _, binary := range binaries {
			out = append(out, binary.Path)
		}
		return strings.Join(out, " ")
	}
	if got := paths(c.PooledRalphex([]string{"codex-api"}, nil)); got != "/r/lane" {
		t.Fatalf("lanes only: %s", got)
	}
	if got := paths(c.PooledRalphex([]string{"codex-api"}, []string{"deepseek/deepseek-flash"})); got != "/r/deepseek /r/lane" {
		t.Fatalf("with DeepSeek Flash: %s", got)
	}
	if got := paths(c.PooledRalphex(nil, []string{"together/gpt-oss-120b", "deepseek/deepseek-pro"})); got != "/r/together" {
		t.Fatalf("open models only: %s", got)
	}
}
