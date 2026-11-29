package serviceapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type testCapacity struct {
	answer CapacityV1
	err    error
	calls  int
}

func (c *testCapacity) Capacity(context.Context) (CapacityV1, error) {
	c.calls++
	return c.answer, c.err
}

var (
	productKey     = strings.Repeat("a", 64)
	developmentKey = strings.Repeat("b", 64)
)

// testCapacityAnswer is the live host's shape: four slots for the product repository and four for a development one.
func testCapacityAnswer() CapacityV1 {
	return CapacityV1{
		SchemaVersion: 1, At: "2026-11-29T10:00:00Z", Slots: CapacitySlotsV1{Local: 8, Builders: 0},
		Running: 4, WaitingForSlot: 2, QueuedForCause: 1, OldestWaitSeconds: 1500, Unknown: 1,
		Repositories: []CapacityRepositoryV1{
			{Key: productKey, Slots: 4, Running: 4, WaitingForSlot: 1, QueuedForCause: 1, OldestWaitSeconds: 1500},
			{Key: developmentKey, Slots: 4, WaitingForSlot: 1, OldestWaitSeconds: 60},
		},
	}
}

// GET /v1/capacity (docs/plans/capacity-read.md): routed, authenticated like GET /v1/runs (any principal), the exact
// shape on a GET, 405 on any other method, 400 on a query or a body, 501 without a reader, 503 when the count fails.
func TestCapacityAnswersAnAuthenticatedGetWithItsShape(t *testing.T) {
	now := time.Now().UTC()
	server := newTestServer(t, &testCatalog{}, now)
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		anonymous := httptest.NewRecorder()
		server.Handler().ServeHTTP(anonymous, httptest.NewRequest(method, "/v1/capacity", nil))
		if anonymous.Code != http.StatusUnauthorized || anonymous.Header().Get("WWW-Authenticate") != "Bearer" {
			t.Fatalf("anonymous %s = %d", method, anonymous.Code)
		}
	}
	unsupported := httptest.NewRecorder()
	server.Handler().ServeHTTP(unsupported, authenticatedRequest(http.MethodGet, "/v1/capacity", nil))
	if unsupported.Code != http.StatusNotImplemented || !strings.Contains(unsupported.Body.String(), "unsupported_capability") {
		t.Fatalf("without a reader = %d %q", unsupported.Code, unsupported.Body.String())
	}

	reader := &testCapacity{answer: testCapacityAnswer()}
	server.reserved.Capacity = reader
	ok := httptest.NewRecorder()
	server.Handler().ServeHTTP(ok, authenticatedRequest(http.MethodGet, "/v1/capacity", nil))
	want := `{"schema_version":1,"at":"2026-11-29T10:00:00Z","slots":{"local":8,"builders":0},` +
		`"running":4,"waiting_for_slot":2,"queued_for_cause":1,"oldest_wait_seconds":1500,"unknown":1,"repositories":[` +
		`{"key":"` + productKey + `","slots":4,"running":4,"waiting_for_slot":1,"queued_for_cause":1,"oldest_wait_seconds":1500,"unknown":0},` +
		`{"key":"` + developmentKey + `","slots":4,"running":0,"waiting_for_slot":1,"queued_for_cause":0,"oldest_wait_seconds":60,"unknown":0}]}` + "\n"
	if ok.Code != http.StatusOK || ok.Body.String() != want || ok.Header().Get("Content-Type") != "application/json" || ok.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("capacity = %d %q %v", ok.Code, ok.Body.String(), ok.Header())
	}

	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
		refused := httptest.NewRecorder()
		server.Handler().ServeHTTP(refused, authenticatedRequest(method, "/v1/capacity", nil))
		if refused.Code != http.StatusMethodNotAllowed || refused.Header().Get("Allow") != http.MethodGet || !strings.Contains(refused.Body.String(), `"code":"method_not_allowed"`) {
			t.Fatalf("%s = %d %q", method, refused.Code, refused.Body.String())
		}
	}
	for _, request := range []*http.Request{
		authenticatedRequest(http.MethodGet, "/v1/capacity?fresh=1", nil),
		authenticatedRequest(http.MethodGet, "/v1/capacity", bytes.NewReader([]byte("{}"))),
	} {
		refused := httptest.NewRecorder()
		server.Handler().ServeHTTP(refused, request)
		if refused.Code != http.StatusBadRequest || !strings.Contains(refused.Body.String(), "invalid_request") {
			t.Fatalf("%s %s = %d %q", request.Method, request.URL, refused.Code, refused.Body.String())
		}
	}
	for _, path := range []string{"/v1/capacity/", "/v1/capacity/local"} {
		missing := httptest.NewRecorder()
		server.Handler().ServeHTTP(missing, authenticatedRequest(http.MethodGet, path, nil))
		if missing.Code == http.StatusOK {
			t.Fatalf("%s = %d", path, missing.Code)
		}
	}
	if reader.calls != 1 {
		t.Fatalf("refused requests never reach the reader: %d calls", reader.calls)
	}

	// Any authenticated principal reads it, as it reads GET /v1/runs.
	for _, principalType := range []PrincipalType{PrincipalUser, PrincipalOperator} {
		other := newTestServer(t, &testCatalog{}, now)
		other.authenticator = fixedAuthenticator{principal: Principal{PrincipalID: "someone", PrincipalType: principalType, AuthnMethod: "test-v1"}}
		other.reserved.Capacity = reader
		answer := httptest.NewRecorder()
		other.Handler().ServeHTTP(answer, httptest.NewRequest(http.MethodGet, "/v1/capacity", nil))
		if answer.Code != http.StatusOK || answer.Body.String() != want {
			t.Fatalf("a %s principal = %d %q", principalType, answer.Code, answer.Body.String())
		}
	}

	reader.err = errors.New("catalog lock busy at /srv/abcp")
	failed := httptest.NewRecorder()
	server.Handler().ServeHTTP(failed, authenticatedRequest(http.MethodGet, "/v1/capacity", nil))
	if failed.Code != http.StatusServiceUnavailable || !strings.Contains(failed.Body.String(), `"code":"capacity_unavailable"`) ||
		!strings.Contains(failed.Body.String(), `"retryable":true`) || strings.Contains(failed.Body.String(), "/srv/abcp") {
		t.Fatalf("a failing count = %d %q", failed.Code, failed.Body.String())
	}
}

// An answer that does not check never leaves: a negative count, a time that is not UTC, slots out of range, more slots
// running than there are.
func TestCapacityRefusesAnAnswerThatDoesNotCheck(t *testing.T) {
	server := newTestServer(t, &testCatalog{}, time.Now().UTC())
	for name, edit := range map[string]func(*CapacityV1){
		"schema":          func(a *CapacityV1) { a.SchemaVersion = 2 },
		"not utc":         func(a *CapacityV1) { a.At = "2026-11-29T15:30:00+05:30" },
		"nanoseconds":     func(a *CapacityV1) { a.At = "2026-11-29T10:00:00.5Z" },
		"no slots":        func(a *CapacityV1) { a.Slots.Local = 0 },
		"too many":        func(a *CapacityV1) { a.Slots.Local = MaxCapacityLocalSlots + 1 },
		"over slots":      func(a *CapacityV1) { a.Running = a.Slots.Local + 1 },
		"builders":        func(a *CapacityV1) { a.Slots.Builders = 1 },
		"running":         func(a *CapacityV1) { a.Running = -1 },
		"waiting":         func(a *CapacityV1) { a.WaitingForSlot = -1 },
		"queued":          func(a *CapacityV1) { a.QueuedForCause = -1 },
		"oldest":          func(a *CapacityV1) { a.OldestWaitSeconds = -1 },
		"unknown":         func(a *CapacityV1) { a.Unknown = -1 },
		"no time":         func(a *CapacityV1) { a.At = "" },
		"not a time":      func(a *CapacityV1) { a.At = "now" },
		"date only":       func(a *CapacityV1) { a.At = "2026-11-29" },
		"zero answer":     func(a *CapacityV1) { *a = CapacityV1{} },
		"no repositories": func(a *CapacityV1) { a.Repositories = nil },
		"a path as key":   func(a *CapacityV1) { a.Repositories[0].Key = "/srv/product-repo" },
		"unsorted":        func(a *CapacityV1) { a.Repositories[0], a.Repositories[1] = a.Repositories[1], a.Repositories[0] },
		"twice":           func(a *CapacityV1) { a.Repositories[1].Key = productKey },
		"slots apart":     func(a *CapacityV1) { a.Repositories[1].Slots = 3 },
		"running apart":   func(a *CapacityV1) { a.Repositories[1].Running = 1 },
		"over its slots": func(a *CapacityV1) {
			a.Repositories[0].Running, a.Repositories[0].Slots, a.Repositories[1].Slots = 4, 3, 5
		},
		"more waiting": func(a *CapacityV1) { a.Repositories[1].WaitingForSlot = 2 },
		"more queued":  func(a *CapacityV1) { a.Repositories[1].QueuedForCause = 1 },
		"more unknown": func(a *CapacityV1) { a.Repositories[1].Unknown = 2 },
		"older":        func(a *CapacityV1) { a.Repositories[1].OldestWaitSeconds = 1501 },
		"no slot":      func(a *CapacityV1) { a.Repositories[1].Slots, a.Slots.Local = 0, 4 },
	} {
		answer := testCapacityAnswer()
		edit(&answer)
		server.reserved.Capacity = &testCapacity{answer: answer}
		refused := httptest.NewRecorder()
		server.Handler().ServeHTTP(refused, authenticatedRequest(http.MethodGet, "/v1/capacity", nil))
		if refused.Code != http.StatusInternalServerError || strings.Contains(refused.Body.String(), "running") {
			t.Fatalf("%s: %d %q", name, refused.Code, refused.Body.String())
		}
	}
	if err := ValidateCapacityV1(testCapacityAnswer()); err != nil {
		t.Fatal(err)
	}
}

// testPoolAnswer is an answer while the builder pool runs: 3 builders of 2 slots, one draining, 2 slots held.
func testPoolAnswer(open bool) CapacityV1 {
	answer := testCapacityAnswer()
	waiting, oldest, one, zero := 1, int64(60), 1, 0
	answer.WaitingForBuilder, answer.OldestBuilderWaitSeconds = &waiting, &oldest
	answer.Builders = &CapacityBuildersV1{Registered: 3, Draining: 1, Slots: 6, Running: 2, Free: 3}
	answer.Repositories[0].WaitingForBuilder, answer.Repositories[1].WaitingForBuilder = &zero, &one
	if open {
		answer.Slots.Builders = 4
	}
	return answer
}

// PR 3: slots.builders is what ANY build may use (0 while dispatch is limited); builders.slots every registered
// builder's slots; waiting_for_builder Stream B's scaling signal. Each is checked before it leaves.
func TestTheBuilderPoolsCapacityIsCheckedBeforeItLeaves(t *testing.T) {
	for _, open := range []bool{false, true} {
		if err := ValidateCapacityV1(testPoolAnswer(open)); err != nil {
			t.Fatalf("open %t: %v", open, err)
		}
	}
	data, _ := json.Marshal(testPoolAnswer(false))
	for _, field := range []string{`"waiting_for_builder":1`, `"oldest_builder_wait_seconds":60`, `"builders":{"registered":3,"draining":1,"slots":6,"running":2,"free":3}`, `"builders":0`} {
		if !strings.Contains(string(data), field) {
			t.Fatalf("the answer has no %s: %s", field, data)
		}
	}
	// Without the pool, none of its fields, as #216 answered.
	plain, _ := json.Marshal(testCapacityAnswer())
	if strings.Contains(string(plain), "waiting_for_builder") || strings.Contains(string(plain), `"builders":{`) {
		t.Fatalf("an answer without the pool: %s", plain)
	}
	n := func(v int) *int { return &v }
	refused := map[string]func(*CapacityV1){
		"builder slots without the pool":    func(a *CapacityV1) { a.Builders, a.WaitingForBuilder, a.OldestBuilderWaitSeconds = nil, nil, nil },
		"more draining than registered":     func(a *CapacityV1) { a.Builders.Draining = 4 },
		"more slots than 8 a builder":       func(a *CapacityV1) { a.Builders.Slots = 25 },
		"more free than not held":           func(a *CapacityV1) { a.Builders.Free = 5 },
		"more open slots than registered":   func(a *CapacityV1) { a.Slots.Builders = 7 },
		"open slots under the free ones":    func(a *CapacityV1) { a.Slots.Builders = 2 },
		"more waiting for a builder":        func(a *CapacityV1) { a.WaitingForBuilder = n(3) },
		"no waiting for a builder":          func(a *CapacityV1) { a.WaitingForBuilder = nil },
		"older than the oldest wait":        func(a *CapacityV1) { v := int64(1501); a.OldestBuilderWaitSeconds = &v },
		"a repository without its share":    func(a *CapacityV1) { a.Repositories[0].WaitingForBuilder = nil },
		"a repository's share past its own": func(a *CapacityV1) { a.Repositories[0].WaitingForBuilder = n(2) },
		"shares past the total":             func(a *CapacityV1) { a.Repositories[0].WaitingForBuilder = n(1) },
	}
	for name, edit := range refused {
		answer := testPoolAnswer(true)
		if name == "builder slots without the pool" {
			answer.Repositories[0].WaitingForBuilder, answer.Repositories[1].WaitingForBuilder = nil, nil
		}
		edit(&answer)
		if ValidateCapacityV1(answer) == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
