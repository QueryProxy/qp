package cli

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/QueryProxy/qp/internal/api"
	"github.com/QueryProxy/qp/internal/client"
)

// maxPollFailures is how many transient errors in a row end a wait. One
// dropped connection must not fail a pipeline that waits for an approval.
const maxPollFailures = 5

// isTerminal reports whether a request will not change status any more.
func isTerminal(s api.QueryRequestStatus) bool {
	switch s {
	case api.QueryRequestStatusCompleted, api.QueryRequestStatusRejected,
		api.QueryRequestStatusFailed, api.QueryRequestStatusCancelled:
		return true
	default:
		return false
	}
}

// exitCodeFor maps a terminal status to the CLI's exit code.
func exitCodeFor(s api.QueryRequestStatus) int {
	switch s {
	case api.QueryRequestStatusRejected:
		return ExitRejected
	case api.QueryRequestStatusFailed, api.QueryRequestStatusCancelled:
		return ExitFailed
	default:
		return ExitOK
	}
}

// waitTerminal polls the request until it reaches a terminal status. timeout
// of zero waits for as long as it takes. The request is never cancelled here:
// a timeout or an interrupt only stops the waiting.
func (a *App) waitTerminal(ctx context.Context, c *client.Client, id int, timeout, interval time.Duration) (*api.QueryRequest, error) {
	var final *api.QueryRequest

	w := waiting{subject: fmt.Sprintf("request #%d", id), follow: fmt.Sprintf("qp status %d", id)}

	err := a.poll(ctx, w, timeout, interval, func(ctx context.Context) (string, bool, error) {
		req, err := c.Get(ctx, id)
		if err != nil {
			return "", false, err
		}

		final = req

		return string(req.Status), isTerminal(req.Status), nil
	})
	if err != nil {
		return nil, err
	}

	return final, nil
}

// waiting names what is being waited for, for the messages.
type waiting struct {
	subject string // "request #7"
	follow  string // the command that shows it later
}

// poll calls read until it reports that it is done, logging every change of
// status. Transient server errors are retried; any other error ends the wait.
func (a *App) poll(ctx context.Context, w waiting, timeout, interval time.Duration, read func(context.Context) (status string, done bool, err error)) error {
	waitCtx := ctx

	if timeout > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	var (
		last     string
		failures int
	)

	for {
		status, done, err := read(waitCtx)
		pause := interval

		switch {
		case err == nil:
			failures = 0

			if status != last {
				a.logf("%s: %s", w.subject, status)
				last = status
			}

			if done {
				return nil
			}
		case waitCtx.Err() != nil:
			return a.stoppedWaiting(ctx, w)
		default:
			var apiErr *client.APIError
			if errors.As(err, &apiErr) {
				if !apiErr.Transient() {
					return err
				}

				if apiErr.RetryAfter > 0 {
					pause = apiErr.RetryAfter
				}
			}

			failures++
			if failures >= maxPollFailures {
				return fmt.Errorf("giving up after %d failed attempts to read %s: %w", failures, w.subject, err)
			}

			a.logf("qp: could not read %s (%v); retrying", w.subject, err)
		}

		select {
		case <-waitCtx.Done():
			return a.stoppedWaiting(ctx, w)
		case <-time.After(pause):
		}
	}
}

// stoppedWaiting names why waiting ended: the user interrupted it, or the
// timeout ran out.
func (a *App) stoppedWaiting(parent context.Context, w waiting) error {
	if parent.Err() != nil {
		a.logf("qp: interrupted; %s is still on the server - follow it with: %s", w.subject, w.follow)

		return &exitError{code: ExitInterrupted}
	}

	return fail(ExitTimeout, "timed out waiting for %s; it is still on the server - follow it with: %s", w.subject, w.follow)
}
