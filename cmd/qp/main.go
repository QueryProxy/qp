// Command qp submits QueryProxy requests, follows them and fetches their
// results through the REST API (ADR-030).
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/QueryProxy/qp/internal/cli"
)

// Set by goreleaser through -ldflags.
var (
	version = "dev"
	commit  = ""
	date    = ""
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)

	app := &cli.App{
		Stdin:  os.Stdin,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
		Getenv: os.Getenv,
		Build:  cli.Build{Version: version, Commit: commit, Date: date},
	}

	code := app.Run(ctx, os.Args[1:])

	stop()
	os.Exit(code)
}
