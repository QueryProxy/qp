package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/QueryProxy/qp/internal/api"
	"github.com/QueryProxy/qp/internal/client"
)

const (
	maxSQLChars    = 65535 // SubmitRequest.sql maxLength in the OpenAPI document
	maxReasonChars = 1000
	maxTitleChars  = 150
)

func (a *App) submit(ctx context.Context, args []string) error {
	var (
		conn     connFlags
		ref      string
		file     string
		reason   string
		title    string
		wait     bool
		timeout  time.Duration
		interval time.Duration
		format   string
		output   string
	)

	fs := a.newFlagSet("submit", "submit --conn <id|name> --file <sql-file|-> --reason <text> [--wait] [--timeout 30m]")
	conn.register(fs)
	fs.StringVar(&ref, "conn", "", "connection id, or its exact name")
	fs.StringVar(&file, "file", "", "file with the SQL to run, or - for stdin")
	fs.StringVar(&reason, "reason", "", "why the statement is needed (shown to the approver)")
	fs.StringVar(&title, "title", "", "short title for the request (optional)")
	fs.BoolVar(&wait, "wait", false, "wait for the approval and the run, then print the result")
	fs.DurationVar(&timeout, "timeout", 30*time.Minute, "with --wait: give up after this long (0 waits forever)")
	fs.DurationVar(&interval, "poll-interval", 3*time.Second, "with --wait: how often to ask the server")
	fs.StringVar(&format, "format", formatCSV, "with --wait: result format, csv or json")
	fs.StringVar(&output, "output", "", "with --wait: write the result to this file instead of stdout")

	pos, err := parse(fs, args)
	if err != nil {
		return a.helpOr(fs, err)
	}

	if len(pos) > 0 {
		return usageError{fmt.Sprintf("unexpected argument %q", pos[0])}
	}

	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })

	if err := validateSubmitFlags(ref, file, reason, title, wait, set, timeout, interval, format); err != nil {
		return err
	}

	sql, err := a.readSQL(file)
	if err != nil {
		return err
	}

	c, err := a.newClient(&conn)
	if err != nil {
		return err
	}

	connID, err := resolveConnection(ctx, c, ref)
	if err != nil {
		return err
	}

	body := api.SubmitRequest{ConnectionId: connID, Sql: sql, Reason: &reason}
	if title != "" {
		body.Title = &title
	}

	req, err := c.Submit(ctx, body)
	if err != nil {
		if ctx.Err() != nil {
			a.logf("qp: interrupted while filing the request; the server may have received it - check your requests in the web UI")
		}

		return err
	}

	a.logf("request #%d filed on connection %d (%s)", req.Id, req.ConnectionId, req.Status)
	a.logf("web: %s", req.WebUrl)

	if !wait {
		// stdout carries just the id, so `id=$(qp submit ...)` works.
		fmt.Fprintln(a.Stdout, req.Id)
		a.logf("follow it with: qp status %d", req.Id)

		return nil
	}

	final, err := a.waitTerminal(ctx, c, req.Id, timeout, interval)
	if err != nil {
		return err
	}

	return a.finish(ctx, c, final, format, output)
}

// finish reports a terminal request and, for a completed one, prints the result.
func (a *App) finish(ctx context.Context, c *client.Client, r *api.QueryRequest, format, output string) error {
	switch r.Status {
	case api.QueryRequestStatusCompleted:
		if r.Result.Available {
			var columns []string
			if r.Result.Columns != nil {
				columns = *r.Result.Columns
			}

			return a.writeResult(ctx, c, r.Id, format, output, columns)
		}

		if r.AffectedRows != nil {
			a.logf("request #%d completed: %d rows affected", r.Id, *r.AffectedRows)
		} else {
			a.logf("request #%d completed", r.Id)
		}

		return nil
	case api.QueryRequestStatusRejected:
		reason := "no reason given"
		if r.RejectionReason != nil && *r.RejectionReason != "" {
			reason = *r.RejectionReason
		}

		return fail(ExitRejected, "request #%d was rejected: %s", r.Id, reason)
	case api.QueryRequestStatusFailed:
		msg := "no error message"
		if r.ErrorMessage != nil && *r.ErrorMessage != "" {
			msg = *r.ErrorMessage
		}

		return fail(ExitFailed, "request #%d failed: %s", r.Id, msg)
	default:
		return fail(ExitFailed, "request #%d was %s", r.Id, r.Status)
	}
}

func validateSubmitFlags(ref, file, reason, title string, wait bool, set map[string]bool, timeout, interval time.Duration, format string) error {
	switch {
	case strings.TrimSpace(ref) == "":
		return usageError{"--conn is required"}
	case file == "":
		return usageError{"--file is required (use - for stdin)"}
	case strings.TrimSpace(reason) == "":
		return usageError{"--reason is required"}
	case utf8.RuneCountInString(reason) > maxReasonChars:
		return usageError{fmt.Sprintf("--reason is longer than %d characters", maxReasonChars)}
	case utf8.RuneCountInString(title) > maxTitleChars:
		return usageError{fmt.Sprintf("--title is longer than %d characters", maxTitleChars)}
	case timeout < 0:
		return usageError{"--timeout must not be negative"}
	case interval <= 0:
		return usageError{"--poll-interval must be positive"}
	}

	if !wait {
		for _, name := range []string{"timeout", "poll-interval", "format", "output"} {
			if set[name] {
				return usageError{fmt.Sprintf("--%s only makes sense with --wait", name)}
			}
		}
	}

	return checkFormat(format)
}

// readSQL reads the statement from a file or, for "-", from stdin.
func (a *App) readSQL(path string) (string, error) {
	var (
		raw []byte
		err error
	)

	// One byte past the limit is enough to know the file is too large;
	// four bytes per character covers the longest UTF-8 sequence.
	limit := int64(maxSQLChars*4 + 1)

	if path == "-" {
		raw, err = io.ReadAll(io.LimitReader(a.Stdin, limit))
	} else {
		var f *os.File

		f, err = os.Open(path) //nolint:gosec // the path is the user's own --file value
		if err != nil {
			return "", fmt.Errorf("cannot read %s: %w", path, err)
		}
		defer func() { _ = f.Close() }()

		raw, err = io.ReadAll(io.LimitReader(f, limit))
	}

	if err != nil {
		return "", fmt.Errorf("cannot read the SQL: %w", err)
	}

	if !utf8.Valid(raw) {
		return "", fmt.Errorf("%s is not valid UTF-8 text", path)
	}

	sql := string(raw)

	switch n := utf8.RuneCountInString(sql); {
	case strings.TrimSpace(sql) == "":
		return "", fmt.Errorf("%s holds no SQL", path)
	case n > maxSQLChars:
		return "", fmt.Errorf("the SQL is longer than the %d characters the API accepts", maxSQLChars)
	}

	return sql, nil
}

// resolveConnection turns --conn into a connection id. A number is taken as
// the id; anything else is matched against the names the token can see.
func resolveConnection(ctx context.Context, c *client.Client, ref string) (int, error) {
	ref = strings.TrimSpace(ref)

	if id, err := strconv.Atoi(ref); err == nil {
		if id < 1 {
			return 0, usageError{fmt.Sprintf("%q is not a connection id", ref)}
		}

		return id, nil
	}

	conns, err := c.ListConnections(ctx)
	if err != nil {
		return 0, fmt.Errorf("cannot look up the connection %q: %w", ref, err)
	}

	var exact []api.Connection

	for _, cn := range conns {
		if cn.Name == ref {
			exact = append(exact, cn)
		}
	}

	if len(exact) == 0 {
		for _, cn := range conns {
			if strings.EqualFold(cn.Name, ref) {
				exact = append(exact, cn)
			}
		}
	}

	switch len(exact) {
	case 1:
		return exact[0].Id, nil
	case 0:
		return 0, fmt.Errorf("no connection named %q is visible to this token (available: %s)", ref, describeConnections(conns))
	default:
		return 0, fmt.Errorf("%d connections are named %q; pass the id instead (%s)", len(exact), ref, describeConnections(exact))
	}
}

func describeConnections(conns []api.Connection) string {
	if len(conns) == 0 {
		return "none"
	}

	const show = 20

	parts := make([]string, 0, show)

	for i, cn := range conns {
		if i == show {
			parts = append(parts, fmt.Sprintf("... %d more", len(conns)-show))

			break
		}

		parts = append(parts, fmt.Sprintf("%s=%d", cn.Name, cn.Id))
	}

	return strings.Join(parts, ", ")
}
