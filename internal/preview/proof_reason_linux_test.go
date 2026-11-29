//go:build linux

package preview

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

var proofLine = regexp.MustCompile(`^abcp preview proof id=([a-z0-9-]+) available=false step=([a-z-]+) elapsed=[0-9]+ms( check=[a-z-]+)?( deadline=true)?$`)

// A failed proof says which step failed and how long it took, and nothing private (AWS host, 2026-11: a different
// handful of profiles was approved at each start, with no reason logged).
func TestEachFailedProofLogsItsStep(t *testing.T) {
	commandIs := func(name string) func([]string) bool {
		return func(args []string) bool { return args[0] == name }
	}
	execOf := func(fragment string) func([]string) bool {
		return func(args []string) bool {
			return args[0] == "exec" && strings.Contains(strings.Join(args, " "), fragment)
		}
	}
	cases := []struct {
		name    string
		profile PreviewProfileV1
		reject  func([]string) bool
		connect bool
		cancel  bool
		step    string
		check   string
	}{
		{name: "host support", profile: testProfile(), reject: func(args []string) bool { return args[0] == "info" && args[len(args)-1] == "{{json .}}" }, step: proofHostSupport},
		{name: "runtime available", profile: gvisorProfile(), step: proofRuntimeAvailable},
		{name: "source mount", profile: testProfile(), reject: execOf("cat /source/"), step: proofSourceMount},
		{name: "pages", profile: pagesProfile(), reject: execOf("cat " + PagesPath + "/"), step: proofPages},
		{name: "volume", profile: hostedProfile(), reject: func(args []string) bool { return args[0] == "volume" && args[1] == "create" }, step: proofVolume},
		{name: "start", profile: testProfile(), reject: commandIs("create"), step: proofStart},
		{name: "isolation", profile: testProfile(), reject: execOf("wget --help"), step: proofIsolation, check: "probe-tools"},
		{name: "health", profile: testProfile(), step: proofHealth},
		{name: "cleanup", profile: testProfile(), reject: commandIs("rm"), connect: true, step: proofCleanup},
		{name: "deadline", profile: testProfile(), cancel: true, step: proofStart},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			f := newDockerFixture(t, test.profile)
			f.id = jsonDigest([]string{f.d.namespace, test.profile.Digest(), "isolation-probe"})
			var log strings.Builder
			f.d.proofLog = &log
			if test.reject != nil {
				f.reject = func(_ context.Context, args []string) error {
					if test.reject(args) {
						return ErrUnavailable
					}
					return nil
				}
			}
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) }))
			defer target.Close()
			if test.connect {
				f.external = func() { connectPresentation(t, f.d.groups[f.id], target.URL) }
			}
			ctx, cancel := context.WithCancel(context.Background())
			if test.cancel {
				cancel()
			}
			defer cancel()
			if f.d.prove(ctx, test.profile) {
				t.Fatal("the proof passed")
			}
			line := strings.TrimSuffix(log.String(), "\n")
			match := proofLine.FindStringSubmatch(line)
			if match == nil || strings.Contains(line, "\n") {
				t.Fatalf("reason line %q", log.String())
			}
			if match[1] != test.profile.ProfileID || match[2] != test.step || strings.TrimPrefix(match[3], " check=") != test.check ||
				(match[4] != "") != test.cancel {
				t.Fatalf("reason line %q, want step %s check %q deadline %t", line, test.step, test.check, test.cancel)
			}
			if strings.Contains(line, f.d.root) || strings.Contains(line, f.id) || strings.Contains(line, "/") {
				t.Fatalf("reason line %q holds a path or an ID", line)
			}
		})
	}
}

func TestAProvedProfileLogsNoReason(t *testing.T) {
	p := testProfile()
	f := newDockerFixture(t, p)
	f.id = jsonDigest([]string{f.d.namespace, p.Digest(), "isolation-probe"})
	var log strings.Builder
	f.d.proofLog = &log
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) }))
	defer target.Close()
	f.external = func() { connectPresentation(t, f.d.groups[f.id], target.URL) }
	if !f.d.prove(context.Background(), p) {
		t.Fatal("the proof failed:", log.String())
	}
	if log.Len() != 0 {
		t.Fatal("a proved profile logged", log.String())
	}
}
