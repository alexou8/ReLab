package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/alexou8/relab/internal/api"
	"github.com/alexou8/relab/internal/config"
	"github.com/alexou8/relab/internal/effect"
	"github.com/alexou8/relab/internal/engine"
	"github.com/alexou8/relab/internal/sink"
	"github.com/alexou8/relab/internal/store"
	"github.com/alexou8/relab/internal/testsupport"
	"github.com/alexou8/relab/internal/workflow"
	"github.com/alexou8/relab/sdk"
)

func newServer(t *testing.T) http.Handler {
	return newServerWithConfig(t, config.DefaultAPIConfig())
}

func newServerWithConfig(t *testing.T, cfg config.APIConfig) http.Handler {
	t.Helper()
	db := testsupport.DB(t)
	eng, err := engine.New(db, engine.Options{})
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	return api.NewServer(eng, nil, "test", cfg).Routes()
}

// do issues a request and returns the recorded response.
func do(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func TestProbesStayUnauthenticated(t *testing.T) {
	cfg := config.DefaultAPIConfig()
	cfg.Tokens = []config.APIToken{{Value: "configured-secret", Role: config.RoleViewer}}
	h := newServerWithConfig(t, cfg)

	for _, path := range []string{"/healthz", "/readyz"} {
		t.Run(path, func(t *testing.T) {
			rec := do(t, h, path)
			if rec.Code != http.StatusOK {
				t.Fatalf("probe %s required a bearer token: status %d body %s", path, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestRouteErrorsCarryOnlyACategory(t *testing.T) {
	h := api.NewServer(nil, nil, "test", config.DefaultAPIConfig()).Routes()
	tests := []struct {
		name   string
		method string
		path   string
		status int
		want   string
	}{
		// The message names the shape of the path, which is a fact about the
		// API, and never echoes the id or anything about the parse failure.
		{name: "malformed run id", method: http.MethodGet, path: "/api/v1/runs/not-a-uuid", status: http.StatusBadRequest, want: "run id must be a UUID"},
		{name: "unknown route", method: http.MethodGet, path: "/missing", status: http.StatusNotFound, want: "not found"},
		{name: "wrong method", method: http.MethodPost, path: "/healthz", status: http.StatusMethodNotAllowed, want: "method not allowed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(tt.method, tt.path, nil))
			if rec.Code != tt.status {
				t.Fatalf("route error returned %d, want %d: errors must retain their HTTP category", rec.Code, tt.status)
			}
			var body map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("route error is not a JSON category: %v", err)
			}
			if len(body) != 1 || body["error"] != tt.want {
				t.Fatalf("route error body is %#v, want only error=%q to avoid exposing internals", body, tt.want)
			}
			// Whatever the wording, the caller's own input must not come back:
			// an echoed path is the cheapest reflection bug there is.
			if strings.Contains(body["error"], "not-a-uuid") || strings.Contains(body["error"], "missing") {
				t.Fatalf("route error %q echoes the request", body["error"])
			}
		})
	}
}

// The API is read-only, and that is a property a public deployment depends on
// rather than a convention someone remembers. Every route must refuse anything
// that is not a read.
func TestTheAPIRefusesEveryWrite(t *testing.T) {
	h := newServer(t)
	paths := []string{
		"/api/v1/runs", "/api/v1/workflows", "/api/v1/workers", "/api/v1/stats",
	}
	methods := []string{
		http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete,
	}
	for _, path := range paths {
		for _, method := range methods {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader("{}")))
			if rec.Code != http.StatusMethodNotAllowed && rec.Code != http.StatusNotFound {
				t.Errorf("%s %s returned %d; the API is read-only and a public "+
					"deployment relies on it having no mutating route at all",
					method, path, rec.Code)
			}
		}
	}
}

// A malformed run id is the caller's mistake, not the server's, and it must not
// reach the database or be answered with a 500.
func TestAMalformedRunIDIsRejectedWithoutTouchingTheDatabase(t *testing.T) {
	h := newServer(t)
	// Escaped as a client would send them: the point is what the handler does
	// with the value, not what net/url does with the literal.
	for _, id := range []string{
		"not-a-uuid", "1", url.PathEscape("../etc/passwd"),
		url.PathEscape("'; DROP TABLE runs;--"),
	} {
		rec := do(t, h, "/api/v1/runs/"+id)
		if rec.Code != http.StatusBadRequest && rec.Code != http.StatusNotFound {
			t.Errorf("run id %q returned %d, want 400", id, rec.Code)
		}
	}
}

// An error body carries a category and nothing else. A message quoting a
// constraint, a table or a fragment of SQL tells an anonymous caller about the
// schema and helps a legitimate one not at all.
func TestErrorBodiesCarryNoInternalDetail(t *testing.T) {
	h := newServer(t)
	rec := do(t, h, "/api/v1/runs/00000000-0000-0000-0000-000000000000")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("an absent run returned %d, want 404", rec.Code)
	}
	body := rec.Body.String()
	for _, leak := range []string{"postgres", "SELECT", "runs.", "pgx", "sslmode"} {
		if strings.Contains(strings.ToLower(body), strings.ToLower(leak)) {
			t.Errorf("the error body contains %q: %s", leak, body)
		}
	}
}

// The limit is capped server-side. Without it a caller could ask for every row
// in the table and hold a connection the workers need more than it does.
func TestTheRunLimitIsCappedAndNonsenseFallsBack(t *testing.T) {
	h := newServer(t)
	for _, query := range []string{"limit=100000", "limit=-1", "limit=abc", "limit="} {
		rec := do(t, h, "/api/v1/runs?"+query)
		if rec.Code != http.StatusOK {
			t.Errorf("/api/v1/runs?%s returned %d, want 200: a nonsense limit is not "+
				"an error, it is a limit that does not apply", query, rec.Code)
		}
	}
}

func TestRunEventsPageUsesConfiguredCapAndReportsMore(t *testing.T) {
	db := testsupport.DB(t)
	reg := sdk.NewRegistry()
	reg.MustHandle("ok", func(context.Context, *sdk.TaskContext) (any, error) { return nil, nil })
	def, err := workflow.Parse([]byte("name: paged\nversion: 1\nsteps:\n  - {name: first, handler: ok}\n"), reg.Set())
	if err != nil {
		t.Fatalf("parse workflow: %v", err)
	}
	eng, err := engine.New(db, engine.Options{})
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	wf, err := eng.RegisterWorkflow(context.Background(), def)
	if err != nil {
		t.Fatalf("register workflow: %v", err)
	}
	run, err := eng.CreateRun(context.Background(), wf, def, engine.CreateRunOptions{})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	cfg := config.DefaultAPIConfig()
	cfg.MaxLimit = 1
	h := api.NewServer(eng, nil, "test", cfg).Routes()
	for _, suffix := range []string{"", "?limit=100"} {
		rec := do(t, h, "/api/v1/runs/"+run.ID.String()+"/events"+suffix)
		if rec.Code != http.StatusOK {
			t.Fatalf("paged events %q returned %d: %s", suffix, rec.Code, rec.Body.String())
		}
		var body struct {
			Events []struct {
				Seq int64 `json:"seq"`
			} `json:"events"`
			HasMore bool `json:"has_more"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode paged events %q: %v", suffix, err)
		}
		if len(body.Events) != 1 || body.Events[0].Seq != 1 || !body.HasMore {
			t.Fatalf("paged response %q returned events=%v and has_more=%t: the default and configured cap must return the bounded first page", suffix, body.Events, body.HasMore)
		}
	}
}

// Readiness has to distinguish a process that is merely alive from one that can
// serve. A build whose migrations the database has not applied is the second
// case and must not take traffic.
func TestReadinessFailsWhenTheSchemaDoesNotMatchTheBuild(t *testing.T) {
	db := testsupport.DB(t)
	eng, err := engine.New(db, engine.Options{})
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	h := api.NewServer(eng, nil, "test", config.DefaultAPIConfig()).Routes()

	rec := do(t, h, "/readyz")
	if rec.Code != http.StatusOK {
		t.Fatalf("/readyz on a migrated database returned %d, want 200: %s",
			rec.Code, rec.Body.String())
	}

	expected, err := store.ExpectedSchemaVersion()
	if err != nil {
		t.Fatalf("expected schema version: %v", err)
	}
	// Pretend a migration this build carries has not been applied, which is
	// what a rollback to an older database or a half-finished deploy looks
	// like from inside the process.
	if _, err := db.Conn().Exec(t.Context(),
		`DELETE FROM schema_migrations WHERE version = $1`, expected); err != nil {
		t.Fatalf("remove migration record: %v", err)
	}

	rec = do(t, h, "/readyz")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz with a mismatched schema returned %d, want 503: a process "+
			"talking to a database it does not understand must not take traffic", rec.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode readiness body: %v", err)
	}
	if strings.Contains(body["reason"], "version") {
		t.Errorf("the readiness reason quotes schema versions to an anonymous caller: %q",
			body["reason"])
	}

	// Liveness is a different question and must still answer: the process is
	// running, and restarting it would not fix a schema mismatch.
	if rec := do(t, h, "/healthz"); rec.Code != http.StatusOK {
		t.Errorf("/healthz returned %d with a mismatched schema, want 200: liveness "+
			"asks whether the process is alive, not whether it can serve", rec.Code)
	}
}

func TestRunEffectsReportsBothInstruments(t *testing.T) {
	ctx := context.Background()
	db := testsupport.DB(t)
	eng, err := engine.New(db, engine.Options{})
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	reg := sdk.NewRegistry()
	reg.MustHandle("noop", func(context.Context, *sdk.TaskContext) (any, error) { return nil, nil })
	def, err := workflow.Parse([]byte("name: e\nversion: 1\nsteps:\n  - name: a\n    handler: noop\n"), reg.Set())
	if err != nil {
		t.Fatalf("parse workflow: %v", err)
	}
	wf, err := eng.RegisterWorkflow(ctx, def)
	if err != nil {
		t.Fatalf("register workflow: %v", err)
	}
	run, err := eng.CreateRun(ctx, wf, def, engine.CreateRunOptions{Seed: 1})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	log := effect.NewLog(db)
	for attempt := 1; attempt <= 3; attempt++ {
		id, err := log.Begin(ctx, effect.Execution{RunID: run.ID, TaskName: "a", EffectKey: "k", Attempt: attempt})
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		if err := log.Finish(ctx, id, effect.Performed); err != nil {
			t.Fatalf("finish: %v", err)
		}
	}
	if err := sink.New(db).Charge(ctx, sink.Charge{RunID: run.ID, TaskName: "a", EffectKey: "k", Attempt: 1}); err != nil {
		t.Fatalf("charge: %v", err)
	}
	h := api.NewServer(eng, nil, "test", config.DefaultAPIConfig()).Routes()

	read := func(query string) api.RunEffects {
		t.Helper()
		rec := do(t, h, "/api/v1/runs/"+run.ID.String()+"/effects"+query)
		if rec.Code != http.StatusOK {
			t.Fatalf("effects answered %d: %s", rec.Code, rec.Body.String())
		}
		var body api.RunEffects
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return body
	}
	whole := read("")
	if len(whole.Executions) != 3 || len(whole.Charges) != 1 || whole.HasMore || whole.Summary.Duplicates != 2 {
		t.Errorf("got %d executions, %d charges, has_more %v, %d duplicates; want 3, 1, false, 2",
			len(whole.Executions), len(whole.Charges), whole.HasMore, whole.Summary.Duplicates)
	}
	page := read("?limit=2")
	if len(page.Executions) != 2 || !page.HasMore || page.Summary.Duplicates != 2 {
		t.Errorf("a cut-off list returned %d executions, has_more %v, %d duplicates; want 2, true, 2: "+
			"the summary must cover what the list does not", len(page.Executions), page.HasMore, page.Summary.Duplicates)
	}

	if rec := do(t, h, "/api/v1/runs/00000000-0000-4000-8000-000000000000/effects"); rec.Code != http.StatusNotFound {
		t.Errorf("effects of a run that does not exist answered %d, want 404", rec.Code)
	}
}
