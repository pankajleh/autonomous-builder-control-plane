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
	account := func(path string) string { a, _ := runAdmission(path); return a }
	for text, want := range cases {
		if got := account(plan(text)); got != want {
			t.Errorf("account of %q = %q, want %q", text, got, want)
		}
	}
	if got := account(filepath.Join(t.TempDir(), "missing.md")); got != "" {
		t.Errorf("a missing plan's account = %q", got)
	}
}

// dispatch_tasks names the product tasks that may go to builders, by the plan's "Product task ID" line: Repo C submits
// every customer build as its operator, so the delegated actor never names the person.
func TestARunsProductTaskIsItsAdmissionsProductTaskID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.md")
	write := func(text string) {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("# Product run admission\n\n- Request ID: `r-1`\n- Product task ID: `0f8e2c1a-6b7d-4e3f-9a1b-2c3d4e5f6a7b`\n" +
		"- Delegated actor: `operator-p1` (`operator`)\n\n### Task 1: Implement the authorized product task\n\n- Product task ID: `other`\n")
	if account, task := runAdmission(path); account != "operator-p1" || task != "0f8e2c1a-6b7d-4e3f-9a1b-2c3d4e5f6a7b" {
		t.Fatalf("a product admission = %q %q", account, task)
	}
	write("# Development run admission\n\n- Development capsule ID: `c`\n- Delegated actor: `stream-a-proof` (`operator`)\n\n### Task 1: x\n")
	if account, task := runAdmission(path); account != "stream-a-proof" || task != "" {
		t.Fatalf("a development admission = %q %q", account, task)
	}
	write("- Product task ID: `a`\n- Product task ID: `b`\n### Task 1\n")
	if _, task := runAdmission(path); task != "" {
		t.Fatalf("two task lines = %q", task)
	}
}
