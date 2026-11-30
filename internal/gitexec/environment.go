// Package gitexec defines the environment boundary for controller-owned Git
// subprocesses. Governed child processes must not inherit ambient Git routing
// overrides or unrelated controller credentials.
package gitexec

import (
	"os"
	"strings"
)

// passedOn are the keys Environment passes on from this process's own environment when it has them.
var passedOn = []string{"PATH", "LANG", "LANGUAGE", "LC_ALL", "LC_CTYPE", "TZ", "TMPDIR"}

// Key reports whether key is one Environment may give a Git command: one it passes on, or one of its own settings. A
// builder takes it in an acceptance's Git reads (builder pool PR 5), and no other key.
func Key(key string) bool {
	for _, known := range passedOn {
		if key == known {
			return true
		}
	}
	for _, entry := range Environment() {
		if known, _, _ := strings.Cut(entry, "="); key == known && strings.HasPrefix(key, "GIT_") {
			return true
		}
	}
	return false
}

// Environment returns the allowlisted environment for local controller-owned
// Git commands. Command-scoped configuration disables executable hooks,
// fsmonitor helpers, credential helpers, replacement objects, grafts, lazy
// promisor fetching, and host Git configuration.
func Environment() []string {
	environment := make([]string, 0, len(passedOn)+14)
	for _, key := range passedOn {
		if value, ok := os.LookupEnv(key); ok {
			environment = append(environment, key+"="+value)
		}
	}
	environment = append(environment,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_NO_REPLACE_OBJECTS=1",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_GRAFT_FILE=",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_COUNT=3",
		"GIT_CONFIG_KEY_0=core.hooksPath",
		"GIT_CONFIG_VALUE_0="+os.DevNull,
		"GIT_CONFIG_KEY_1=core.fsmonitor",
		"GIT_CONFIG_VALUE_1=false",
		"GIT_CONFIG_KEY_2=credential.helper",
		"GIT_CONFIG_VALUE_2=",
	)
	return environment
}
