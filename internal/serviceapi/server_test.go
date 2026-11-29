package serviceapi

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
)

type testFutureDependencies struct {
	mu           sync.Mutex
	err          error
	eventsPage   PageRequestV1
	timelinePage PageRequestV1
	evidencePage PageRequestV1
	actionKinds  []ActionKind
}

type testRunAdmissionController struct {
	mu        sync.Mutex
	principal Principal
	request   RunAdmissionRequestV1
	response  RunAdmissionResponseV1
	err       error
	calls     int
}

type testDevelopmentRunAdmissionController struct {
	mu        sync.Mutex
	principal Principal
	request   DevelopmentRunAdmissionRequestV1
	response  RunAdmissionResponseV1
	err       error
	calls     int
}

func (c *testRunAdmissionController) AdmitRun(_ context.Context, principal Principal, request RunAdmissionRequestV1) (RunAdmissionResponseV1, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	c.principal = principal
	c.request = request
	return c.response, c.err
}

func (c *testDevelopmentRunAdmissionController) AdmitDevelopmentRun(_ context.Context, principal Principal, request DevelopmentRunAdmissionRequestV1) (RunAdmissionResponseV1, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	c.principal = principal
	c.request = request
	return c.response, c.err
}

type heldResponseWriter struct {
	header  http.Header
	entered chan<- struct{}
	release <-chan struct{}
	status  int
	body    bytes.Buffer
}

func (w *heldResponseWriter) Header() http.Header { return w.header }

func (w *heldResponseWriter) WriteHeader(status int) { w.status = status }

func (w *heldResponseWriter) Write(data []byte) (int, error) {
	w.entered <- struct{}{}
	<-w.release
	return w.body.Write(data)
}

type observedCancelContext struct {
	context.Context
	done     chan struct{}
	observed chan struct{}
	once     sync.Once
}

func (c *observedCancelContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.observed) })
	return c.done
}

func (c *observedCancelContext) Err() error {
	select {
	case <-c.done:
		return context.Canceled
	default:
		return nil
	}
}

type trackedEvidenceReader struct {
	lists    chan<- struct{}
	reads    chan<- struct{}
	listData json.RawMessage
	data     []byte
	err      error
}

func (r *trackedEvidenceReader) ListEvidence(context.Context, string, PageRequestV1) (json.RawMessage, error) {
	if r.lists != nil {
		r.lists <- struct{}{}
	}
	if r.listData != nil {
		return r.listData, r.err
	}
	return json.RawMessage(`{"kind":"evidence"}`), r.err
}

func (r *trackedEvidenceReader) ReadEvidence(context.Context, string, string) ([]byte, error) {
	r.reads <- struct{}{}
	return r.data, r.err
}

func (d *testFutureDependencies) ReadRunProjection(context.Context, string) (json.RawMessage, error) {
	return json.RawMessage(`{"kind":"run"}`), d.err
}

func (d *testFutureDependencies) ReadEventProjection(_ context.Context, _ string, page PageRequestV1) (json.RawMessage, error) {
	d.mu.Lock()
	d.eventsPage = page
	d.mu.Unlock()
	return json.RawMessage(`{"kind":"events"}`), d.err
}

func (d *testFutureDependencies) ReadTimeline(_ context.Context, _ string, page PageRequestV1) (json.RawMessage, error) {
	d.mu.Lock()
	d.timelinePage = page
	d.mu.Unlock()
	return json.RawMessage(`{"kind":"timeline"}`), d.err
}

func (d *testFutureDependencies) ListEvidence(_ context.Context, _ string, page PageRequestV1) (json.RawMessage, error) {
	d.mu.Lock()
	d.evidencePage = page
	d.mu.Unlock()
	return json.RawMessage(`{"kind":"evidence"}`), d.err
}

func (d *testFutureDependencies) ReadEvidence(context.Context, string, string) ([]byte, error) {
	return []byte("verified evidence"), d.err
}

func (d *testFutureDependencies) AdmitAction(_ context.Context, _ Principal, runID string, kind ActionKind, _ CommandEnvelopeV1) (ActionStatusV1, error) {
	d.mu.Lock()
	d.actionKinds = append(d.actionKinds, kind)
	d.mu.Unlock()
	operationID := "op-" + string(kind)
	return ActionStatusV1{OperationID: operationID, Status: "RECEIVED", StatusURL: "/v1/runs/" + runID + "/actions/" + operationID}, d.err
}

func (d *testFutureDependencies) ReadAction(_ context.Context, _ Principal, runID, operationID string) (ActionStatusV1, error) {
	return ActionStatusV1{OperationID: operationID, Status: "APPLIED", StatusURL: "/v1/runs/" + runID + "/actions/" + operationID, AuthoritativeEventIDs: []string{"event-1"}}, d.err
}

type testAuthenticator struct{}

func (testAuthenticator) Authenticate(request *http.Request) (Principal, error) {
	if request.Header.Get("Authorization") != "Bearer valid" {
		return Principal{}, ErrUnauthenticated
	}
	return Principal{PrincipalID: "test", PrincipalType: PrincipalService, AuthnMethod: "test-v1"}, nil
}

type fixedAuthenticator struct{ principal Principal }

func (a fixedAuthenticator) Authenticate(*http.Request) (Principal, error) { return a.principal, nil }

func grantRunAdmission(server *Server) {
	server.authority.grants["test"] = authorityGrant{authorities: map[string]struct{}{}, mayDelegate: true}
}

type testCatalog struct {
	mu      sync.Mutex
	runs    []runtimecatalog.RunRegistrationV1
	entered chan struct{}
	release chan struct{}
	readErr error
}

func (c *testCatalog) ListRuns(after string, limit int) ([]runtimecatalog.RunRegistrationV1, bool, error) {
	if c.entered != nil {
		c.entered <- struct{}{}
		<-c.release
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	runs := append([]runtimecatalog.RunRegistrationV1(nil), c.runs...)
	sort.Slice(runs, func(i, j int) bool { return runs[i].RunID < runs[j].RunID })
	page := make([]runtimecatalog.RunRegistrationV1, 0, limit)
	more := false
	for _, run := range runs {
		if run.RunID <= after {
			continue
		}
		if len(page) == limit {
			more = true
			continue
		}
		page = append(page, run)
	}
	return page, more, nil
}

func (c *testCatalog) ReadRun(string) (runtimecatalog.RunRegistrationV1, error) {
	return runtimecatalog.RunRegistrationV1{}, c.readErr
}

func newTestServer(t *testing.T, catalog CatalogReader, now time.Time) *Server {
	t.Helper()
	signer, err := NewCursorSignerWithClock("key-v1", make([]byte, 32), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(ServerConfig{
		Authenticator: testAuthenticator{}, Authority: &AuthorityMatcher{grants: map[string]authorityGrant{}, digest: strings.Repeat("a", 64)},
		Catalog: catalog, CursorSigner: signer, Clock: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	return server
}

func authenticatedRequest(method, target string, body *bytes.Reader) *http.Request {
	var request *http.Request
	if body == nil {
		request = httptest.NewRequest(method, target, nil)
	} else {
		request = httptest.NewRequest(method, target, body)
	}
	request.Header.Set("Authorization", "Bearer valid")
	return request
}

func TestEveryV1RouteAuthenticatesAndCapabilitiesAreDeterministic(t *testing.T) {
	now := time.Now().UTC()
	server := newTestServer(t, &testCatalog{}, now)
	for _, path := range []string{
		"/v1", "/v1/capabilities", "/v1/runs", "/v1/development-runs", "/v1/runs/run", "/v1/runs/run/events",
		"/v1/runs/run/timeline", "/v1/runs/run/evidence", "/v1/runs/run/evidence/item",
		"/v1/runs/run/actions/cancel", "/v1/runs/run/actions/operation", "/v1/engines", "/v1/capacity", "/v1/account-lanes",
		"/v1/account-lanes/codex-account", "/v1/unknown",
	} {
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusUnauthorized {
			t.Fatalf("anonymous %s = %d", path, response.Code)
		}
	}
	first := httptest.NewRecorder()
	server.Handler().ServeHTTP(first, authenticatedRequest(http.MethodGet, "/v1/capabilities", nil))
	second := httptest.NewRecorder()
	server.Handler().ServeHTTP(second, authenticatedRequest(http.MethodGet, "/v1/capabilities", nil))
	if first.Code != http.StatusOK || first.Body.String() != second.Body.String() || first.Body.String() != "{\"run_admission\":false,\"retry\":false,\"resume\":false,\"recovery\":false,\"cancel\":false,\"decision\":false,\"evidence_download\":false}\n" {
		t.Fatalf("capabilities response = %d %q", first.Code, first.Body.String())
	}
	unsupported := httptest.NewRecorder()
	server.Handler().ServeHTTP(unsupported, authenticatedRequest(http.MethodPost, "/v1/runs/run/actions/cancel", nil))
	if unsupported.Code != http.StatusNotImplemented || !strings.Contains(unsupported.Body.String(), "unsupported_capability") {
		t.Fatalf("unsupported route = %d %q", unsupported.Code, unsupported.Body.String())
	}
}

func TestRunAdmissionCapabilityAuthenticationAndAcceptedResponse(t *testing.T) {
	controller := &testRunAdmissionController{response: RunAdmissionResponseV1{RunID: "admission-run-1", RunURL: "/v1/runs/admission-run-1"}}
	server := newTestServer(t, &testCatalog{}, time.Now().UTC())
	server.reserved.RunAdmission = controller
	grantRunAdmission(server)

	capabilities := httptest.NewRecorder()
	server.Handler().ServeHTTP(capabilities, authenticatedRequest(http.MethodGet, "/v1/capabilities", nil))
	if capabilities.Code != http.StatusOK || !strings.Contains(capabilities.Body.String(), `"run_admission":true`) {
		t.Fatalf("admission capability = %d %q", capabilities.Code, capabilities.Body.String())
	}
	body := validRunAdmissionJSON("request-1", "task")
	unauthenticated := httptest.NewRecorder()
	server.Handler().ServeHTTP(unauthenticated, httptest.NewRequest(http.MethodPost, "/v1/runs", strings.NewReader(body)))
	if unauthenticated.Code != http.StatusUnauthorized || controller.calls != 0 {
		t.Fatalf("unauthenticated admission = %d, calls=%d", unauthenticated.Code, controller.calls)
	}
	accepted := httptest.NewRecorder()
	server.Handler().ServeHTTP(accepted, authenticatedRequest(http.MethodPost, "/v1/runs", bytes.NewReader([]byte(body))))
	if accepted.Code != http.StatusAccepted || accepted.Body.String() != `{"run_id":"admission-run-1","run_url":"/v1/runs/admission-run-1"}`+"\n" {
		t.Fatalf("accepted admission = %d %q", accepted.Code, accepted.Body.String())
	}
	if controller.calls != 1 || controller.principal.PrincipalID != "test" || controller.request.DelegatedActor.SubjectType != PrincipalUser {
		t.Fatalf("admission dispatch = calls=%d principal=%+v request=%+v", controller.calls, controller.principal, controller.request)
	}
}

func TestRunAdmissionStrictDecodeAndTypedErrors(t *testing.T) {
	controller := &testRunAdmissionController{response: RunAdmissionResponseV1{RunID: "admission-run-1", RunURL: "/v1/runs/admission-run-1"}}
	server := newTestServer(t, &testCatalog{}, time.Now().UTC())
	server.reserved.RunAdmission = controller
	grantRunAdmission(server)
	valid := validRunAdmissionJSON("request-1", "task")
	for name, body := range map[string]string{
		"unknown field":     strings.TrimSuffix(valid, "}") + `,"manifest_path":"/private"}`,
		"development field": strings.TrimSuffix(valid, "}") + `,"development_capsule_id":"capsule-004"}`,
		"duplicate field":   strings.Replace(valid, `"profile_id":"default"`, `"profile_id":"default","profile_id":"other"`, 1),
		"partial SHA":       strings.Replace(valid, strings.Repeat("b", 40), strings.Repeat("b", 12), 1),
		"missing actor":     strings.Replace(valid, `,"delegated_actor":{"subject_id":"human-1","subject_type":"user"}`, "", 1),
		"empty executor":    strings.TrimSuffix(valid, "}") + `,"executor":{}}`,
		"executor field":    strings.TrimSuffix(valid, "}") + `,"executor":{"model":"gpt-6-astra","review_model":"haiku"}}`,
		"executor level":    strings.TrimSuffix(valid, "}") + `,"executor":{"effort":"extreme"}}`,
		"executor model":    strings.TrimSuffix(valid, "}") + `,"executor":{"model":"GPT 6"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, authenticatedRequest(http.MethodPost, "/v1/runs", bytes.NewReader([]byte(body))))
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"code":"invalid_request"`) {
				t.Fatalf("strict admission = %d %q", response.Code, response.Body.String())
			}
		})
	}
	for name, body := range map[string][]byte{
		"case alias":    bytes.Replace([]byte(valid), []byte(`"schema_version"`), []byte(`"Schema_Version"`), 1),
		"invalid UTF-8": bytes.Replace([]byte(valid), []byte(`"task"`), []byte{'"', 't', 'a', 0xff, 's', 'k', '"'}, 1),
	} {
		t.Run(name, func(t *testing.T) {
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, authenticatedRequest(http.MethodPost, "/v1/runs", bytes.NewReader(body)))
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"code":"invalid_request"`) {
				t.Fatalf("strict admission = %d %q", response.Code, response.Body.String())
			}
		})
	}
	for _, test := range []struct {
		err    error
		status int
		code   string
	}{
		{ErrRequestIDConflict, http.StatusConflict, "request_id_conflict"},
		{ErrUnknownAdmissionProfile, http.StatusNotFound, "unknown_profile"},
		{ErrRepositoryBaseMismatch, http.StatusConflict, "repository_base_mismatch"},
		{ErrReconciliationRequired, http.StatusConflict, "reconciliation_required"},
		{ErrAdmissionUnavailable, http.StatusServiceUnavailable, "admission_unavailable"},
		{ErrUnsafeAdmissionMaterialization, http.StatusInternalServerError, "unsafe_admission_materialization"},
		{ErrExecutorChoiceNotAccepted, http.StatusUnprocessableEntity, "executor_choice_not_accepted"},
		{ErrExactEditNotAccepted, http.StatusUnprocessableEntity, "exact_edit_not_accepted"},
		{ErrBuildWallUnavailable, http.StatusServiceUnavailable, "build_wall_unavailable"},
		{ErrReadPathNotAccepted, http.StatusUnprocessableEntity, "read_path_not_accepted"},
	} {
		controller.err = test.err
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, authenticatedRequest(http.MethodPost, "/v1/runs", bytes.NewReader([]byte(valid))))
		if response.Code != test.status || !strings.Contains(response.Body.String(), `"code":"`+test.code+`"`) || strings.Contains(response.Body.String(), "/private") {
			t.Fatalf("mapped admission error %v = %d %q", test.err, response.Code, response.Body.String())
		}
	}
}

func TestRunAdmissionCarriesTheExecutorChoice(t *testing.T) {
	controller := &testRunAdmissionController{response: RunAdmissionResponseV1{RunID: "admission-run-1", RunURL: "/v1/runs/admission-run-1"}}
	server := newTestServer(t, &testCatalog{}, time.Now().UTC())
	server.reserved.RunAdmission = controller
	grantRunAdmission(server)
	body := strings.TrimSuffix(validRunAdmissionJSON("request-1", "task"), "}") + `,"executor":{"model":"claude-opus-5-5","effort":"high"}}`
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, authenticatedRequest(http.MethodPost, "/v1/runs", bytes.NewReader([]byte(body))))
	if response.Code != http.StatusAccepted {
		t.Fatalf("admission with an executor choice = %d %q", response.Code, response.Body.String())
	}
	if controller.request.Executor == nil || *controller.request.Executor != (RunExecutorV1{Model: "claude-opus-5-5", Effort: "high"}) {
		t.Fatalf("the executor choice reaches admission: %+v", controller.request.Executor)
	}
}

func TestRunAdmissionRequiresMachineServiceDelegationGrant(t *testing.T) {
	controller := &testRunAdmissionController{response: RunAdmissionResponseV1{RunID: "admission-run-1", RunURL: "/v1/runs/admission-run-1"}}
	server := newTestServer(t, &testCatalog{}, time.Now().UTC())
	server.reserved.RunAdmission = controller
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, authenticatedRequest(http.MethodPost, "/v1/runs", bytes.NewReader([]byte(validRunAdmissionJSON("request-1", "task")))))
	if response.Code != http.StatusForbidden || !strings.Contains(response.Body.String(), `"code":"authority_denied"`) || controller.calls != 0 {
		t.Fatalf("ungranted delegated admission = %d %q, calls=%d", response.Code, response.Body.String(), controller.calls)
	}
}

func TestRunAdmissionRejectsGrantedNonServicePrincipal(t *testing.T) {
	controller := &testRunAdmissionController{response: RunAdmissionResponseV1{RunID: "admission-run-1", RunURL: "/v1/runs/admission-run-1"}}
	server := newTestServer(t, &testCatalog{}, time.Now().UTC())
	server.reserved.RunAdmission = controller
	server.authenticator = fixedAuthenticator{principal: Principal{PrincipalID: "test", PrincipalType: PrincipalUser, AuthnMethod: "test-v1"}}
	grantRunAdmission(server)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, authenticatedRequest(http.MethodPost, "/v1/runs", bytes.NewReader([]byte(validRunAdmissionJSON("request-1", "task")))))
	if response.Code != http.StatusForbidden || !strings.Contains(response.Body.String(), `"code":"authority_denied"`) || controller.calls != 0 {
		t.Fatalf("non-service admission = %d %q, calls=%d", response.Code, response.Body.String(), controller.calls)
	}
}

func TestDevelopmentRunAdmissionAcceptedWithoutChangingCapabilities(t *testing.T) {
	controller := &testDevelopmentRunAdmissionController{response: RunAdmissionResponseV1{RunID: "admission-development-1", RunURL: "/v1/runs/admission-development-1"}}
	server := newTestServer(t, &testCatalog{}, time.Now().UTC())
	server.reserved.DevelopmentRunAdmission = controller
	grantRunAdmission(server)

	capabilities := httptest.NewRecorder()
	server.Handler().ServeHTTP(capabilities, authenticatedRequest(http.MethodGet, "/v1/capabilities", nil))
	if capabilities.Code != http.StatusOK || capabilities.Body.String() != "{\"run_admission\":false,\"retry\":false,\"resume\":false,\"recovery\":false,\"cancel\":false,\"decision\":false,\"evidence_download\":false}\n" {
		t.Fatalf("development admission changed frozen capabilities = %d %q", capabilities.Code, capabilities.Body.String())
	}

	body := validDevelopmentRunAdmissionJSON("request-1", "# Immutable development capsule\n")
	accepted := httptest.NewRecorder()
	server.Handler().ServeHTTP(accepted, authenticatedRequest(http.MethodPost, "/v1/development-runs", bytes.NewReader([]byte(body))))
	if accepted.Code != http.StatusAccepted || accepted.Body.String() != `{"run_id":"admission-development-1","run_url":"/v1/runs/admission-development-1"}`+"\n" {
		t.Fatalf("accepted development admission = %d %q", accepted.Code, accepted.Body.String())
	}
	if controller.calls != 1 || controller.principal.PrincipalID != "test" || controller.request.DevelopmentCapsuleID != "capsule-004" {
		t.Fatalf("development dispatch = calls=%d principal=%+v request=%+v", controller.calls, controller.principal, controller.request)
	}
}

func TestDevelopmentRunAdmissionStrictShapeDigestAuthorizationAndErrors(t *testing.T) {
	controller := &testDevelopmentRunAdmissionController{response: RunAdmissionResponseV1{RunID: "admission-development-1", RunURL: "/v1/runs/admission-development-1"}}
	server := newTestServer(t, &testCatalog{}, time.Now().UTC())
	server.reserved.DevelopmentRunAdmission = controller
	valid := validDevelopmentRunAdmissionJSON("request-1", "development capsule")

	unauthorized := httptest.NewRecorder()
	server.Handler().ServeHTTP(unauthorized, authenticatedRequest(http.MethodPost, "/v1/development-runs", bytes.NewReader([]byte(valid))))
	if unauthorized.Code != http.StatusForbidden || controller.calls != 0 {
		t.Fatalf("ungranted development admission = %d %q, calls=%d", unauthorized.Code, unauthorized.Body.String(), controller.calls)
	}
	grantRunAdmission(server)

	for name, body := range map[string][]byte{
		"unknown private policy": []byte(strings.TrimSuffix(valid, "}") + `,"manifest_path":"/private"}`),
		"product field":          []byte(strings.TrimSuffix(valid, "}") + `,"product_task_id":"task-1"}`),
		"duplicate field":        []byte(strings.Replace(valid, `"profile_id":"repo-c-development-v1"`, `"profile_id":"repo-c-development-v1","profile_id":"local-p02"`, 1)),
		"case alias":             bytes.Replace([]byte(valid), []byte(`"schema_version"`), []byte(`"Schema_Version"`), 1),
		"digest mismatch":        bytes.Replace([]byte(valid), []byte(`"task_markdown":"development capsule"`), []byte(`"task_markdown":"changed capsule"`), 1),
		"missing actor":          []byte(strings.Replace(valid, `,"delegated_actor":{"subject_id":"human-1","subject_type":"user"}`, "", 1)),
		"invalid UTF-8":          bytes.Replace([]byte(valid), []byte("development capsule"), []byte{'d', 'e', 'v', 0xff}, 1),
	} {
		t.Run(name, func(t *testing.T) {
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, authenticatedRequest(http.MethodPost, "/v1/development-runs", bytes.NewReader(body)))
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"code":"invalid_request"`) {
				t.Fatalf("strict development admission = %d %q", response.Code, response.Body.String())
			}
		})
	}
	if controller.calls != 0 {
		t.Fatalf("invalid development requests dispatched %d calls", controller.calls)
	}

	for _, test := range []struct {
		err    error
		status int
		code   string
	}{
		{ErrRequestIDConflict, http.StatusConflict, "request_id_conflict"},
		{ErrUnknownAdmissionProfile, http.StatusNotFound, "unknown_profile"},
		{ErrRepositoryBaseMismatch, http.StatusConflict, "repository_base_mismatch"},
		{ErrReconciliationRequired, http.StatusConflict, "reconciliation_required"},
		{ErrAdmissionUnavailable, http.StatusServiceUnavailable, "admission_unavailable"},
		{ErrUnsafeAdmissionMaterialization, http.StatusInternalServerError, "unsafe_admission_materialization"},
	} {
		controller.err = test.err
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, authenticatedRequest(http.MethodPost, "/v1/development-runs", bytes.NewReader([]byte(valid))))
		if response.Code != test.status || !strings.Contains(response.Body.String(), `"code":"`+test.code+`"`) {
			t.Fatalf("mapped development admission error %v = %d %q", test.err, response.Code, response.Body.String())
		}
	}
}

func validRunAdmissionJSON(requestID, task string) string {
	request := RunAdmissionRequestV1{
		SchemaVersion: 1, RequestID: requestID, ProfileID: "default",
		ProductAuthorizationID: "authorization-1", ProductTaskID: "task-1", ProductVersionID: "version-1",
		ProductManifestSHA256: strings.Repeat("a", 64), RepositoryBaseSHA: strings.Repeat("b", 40),
		TaskMarkdown: task, DelegatedActor: DelegatedActorV1{SubjectID: "human-1", SubjectType: PrincipalUser},
	}
	data, _ := json.Marshal(request)
	return string(data)
}

func validDevelopmentRunAdmissionJSON(requestID, task string) string {
	digest := sha256.Sum256([]byte(task))
	request := DevelopmentRunAdmissionRequestV1{
		SchemaVersion: 1, RequestID: requestID, ProfileID: "repo-c-development-v1",
		DevelopmentCapsuleID: "capsule-004", DevelopmentSliceID: "slice-1",
		DevelopmentCapsuleSHA256: hex.EncodeToString(digest[:]), RepositoryBaseSHA: strings.Repeat("b", 40),
		TaskMarkdown: task, DelegatedActor: DelegatedActorV1{SubjectID: "human-1", SubjectType: PrincipalUser},
	}
	data, _ := json.Marshal(request)
	return string(data)
}

func TestFutureRoutesDispatchTypedInputsAndDeriveCapabilities(t *testing.T) {
	now := time.Now().UTC()
	dependencies := &testFutureDependencies{}
	server := newFutureTestServer(t, now, dependencies, dependencies, dependencies, dependencies, dependencies)

	capabilities := httptest.NewRecorder()
	server.Handler().ServeHTTP(capabilities, authenticatedRequest(http.MethodGet, "/v1/capabilities", nil))
	if capabilities.Code != http.StatusOK || capabilities.Body.String() != "{\"run_admission\":false,\"retry\":false,\"resume\":false,\"recovery\":false,\"cancel\":true,\"decision\":true,\"evidence_download\":true}\n" {
		t.Fatalf("installed-dependency capabilities = %d %q", capabilities.Code, capabilities.Body.String())
	}

	for _, target := range []string{
		"/v1/runs/run-1",
		"/v1/runs/run-1/events?page_size=321&cursor=events-cursor",
		"/v1/runs/run-1/timeline?page_size=123&cursor=timeline-cursor",
		"/v1/runs/run-1/evidence?page_size=42&cursor=evidence-cursor",
	} {
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, authenticatedRequest(http.MethodGet, target, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %q", target, response.Code, response.Body.String())
		}
	}
	if dependencies.eventsPage != (PageRequestV1{PageSize: 321, Cursor: "events-cursor"}) || dependencies.timelinePage != (PageRequestV1{PageSize: 123, Cursor: "timeline-cursor"}) || dependencies.evidencePage != (PageRequestV1{PageSize: 42, Cursor: "evidence-cursor"}) {
		t.Fatalf("typed pages = events %+v, timeline %+v, evidence %+v", dependencies.eventsPage, dependencies.timelinePage, dependencies.evidencePage)
	}

	download := httptest.NewRecorder()
	server.Handler().ServeHTTP(download, authenticatedRequest(http.MethodGet, "/v1/runs/run-1/evidence/evidence-1", nil))
	if download.Code != http.StatusOK || download.Body.String() != "verified evidence" || download.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("evidence download = %d %q", download.Code, download.Body.String())
	}

	command := func(decision bool) *bytes.Reader {
		delegated := ""
		if decision {
			delegated = `,"delegated_actor":{"subject_id":"human-1","subject_type":"user"}`
		}
		return bytes.NewReader([]byte(`{"schema_version":1,"request_id":"request-1","attempt_id":"attempt-1","expected_state":"RUNNING","expected_revision":"` + strings.Repeat("a", 64) + `","reason":"operator request"` + delegated + `,"payload":{}}`))
	}
	for _, action := range []struct {
		kind     ActionKind
		decision bool
	}{{ActionCancel, false}, {ActionDecision, true}} {
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, authenticatedRequest(http.MethodPost, "/v1/runs/run-1/actions/"+string(action.kind), command(action.decision)))
		if response.Code != http.StatusAccepted {
			t.Fatalf("POST %s = %d %q", action.kind, response.Code, response.Body.String())
		}
	}
	if len(dependencies.actionKinds) != 2 || dependencies.actionKinds[0] != ActionCancel || dependencies.actionKinds[1] != ActionDecision {
		t.Fatalf("typed action kinds = %#v", dependencies.actionKinds)
	}
	status := httptest.NewRecorder()
	server.Handler().ServeHTTP(status, authenticatedRequest(http.MethodGet, "/v1/runs/run-1/actions/operation-1", nil))
	if status.Code != http.StatusOK || !strings.Contains(status.Body.String(), `"operation_id":"operation-1"`) {
		t.Fatalf("action status = %d %q", status.Code, status.Body.String())
	}
}

func TestEvidenceBufferGuardCoversMixedRoutesThroughResponseCompletion(t *testing.T) {
	reads := make(chan struct{}, maxEvidenceBuffers)
	lists := make(chan struct{}, 1)
	evidence := &trackedEvidenceReader{lists: lists, reads: reads, data: []byte("verified evidence")}
	server := newFutureTestServer(t, time.Now().UTC(), nil, nil, nil, evidence, nil)
	if capacity := cap(server.evidenceBuffers); capacity != 4 {
		t.Fatalf("evidence buffer guard capacity = %d", capacity)
	}

	writesEntered := make(chan struct{}, maxEvidenceBuffers)
	releaseWrites := make([]chan struct{}, maxEvidenceBuffers)
	var requests sync.WaitGroup
	for index := 0; index < maxEvidenceBuffers; index++ {
		releaseWrites[index] = make(chan struct{})
		requests.Add(1)
		go func(release <-chan struct{}) {
			defer requests.Done()
			response := &heldResponseWriter{header: make(http.Header), entered: writesEntered, release: release}
			server.Handler().ServeHTTP(response, authenticatedRequest(http.MethodGet, "/v1/runs/run-1/evidence/evidence-1", nil))
			if response.status != http.StatusOK || response.body.String() != "verified evidence" {
				t.Errorf("evidence response = %d %q", response.status, response.body.String())
			}
		}(releaseWrites[index])
	}
	for index := 0; index < maxEvidenceBuffers; index++ {
		<-reads
		<-writesEntered
	}
	if held := len(server.evidenceBuffers); held != maxEvidenceBuffers {
		t.Fatalf("buffer permits held during download writes = %d", held)
	}

	cancelContext := &observedCancelContext{Context: context.Background(), done: make(chan struct{}), observed: make(chan struct{})}
	fifthRequest := authenticatedRequest(http.MethodGet, "/v1/runs/run-1/evidence", nil).WithContext(cancelContext)
	fifthResponse := httptest.NewRecorder()
	fifthDone := make(chan struct{})
	go func() {
		server.Handler().ServeHTTP(fifthResponse, fifthRequest)
		close(fifthDone)
	}()
	<-cancelContext.observed
	select {
	case <-lists:
		t.Fatal("evidence list proceeded while all buffer permits were held")
	default:
	}
	select {
	case <-fifthDone:
		t.Fatal("fifth request completed before cancellation or response release")
	default:
	}
	close(cancelContext.done)
	<-fifthDone
	if fifthResponse.Code != http.StatusServiceUnavailable || !strings.Contains(fifthResponse.Body.String(), `"code":"authoritative_read_busy"`) {
		t.Fatalf("canceled fifth response = %d %q", fifthResponse.Code, fifthResponse.Body.String())
	}
	if held := len(server.evidenceBuffers); held != maxEvidenceBuffers {
		t.Fatalf("canceled acquisition changed held permits: %d", held)
	}

	waitContext := &observedCancelContext{Context: context.Background(), done: make(chan struct{}), observed: make(chan struct{})}
	listRequest := authenticatedRequest(http.MethodGet, "/v1/runs/run-1/evidence", nil).WithContext(waitContext)
	listResponse := httptest.NewRecorder()
	listDone := make(chan struct{})
	go func() {
		server.Handler().ServeHTTP(listResponse, listRequest)
		close(listDone)
	}()
	<-waitContext.observed
	select {
	case <-lists:
		t.Fatal("evidence list proceeded before a download write released its permit")
	default:
	}

	close(releaseWrites[0])
	<-lists
	<-listDone
	if listResponse.Code != http.StatusOK || listResponse.Body.String() != "{\"kind\":\"evidence\"}\n" {
		t.Fatalf("evidence list response = %d %q", listResponse.Code, listResponse.Body.String())
	}
	if held := len(server.evidenceBuffers); held != maxEvidenceBuffers-1 {
		t.Fatalf("buffer permits held after list completion = %d", held)
	}

	for index := 1; index < maxEvidenceBuffers; index++ {
		close(releaseWrites[index])
	}
	requests.Wait()
	if held := len(server.evidenceBuffers); held != 0 {
		t.Fatalf("buffer permits held after all responses completed = %d", held)
	}
}

func TestEvidenceBufferGuardCoversListJSONWriteCompletion(t *testing.T) {
	lists := make(chan struct{}, 1)
	evidence := &trackedEvidenceReader{lists: lists}
	server := newFutureTestServer(t, time.Now().UTC(), nil, nil, nil, evidence, nil)
	writesEntered := make(chan struct{}, 1)
	releaseWrite := make(chan struct{})
	response := &heldResponseWriter{header: make(http.Header), entered: writesEntered, release: releaseWrite}
	done := make(chan struct{})
	go func() {
		server.Handler().ServeHTTP(response, authenticatedRequest(http.MethodGet, "/v1/runs/run-1/evidence", nil))
		close(done)
	}()
	<-lists
	<-writesEntered
	if held := len(server.evidenceBuffers); held != 1 {
		t.Fatalf("buffer permits held during list JSON write = %d", held)
	}
	close(releaseWrite)
	<-done
	if response.status != http.StatusOK || response.body.String() != "{\"kind\":\"evidence\"}\n" {
		t.Fatalf("evidence list response = %d %q", response.status, response.body.String())
	}
	if held := len(server.evidenceBuffers); held != 0 {
		t.Fatalf("buffer permits held after list JSON write = %d", held)
	}
}

func TestEvidenceBufferGuardReleasesAfterDependencyFailures(t *testing.T) {
	tests := []struct {
		name   string
		reader *trackedEvidenceReader
		target string
		status int
		code   string
	}{
		{
			name:   "download dependency error",
			reader: &trackedEvidenceReader{reads: make(chan struct{}, 1), err: ErrEvidenceIntegrityChanged},
			target: "/v1/runs/run-1/evidence/evidence-1",
			status: http.StatusConflict,
			code:   `"code":"evidence_integrity_changed"`,
		},
		{
			name:   "oversized artifact",
			reader: &trackedEvidenceReader{reads: make(chan struct{}, 1), data: make([]byte, MaxEvidenceDownloadSize+1)},
			target: "/v1/runs/run-1/evidence/evidence-1",
			status: http.StatusConflict,
			code:   `"code":"evidence_integrity_changed"`,
		},
		{
			name:   "list dependency error",
			reader: &trackedEvidenceReader{err: ErrEvidenceIntegrityChanged},
			target: "/v1/runs/run-1/evidence",
			status: http.StatusConflict,
			code:   `"code":"evidence_integrity_changed"`,
		},
		{
			name:   "invalid list response",
			reader: &trackedEvidenceReader{listData: json.RawMessage(`not-json`)},
			target: "/v1/runs/run-1/evidence",
			status: http.StatusInternalServerError,
			code:   `"code":"internal_durable_substrate_failure"`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := newFutureTestServer(t, time.Now().UTC(), nil, nil, nil, test.reader, nil)
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, authenticatedRequest(http.MethodGet, test.target, nil))
			if response.Code != test.status || !strings.Contains(response.Body.String(), test.code) {
				t.Fatalf("evidence failure = %d %q", response.Code, response.Body.String())
			}
			if held := len(server.evidenceBuffers); held != 0 {
				t.Fatalf("buffer permits held after evidence failure = %d", held)
			}
		})
	}
}

func TestFutureRoutesRemainUnsupportedWithNilDependencies(t *testing.T) {
	server := newTestServer(t, &testCatalog{}, time.Now().UTC())
	requests := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/v1/runs/run-1"},
		{http.MethodGet, "/v1/runs/run-1/events"},
		{http.MethodGet, "/v1/runs/run-1/timeline"},
		{http.MethodGet, "/v1/runs/run-1/evidence"},
		{http.MethodGet, "/v1/runs/run-1/evidence/evidence-1"},
		{http.MethodPost, "/v1/runs/run-1/actions/cancel"},
		{http.MethodPost, "/v1/runs/run-1/actions/decision"},
		{http.MethodGet, "/v1/runs/run-1/actions/operation-1"},
	}
	for _, test := range requests {
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, authenticatedRequest(test.method, test.path, nil))
		if response.Code != http.StatusNotImplemented || !strings.Contains(response.Body.String(), `"code":"unsupported_capability"`) {
			t.Fatalf("%s %s = %d %q", test.method, test.path, response.Code, response.Body.String())
		}
	}
	unknown := httptest.NewRecorder()
	server.Handler().ServeHTTP(unknown, authenticatedRequest(http.MethodPost, "/v1/runs/run-1/actions/retry", nil))
	if unknown.Code != http.StatusNotFound {
		t.Fatalf("deferred retry route = %d %q", unknown.Code, unknown.Body.String())
	}
}

func TestFutureRoutesRequireAnImmutableCatalogRegistration(t *testing.T) {
	dependencies := &testFutureDependencies{}
	server := newFutureTestServer(t, time.Now().UTC(), dependencies, nil, nil, nil, nil)
	server.catalog = &testCatalog{readErr: os.ErrNotExist}
	missing := httptest.NewRecorder()
	server.Handler().ServeHTTP(missing, authenticatedRequest(http.MethodGet, "/v1/runs/missing", nil))
	if missing.Code != http.StatusNotFound || !strings.Contains(missing.Body.String(), `"code":"not_found"`) {
		t.Fatalf("unregistered future read = %d %q", missing.Code, missing.Body.String())
	}
	server.catalog = &testCatalog{readErr: runtimecatalog.ErrIntegrity}
	unsafe := httptest.NewRecorder()
	server.Handler().ServeHTTP(unsafe, authenticatedRequest(http.MethodGet, "/v1/runs/unsafe", nil))
	if unsafe.Code != http.StatusInternalServerError || !strings.Contains(unsafe.Body.String(), `"code":"catalog_integrity_failure"`) {
		t.Fatalf("unsafe registration read = %d %q", unsafe.Code, unsafe.Body.String())
	}
}

func TestActionDecodingIsStrictAndBounded(t *testing.T) {
	now := time.Now().UTC()
	dependencies := &testFutureDependencies{}
	server := newFutureTestServer(t, now, nil, nil, nil, nil, dependencies)
	base := `{"schema_version":1,"request_id":"request-1","attempt_id":"attempt-1","expected_state":"RUNNING","expected_revision":"` + strings.Repeat("a", 64) + `","reason":"reason","payload":{}}`
	for name, body := range map[string]string{
		"unknown field":   strings.TrimSuffix(base, "}") + `,"unknown":true}`,
		"duplicate field": strings.Replace(base, `"reason":"reason"`, `"reason":"one","reason":"two"`, 1),
		"deep payload":    strings.Replace(base, `"payload":{}`, `"payload":[[[[[[[[[0]]]]]]]]]`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, authenticatedRequest(http.MethodPost, "/v1/runs/run-1/actions/cancel", bytes.NewReader([]byte(body))))
			if response.Code != http.StatusBadRequest {
				t.Fatalf("strict decode = %d %q", response.Code, response.Body.String())
			}
		})
	}
	oversizedRequest := authenticatedRequest(http.MethodPost, "/v1/runs/run-1/actions/cancel", bytes.NewReader(make([]byte, MaxRequestBodyBytes+1)))
	oversizedRequest.ContentLength = -1
	oversized := httptest.NewRecorder()
	server.Handler().ServeHTTP(oversized, oversizedRequest)
	if oversized.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("chunked oversized action = %d %q", oversized.Code, oversized.Body.String())
	}
	invalidPage := httptest.NewRecorder()
	server.Handler().ServeHTTP(invalidPage, authenticatedRequest(http.MethodGet, "/v1/runs/run-1/events?page_size=501", nil))
	if invalidPage.Code != http.StatusBadRequest {
		t.Fatalf("oversized events page = %d %q", invalidPage.Code, invalidPage.Body.String())
	}
}

func TestCanonicalDependencyErrorMapping(t *testing.T) {
	now := time.Now().UTC()
	for _, test := range []struct {
		name      string
		err       error
		status    int
		code      string
		retryable bool
		reconcile bool
	}{
		{"not found", ErrDependencyNotFound, http.StatusNotFound, "not_found", false, false},
		{"busy", ErrAuthoritativeReadBusy, http.StatusServiceUnavailable, "authoritative_read_busy", true, false},
		{"lineage", ErrProjectionLineageChanged, http.StatusConflict, "projection_lineage_changed", false, false},
		{"cursor epoch", ErrCursorEpochChanged, http.StatusConflict, "cursor_epoch_changed", false, false},
		{"invalid cursor", ErrInvalidCursor, http.StatusBadRequest, "invalid_cursor", false, false},
		{"integrity", ErrProjectionIntegrity, http.StatusInternalServerError, "projection_integrity_failure", false, false},
		{"stale state", ErrStaleExpectedState, http.StatusConflict, "stale_expected_state", false, false},
		{"request conflict", ErrRequestIDConflict, http.StatusConflict, "request_id_conflict", false, false},
		{"reconcile", ErrReconciliationRequired, http.StatusConflict, "reconciliation_required", false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dependencies := &testFutureDependencies{err: test.err}
			server := newFutureTestServer(t, now, dependencies, nil, nil, nil, nil)
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, authenticatedRequest(http.MethodGet, "/v1/runs/run-1", nil))
			var decoded ErrorResponseV1
			if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
				t.Fatal(err)
			}
			if response.Code != test.status || decoded.Error.Code != test.code || decoded.Error.Retryable != test.retryable || decoded.Error.ReconciliationRequired != test.reconcile {
				t.Fatalf("mapped error = %d %+v", response.Code, decoded.Error)
			}
		})
	}
}

func newFutureTestServer(t *testing.T, now time.Time, runs RunProjectionReader, events EventProjectionReader, timeline TimelineReader, evidence EvidenceReader, actions ActionController) *Server {
	t.Helper()
	signer, err := NewCursorSignerWithClock("key-v1", make([]byte, 32), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(ServerConfig{
		Authenticator: testAuthenticator{}, Authority: &AuthorityMatcher{grants: map[string]authorityGrant{}, digest: strings.Repeat("a", 64)},
		Catalog: &testCatalog{}, CursorSigner: signer, Clock: func() time.Time { return now },
		RunProjections: runs, Events: events, Timeline: timeline, Evidence: evidence, Actions: actions,
	})
	if err != nil {
		t.Fatal(err)
	}
	return server
}

func TestRunListUsesSignedLexicalKeysetAndOnlyPublicRegistrationFacts(t *testing.T) {
	now := time.Date(2026, 9, 13, 0, 0, 0, 0, time.UTC)
	makeRun := func(id string) runtimecatalog.RunRegistrationV1 {
		return runtimecatalog.RunRegistrationV1{
			Kind: "RunRegistrationV1", RunID: id, RepositoryIdentityDigest: strings.Repeat("a", 64),
			AuthorityDigest: strings.Repeat("b", 64), CanonicalLedgerPath: "/private/ledger/" + id,
			CanonicalEvidenceRoot: "/private/evidence/" + id, InitialRegistrationTimestamp: now.Format(time.RFC3339Nano),
		}
	}
	catalog := &testCatalog{runs: []runtimecatalog.RunRegistrationV1{makeRun("run-c"), makeRun("run-a"), makeRun("run-b")}}
	server := newTestServer(t, catalog, now)
	first := httptest.NewRecorder()
	server.Handler().ServeHTTP(first, authenticatedRequest(http.MethodGet, "/v1/runs?page_size=2", nil))
	if first.Code != http.StatusOK {
		t.Fatalf("first page = %d %q", first.Code, first.Body.String())
	}
	var page RunsPageV1
	if err := json.Unmarshal(first.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Runs) != 2 || page.Runs[0].RunID != "run-a" || page.Runs[1].RunID != "run-b" || page.NextCursor == "" {
		t.Fatalf("first page = %+v", page)
	}
	if strings.Contains(first.Body.String(), "/private/") || strings.Contains(first.Body.String(), "authority") || strings.Contains(first.Body.String(), "active") {
		t.Fatalf("run list disclosed internal metadata: %q", first.Body.String())
	}
	// Insertions at or before the last key are skipped by this continuation;
	// greater keys may appear, exactly as the weak-consistency contract states.
	catalog.mu.Lock()
	catalog.runs = append(catalog.runs, makeRun("run-aa"), makeRun("run-d"))
	catalog.mu.Unlock()
	second := httptest.NewRecorder()
	server.Handler().ServeHTTP(second, authenticatedRequest(http.MethodGet, "/v1/runs?page_size=2&cursor="+page.NextCursor, nil))
	if second.Code != http.StatusOK {
		t.Fatalf("second page = %d %q", second.Code, second.Body.String())
	}
	page = RunsPageV1{}
	if err := json.Unmarshal(second.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Runs) != 2 || page.Runs[0].RunID != "run-c" || page.Runs[1].RunID != "run-d" {
		t.Fatalf("continuation page = %+v", page)
	}
}

func TestServerBoundsBodiesConcurrencyAddressesAndTimeouts(t *testing.T) {
	if err := ValidateLoopbackAddress("0.0.0.0:8080"); err == nil {
		t.Fatal("non-loopback address accepted")
	}
	if err := ValidateLoopbackAddress("localhost:8080"); err == nil {
		t.Fatal("hostname listener accepted")
	}
	server := newTestServer(t, &testCatalog{}, time.Now().UTC())
	httpServer, err := server.HTTPServer("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if httpServer.ReadHeaderTimeout != 5*time.Second || httpServer.ReadTimeout != 10*time.Second || httpServer.WriteTimeout != 30*time.Second || httpServer.IdleTimeout != 60*time.Second {
		t.Fatalf("HTTP timeouts = %+v", httpServer)
	}
	body := bytes.NewReader(make([]byte, MaxRequestBodyBytes+1))
	request := authenticatedRequest(http.MethodPost, "/v1/capabilities", body)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body = %d", response.Code)
	}

	blocking := &testCatalog{entered: make(chan struct{}, MaxInFlightRequests), release: make(chan struct{})}
	server = newTestServer(t, blocking, time.Now().UTC())
	var wait sync.WaitGroup
	for index := 0; index < MaxInFlightRequests; index++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, authenticatedRequest(http.MethodGet, "/v1/runs", nil))
		}()
	}
	for index := 0; index < MaxInFlightRequests; index++ {
		<-blocking.entered
	}
	overflow := httptest.NewRecorder()
	server.Handler().ServeHTTP(overflow, authenticatedRequest(http.MethodGet, "/v1/runs", nil))
	if overflow.Code != http.StatusServiceUnavailable {
		t.Fatalf("request 65 = %d %q", overflow.Code, overflow.Body.String())
	}
	close(blocking.release)
	wait.Wait()
}

func TestServerRejectsMissingSecurityDependenciesAndHidesSecrets(t *testing.T) {
	signer, _ := NewCursorSigner("key", make([]byte, 32))
	catalog := &testCatalog{}
	base := ServerConfig{Authenticator: testAuthenticator{}, Authority: &AuthorityMatcher{grants: map[string]authorityGrant{}, digest: strings.Repeat("a", 64)}, Catalog: catalog, CursorSigner: signer}
	for _, mutate := range []func(*ServerConfig){
		func(c *ServerConfig) { c.Authenticator = nil }, func(c *ServerConfig) { c.Authority = nil },
		func(c *ServerConfig) { c.Catalog = nil }, func(c *ServerConfig) { c.CursorSigner = nil },
	} {
		config := base
		mutate(&config)
		if _, err := NewServer(config); err == nil {
			t.Fatal("server accepted a missing security dependency")
		}
	}
	server := newTestServer(t, catalog, time.Now().UTC())
	request := httptest.NewRequest(http.MethodGet, "/v1/capabilities", nil)
	request.Header.Set("Authorization", "Bearer do-not-disclose-this-token")
	request.Header.Set("X-Request-ID", "/private/path")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if strings.Contains(response.Body.String(), "do-not-disclose") || strings.Contains(response.Body.String(), "/private/path") {
		t.Fatalf("safe error disclosed sensitive input: %q", response.Body.String())
	}
}

func TestFrozenServiceResourceCeilings(t *testing.T) {
	if MaxInFlightRequests != 64 || MaxRequestBodyBytes != 1<<20 || DefaultRunsPageSize != 50 || MaxRunsPageSize != 200 {
		t.Fatal("HTTP request or pagination ceiling changed")
	}
	if maxEvidenceBuffers != 4 || MaxEvidenceDownloadSize != 16<<20 {
		t.Fatal("evidence response or artifact ceiling changed")
	}
	if MaxCursorTokenBytes != 4<<10 || MaxCursorLifetime != 15*time.Minute || MaxTokenFileBytes != 4<<10 || MaxCursorKeyBytes != 8<<10 || MaxGrantFileBytes != 64<<10 {
		t.Fatal("security configuration or cursor ceiling changed")
	}
	if MaxCommandReasonBytes != 1<<10 || MaxActionPayloadBytes != 16<<10 || MaxActionPayloadDepth != 8 {
		t.Fatal("command envelope ceiling changed")
	}
}

type activityTestReader struct {
	err   error
	frame bool
	page  PageRequestV1
	last  string
}

func (a *activityTestReader) ReadActivity(_ context.Context, run string, p PageRequestV1) (json.RawMessage, error) {
	a.page = p
	return json.RawMessage(`{"schema_version":"ActivityPageV1","run_id":"` + run + `","events":[],"next_cursor":""}`), a.err
}
func (a *activityTestReader) OpenActivityStream(_ context.Context, _ string, last string) (ActivitySubscription, error) {
	a.last = last
	if a.err != nil {
		return nil, a.err
	}
	return &activityTestSubscription{frame: a.frame}, nil
}

type activityTestSubscription struct{ frame bool }

func (a *activityTestSubscription) Close() error { return nil }
func (a *activityTestSubscription) Next(ctx context.Context) (ActivityFrame, error) {
	if a.frame {
		a.frame = false
		return ActivityFrame{Ordinal: 42, Data: json.RawMessage("{\n\"status\":\"COMPLETED\",\"title\":\"safe\\nid: 99\"\n}")}, nil
	}
	<-ctx.Done()
	return ActivityFrame{}, ctx.Err()
}

func TestActivityRoutesAreAdditiveAndAuthenticated(t *testing.T) {
	s := newTestServer(t, &testCatalog{}, time.Now())
	activity := &activityTestReader{}
	s.reserved.Activity = activity
	for _, target := range []string{"/v1/extensions/pdlc-experience", "/v1/runs/run/activity", "/v1/runs/run/activity/stream"} {
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
		if w.Code != http.StatusUnauthorized {
			t.Fatal(target, w.Code)
		}
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, authenticatedRequest(http.MethodGet, "/v1/extensions/pdlc-experience", nil))
	var extension map[string]any
	if json.Unmarshal(w.Body.Bytes(), &extension) != nil || len(extension) != 3 || extension["schema_version"] != "PdlcExperienceCapabilitiesV1" || extension["activity_stream"] != true || extension["preview_runtime"] != false {
		t.Fatal(w.Body.String())
	}
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, authenticatedRequest(http.MethodGet, "/v1/capabilities", nil))
	var existing map[string]any
	json.Unmarshal(w.Body.Bytes(), &existing)
	if len(existing) != 7 {
		t.Fatal("existing capabilities changed", w.Body.String())
	}
	for _, target := range []string{"/v1/runs/run/activity", "/v1/runs/run/activity?page_size=500&cursor=opaque"} {
		w = httptest.NewRecorder()
		s.Handler().ServeHTTP(w, authenticatedRequest(http.MethodGet, target, nil))
		if w.Code != 200 {
			t.Fatal(target, w.Code, w.Body.String())
		}
	}
	if activity.page.PageSize != 500 || activity.page.Cursor != "opaque" {
		t.Fatal(activity.page)
	}
	for _, query := range []string{"page_size=501", "page_size=0", "page_size=01", "page_size=1&page_size=2", "path=/tmp", "cursor=%zz", "page_size=1;cursor=x"} {
		w = httptest.NewRecorder()
		s.Handler().ServeHTTP(w, authenticatedRequest(http.MethodGet, "/v1/runs/run/activity?"+query, nil))
		if w.Code != 400 {
			t.Fatal(query, w.Code)
		}
	}
}

func TestActivityStreamRejectsBeforeHeaders(t *testing.T) {
	for _, scenario := range []string{"resume", "generation", "unregistered", "unavailable", "method", "query", "duplicate-header"} {
		t.Run(scenario, func(t *testing.T) {
			catalog := &testCatalog{}
			s := newTestServer(t, catalog, time.Now())
			reader := &activityTestReader{}
			s.reserved.Activity = reader
			r := authenticatedRequest(http.MethodGet, "/v1/runs/run/activity/stream", nil)
			switch scenario {
			case "resume":
				reader.err = ErrInvalidCursor
			case "generation":
				reader.err = ErrProjectionLineageChanged
			case "unregistered":
				catalog.readErr = os.ErrNotExist
			case "unavailable":
				reader.err = ErrActivityUnavailable
			case "method":
				r.Method = http.MethodPost
			case "query":
				r.URL.RawQuery = "cursor=1"
			case "duplicate-header":
				r.Header.Add("Last-Event-ID", "1")
				r.Header.Add("Last-Event-ID", "2")
			}
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, r)
			if w.Code < 400 || strings.Contains(w.Header().Get("Content-Type"), "event-stream") {
				t.Fatal("committed SSE before rejecting", w.Code, w.Body.String())
			}
			if len(s.activityStreams) != 0 {
				t.Fatal("capacity leaked")
			}
		})
	}
}

func TestActivityStreamCapacityIsolationAndWireFrames(t *testing.T) {
	s := newTestServer(t, &testCatalog{}, time.Now())
	s.reserved.Activity = &activityTestReader{}
	server := httptest.NewServer(s.Handler())
	defer server.Close()
	client := server.Client()
	client.Timeout = 3 * time.Second
	var bodies []io.ReadCloser
	defer func() {
		for _, body := range bodies {
			body.Close()
		}
	}()
	for i := 0; i < MaxActivityStreams; i++ {
		r, _ := http.NewRequest(http.MethodGet, server.URL+"/v1/runs/run/activity/stream", nil)
		r.Header.Set("Authorization", "Bearer valid")
		response, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		if response.StatusCode != 200 || response.Header.Get("Content-Type") != "text/event-stream" {
			t.Fatal(response.StatusCode)
		}
		bodies = append(bodies, response.Body)
	}
	if len(s.inFlight) != 0 {
		t.Fatal("streams consumed generic slots", len(s.inFlight))
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, authenticatedRequest(http.MethodGet, "/v1/runs/run/activity/stream", nil))
	if w.Code != 503 || w.Header().Get("Retry-After") != "1" || strings.Contains(w.Header().Get("Content-Type"), "event-stream") {
		t.Fatal("saturation", w.Code, w.Body.String())
	}
	for _, path := range []string{"/v1/capabilities", "/v1/runs/run/activity"} {
		w = httptest.NewRecorder()
		s.Handler().ServeHTTP(w, authenticatedRequest(http.MethodGet, path, nil))
		if w.Code != 200 {
			t.Fatal("ordinary route starved", w.Code)
		}
	}
}

func TestActivitySSEUsesDurableOrdinalAndEscapesFraming(t *testing.T) {
	s := newTestServer(t, &testCatalog{}, time.Now())
	reader := &activityTestReader{frame: true}
	s.reserved.Activity = reader
	server := httptest.NewServer(s.Handler())
	defer server.Close()
	r, _ := http.NewRequest(http.MethodGet, server.URL+"/v1/runs/run/activity/stream", nil)
	r.Header.Set("Authorization", "Bearer valid")
	r.Header.Set("Last-Event-ID", "41")
	client := server.Client()
	client.Timeout = 3 * time.Second
	response, err := client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	scanner := bufio.NewScanner(response.Body)
	var lines []string
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
		if scanner.Text() == "" {
			break
		}
	}
	if len(lines) != 3 || lines[0] != "id: 42" || !strings.HasPrefix(lines[1], "data: {") || reader.last != "41" {
		t.Fatal("invalid framing", lines, reader.last)
	}
}

type blockedActivityBody struct {
	entered chan<- struct{}
	release <-chan struct{}
}

func (b blockedActivityBody) Read(data []byte) (int, error) {
	b.entered <- struct{}{}
	<-b.release
	data[0] = 'x'
	return 1, nil
}
func (blockedActivityBody) Close() error { return nil }

func TestActivityStreamBoundsBlockedBodyValidation(t *testing.T) {
	s := newTestServer(t, &testCatalog{}, time.Now())
	s.reserved.Activity = &activityTestReader{}
	entered := make(chan struct{}, MaxActivityStreams+1)
	release := make(chan struct{})
	var wg sync.WaitGroup
	defer func() { close(release); wg.Wait() }()
	launch := func() <-chan *httptest.ResponseRecorder {
		done := make(chan *httptest.ResponseRecorder, 1)
		r := authenticatedRequest(http.MethodGet, "/v1/runs/run/activity/stream", nil)
		r.Body = blockedActivityBody{entered, release}
		r.ContentLength = -1
		r.TransferEncoding = []string{"chunked"}
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, r)
			done <- w
		}()
		return done
	}
	for i := 0; i < MaxActivityStreams; i++ {
		launch()
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("body validation did not start")
		}
	}
	select {
	case w := <-launch():
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "1" || strings.Contains(w.Header().Get("Content-Type"), "event-stream") {
			t.Fatal("stream preprocessing saturation was not rejected", w.Code)
		}
	case <-entered:
		t.Fatal("request exceeded stream capacity before body validation")
	case <-time.After(time.Second):
		t.Fatal("saturated request blocked")
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, authenticatedRequest(http.MethodGet, "/v1/capabilities", nil))
	if w.Code != http.StatusOK || len(s.inFlight) != 0 {
		t.Fatal("stream preprocessing consumed ordinary request capacity")
	}
}

func TestActivityStreamSaturationDoesNotDrainChunkedBody(t *testing.T) {
	s := newTestServer(t, &testCatalog{}, time.Now())
	s.reserved.Activity = &activityTestReader{}
	for i := 0; i < MaxActivityStreams; i++ {
		s.activityStreams <- struct{}{}
	}
	server := httptest.NewServer(s.Handler())
	defer server.Close()
	conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err = conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	// Leave the chunked body unfinished. A saturation response must reach the
	// client without net/http first draining the pending request body.
	if _, err = io.WriteString(conn, "GET /v1/runs/run/activity/stream HTTP/1.1\r\nHost: localhost\r\nAuthorization: Bearer valid\r\nTransfer-Encoding: chunked\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal("saturated request blocked on unfinished body", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusServiceUnavailable || response.Header.Get("Retry-After") != "1" || !response.Close {
		t.Fatal("saturation did not close the unconsumed request", response.StatusCode)
	}
}

type testPreviewController struct {
	principal         Principal
	authorityDigest   string
	available         bool
	result            PreviewV1
	route             PreviewRouteV1
	routeRun, routeID string
	calls             int
	forgot            int
	err               error
	// created is the last create's command, as the controller got it.
	created PreviewRequestV1
}

func grantPreviewControl(s *Server) {
	s.authority.grants["test"] = authorityGrant{authorities: map[string]struct{}{"preview.control": {}}, mayDelegate: true}
}

func (p *testPreviewController) Available() bool { return p.available }
func (p *testPreviewController) ResolvePreviewRoute(_ context.Context, principal Principal, run, id string) (PreviewRouteV1, error) {
	p.calls++
	p.principal = principal
	p.routeRun, p.routeID = run, id
	return p.route, p.err
}
func (p *testPreviewController) CreatePreview(_ context.Context, principal Principal, authorityDigest, _ string, c PreviewRequestV1) (PreviewV1, error) {
	p.calls++
	p.created = c
	p.principal = principal
	p.authorityDigest = authorityDigest
	return p.result, p.err
}
func (p *testPreviewController) StopPreview(_ context.Context, principal Principal, authorityDigest, _, _ string, _ PreviewStopRequestV1) (PreviewV1, error) {
	p.calls++
	p.principal = principal
	p.authorityDigest = authorityDigest
	return p.result, p.err
}
func (p *testPreviewController) ForgetPreviewData(_ context.Context, principal Principal, authorityDigest, _, _ string, _ PreviewStopRequestV1) (PreviewV1, error) {
	p.calls++
	p.forgot++
	p.principal = principal
	p.authorityDigest = authorityDigest
	return p.result, p.err
}
func (p *testPreviewController) ReadPreview(_ context.Context, principal Principal, _, _ string) (PreviewV1, error) {
	p.calls++
	p.principal = principal
	return p.result, p.err
}
func (p *testPreviewController) ListPreviews(_ context.Context, principal Principal, run string) (PreviewListV1, error) {
	p.calls++
	p.principal = principal
	return PreviewListV1{SchemaVersion: "PreviewListV1", RunID: run, Previews: []PreviewV1{p.result}}, p.err
}
func previewDTO() PreviewV1 {
	return PreviewV1{SchemaVersion: "PreviewV1", PreviewID: strings.Repeat("a", 64), Revision: 1, ProductAuthorizationID: "authorization-1", ProductTaskID: "task-1", ProductVersionID: "version-1", RunID: "run-1", CheckpointActivityID: strings.Repeat("b", 64), SourceSHA: strings.Repeat("c", 40), ProfileID: "web-v1", ProfileDigest: strings.Repeat("d", 64), Status: "REQUESTED", Health: "UNKNOWN", CreatedAt: "2026-09-26T10:00:00Z", ExpiresAt: "2026-09-26T10:01:00Z", ValidationID: strings.Repeat("e", 64), EvidenceID: strings.Repeat("f", 64), RequestID: "request-1", RequestDigest: strings.Repeat("a", 64)}
}
func TestPreviewRoutesAreAdditiveStrictAndDelegated(t *testing.T) {
	now := time.Date(2026, 9, 26, 10, 0, 0, 0, time.UTC)
	s := newTestServer(t, &testCatalog{runs: []runtimecatalog.RunRegistrationV1{{RunID: "run-1"}}}, now)
	legacy := httptest.NewRecorder()
	s.Handler().ServeHTTP(legacy, authenticatedRequest(http.MethodGet, "/v1/capabilities", nil))
	original := legacy.Body.String()
	backend := &testPreviewController{available: true, result: previewDTO()}
	s.reserved.Preview = backend
	again := httptest.NewRecorder()
	s.Handler().ServeHTTP(again, authenticatedRequest(http.MethodGet, "/v1/capabilities", nil))
	if again.Body.String() != original {
		t.Fatal("legacy capabilities changed")
	}
	extension := httptest.NewRecorder()
	s.Handler().ServeHTTP(extension, authenticatedRequest(http.MethodGet, "/v1/extensions/pdlc-experience", nil))
	if extension.Body.String() != `{"schema_version":"PdlcExperienceCapabilitiesV1","activity_stream":false,"preview_runtime":false}`+"\n" {
		t.Fatal(extension.Body.String())
	}
	c := PreviewRequestV1{SchemaVersion: 1, RequestID: "create-1", ExpectedRunID: "run-1", CheckpointActivityID: strings.Repeat("b", 64), ProfileID: "web-v1", DelegatedActor: DelegatedActorV1{SubjectID: "alice", SubjectType: PrincipalUser}}
	data, _ := json.Marshal(c)
	denied := httptest.NewRecorder()
	s.Handler().ServeHTTP(denied, authenticatedRequest(http.MethodPost, "/v1/runs/run-1/previews", bytes.NewReader(data)))
	if denied.Code != 403 || backend.calls != 0 {
		t.Fatal("delegation bypass", denied.Code)
	}
	grantPreviewControl(s)
	for _, route := range []struct {
		method, path string
		body         []byte
		status       int
	}{
		{http.MethodPost, "/v1/runs/run-1/previews", data, 202},
		{http.MethodGet, "/v1/runs/run-1/previews", nil, 200},
		{http.MethodGet, "/v1/runs/run-1/previews/" + backend.result.PreviewID, nil, 200},
		{http.MethodGet, "/v1/runs/run-1/previews?route=host", nil, 400},
		{http.MethodPost, "/v1/runs/run-1/previews", []byte(strings.TrimSuffix(string(data), "}") + `,"image":"untrusted:latest"}`), 400},
		{http.MethodPost, "/v1/runs/run-1/previews", []byte(strings.TrimSuffix(string(data), "}") + `,"request_id":"again"}`), 400},
		{http.MethodPost, "/v1/runs/run-1/previews", []byte(strings.Replace(string(data), "run-1", "run-2", 1)), 400},
		{http.MethodGet, "/v1/runs/run-1/previews/../../host", nil, 404},
		{http.MethodDelete, "/v1/runs/run-1/previews", nil, 400},
	} {
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, authenticatedRequest(route.method, route.path, bytes.NewReader(route.body)))
		if w.Code != route.status {
			t.Fatalf("%s %s: %d %s", route.method, route.path, w.Code, w.Body.String())
		}
	}
	stop := PreviewStopRequestV1{SchemaVersion: 1, RequestID: "stop-1", ExpectedRunID: "run-1", ExpectedPreviewID: backend.result.PreviewID, DelegatedActor: c.DelegatedActor}
	body, _ := json.Marshal(stop)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, authenticatedRequest(http.MethodPost, "/v1/runs/run-1/previews/"+stop.ExpectedPreviewID+"/stop", bytes.NewReader(body)))
	if w.Code != 202 || backend.forgot != 0 {
		t.Fatal(w.Code, w.Body.String())
	}
	// Start fresh (Repo C design note TRY_IT_KEEPS_DATA) takes a stop's body on its own path; a GET of it is no route.
	forget, _ := json.Marshal(PreviewStopRequestV1{SchemaVersion: 1, RequestID: "forget-1", ExpectedRunID: "run-1", ExpectedPreviewID: backend.result.PreviewID, DelegatedActor: c.DelegatedActor})
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, authenticatedRequest(http.MethodPost, "/v1/runs/run-1/previews/"+stop.ExpectedPreviewID+"/forget-data", bytes.NewReader(forget)))
	if w.Code != 202 || backend.forgot != 1 {
		t.Fatal("forget-data", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, authenticatedRequest(http.MethodPost, "/v1/runs/run-1/previews/"+stop.ExpectedPreviewID+"/forget-everything", bytes.NewReader(forget)))
	if w.Code != 404 || backend.forgot != 1 {
		t.Fatal("unknown preview action", w.Code, w.Body.String())
	}
	backend.available = false
	backend.err = ErrPreviewUnavailable
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, authenticatedRequest(http.MethodPost, "/v1/runs/run-1/previews", bytes.NewReader(data)))
	if w.Code != 503 || !strings.Contains(w.Body.String(), "NOT_AVAILABLE") {
		t.Fatal("unavailable runtime", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, authenticatedRequest(http.MethodGet, "/v1/extensions/pdlc-experience", nil))
	if !strings.Contains(w.Body.String(), `"preview_runtime":false`) {
		t.Fatal("unsupported runtime advertised")
	}
}
func TestPreviewDTORejectsDependencyLeaks(t *testing.T) {
	s := newTestServer(t, &testCatalog{runs: []runtimecatalog.RunRegistrationV1{{RunID: "run-1"}}}, time.Now())
	grantPreviewControl(s)
	backend := &testPreviewController{result: previewDTO()}
	s.reserved.Preview = backend
	for _, field := range []string{"route", "profile", "evidence", "product"} {
		backend.result = previewDTO()
		switch field {
		case "route":
			backend.result.RouteHandle = "http://127.0.0.1:23456/"
		case "profile":
			backend.result.ProfileID = "/private/path"
		case "evidence":
			backend.result.EvidenceID = "container-id-secret"
		case "product":
			backend.result.ProductTaskID = "Bearer secret"
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, authenticatedRequest(http.MethodGet, "/v1/runs/run-1/previews/"+backend.result.PreviewID, nil))
		if w.Code != 500 || strings.Contains(w.Body.String(), "secret") || strings.Contains(w.Body.String(), "/private/") {
			t.Fatal("private dependency field escaped", w.Code, w.Body.String())
		}
	}
}

func TestPreviewFixedAuthorityAndPrincipalCapability(t *testing.T) {
	for _, tc := range []struct {
		name         string
		principal    PrincipalType
		authorities  []string
		delegate     bool
		available    bool
		read, mutate int
		capability   bool
	}{
		{"empty-grants-with-delegation", PrincipalService, nil, true, true, 403, 403, false},
		{"unrelated-authority", PrincipalService, []string{"run.admit", "preview.other"}, true, true, 403, 403, false},
		{"read-without-delegation", PrincipalService, []string{"preview.control"}, false, true, 200, 403, false},
		{"authorized", PrincipalService, []string{"preview.control"}, true, true, 200, 202, true},
		{"host-unavailable", PrincipalService, []string{"preview.control"}, true, false, 200, 202, false},
		{"user-denied", PrincipalUser, []string{"preview.control"}, true, true, 403, 403, false},
		{"operator-denied", PrincipalOperator, []string{"preview.control"}, true, true, 403, 403, false},
		{"test-denied", PrincipalTest, []string{"preview.control"}, true, true, 403, 403, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(t, &testCatalog{}, time.Now())
			p := Principal{PrincipalID: "caller", PrincipalType: tc.principal, AuthnMethod: "test-v1"}
			s.authenticator = fixedAuthenticator{p}
			grant := authorityGrant{authorities: map[string]struct{}{}, mayDelegate: tc.delegate}
			for _, a := range tc.authorities {
				grant.authorities[a] = struct{}{}
			}
			s.authority.grants[p.PrincipalID] = grant
			s.authority.digest = strings.Repeat("b", 64)
			legacy := httptest.NewRecorder()
			s.Handler().ServeHTTP(legacy, authenticatedRequest(http.MethodGet, "/v1/capabilities", nil))
			backend := &testPreviewController{available: tc.available, result: previewDTO()}
			s.reserved.Preview = backend
			again := httptest.NewRecorder()
			s.Handler().ServeHTTP(again, authenticatedRequest(http.MethodGet, "/v1/capabilities", nil))
			if again.Code != 200 || again.Body.String() != legacy.Body.String() {
				t.Fatal("legacy capability changed")
			}
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, authenticatedRequest(http.MethodGet, "/v1/extensions/pdlc-experience", nil))
			var capability PdlcExperienceCapabilitiesV1
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &capability) != nil || capability.PreviewRuntime != tc.capability {
				t.Fatal("incorrect principal capability", w.Code, w.Body.String())
			}
			create := PreviewRequestV1{SchemaVersion: 1, RequestID: "create", ExpectedRunID: "run-1", CheckpointActivityID: strings.Repeat("b", 64), ProfileID: "web-v1", DelegatedActor: DelegatedActorV1{SubjectID: "alice", SubjectType: PrincipalUser}}
			stop := PreviewStopRequestV1{SchemaVersion: 1, RequestID: "stop", ExpectedRunID: "run-1", ExpectedPreviewID: backend.result.PreviewID, DelegatedActor: create.DelegatedActor}
			createJSON, _ := json.Marshal(create)
			stopJSON, _ := json.Marshal(stop)
			for _, route := range []struct {
				method, path string
				body         []byte
				status       int
			}{
				{http.MethodGet, "/v1/runs/run-1/previews", nil, tc.read},
				{http.MethodGet, "/v1/runs/run-1/previews/" + stop.ExpectedPreviewID, nil, tc.read},
				{http.MethodPost, "/v1/runs/run-1/previews", createJSON, tc.mutate},
				{http.MethodPost, "/v1/runs/run-1/previews/" + stop.ExpectedPreviewID + "/stop", stopJSON, tc.mutate},
			} {
				before := backend.calls
				w := httptest.NewRecorder()
				s.Handler().ServeHTTP(w, authenticatedRequest(route.method, route.path, bytes.NewReader(route.body)))
				if w.Code != route.status {
					t.Fatal(route.path, w.Code, w.Body.String())
				}
				if route.status == 403 {
					if backend.calls != before {
						t.Fatal("denied request reached preview controller")
					}
				} else if backend.calls != before+1 || backend.principal != p || route.method == http.MethodPost && backend.authorityDigest != s.authority.Digest() {
					t.Fatal("authenticated admission context not forwarded")
				}
			}
		})
	}
}

func TestPreviewMutationsRejectInvalidActorsAndCallerAuthority(t *testing.T) {
	s := newTestServer(t, &testCatalog{}, time.Now())
	grantPreviewControl(s)
	backend := &testPreviewController{available: true, result: previewDTO()}
	s.reserved.Preview = backend
	for _, actor := range []DelegatedActorV1{
		{}, {SubjectID: "../invalid", SubjectType: PrincipalUser},
		{SubjectID: "alice", SubjectType: PrincipalService}, {SubjectID: "alice", SubjectType: PrincipalTest},
		{SubjectID: "alice", SubjectType: PrincipalUser}, {SubjectID: "operator-1", SubjectType: PrincipalOperator},
	} {
		create := PreviewRequestV1{SchemaVersion: 1, RequestID: "create", ExpectedRunID: "run-1", CheckpointActivityID: strings.Repeat("b", 64), ProfileID: "web-v1", DelegatedActor: actor}
		stop := PreviewStopRequestV1{SchemaVersion: 1, RequestID: "stop", ExpectedRunID: "run-1", ExpectedPreviewID: backend.result.PreviewID, DelegatedActor: actor}
		for _, command := range []struct {
			path string
			body any
		}{{"/v1/runs/run-1/previews", create}, {"/v1/runs/run-1/previews/" + stop.ExpectedPreviewID + "/stop", stop}} {
			data, _ := json.Marshal(command.body)
			for _, injected := range []string{"", `,"required_authority":"preview.control"`, `,"authority_digest":"` + s.authority.Digest() + `"`, `,"owner_principal_id":"test"`, `,"principal_id":"test"`} {
				body := strings.TrimSuffix(string(data), "}") + injected + "}"
				before := backend.calls
				w := httptest.NewRecorder()
				s.Handler().ServeHTTP(w, authenticatedRequest(http.MethodPost, command.path, bytes.NewReader([]byte(body))))
				valid := injected == "" && (actor.SubjectType == PrincipalUser || actor.SubjectType == PrincipalOperator) && ValidatePrincipalID(actor.SubjectID) == nil
				if valid {
					if w.Code != 202 || backend.calls != before+1 {
						t.Fatal("valid actor rejected", w.Code, w.Body.String())
					}
				} else if w.Code != 400 || backend.calls != before {
					t.Fatal("invalid actor or caller authority reached controller", w.Code, w.Body.String())
				}
			}
		}
	}
}

type testBuildIsolation string

func (b testBuildIsolation) BuildIsolation() string { return string(b) }

func TestRunAdmissionCarriesTheAppsReadPathsAndCapabilitiesSayWhetherBuildsAreWalled(t *testing.T) {
	controller := &testRunAdmissionController{response: RunAdmissionResponseV1{RunID: "admission-run-1", RunURL: "/v1/runs/admission-run-1"}}
	server := newTestServer(t, &testCatalog{}, time.Now().UTC())
	server.reserved.RunAdmission = controller
	grantRunAdmission(server)
	base := strings.TrimSuffix(validRunAdmissionJSON("request-1", "task"), "}")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, authenticatedRequest(http.MethodPost, "/v1/runs", bytes.NewReader([]byte(base+`,"read_paths":["/vendor/versions/task/v1/files","/vendor/brands/user/v2/brand"]}`))))
	if response.Code != http.StatusAccepted || len(controller.request.ReadPaths) != 2 || controller.request.ReadPaths[1] != "/vendor/brands/user/v2/brand" {
		t.Fatalf("admission with read paths = %d %q %v", response.Code, response.Body.String(), controller.request.ReadPaths)
	}
	tooMany := make([]string, MaxRunReadPaths+1)
	for index := range tooMany {
		tooMany[index] = fmt.Sprintf(`"/vendor/versions/%d"`, index)
	}
	for name, paths := range map[string]string{
		"relative": `["vendor/x"]`, "unclean": `["/vendor/../secrets"]`, "twice": `["/v/a","/v/a"]`, "the root": `["/"]`,
		"empty": `[]`, "too many": "[" + strings.Join(tooMany, ",") + "]", "not a list": `"/v/a"`,
	} {
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, authenticatedRequest(http.MethodPost, "/v1/runs", bytes.NewReader([]byte(base+`,"read_paths":`+paths+`}`))))
		if response.Code != http.StatusBadRequest {
			t.Fatalf("read paths %s = %d %q", name, response.Code, response.Body.String())
		}
	}
	for want, reporter := range map[string]BuildIsolationReporter{`"build_isolation":"bwrap-v1"`: testBuildIsolation("bwrap-v1"), "": testBuildIsolation(""), " ": nil} {
		server.reserved.BuildIsolation = reporter
		capabilities := httptest.NewRecorder()
		server.Handler().ServeHTTP(capabilities, authenticatedRequest(http.MethodGet, "/v1/capabilities", nil))
		if strings.TrimSpace(want) == "" {
			if strings.Contains(capabilities.Body.String(), "build_isolation") {
				t.Fatalf("capabilities without a working wall = %q", capabilities.Body.String())
			}
		} else if !strings.Contains(capabilities.Body.String(), want) {
			t.Fatalf("capabilities with a working wall = %q", capabilities.Body.String())
		}
	}
}
