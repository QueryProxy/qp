// Package client wraps the generated API client with the behaviour the CLI
// needs: bearer authentication, typed errors and streamed result downloads.
package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/QueryProxy/qp/internal/api"
)

// maxBodyBytes bounds how much of a JSON answer is read into memory.
const maxBodyBytes = 8 << 20

// maxRunBytes is the bound for a migration run: its answer carries the scripts
// it covers, up to 1 MiB each, as written and redacted.
const maxRunBytes = 128 << 20

// callTimeout bounds one JSON call; result downloads are bounded by the
// caller's context instead because their size is not known.
const callTimeout = 30 * time.Second

// Client talks to one QueryProxy installation with one token.
type Client struct {
	api   *api.Client
	token string
}

// New builds a client for the installation at baseURL. The token is sent as a
// bearer token and is never part of an error message.
func New(baseURL, token, userAgent string, hc *http.Client) (*Client, error) {
	if hc == nil {
		hc = http.DefaultClient
	}

	editor := func(_ context.Context, req *http.Request) error {
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("User-Agent", userAgent)

		return nil
	}

	raw, err := api.NewClient(baseURL, api.WithHTTPClient(hc), api.WithRequestEditorFn(editor))
	if err != nil {
		return nil, err
	}

	return &Client{api: raw, token: token}, nil
}

// APIError is an answer the server gave with a non-success status.
type APIError struct {
	StatusCode  int
	Message     string
	Violations  []string
	Fields      map[string][]string
	OverrideURL string
	RetryAfter  time.Duration
}

func (e *APIError) Error() string {
	var b strings.Builder

	fmt.Fprintf(&b, "server answered %d", e.StatusCode)

	if e.Message != "" {
		b.WriteString(": " + e.Message)
	}

	for _, v := range e.Violations {
		b.WriteString("\n  - " + v)
	}

	for field, msgs := range e.Fields {
		for _, m := range msgs {
			fmt.Fprintf(&b, "\n  - %s: %s", field, m)
		}
	}

	if e.OverrideURL != "" {
		b.WriteString("\n  approve it in the web UI: " + e.OverrideURL)
	}

	return b.String()
}

// Transient reports whether retrying the same call later can succeed.
func (e *APIError) Transient() bool {
	return e.StatusCode == http.StatusTooManyRequests || e.StatusCode >= 500
}

type errorBody struct {
	Message     string              `json:"message"`
	Errors      map[string][]string `json:"errors"`
	Violations  []string            `json:"violations"`
	OverrideURL string              `json:"override_url"`
}

func apiError(resp *http.Response) *APIError {
	e := &APIError{StatusCode: resp.StatusCode}

	if secs, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && secs > 0 {
		e.RetryAfter = time.Duration(secs) * time.Second
	}

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))

	var body errorBody
	if json.Unmarshal(raw, &body) == nil {
		e.Message, e.Fields, e.Violations, e.OverrideURL = body.Message, body.Errors, body.Violations, body.OverrideURL
	}

	if e.Message == "" {
		e.Message = http.StatusText(resp.StatusCode)
	}

	return e
}

// do runs a JSON call and decodes the success body into out.
func (c *Client) do(ctx context.Context, call func(context.Context) (*http.Response, error), wantStatus int, out any) error {
	return c.doLimit(ctx, call, wantStatus, maxBodyBytes, out)
}

// doLimit is do with its own bound on the size of the success body.
func (c *Client) doLimit(ctx context.Context, call func(context.Context) (*http.Response, error), wantStatus int, limit int64, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()

	resp, err := call(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != wantStatus {
		return apiError(resp)
	}

	if err := json.NewDecoder(io.LimitReader(resp.Body, limit)).Decode(out); err != nil {
		return fmt.Errorf("the server's answer is not valid JSON: %w", err)
	}

	return nil
}

// ListConnections returns the connections the token's owner can use.
func (c *Client) ListConnections(ctx context.Context) ([]api.Connection, error) {
	var out struct {
		Data []api.Connection `json:"data"`
	}

	err := c.do(ctx, func(ctx context.Context) (*http.Response, error) {
		return c.api.ListConnections(ctx)
	}, http.StatusOK, &out)

	return out.Data, err
}

// Submit files a request for approval.
func (c *Client) Submit(ctx context.Context, body api.SubmitRequest) (*api.QueryRequest, error) {
	var out api.QueryRequestEnvelope

	err := c.do(ctx, func(ctx context.Context) (*http.Response, error) {
		return c.api.SubmitRequest(ctx, body)
	}, http.StatusCreated, &out)
	if err != nil {
		return nil, err
	}

	return &out.Data, nil
}

// Get reads a request.
func (c *Client) Get(ctx context.Context, id int) (*api.QueryRequest, error) {
	var out api.QueryRequestEnvelope

	err := c.do(ctx, func(ctx context.Context) (*http.Response, error) {
		return c.api.GetRequest(ctx, id)
	}, http.StatusOK, &out)
	if err != nil {
		return nil, err
	}

	return &out.Data, nil
}

// ListMigrationProjects returns the migration projects the token's owner can see.
func (c *Client) ListMigrationProjects(ctx context.Context) ([]api.MigrationProject, error) {
	var out struct {
		Data []api.MigrationProject `json:"data"`
	}

	err := c.do(ctx, func(ctx context.Context) (*http.Response, error) {
		return c.api.ListMigrationProjects(ctx)
	}, http.StatusOK, &out)

	return out.Data, err
}

// GetMigrationProject reads a project with its targets and migrations.
func (c *Client) GetMigrationProject(ctx context.Context, projectID int) (*api.MigrationProjectDetail, error) {
	var out api.MigrationProjectEnvelope

	err := c.do(ctx, func(ctx context.Context) (*http.Response, error) {
		return c.api.GetMigrationProject(ctx, projectID)
	}, http.StatusOK, &out)
	if err != nil {
		return nil, err
	}

	return &out.Data, nil
}

// GetMigrationTarget reads the state and ledger of one target of a project.
func (c *Client) GetMigrationTarget(ctx context.Context, projectID, connectionID int) (*api.MigrationTargetStatus, error) {
	var out api.MigrationTargetEnvelope

	err := c.do(ctx, func(ctx context.Context) (*http.Response, error) {
		return c.api.GetMigrationTarget(ctx, projectID, connectionID)
	}, http.StatusOK, &out)
	if err != nil {
		return nil, err
	}

	return &out.Data, nil
}

// CreateMigrationRun requests a run on a target; it waits for approval.
func (c *Client) CreateMigrationRun(ctx context.Context, projectID, connectionID int, body api.CreateMigrationRun) (*api.MigrationRun, error) {
	var out api.MigrationRunEnvelope

	err := c.doLimit(ctx, func(ctx context.Context) (*http.Response, error) {
		return c.api.CreateMigrationRun(ctx, projectID, connectionID, body)
	}, http.StatusCreated, maxRunBytes, &out)
	if err != nil {
		return nil, err
	}

	return &out.Data, nil
}

// GetMigrationRun reads a run.
func (c *Client) GetMigrationRun(ctx context.Context, id int) (*api.MigrationRun, error) {
	var out api.MigrationRunEnvelope

	err := c.doLimit(ctx, func(ctx context.Context) (*http.Response, error) {
		return c.api.GetMigrationRun(ctx, id)
	}, http.StatusOK, maxRunBytes, &out)
	if err != nil {
		return nil, err
	}

	return &out.Data, nil
}

// Result is a stored result being streamed from the server. Close it.
type Result struct {
	Body        io.ReadCloser
	ContentType string
	RowCount    int
	Truncated   bool
}

// Close releases the connection.
func (r *Result) Close() error { return r.Body.Close() }

// Result opens the stored result of a completed request. accept is
// "text/csv" or "application/x-ndjson".
func (c *Client) Result(ctx context.Context, id int, accept string) (*Result, error) {
	editor := func(_ context.Context, req *http.Request) error {
		req.Header.Set("Accept", accept)

		return nil
	}

	resp, err := c.api.GetRequestResult(ctx, id, editor)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != http.StatusOK {
		defer func() { _ = resp.Body.Close() }()

		return nil, apiError(resp)
	}

	res := &Result{Body: resp.Body, ContentType: resp.Header.Get("Content-Type")}
	res.RowCount, _ = strconv.Atoi(resp.Header.Get("X-QueryProxy-Row-Count"))
	res.Truncated = resp.Header.Get("X-QueryProxy-Truncated") == "true"

	return res, nil
}

// ErrRedirect is returned by CheckRedirect: a redirected POST would silently
// turn into a GET, so the CLI asks for the final URL instead.
var ErrRedirect = errors.New("the server redirected the call; set the URL to the address it redirects to")

// NoRedirect is an http.Client.CheckRedirect that refuses every redirect.
func NoRedirect(req *http.Request, _ []*http.Request) error {
	return fmt.Errorf("%w (%s)", ErrRedirect, sanitizeURL(req.URL))
}

func sanitizeURL(u *url.URL) string {
	c := *u
	c.User, c.RawQuery = nil, ""

	return c.String()
}
