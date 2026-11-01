package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

const testToken = "7|qp_supersecrettokenvalue"

// fakeServer is a scripted QueryProxy: it records what it was asked and
// answers requests from the scenario fields.
type fakeServer struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	statuses []string // statuses answered by successive GET /requests/7, the last one repeats
	polls    int
	patch    map[string]any // fields merged into the request JSON
	conns    []map[string]any
	submits  []map[string]any
	auth     []string

	submitStatus int
	submitBody   string
	csv          string
	ndjson       string
	truncated    bool
	getFailures  int // leading GETs answered with 503
	hangOnSubmit bool
}

func newFakeServer(t *testing.T) *fakeServer {
	t.Helper()

	f := &fakeServer{t: t, submitStatus: http.StatusCreated, statuses: []string{"pending"}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)

	return f
}

func (f *fakeServer) requestJSON(status string) map[string]any {
	r := map[string]any{
		"id": 7, "status": status, "type": "read", "connection_id": 3, "team_id": 1, "requested_by": 9,
		"title": nil, "note": nil, "sql_original": "select 1", "sql_prepared": "select 1", "sql_redacted": nil,
		"statement_count": 1, "is_transaction": false, "is_ddl": false, "created_at": "2026-11-01T10:00:00Z",
		"reviewed_by": nil, "reviewed_at": nil, "review_channel": nil, "rejection_reason": nil,
		"executed_at": nil, "duration_ms": nil, "affected_rows": nil, "error_message": nil,
		"result":  map[string]any{"available": false, "row_count": nil, "truncated": nil, "columns": nil},
		"web_url": f.srv.URL + "/requests/7",
	}
	for k, v := range f.patch {
		r[k] = v
	}

	return r
}

func (f *fakeServer) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.auth = append(f.auth, r.Header.Get("Authorization"))
	w.Header().Set("Content-Type", "application/json")

	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/connections":
		_ = json.NewEncoder(w).Encode(map[string]any{"data": f.conns})
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/requests":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.submits = append(f.submits, body)

		if f.hangOnSubmit {
			<-r.Context().Done()

			return
		}

		w.WriteHeader(f.submitStatus)

		if f.submitBody != "" {
			_, _ = w.Write([]byte(f.submitBody))

			return
		}

		_ = json.NewEncoder(w).Encode(map[string]any{"data": f.requestJSON("pending")})
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/requests/7":
		f.polls++

		if f.polls <= f.getFailures {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"message":"try later"}`))

			return
		}

		i := f.polls - f.getFailures - 1
		if i >= len(f.statuses) {
			i = len(f.statuses) - 1
		}

		_ = json.NewEncoder(w).Encode(map[string]any{"data": f.requestJSON(f.statuses[i])})
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/requests/7/result":
		w.Header().Set("X-QueryProxy-Row-Count", "2")
		w.Header().Set("X-QueryProxy-Truncated", fmt.Sprint(f.truncated))

		if strings.Contains(r.Header.Get("Accept"), "csv") {
			w.Header().Set("Content-Type", "text/csv")
			_, _ = w.Write([]byte(f.csv))

			return
		}

		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = w.Write([]byte(f.ndjson))
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"not found"}`))
	}
}

func (f *fakeServer) completed() {
	f.patch = map[string]any{
		"reviewed_by": 5, "reviewed_at": "2026-11-01T10:05:00Z", "review_channel": "api",
		"result": map[string]any{"available": true, "row_count": 2, "truncated": false, "columns": []string{"id", "name"}},
	}
	f.csv = "id,name\n1,ada\n2,linus\n"
	f.ndjson = "[1,\"ada\"]\n[2,\"linus\"]\n"
}

type outcome struct {
	code           int
	stdout, stderr string
}

func (f *fakeServer) run(t *testing.T, stdin string, args ...string) outcome {
	t.Helper()

	return f.runCtx(t, context.Background(), stdin, args...)
}

func (f *fakeServer) runCtx(t *testing.T, ctx context.Context, stdin string, args ...string) outcome {
	t.Helper()

	env := map[string]string{"QP_URL": f.srv.URL, "QP_TOKEN": testToken}

	return runApp(ctx, env, stdin, args...)
}

func runApp(ctx context.Context, env map[string]string, stdin string, args ...string) outcome {
	var stdout, stderr bytes.Buffer

	app := &App{
		Stdin:  strings.NewReader(stdin),
		Stdout: &stdout,
		Stderr: &stderr,
		Getenv: func(k string) string { return env[k] },
		Build:  Build{Version: "1.2.3", Commit: "abc123", Date: "2026-11-01"},
	}

	code := app.Run(ctx, args)

	return outcome{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

func writeSQL(t *testing.T, sql string) string {
	t.Helper()

	p := filepath.Join(t.TempDir(), "q.sql")
	if err := os.WriteFile(p, []byte(sql), 0o600); err != nil {
		t.Fatal(err)
	}

	return p
}

func (o outcome) noToken(t *testing.T) {
	t.Helper()

	if strings.Contains(o.stdout, testToken) || strings.Contains(o.stderr, testToken) || strings.Contains(o.stderr, "supersecret") {
		t.Fatalf("the token leaked into the output:\nstdout=%q\nstderr=%q", o.stdout, o.stderr)
	}
}

func TestSubmitWaitCompletedPrintsCSV(t *testing.T) {
	f := newFakeServer(t)
	f.statuses = []string{"pending", "pending", "queued", "running", "completed"}
	f.completed()
	f.conns = []map[string]any{{"id": 3, "name": "orders-db", "driver": "pgsql", "team_id": 1}}

	o := f.run(t, "", "submit", "--conn", "orders-db", "--file", writeSQL(t, "select id, name from users"),
		"--reason", "monthly report", "--wait", "--poll-interval", "5ms")

	if o.code != ExitOK {
		t.Fatalf("exit %d, stderr: %s", o.code, o.stderr)
	}

	if o.stdout != "id,name\n1,ada\n2,linus\n" {
		t.Fatalf("stdout = %q", o.stdout)
	}

	for _, want := range []string{"request #7 filed on connection 3", "request #7: queued", "request #7: completed"} {
		if !strings.Contains(o.stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, o.stderr)
		}
	}

	if len(f.submits) != 1 || f.submits[0]["connection_id"] != float64(3) || f.submits[0]["reason"] != "monthly report" ||
		f.submits[0]["sql"] != "select id, name from users" {
		t.Fatalf("submitted body = %v", f.submits)
	}

	for _, a := range f.auth {
		if a != "Bearer "+testToken {
			t.Fatalf("Authorization header = %q", a)
		}
	}

	o.noToken(t)
}

func TestSubmitWaitRejectedExitsTwo(t *testing.T) {
	f := newFakeServer(t)
	f.statuses = []string{"pending", "rejected"}
	f.patch = map[string]any{"rejection_reason": "touches the payroll table"}

	o := f.run(t, "", "submit", "--conn", "3", "--file", writeSQL(t, "select 1"), "--reason", "r", "--wait", "--poll-interval", "5ms")

	if o.code != ExitRejected {
		t.Fatalf("exit %d, want %d", o.code, ExitRejected)
	}

	if o.stdout != "" || !strings.Contains(o.stderr, "rejected: touches the payroll table") {
		t.Fatalf("stdout=%q stderr=%q", o.stdout, o.stderr)
	}
}

func TestSubmitWaitFailedExitsThree(t *testing.T) {
	f := newFakeServer(t)
	f.statuses = []string{"queued", "failed"}
	f.patch = map[string]any{"error_message": "relation \"x\" does not exist"}

	o := f.run(t, "", "submit", "--conn", "3", "--file", writeSQL(t, "select 1"), "--reason", "r", "--wait", "--poll-interval", "5ms")

	if o.code != ExitFailed || !strings.Contains(o.stderr, `relation "x" does not exist`) {
		t.Fatalf("exit %d stderr %s", o.code, o.stderr)
	}
}

func TestSubmitWaitTimeoutExitsFour(t *testing.T) {
	f := newFakeServer(t) // stays pending

	o := f.run(t, "", "submit", "--conn", "3", "--file", writeSQL(t, "select 1"), "--reason", "r",
		"--wait", "--timeout", "80ms", "--poll-interval", "10ms")

	if o.code != ExitTimeout {
		t.Fatalf("exit %d, want %d; stderr %s", o.code, ExitTimeout, o.stderr)
	}

	if !strings.Contains(o.stderr, "qp status 7") {
		t.Errorf("stderr does not say how to follow the request: %s", o.stderr)
	}
}

func TestSubmitWaitInterruptedExits130(t *testing.T) {
	f := newFakeServer(t)

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(60*time.Millisecond, cancel)

	o := f.runCtx(t, ctx, "", "submit", "--conn", "3", "--file", writeSQL(t, "select 1"), "--reason", "r", "--wait", "--poll-interval", "10ms")

	if o.code != ExitInterrupted {
		t.Fatalf("exit %d, want %d; stderr %s", o.code, ExitInterrupted, o.stderr)
	}
}

func TestSubmitWithoutWaitPrintsOnlyTheID(t *testing.T) {
	f := newFakeServer(t)

	o := f.run(t, "select 1", "submit", "--conn", "3", "--file", "-", "--reason", "r", "--title", "t")

	if o.code != ExitOK || o.stdout != "7\n" {
		t.Fatalf("exit %d stdout %q stderr %s", o.code, o.stdout, o.stderr)
	}

	if f.submits[0]["title"] != "t" {
		t.Fatalf("title not sent: %v", f.submits[0])
	}
}

func TestSubmitWaitSurvivesTransientErrors(t *testing.T) {
	f := newFakeServer(t)
	f.statuses = []string{"completed"}
	f.completed()
	f.getFailures = 2

	o := f.run(t, "", "submit", "--conn", "3", "--file", writeSQL(t, "select 1"), "--reason", "r", "--wait", "--poll-interval", "5ms")

	if o.code != ExitOK {
		t.Fatalf("exit %d stderr %s", o.code, o.stderr)
	}
}

func TestSubmitWaitGivesUpAfterRepeatedErrors(t *testing.T) {
	f := newFakeServer(t)
	f.getFailures = 100

	o := f.run(t, "", "submit", "--conn", "3", "--file", writeSQL(t, "select 1"), "--reason", "r", "--wait", "--poll-interval", "2ms")

	if o.code != ExitError || !strings.Contains(o.stderr, "giving up") {
		t.Fatalf("exit %d stderr %s", o.code, o.stderr)
	}
}

func TestSubmitWriteStatementCompletedHasNoResult(t *testing.T) {
	f := newFakeServer(t)
	f.statuses = []string{"completed"}
	f.patch = map[string]any{"affected_rows": 12}

	o := f.run(t, "", "submit", "--conn", "3", "--file", writeSQL(t, "update t set a = 1"), "--reason", "r", "--wait", "--poll-interval", "5ms")

	if o.code != ExitOK || o.stdout != "" || !strings.Contains(o.stderr, "12 rows affected") {
		t.Fatalf("exit %d stdout %q stderr %s", o.code, o.stdout, o.stderr)
	}
}

func TestConnectionResolution(t *testing.T) {
	f := newFakeServer(t)
	f.conns = []map[string]any{
		{"id": 3, "name": "orders-db", "driver": "pgsql", "team_id": 1},
		{"id": 4, "name": "Billing", "driver": "mysql", "team_id": 1},
		{"id": 5, "name": "twin", "driver": "mysql", "team_id": 1},
		{"id": 6, "name": "twin", "driver": "mysql", "team_id": 2},
	}
	sql := writeSQL(t, "select 1")

	if o := f.run(t, "", "submit", "--conn", "billing", "--file", sql, "--reason", "r"); o.code != ExitOK {
		t.Fatalf("case-insensitive name: exit %d %s", o.code, o.stderr)
	}

	if f.submits[0]["connection_id"] != float64(4) {
		t.Fatalf("resolved to %v", f.submits[0]["connection_id"])
	}

	o := f.run(t, "", "submit", "--conn", "nope", "--file", sql, "--reason", "r")
	if o.code != ExitError || !strings.Contains(o.stderr, "orders-db=3") {
		t.Fatalf("unknown name: exit %d %s", o.code, o.stderr)
	}

	o = f.run(t, "", "submit", "--conn", "twin", "--file", sql, "--reason", "r")
	if o.code != ExitError || !strings.Contains(o.stderr, "pass the id") {
		t.Fatalf("ambiguous name: exit %d %s", o.code, o.stderr)
	}

	if len(f.submits) != 1 {
		t.Fatalf("a failed lookup still submitted: %d submits", len(f.submits))
	}
}

func TestSubmitShowsGuardViolations(t *testing.T) {
	f := newFakeServer(t)
	f.submitStatus = http.StatusUnprocessableEntity
	f.submitBody = `{"message":"The SQL was refused.","violations":["DROP is not allowed"]}`

	o := f.run(t, "", "submit", "--conn", "3", "--file", writeSQL(t, "drop table x"), "--reason", "r")

	if o.code != ExitError || !strings.Contains(o.stderr, "DROP is not allowed") || !strings.Contains(o.stderr, "422") {
		t.Fatalf("exit %d stderr %s", o.code, o.stderr)
	}
}

func TestErrorMessagesNeverCarryTheToken(t *testing.T) {
	f := newFakeServer(t)
	f.submitStatus = http.StatusUnauthorized
	f.submitBody = `{"message":"bad token ` + testToken + `"}`

	o := f.run(t, "", "submit", "--conn", "3", "--file", writeSQL(t, "select 1"), "--reason", "r")

	if o.code != ExitError || !strings.Contains(o.stderr, "bad token ***") {
		t.Fatalf("exit %d stderr %s", o.code, o.stderr)
	}

	o.noToken(t)
}

func TestTokenFlagIsScrubbedToo(t *testing.T) {
	f := newFakeServer(t)
	f.submitStatus = http.StatusForbidden
	f.submitBody = `{"message":"nope flagtoken-9"}`

	o := runApp(context.Background(), map[string]string{"QP_URL": f.srv.URL}, "",
		"submit", "--token", "flagtoken-9", "--conn", "3", "--file", writeSQL(t, "select 1"), "--reason", "r")

	if strings.Contains(o.stderr, "flagtoken-9") {
		t.Fatalf("flag token leaked: %s", o.stderr)
	}
}

func TestOverrideRefusalShowsTheWebLink(t *testing.T) {
	f := newFakeServer(t)
	f.submitStatus = http.StatusForbidden
	f.submitBody = `{"message":"override needed","override_url":"https://qp.example/requests/7/override"}`

	o := f.run(t, "", "submit", "--conn", "3", "--file", writeSQL(t, "select 1"), "--reason", "r")

	if !strings.Contains(o.stderr, "https://qp.example/requests/7/override") {
		t.Fatalf("stderr %s", o.stderr)
	}
}

func TestSubmitUsageErrors(t *testing.T) {
	f := newFakeServer(t)
	sql := writeSQL(t, "select 1")
	empty := writeSQL(t, "  \n")

	cases := map[string][]string{
		"no conn":         {"submit", "--file", sql, "--reason", "r"},
		"no file":         {"submit", "--conn", "3", "--reason", "r"},
		"no reason":       {"submit", "--conn", "3", "--file", sql},
		"blank reason":    {"submit", "--conn", "3", "--file", sql, "--reason", "  "},
		"timeout no wait": {"submit", "--conn", "3", "--file", sql, "--reason", "r", "--timeout", "1m"},
		"bad format":      {"submit", "--conn", "3", "--file", sql, "--reason", "r", "--wait", "--format", "xml"},
		"missing file":    {"submit", "--conn", "3", "--file", "/no/such/file.sql", "--reason", "r"},
		"empty file":      {"submit", "--conn", "3", "--file", empty, "--reason", "r"},
		"unknown flag":    {"submit", "--bogus"},
		"stray arg":       {"submit", "x", "--conn", "3", "--file", sql, "--reason", "r"},
		"unknown command": {"frobnicate"},
		"no command":      {},
	}

	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			if o := f.run(t, "", args...); o.code != ExitError {
				t.Fatalf("exit %d, want %d; stderr %s", o.code, ExitError, o.stderr)
			}
		})
	}

	if len(f.submits) != 0 {
		t.Fatalf("a usage error still reached the server: %v", f.submits)
	}
}

func TestSQLTooLongIsRefusedBeforeTheNetwork(t *testing.T) {
	f := newFakeServer(t)

	o := f.run(t, strings.Repeat("a", maxSQLChars+1), "submit", "--conn", "3", "--file", "-", "--reason", "r")

	if o.code != ExitError || !strings.Contains(o.stderr, "65535") || len(f.submits) != 0 {
		t.Fatalf("exit %d stderr %s submits %d", o.code, o.stderr, len(f.submits))
	}
}

func TestConfigurationErrors(t *testing.T) {
	sql := writeSQL(t, "select 1")
	base := []string{"status", "7"}

	cases := map[string]map[string]string{
		"no url":      {"QP_TOKEN": testToken},
		"no token":    {"QP_URL": "https://qp.example"},
		"relative":    {"QP_URL": "qp.example", "QP_TOKEN": testToken},
		"ftp":         {"QP_URL": "ftp://qp.example", "QP_TOKEN": testToken},
		"credentials": {"QP_URL": "https://user:pw@qp.example", "QP_TOKEN": testToken},
	}

	for name, env := range cases {
		t.Run(name, func(t *testing.T) {
			o := runApp(context.Background(), env, "", base...)
			if o.code != ExitError {
				t.Fatalf("exit %d stderr %s", o.code, o.stderr)
			}

			o.noToken(t)
		})
	}

	_ = sql
}

func TestPlainHTTPToARemoteHostWarns(t *testing.T) {
	o := runApp(context.Background(), map[string]string{"QP_URL": "http://qp.invalid.example", "QP_TOKEN": testToken}, "", "status", "7")

	if !strings.Contains(o.stderr, "not HTTPS") {
		t.Fatalf("no warning: %s", o.stderr)
	}

	o.noToken(t)
}

func TestFlagsOverrideEnvironment(t *testing.T) {
	f := newFakeServer(t)

	o := runApp(context.Background(), map[string]string{"QP_URL": "http://127.0.0.1:1", "QP_TOKEN": "env-token"}, "",
		"status", "7", "--url", f.srv.URL+"/", "--token", testToken)

	if o.code != ExitOK {
		t.Fatalf("exit %d stderr %s", o.code, o.stderr)
	}

	if f.auth[0] != "Bearer "+testToken {
		t.Fatalf("auth = %q", f.auth[0])
	}
}

func TestRedirectsAreRefused(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("followed a redirect") }))
	defer target.Close()

	redirector := httptest.NewServer(http.RedirectHandler(target.URL, http.StatusMovedPermanently))
	defer redirector.Close()

	o := runApp(context.Background(), map[string]string{"QP_URL": redirector.URL, "QP_TOKEN": testToken}, "", "status", "7")

	if o.code != ExitError || !strings.Contains(o.stderr, "redirected") {
		t.Fatalf("exit %d stderr %s", o.code, o.stderr)
	}

	o.noToken(t)
}

func TestStatusPrintsAndMapsExitCodes(t *testing.T) {
	f := newFakeServer(t)

	f.statuses = []string{"pending"}
	o := f.run(t, "", "status", "7")

	if o.code != ExitOK || !strings.Contains(o.stdout, "Status:") || !strings.Contains(o.stdout, "pending") {
		t.Fatalf("pending: exit %d stdout %s", o.code, o.stdout)
	}

	f.statuses = []string{"rejected"}
	f.patch = map[string]any{"rejection_reason": "no", "reviewed_at": "2026-11-01T10:05:00Z", "reviewed_by": 5, "review_channel": "web"}

	if o = f.run(t, "", "status", "7"); o.code != ExitRejected || !strings.Contains(o.stdout, "Rejection:") {
		t.Fatalf("rejected: exit %d stdout %s", o.code, o.stdout)
	}

	f.statuses = []string{"failed"}

	if o = f.run(t, "", "status", "7"); o.code != ExitFailed {
		t.Fatalf("failed: exit %d", o.code)
	}

	f.statuses = []string{"completed"}
	f.completed()
	o = f.run(t, "", "status", "--json", "7")

	var got map[string]any
	if err := json.Unmarshal([]byte(o.stdout), &got); err != nil || got["status"] != "completed" || o.code != ExitOK {
		t.Fatalf("json: exit %d err %v stdout %s", o.code, err, o.stdout)
	}
}

func TestStatusRejectsBadIDs(t *testing.T) {
	f := newFakeServer(t)

	for _, args := range [][]string{{"status"}, {"status", "abc"}, {"status", "0"}, {"status", "1", "2"}} {
		if o := f.run(t, "", args...); o.code != ExitError {
			t.Errorf("%v: exit %d", args, o.code)
		}
	}
}

func TestStatusNotFound(t *testing.T) {
	f := newFakeServer(t)

	o := f.run(t, "", "status", "8")
	if o.code != ExitError || !strings.Contains(o.stderr, "404") {
		t.Fatalf("exit %d stderr %s", o.code, o.stderr)
	}
}

func TestResultsCSVAndJSON(t *testing.T) {
	f := newFakeServer(t)
	f.statuses = []string{"completed"}
	f.completed()

	o := f.run(t, "", "results", "7")
	if o.code != ExitOK || o.stdout != f.csv {
		t.Fatalf("csv: exit %d stdout %q stderr %s", o.code, o.stdout, o.stderr)
	}

	o = f.run(t, "", "results", "7", "--format", "json")
	if o.code != ExitOK {
		t.Fatalf("json: exit %d stderr %s", o.code, o.stderr)
	}

	var rows []map[string]any
	if err := json.Unmarshal([]byte(o.stdout), &rows); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, o.stdout)
	}

	if len(rows) != 2 || rows[0]["name"] != "ada" || rows[1]["id"] != float64(2) {
		t.Fatalf("rows = %v", rows)
	}
}

func TestResultsOutputFileIsPrivateAndTruncationWarns(t *testing.T) {
	f := newFakeServer(t)
	f.statuses = []string{"completed"}
	f.completed()
	f.truncated = true
	path := filepath.Join(t.TempDir(), "out.csv")

	o := f.run(t, "", "results", "7", "--output", path)
	if o.code != ExitOK || o.stdout != "" || !strings.Contains(o.stderr, "cut at the server's row limit") {
		t.Fatalf("exit %d stdout %q stderr %s", o.code, o.stdout, o.stderr)
	}

	got, err := os.ReadFile(path)
	if err != nil || string(got) != f.csv {
		t.Fatalf("file = %q, %v", got, err)
	}

	if runtime.GOOS != "windows" {
		if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
			t.Fatalf("mode = %v", st.Mode().Perm())
		}
	}
}

func TestResultsNotAvailable(t *testing.T) {
	f := newFakeServer(t) // the fake answers 404 for unknown paths; ask for another id

	o := f.run(t, "", "results", "99")
	if o.code != ExitError {
		t.Fatalf("exit %d", o.code)
	}
}

func TestSubmitWaitJSONToFile(t *testing.T) {
	f := newFakeServer(t)
	f.statuses = []string{"completed"}
	f.completed()
	path := filepath.Join(t.TempDir(), "r.json")

	o := f.run(t, "", "submit", "--conn", "3", "--file", writeSQL(t, "select 1"), "--reason", "r",
		"--wait", "--poll-interval", "5ms", "--format", "json", "--output", path)
	if o.code != ExitOK || o.stdout != "" {
		t.Fatalf("exit %d stdout %q stderr %s", o.code, o.stdout, o.stderr)
	}

	raw, _ := os.ReadFile(path)

	var rows []map[string]any
	if err := json.Unmarshal(raw, &rows); err != nil || len(rows) != 2 {
		t.Fatalf("file = %s (%v)", raw, err)
	}
}

func TestWriteJSONRows(t *testing.T) {
	var out bytes.Buffer

	err := writeJSONRows(&out, strings.NewReader("[1,\"a\\\"b\",null,12345678901234567890]\n[2,\"c\",true,1.50]\n"), []string{"id", "na\"me", "flag", "big"})
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{`"big":12345678901234567890`, `"na\"me":"a\"b"`, `"big":1.50`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %s:\n%s", want, out.String())
		}
	}

	var parsed []map[string]any
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil || len(parsed) != 2 {
		t.Fatalf("not valid JSON: %v\n%s", err, out.String())
	}

	out.Reset()

	if err := writeJSONRows(&out, strings.NewReader(""), nil); err != nil || strings.TrimSpace(out.String()) != "[\n]" {
		t.Fatalf("empty result: %v %q", err, out.String())
	}

	if err := writeJSONRows(&out, strings.NewReader("[1,2]\n"), []string{"only"}); err == nil {
		t.Fatal("a row wider than the columns was accepted")
	}

	if err := writeJSONRows(&out, strings.NewReader("{oops"), []string{"a"}); err == nil {
		t.Fatal("garbage was accepted")
	}
}

func TestVersionAndHelp(t *testing.T) {
	o := runApp(context.Background(), nil, "", "version")
	if o.code != ExitOK || !strings.HasPrefix(o.stdout, "qp 1.2.3 (commit abc123, built 2026-11-01)") {
		t.Fatalf("version: %d %q", o.code, o.stdout)
	}

	for _, args := range [][]string{{"help"}, {"submit", "-h"}, {"status", "-h"}, {"results", "-h"}} {
		if o = runApp(context.Background(), nil, "", args...); o.code != ExitOK {
			t.Errorf("%v: exit %d", args, o.code)
		}
	}

	if o = runApp(context.Background(), nil, "", "submit", "-h"); !strings.Contains(o.stderr, "--conn") {
		t.Errorf("submit -h does not list its flags: %s", o.stderr)
	}
}

func TestInterruptWhileFilingExitsWith130AndWarns(t *testing.T) {
	f := newFakeServer(t)
	f.hangOnSubmit = true

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(80*time.Millisecond, cancel)

	o := f.runCtx(t, ctx, "", "submit", "--conn", "3", "--file", writeSQL(t, "select 1"), "--reason", "r")

	if o.code != ExitInterrupted || !strings.Contains(o.stderr, "may have received it") {
		t.Fatalf("exit %d stderr %s", o.code, o.stderr)
	}
}

func TestDoubleDashEndsFlagParsing(t *testing.T) {
	f := newFakeServer(t)

	// "--json" after "--" is a (bad) positional argument, not the flag.
	if o := f.run(t, "", "status", "--", "7", "--json"); o.code != ExitError || !strings.Contains(o.stderr, "exactly one request id") {
		t.Fatalf("exit %d stderr %s", o.code, o.stderr)
	}

	// Flags before "--" still work, and the id after it is read.
	if o := f.run(t, "", "status", "--json", "--", "7"); o.code != ExitOK || !strings.Contains(o.stdout, `"status"`) {
		t.Fatalf("exit %d stdout %s stderr %s", o.code, o.stdout, o.stderr)
	}

	// "--" as the value of a flag is that value, not a terminator.
	o := f.run(t, "", "submit", "--conn", "3", "--file", writeSQL(t, "select 1"), "--reason", "--")
	if o.code != ExitOK || f.submits[len(f.submits)-1]["reason"] != "--" {
		t.Fatalf("exit %d stderr %s submits %v", o.code, o.stderr, f.submits)
	}
}

func TestOutputFileIsTightenedWhenItExists(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX modes")
	}

	f := newFakeServer(t)
	f.statuses = []string{"completed"}
	f.completed()
	path := filepath.Join(t.TempDir(), "out.csv")

	if err := os.WriteFile(path, []byte("old contents that are longer than the new ones........................."), 0o644); err != nil { //nolint:gosec
		t.Fatal(err)
	}

	if o := f.run(t, "", "results", "7", "--output", path); o.code != ExitOK {
		t.Fatalf("exit %d stderr %s", o.code, o.stderr)
	}

	st, _ := os.Stat(path)
	got, _ := os.ReadFile(path)

	if st.Mode().Perm() != 0o600 || string(got) != f.csv {
		t.Fatalf("mode %v contents %q", st.Mode().Perm(), got)
	}
}
