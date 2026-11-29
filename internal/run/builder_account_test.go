package run

import (
	"os"
	"path/filepath"
	"testing"
)

// dispatch_accounts names whom a run is for by its admission's delegated actor, from the governed plan's header.
func TestARunsAccountIsItsAdmissionsDelegatedActor(t *testing.T) {
	plan := func(text string) string {
		path := filepath.Join(t.TempDir(), "plan.md")
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	admitted := "# Product run admission\n\n- Request ID: `r-1`\n- Authenticated principal: `repo-c` (`service`)\n" +
		"- Delegated actor: `repo-c-user-qa` (`user`)\n\n### Task 1: Implement the authorized product task\n\n" +
		"- [ ] the task says - Delegated actor: `someone-else` (`user`)\n"
	cases := map[string]string{
		admitted: "repo-c-user-qa",
		"# Development run admission\n\n- Delegated actor: `operator-1` (`operator`)\n\n### Task 1: x\n": "operator-1",
		"### Task 1: walled work\n\n- [ ] implement it\n":                                                "",
		"- Delegated actor: `a` (`user`)\n- Delegated actor: `b` (`user`)\n### Task 1\n":                 "",
		"- Delegated actor: `a b` (`user`)\n### Task 1\n":                                                "",
		"- Delegated actor: `a`\n### Task 1\n":                                                           "",
	}
	for text, want := range cases {
		if got := runAccount(plan(text)); got != want {
			t.Errorf("account of %q = %q, want %q", text, got, want)
		}
	}
	if got := runAccount(filepath.Join(t.TempDir(), "missing.md")); got != "" {
		t.Errorf("a missing plan's account = %q", got)
	}
}
