package gitexec

import (
	"strings"
	"testing"
)

func TestEnvironmentExcludesAmbientGitOverridesAndSecrets(t *testing.T) {
	t.Setenv("GIT_DIR", "/attacker/repository.git")
	t.Setenv("GIT_WORK_TREE", "/attacker/worktree")
	t.Setenv("GIT_CONFIG_COUNT", "99")
	t.Setenv("ABCP_CONTROLLER_SECRET", "secret")

	values := make(map[string]string)
	for _, item := range Environment() {
		key, value, ok := strings.Cut(item, "=")
		if !ok {
			t.Fatalf("invalid environment entry %q", item)
		}
		values[key] = value
	}
	for _, forbidden := range []string{"GIT_DIR", "GIT_WORK_TREE", "ABCP_CONTROLLER_SECRET"} {
		if _, ok := values[forbidden]; ok {
			t.Fatalf("controller Git environment inherited %s", forbidden)
		}
	}
	graftFile, hasGraftFile := values["GIT_GRAFT_FILE"]
	if values["GIT_CONFIG_COUNT"] != "3" || values["GIT_CONFIG_VALUE_1"] != "false" ||
		values["GIT_NO_REPLACE_OBJECTS"] != "1" || values["GIT_NO_LAZY_FETCH"] != "1" ||
		!hasGraftFile || graftFile != "" {
		t.Fatalf("controller Git safety configuration is incomplete: %#v", values)
	}
}

// PR 5: Key names exactly the keys Environment may give, whatever this process's own environment holds.
func TestKeyNamesWhatTheEnvironmentMayGive(t *testing.T) {
	t.Setenv("LANGUAGE", "en")
	for _, entry := range Environment() {
		key, _, _ := strings.Cut(entry, "=")
		if !Key(key) {
			t.Errorf("%s is given but not a key", key)
		}
	}
	for _, key := range []string{"TMPDIR", "LC_CTYPE", "GIT_CONFIG_KEY_2", "GIT_CONFIG_VALUE_0"} {
		if !Key(key) {
			t.Errorf("%s is not a key", key)
		}
	}
	for _, key := range []string{"HOME", "OPENAI_API_KEY", "GIT_DIR", "GIT_WORK_TREE", "GIT_CONFIG_KEY_3", "CODEX_HOME", ""} {
		if Key(key) {
			t.Errorf("%s is a key", key)
		}
	}
}
