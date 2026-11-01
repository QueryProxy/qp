package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"text/tabwriter"
	"time"

	"github.com/QueryProxy/qp/internal/api"
)

func (a *App) status(ctx context.Context, args []string) error {
	var (
		conn   connFlags
		asJSON bool
	)

	fs := a.newFlagSet("status", "status <request-id> [--json]")
	conn.register(fs)
	fs.BoolVar(&asJSON, "json", false, "print the request as JSON")

	pos, err := parse(fs, args)
	if err != nil {
		return a.helpOr(fs, err)
	}

	id, err := requestID(pos)
	if err != nil {
		return err
	}

	c, err := a.newClient(&conn)
	if err != nil {
		return err
	}

	req, err := c.Get(ctx, id)
	if err != nil {
		return err
	}

	if asJSON {
		enc := json.NewEncoder(a.Stdout)
		enc.SetIndent("", "  ")

		if err := enc.Encode(req); err != nil {
			return err
		}
	} else {
		a.printRequest(req)
	}

	// Same codes as `submit --wait`, so a script can branch on a finished request.
	if code := exitCodeFor(req.Status); code != ExitOK {
		return &exitError{code: code}
	}

	return nil
}

func (a *App) printRequest(r *api.QueryRequest) {
	tw := tabwriter.NewWriter(a.Stdout, 0, 0, 2, ' ', 0)
	row := func(k, v string) { fmt.Fprintf(tw, "%s:\t%s\n", k, v) }

	row("Request", "#"+fmt.Sprint(r.Id))
	row("Status", string(r.Status))
	row("Type", string(r.Type))
	row("Connection", fmt.Sprint(r.ConnectionId))
	row("Title", wordsOrDash(r.Title))
	row("Note", wordsOrDash(r.Note))
	row("Requested", r.CreatedAt.Format(time.RFC3339)+" by user "+fmt.Sprint(r.RequestedBy))

	if r.ReviewedAt != nil {
		by, via := "-", wordsOrDash(r.ReviewChannel)
		if r.ReviewedBy != nil {
			by = fmt.Sprint(*r.ReviewedBy)
		}

		row("Reviewed", r.ReviewedAt.Format(time.RFC3339)+" by user "+by+" via "+via)
	}

	if r.RejectionReason != nil {
		row("Rejection", *r.RejectionReason)
	}

	if r.ErrorMessage != nil {
		row("Error", *r.ErrorMessage)
	}

	if r.ExecutedAt != nil {
		row("Executed", r.ExecutedAt.Format(time.RFC3339))
	}

	if r.DurationMs != nil {
		row("Duration", fmt.Sprintf("%d ms", *r.DurationMs))
	}

	if r.AffectedRows != nil {
		row("Affected", fmt.Sprint(*r.AffectedRows))
	}

	if r.Result.Available {
		rows := "-"
		if r.Result.RowCount != nil {
			rows = fmt.Sprint(*r.Result.RowCount)
		}

		if r.Result.Truncated != nil && *r.Result.Truncated {
			rows += " (truncated)"
		}

		row("Result", rows+" rows; fetch with: qp results "+fmt.Sprint(r.Id))
	}

	row("Web", r.WebUrl)

	_ = tw.Flush()
}
