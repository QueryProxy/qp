package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"

	"github.com/QueryProxy/qp/internal/client"
)

func (a *App) results(ctx context.Context, args []string) error {
	var (
		conn   connFlags
		format string
		output string
	)

	fs := a.newFlagSet("results", "results <request-id> [--format csv|json] [--output <file>]")
	conn.register(fs)
	fs.StringVar(&format, "format", formatCSV, "output format: csv or json")
	fs.StringVar(&output, "output", "", "write the result to this file instead of stdout")

	pos, err := parse(fs, args)
	if err != nil {
		return a.helpOr(fs, err)
	}

	id, err := requestID(pos)
	if err != nil {
		return err
	}

	if err := checkFormat(format); err != nil {
		return err
	}

	c, err := a.newClient(&conn)
	if err != nil {
		return err
	}

	var columns []string

	if format == formatJSON {
		// The rows carry no names; the request does.
		req, err := c.Get(ctx, id)
		if err != nil {
			return err
		}

		if req.Result.Columns != nil {
			columns = *req.Result.Columns
		}
	}

	return a.writeResult(ctx, c, id, format, output, columns)
}

// writeResult downloads the stored result and writes it in the chosen format.
func (a *App) writeResult(ctx context.Context, c *client.Client, id int, format, output string, columns []string) error {
	accept := "text/csv"
	if format == formatJSON {
		accept = "application/x-ndjson"
	}

	res, err := c.Result(ctx, id, accept)
	if err != nil {
		return err
	}
	defer func() { _ = res.Close() }()

	if format == formatJSON && columns == nil && res.RowCount > 0 {
		return fmt.Errorf("the column names of request #%d are not available, so the result cannot be written as JSON; use --format csv", id)
	}

	w, closeOut, err := a.openOutput(output)
	if err != nil {
		return err
	}

	var writeErr error

	switch format {
	case formatJSON:
		writeErr = writeJSONRows(w, res.Body, columns)
	default:
		_, writeErr = io.Copy(w, res.Body)
	}

	closeErr := closeOut()

	if writeErr == nil {
		writeErr = closeErr
	}

	if writeErr != nil {
		if output != "" && output != "-" {
			_ = os.Remove(output)
		}

		return fmt.Errorf("could not write the result of request #%d: %w", id, writeErr)
	}

	if res.Truncated {
		a.logf("qp: warning: the result was cut at the server's row limit (%d rows kept)", res.RowCount)
	}

	return nil
}

func requestID(pos []string) (int, error) {
	if len(pos) != 1 {
		return 0, usageError{"expected exactly one request id"}
	}

	id, err := strconv.Atoi(pos[0])
	if err != nil || id < 1 {
		return 0, usageError{fmt.Sprintf("%q is not a request id (a positive number)", pos[0])}
	}

	return id, nil
}

// helpOr turns the flag package's -h into a printed usage and a clean exit.
func (a *App) helpOr(fs *flag.FlagSet, err error) error {
	if errors.Is(err, flag.ErrHelp) {
		fs.Usage()
	}

	return err
}
