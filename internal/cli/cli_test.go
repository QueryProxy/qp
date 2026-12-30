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

// fakeMigrations scripts the migration side of QueryProxy: project 1
// "Billing" with the target "app-db" (connection 3) and run 5.
type fakeMigrations struct {
	srv *httptest.Server

	mu       sync.Mutex
	statuses []string // answered by successive GET /migration-runs/5, the last one repeats
	polls    int
	steps    []map[string]any
	run      map[string]any // fields merged into the run JSON
	state    string         // of the target
	reason   string         // why it is locked; "failed" when empty

	lockAfterRun bool // the target locks once the run was read
	failAfterRun bool // the target cannot be read once the run was
	noPending    bool
	activeRun    any
	projects     []map[string]any
	creates      []map[string]any
	calls        []string

	targetStatus int // overrides the answer of GET target when set
	createStatus int
	createBody   string
	getFailures  int
}

func newFakeMigrations(t *testing.T) *fakeMigrations {
	t.Helper()

	f := &fakeMigrations{
		statuses:     []string{"pending"},
		state:        "ready",
		createStatus: http.StatusCreated,
		projects:     []map[string]any{{"id": 1, "team_id": 1, "name": "Billing", "description": nil, "created_at": "2026-11-01T10:00:00Z", "web_url": "https://qp.example/migrations/1"}},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)

	return f
}

func (f *fakeMigrations) targetJSON() map[string]any {
	t := map[string]any{
		"project_id": 1, "connection_id": 3, "connection_name": "app-db", "driver": "pgsql", "state": f.state,
		"active_run_id": f.activeRun, "locked_reason": nil, "locked_at": nil, "locked_step": nil,
		"applied": []map[string]any{{"migration_id": 11, "sequence": 1, "title": "create invoices", "run_id": 4, "status": "applied", "applied_at": "2026-11-01T09:00:00Z"}},
		"pending": []map[string]any{{"migration_id": 12, "sequence": 2, "title": "add\tdue date", "tx_mode": "transactional"}},
	}
	if f.noPending {
		t["pending"] = []any{}
	}

	if f.state == "locked" {
		t["locked_reason"] = "failed"
		if f.reason != "" {
			t["locked_reason"] = f.reason
		}

		t["locked_at"] = "2026-11-01T11:00:00Z"
		t["locked_step"] = map[string]any{"run_id": 4, "migration_id": 12, "sequence": 2, "status": "not_applied", "error_message": "column \"x\"\ndoes not exist"}
	}

	return t
}

func (f *fakeMigrations) runJSON(status string) map[string]any {
	r := map[string]any{
		"id": 5, "project_id": 1, "connection_id": 3, "kind": "apply", "status": status, "from_sequence": 2, "to_sequence": 3,
		"retry_of_run_id": nil, "requested_by": 9, "note": nil, "created_at": "2026-11-01T10:00:00Z",
		"reviewed_by": nil, "reviewed_at": nil, "review_channel": nil, "rejection_reason": nil,
		"stop_requested_at": nil, "stop_mode": nil, "started_at": nil, "finished_at": nil,
		"migrations": []any{}, "steps": []any{}, "web_url": "https://qp.example/migration-runs/5",
	}
	if f.steps != nil {
		r["steps"] = f.steps
	}

	for k, v := range f.run {
		r[k] = v
	}

	return r
}

func migrationStep(sequence int, status string, message any) map[string]any {
	return map[string]any{
		"migration_id": 10 + sequence, "sequence": sequence, "status": status, "error_message": message,
		"started_at": nil, "finished_at": nil, "rolled_back_at": nil,
	}
}

func (f *fakeMigrations) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	w.Header().Set("Content-Type", "application/json")

	data := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	refuse := func(code int, body string) {
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}

	switch r.Method + " " + r.URL.Path {
	case "GET /api/v1/migration-projects":
		data(f.projects)
	case "GET /api/v1/migration-projects/1":
		p := map[string]any{}
		for k, v := range f.projects[0] {
			p[k] = v
		}

		p["migrations"] = []any{}
		p["targets"] = []map[string]any{{"connection_id": 3, "connection_name": "app-db", "driver": "pgsql", "state": f.state, "active_run_id": nil, "locked_reason": nil, "locked_at": nil}}
		data(p)
	case "GET /api/v1/migration-projects/1/targets/3":
		if f.failAfterRun && f.polls > 0 {
			refuse(http.StatusInternalServerError, `{"message":"boom"}`)

			return
		}

		if f.targetStatus != 0 {
			refuse(f.targetStatus, `{"message":"Invalid ability provided."}`)

			return
		}

		if f.lockAfterRun && f.polls > 0 {
			f.state = "locked"
		}

		data(f.targetJSON())
	case "POST /api/v1/migration-projects/1/targets/3/runs":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.creates = append(f.creates, body)

		if f.createBody != "" {
			refuse(f.createStatus, f.createBody)

			return
		}

		w.WriteHeader(f.createStatus)
		data(f.runJSON("pending"))
	case "GET /api/v1/migration-runs/5":
		f.polls++

		if f.polls <= f.getFailures {
			refuse(http.StatusServiceUnavailable, `{"message":"try later"}`)

			return
		}

		i := min(f.polls-f.getFailures, len(f.statuses)) - 1
		data(f.runJSON(f.statuses[i]))
	default:
		refuse(http.StatusNotFound, `{"message":"not found"}`)
	}
}

func (f *fakeMigrations) env() map[string]string {
	return map[string]string{"QP_URL": f.srv.URL, "QP_TOKEN": testToken}
}

func (f *fakeMigrations) exec(args ...string) outcome {
	return runApp(context.Background(), f.env(), "", args...)
}

func (f *fakeMigrations) apply(args ...string) outcome {
	return f.exec(append([]string{"migrate", "apply", "--project", "1", "--conn", "3"}, args...)...)
}

func (f *fakeMigrations) applyAndWait() outcome {
	return f.apply("--wait", "--poll-interval", "2ms")
}

func (o outcome) expect(t *testing.T, code int, stderr ...string) {
	t.Helper()

	if o.code != code {
		t.Fatalf("exit %d, want %d; stdout %q stderr %s", o.code, code, o.stdout, o.stderr)
	}

	for _, want := range stderr {
		if !strings.Contains(o.stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, o.stderr)
		}
	}
}

func TestMigrateStatusByName(t *testing.T) {
	f := newFakeMigrations(t)

	o := f.exec("migrate", "status", "--project", "billing", "--conn", "app-db")
	o.expect(t, ExitOK)

	for _, want := range []string{"app-db (#3, pgsql)", "ready", "Applied migrations", "create invoices", "Pending migrations", "add due date", "transactional"} {
		if !strings.Contains(o.stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, o.stdout)
		}
	}

	o.noToken(t)
}

func TestMigrateStatusLockedExitsThree(t *testing.T) {
	f := newFakeMigrations(t)
	f.state = "locked"

	o := f.exec("migrate", "status", "--project", "1", "--conn", "3")
	o.expect(t, ExitFailed)

	for _, want := range []string{"locked (failed) since 2026-11-01T11:00:00Z", `migration 2 of run #4 is not_applied: column "x" does not exist`} {
		if !strings.Contains(o.stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, o.stdout)
		}
	}

	if len(f.calls) != 1 {
		t.Errorf("numeric ids needed a lookup: %v", f.calls)
	}
}

func TestMigrateStatusJSON(t *testing.T) {
	f := newFakeMigrations(t)

	o := f.exec("migrate", "status", "--project", "1", "--conn", "3", "--json")
	o.expect(t, ExitOK)

	var got map[string]any
	if err := json.Unmarshal([]byte(o.stdout), &got); err != nil || got["state"] != "ready" {
		t.Fatalf("err %v stdout %s", err, o.stdout)
	}
}

func TestMigrateNameResolutionErrors(t *testing.T) {
	f := newFakeMigrations(t)

	f.exec("migrate", "status", "--project", "nope", "--conn", "3").expect(t, ExitError, "Billing=1")
	f.exec("migrate", "status", "--project", "1", "--conn", "nope").expect(t, ExitError, "app-db=3")
	f.exec("migrate", "status", "--project", "0", "--conn", "3").expect(t, ExitError, "not a migration project id")

	f.projects = append(f.projects, map[string]any{"id": 2, "team_id": 2, "name": "Billing", "description": nil, "created_at": "2026-11-01T10:00:00Z", "web_url": "x"})
	f.exec("migrate", "status", "--project", "Billing", "--conn", "3").expect(t, ExitError, "pass the id")

	f.exec("migrate", "status", "--project", "9", "--conn", "3").expect(t, ExitError, "404", "migration management is off")
}

func TestMigrateApplyWithoutWaitPrintsOnlyTheRunID(t *testing.T) {
	f := newFakeMigrations(t)

	o := f.apply("--to", "3", "--reason", "release 42")
	o.expect(t, ExitOK, "run #5 filed", "qp migrate status --project 1 --conn 3")

	if o.stdout != "5\n" {
		t.Fatalf("stdout = %q", o.stdout)
	}

	body := f.creates[0]
	if body["kind"] != "apply" || body["through_sequence"] != float64(3) || body["reason"] != "release 42" {
		t.Fatalf("body = %v", body)
	}

	// A token that may only request runs must be enough.
	if len(f.calls) != 1 {
		t.Fatalf("calls = %v", f.calls)
	}

	f.apply().expect(t, ExitOK)

	if body = f.creates[1]; len(body) != 1 {
		t.Fatalf("unset flags were sent: %v", body)
	}
}

func TestMigrateApplyWaitSucceeded(t *testing.T) {
	f := newFakeMigrations(t)
	f.statuses = []string{"pending", "queued", "running", "succeeded"}
	f.getFailures = 2

	o := f.applyAndWait()
	o.expect(t, ExitOK, "run #5: queued", "run #5: running", "run #5 succeeded: migrations 2-3 applied")

	if o.stdout != "" {
		t.Fatalf("stdout = %q", o.stdout)
	}

	o.noToken(t)
}

func TestMigrateApplyWaitOutcomes(t *testing.T) {
	cases := map[string]struct {
		statuses []string
		steps    []map[string]any
		run      map[string]any
		locks    bool
		code     int
		stderr   []string
	}{
		"rejected": {
			statuses: []string{"pending", "rejected"}, run: map[string]any{"rejection_reason": "not on a Friday"},
			code: ExitRejected, stderr: []string{"run #5 was rejected: not on a Friday"},
		},
		"failed and locked": {
			statuses: []string{"running", "failed"}, locks: true,
			steps:  []map[string]any{migrationStep(2, "partial", "duplicate key"), migrationStep(3, "pending", nil)},
			code:   ExitFailed,
			stderr: []string{"run #5 failed", "migration 2 is partial: duplicate key", "locked (failed) until a dba resolves it", "/migration-runs/5"},
		},
		"unknown while still running": {
			statuses: []string{"running"}, steps: []map[string]any{migrationStep(2, "unknown", nil)}, locks: true,
			code: ExitFailed, stderr: []string{"unknown outcome", "migration 2 is unknown", "locked"},
		},
		"stopped": {
			statuses: []string{"stopped"}, steps: []map[string]any{migrationStep(2, "applied", nil), migrationStep(3, "pending", nil)},
			code: ExitFailed, stderr: []string{"run #5 stopped"},
		},
		"cancelled": {statuses: []string{"cancelled"}, code: ExitFailed, stderr: []string{"run #5 cancelled"}},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakeMigrations(t)
			f.statuses, f.steps, f.run = tc.statuses, tc.steps, tc.run
			f.lockAfterRun = tc.locks

			o := f.applyAndWait()
			o.expect(t, tc.code, tc.stderr...)

			if name == "stopped" && strings.Contains(o.stderr, "locked") {
				t.Errorf("a clean stop was reported as a lock: %s", o.stderr)
			}
		})
	}
}

func TestMigrateApplyWaitTimeoutAndInterrupt(t *testing.T) {
	f := newFakeMigrations(t) // stays pending

	f.apply("--wait", "--timeout", "80ms", "--poll-interval", "10ms").
		expect(t, ExitTimeout, "timed out waiting for run #5", "qp migrate status --project 1 --conn 3")

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(60*time.Millisecond, cancel)

	runApp(ctx, f.env(), "", "migrate", "apply", "--project", "1", "--conn", "3", "--wait", "--poll-interval", "10ms").
		expect(t, ExitInterrupted, "interrupted; run #5 is still on the server")
}

const (
	refusedTarget   = `{"message":"This target cannot take a new run.","errors":{"target":["This target cannot take a new run."]}}`
	refusedEmpty    = `{"message":"Nothing is pending on this target.","errors":{"migration":["Nothing is pending on this target."]}}`
	refusedSequence = `{"message":"Choose the number of a pending migration.","errors":{"sequence":["Choose the number of a pending migration."]}}`
)

// refusing is a fake whose POST is refused with body.
func refusing(t *testing.T, body string) *fakeMigrations {
	t.Helper()

	f := newFakeMigrations(t)
	f.createStatus, f.createBody, f.noPending = http.StatusUnprocessableEntity, body, true

	return f
}

func TestMigrateApplyWithNothingPendingExitsZero(t *testing.T) {
	cases := map[string][]string{
		"no wait":            {},
		"wait":               {"--wait"},
		"--to already there": {"--to", "1"},
	}

	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			o := refusing(t, refusedEmpty).apply(args...)
			o.expect(t, ExitOK, "nothing to apply")

			if o.stdout != "" || strings.Contains(o.stderr, "422") {
				t.Fatalf("stdout %q stderr %s", o.stdout, o.stderr)
			}
		})
	}
}

func TestMigrateApplyOtherRefusalsExitOne(t *testing.T) {
	cases := map[string]struct {
		body   string
		setup  func(f *fakeMigrations)
		args   []string
		stderr []string
	}{
		"open run":         {body: refusedTarget, setup: func(f *fakeMigrations) { f.activeRun = 8 }, stderr: []string{"cannot take a new run"}},
		"target, now free": {body: refusedTarget, stderr: []string{"cannot take a new run"}},
		"bad sequence":     {body: refusedSequence, setup: func(f *fakeMigrations) { f.noPending = false }, args: []string{"--to", "9"}, stderr: []string{"Choose the number"}},
		"--to never was":   {body: refusedEmpty, args: []string{"--to", "9"}, stderr: []string{"Nothing is pending"}},
		"still pending":    {body: refusedEmpty, setup: func(f *fakeMigrations) { f.noPending = false }, stderr: []string{"Nothing is pending"}},
		"now held":         {body: refusedEmpty, setup: func(f *fakeMigrations) { f.activeRun = 8 }, stderr: []string{"Nothing is pending"}},
		"no read scope":    {body: refusedEmpty, setup: func(f *fakeMigrations) { f.targetStatus = http.StatusForbidden }, stderr: []string{"needs migrations:read", "403", "Nothing is pending"}},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := refusing(t, tc.body)
			if tc.setup != nil {
				tc.setup(f)
			}

			o := f.apply(tc.args...)
			o.expect(t, ExitError, append(tc.stderr, "422")...)

			if strings.Contains(o.stderr, "nothing to apply") {
				t.Errorf("reported as nothing to apply:\n%s", o.stderr)
			}
		})
	}
}

// A lock is a failure of the pipeline, with or without --wait, and comes before
// having nothing to apply.
func TestMigrateApplyLockedTargetExitsThree(t *testing.T) {
	cases := map[string]struct {
		body    string
		pending bool
	}{
		"pending":         {body: refusedTarget, pending: true},
		"nothing pending": {body: refusedTarget},
		"locked since":    {body: refusedEmpty},
	}

	for name, tc := range cases {
		for _, args := range [][]string{{}, {"--wait"}} {
			t.Run(name+strings.Join(args, ""), func(t *testing.T) {
				f := refusing(t, tc.body)
				f.state, f.noPending = "locked", !tc.pending

				o := f.apply(args...)
				o.expect(t, ExitFailed, "422", "the target is locked", "qp migrate status --project 1 --conn 3")

				if strings.Contains(o.stderr, "nothing to apply") {
					t.Errorf("reported as nothing to apply:\n%s", o.stderr)
				}
			})
		}
	}
}

func TestMigrateApplyWaitUnreadableTargetClaimsNoLock(t *testing.T) {
	f := newFakeMigrations(t)
	f.statuses = []string{"failed"}
	f.steps = []map[string]any{migrationStep(2, "not_applied", "syntax\nerror\x1b[2J")}
	f.failAfterRun = true

	o := f.applyAndWait()
	o.expect(t, ExitFailed, "migration 2 is not_applied: syntax error [2J\n", "could not read whether the target is locked")

	if strings.Contains(o.stderr, "target is locked until") {
		t.Errorf("a lock was claimed:\n%s", o.stderr)
	}
}

func TestMigrateApplyWaitWithoutReadScopeRequestsNothing(t *testing.T) {
	f := newFakeMigrations(t)
	f.targetStatus = http.StatusForbidden

	f.applyAndWait().expect(t, ExitError, "migrations:read", "no run was requested", "403")

	if len(f.creates) != 0 {
		t.Fatalf("an unfollowable run was requested: %v", f.creates)
	}
}

func TestMigrateApplyWaitReadsLargeRuns(t *testing.T) {
	f := newFakeMigrations(t)
	f.statuses = []string{"succeeded"}
	f.run = map[string]any{"note": strings.Repeat("x", 9<<20)} // scripts make runs outgrow other answers

	f.applyAndWait().expect(t, ExitOK)
}

func TestMigrateUsageErrors(t *testing.T) {
	f := newFakeMigrations(t)
	base := []string{"migrate", "apply", "--project", "1", "--conn", "3"}
	with := func(extra ...string) []string { return append(append([]string{}, base...), extra...) }

	cases := map[string][]string{
		"no subcommand":      {"migrate"},
		"unknown subcommand": {"migrate", "rollback"},
		"no project":         {"migrate", "status", "--conn", "3"},
		"no conn":            {"migrate", "apply", "--project", "1"},
		"stray argument":     {"migrate", "status", "x", "--project", "1", "--conn", "3"},
		"to zero":            with("--to", "0"),
		"to text":            with("--to", "last"),
		"long reason":        with("--reason", strings.Repeat("r", maxReasonChars+1)),
		"timeout no wait":    with("--timeout", "1m"),
		"interval no wait":   with("--poll-interval", "1s"),
		"zero interval":      with("--wait", "--poll-interval", "0s"),
		"negative timeout":   with("--wait", "--timeout", "-1s"),
	}

	for name, args := range cases {
		t.Run(name, func(t *testing.T) { f.exec(args...).expect(t, ExitError) })
	}

	if len(f.calls) != 0 {
		t.Fatalf("a usage error reached the server: %v", f.calls)
	}

	for _, args := range [][]string{{"migrate", "-h"}, {"migrate", "status", "-h"}, {"migrate", "apply", "-h"}} {
		f.exec(args...).expect(t, ExitOK)
	}
}

// The server leaves a not_applied step behind a clean stop and still returns
// the target to ready: the step alone says nothing about a lock.
func TestMigrateApplyWaitCleanStopDoesNotReportALock(t *testing.T) {
	f := newFakeMigrations(t)
	f.statuses = []string{"running", "stopped"}
	f.steps = []map[string]any{migrationStep(2, "not_applied", "it was rolled back and the target is unchanged.")}

	o := f.applyAndWait()
	o.expect(t, ExitFailed, "run #5 stopped", "migration 2 is not_applied")

	if strings.Contains(o.stderr, "locked") {
		t.Errorf("a lock was reported on a ready target:\n%s", o.stderr)
	}
}

// A worker that died after the commit leaves an applied step, a failed run and
// a locked target.
func TestMigrateApplyWaitReportsALockWithoutAFailedStep(t *testing.T) {
	f := newFakeMigrations(t)
	f.statuses = []string{"failed"}
	f.steps = []map[string]any{migrationStep(2, "applied", nil), migrationStep(3, "pending", nil)}
	f.run = map[string]any{}
	f.lockAfterRun, f.reason = true, "interrupted"

	f.applyAndWait().expect(t, ExitFailed, "run #5 failed", "the target is locked (interrupted)", "/migration-runs/5")
}
