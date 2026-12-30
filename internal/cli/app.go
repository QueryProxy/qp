// Package cli implements the qp commands. It is written against io.Writer and
// an environment lookup function rather than os.Stdout and os.Getenv so every
// command can be driven from a test.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Exit codes. They are part of the CLI's contract (see README.md) so that a
// pipeline can tell the outcomes of a request apart.
const (
	ExitOK          = 0   // completed successfully
	ExitError       = 1   // usage, configuration, network or API error
	ExitRejected    = 2   // the request was rejected
	ExitFailed      = 3   // the request failed to run, or was cancelled
	ExitTimeout     = 4   // --timeout elapsed before the request finished
	ExitInterrupted = 130 // interrupted by SIGINT/SIGTERM
)

// Build describes the running binary; main fills it from linker flags.
type Build struct {
	Version string
	Commit  string
	Date    string
}

// App holds what the commands need from the outside world.
type App struct {
	Stdin      io.Reader
	Stdout     io.Writer
	Stderr     io.Writer
	Getenv     func(string) string
	HTTPClient *http.Client // nil builds the default client
	Build      Build

	secret string // the token in use, kept only to scrub it from messages
}

// exitError carries the exit code a command wants. A nil err prints nothing.
type exitError struct {
	code int
	err  error
}

func (e *exitError) Error() string {
	if e.err == nil {
		return ""
	}

	return e.err.Error()
}

func (e *exitError) Unwrap() error { return e.err }

func fail(code int, format string, args ...any) error {
	return &exitError{code: code, err: fmt.Errorf(format, args...)}
}

// usageError is a mistake in the command line.
type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

const usageText = `qp - submit QueryProxy requests and migration runs from the terminal and follow them

Usage:
  qp submit --conn <id|name> --file <sql-file|-> --reason <text> [--wait] [--timeout 30m]
  qp status <request-id> [--json]
  qp results <request-id> [--format csv|json] [--output <file>]
  qp migrate status --project <id|name> --conn <id|name> [--json]
  qp migrate apply --project <id|name> --conn <id|name> [--to N] [--reason <text>] [--wait] [--timeout 30m]
  qp version

Authentication (all commands):
  QP_URL / --url      base URL of the QueryProxy installation
  QP_TOKEN / --token  personal access token (prefer the environment variable:
                      a flag value is visible in the process list)

Exit codes:
  0  completed successfully
  1  usage, configuration, network or API error
  2  the request or migration run was rejected
  3  it failed to run, was stopped or cancelled, or the migration target is locked
  4  --timeout elapsed before it finished
  130 interrupted

Run "qp <command> -h" for the flags of a command.
`

// Run executes one qp invocation and returns the process exit code.
func (a *App) Run(ctx context.Context, args []string) int {
	err := a.run(ctx, args)
	if err == nil {
		return ExitOK
	}

	var ee *exitError
	if errors.As(err, &ee) {
		a.printError(ee.err)

		return ee.code
	}

	if errors.Is(err, flag.ErrHelp) {
		return ExitOK
	}

	// Ctrl-C or SIGTERM in the middle of a call is an interruption, not an API error.
	if ctx.Err() != nil && errors.Is(err, context.Canceled) {
		a.logf("qp: interrupted")

		return ExitInterrupted
	}

	a.printError(err)

	var ue usageError
	if errors.As(err, &ue) {
		fmt.Fprintln(a.Stderr, `Run "qp -h" for usage.`)
	}

	return ExitError
}

func (a *App) run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		fmt.Fprint(a.Stderr, usageText)

		return &exitError{code: ExitError}
	}

	cmd, rest := args[0], args[1:]

	switch cmd {
	case "submit":
		return a.submit(ctx, rest)
	case "status":
		return a.status(ctx, rest)
	case "results":
		return a.results(ctx, rest)
	case "migrate":
		return a.migrate(ctx, rest)
	case "version", "--version", "-version":
		return a.version(rest)
	case "help", "-h", "--help", "-help":
		fmt.Fprint(a.Stdout, usageText)

		return nil
	default:
		return usageError{fmt.Sprintf("unknown command %q", cmd)}
	}
}

// printError writes the error to stderr. The token is scrubbed as a last line
// of defence: no code path puts it in a message, but a future one must not be
// able to leak it either.
func (a *App) printError(err error) {
	if err == nil {
		return
	}

	msg := err.Error()
	if tok := a.Getenv("QP_TOKEN"); tok != "" {
		msg = strings.ReplaceAll(msg, tok, "***")
	}

	if a.secret != "" {
		msg = strings.ReplaceAll(msg, a.secret, "***")
	}

	fmt.Fprintf(a.Stderr, "qp: %s\n", msg)
}

func (a *App) logf(format string, args ...any) {
	fmt.Fprintf(a.Stderr, format+"\n", args...)
}
