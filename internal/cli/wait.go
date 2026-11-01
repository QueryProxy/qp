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
	case api.Completed, api.Rejected, api.Failed, api.Cancelled:
		return true
	default:
		return false
	}
}

// exitCodeFor maps a terminal status to the CLI's exit code.
func exitCodeFor(s api.QueryRequestStatus) int {
	switch s {
	case api.Rejected:
		return ExitRejected
	case api.Failed, api.Cancelled:
		return ExitFailed
	default:
		return ExitOK
	}
}

// waitTerminal polls the request until it reaches a terminal status. timeout
// of zero waits for as long as it takes. The request is never cancelled here:
// a timeout or an interrupt only stops the waiting.
func (a *App) waitTerminal(ctx context.Context, c *client.Client, id int, timeout, interval time.Duration) (*api.QueryRequest, error) {
	waitCtx := ctx

	if timeout > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	var (
		last     api.QueryRequestStatus
		failures int
	)

	for {
		req, err := c.Get(waitCtx, id)
		pause := interval

		switch {
		case err == nil:
			failures = 0

			if req.Status != last {
				a.logf("request #%d: %s", id, req.Status)
				last = req.Status
			}

			if isTerminal(req.Status) {
				return req, nil
			}
		case waitCtx.Err() != nil:
			return nil, a.stoppedWaiting(ctx, waitCtx, id)
		default:
			var apiErr *client.APIError
			if errors.As(err, &apiErr) {
				if !apiErr.Transient() {
					return nil, err
				}

				if apiErr.RetryAfter > 0 {
					pause = apiErr.RetryAfter
				}
			}

			failures++
			if failures >= maxPollFailures {
				return nil, fmt.Errorf("giving up after %d failed attempts to read request #%d: %w", failures, id, err)
			}

			a.logf("qp: could not read request #%d (%v); retrying", id, err)
		}

		select {
		case <-waitCtx.Done():
			return nil, a.stoppedWaiting(ctx, waitCtx, id)
		case <-time.After(pause):
		}
	}
}

// stoppedWaiting names why waiting ended: the user interrupted it, or the
// timeout ran out.
func (a *App) stoppedWaiting(parent, waitCtx context.Context, id int) error {
	if parent.Err() != nil {
		a.logf("qp: interrupted; request #%d is still on the server - follow it with: qp status %d", id, id)

		return &exitError{code: ExitInterrupted}
	}

	return fail(ExitTimeout, "timed out waiting for request #%d; it is still on the server - follow it with: qp status %d", id, id)
}
