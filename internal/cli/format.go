package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode"
)

const (
	formatCSV  = "csv"
	formatJSON = "json"
)

func checkFormat(format string) error {
	switch format {
	case formatCSV, formatJSON:
		return nil
	default:
		return usageError{fmt.Sprintf("unknown --format %q (use csv or json)", format)}
	}
}

// openOutput returns the writer for --output. "" and "-" mean stdout. A file
// is created with mode 0600: results can hold data the reader is allowed to
// see but nobody else on the machine is.
func (a *App) openOutput(path string) (w io.Writer, closeFn func() error, err error) {
	if path == "" || path == "-" {
		return a.Stdout, func() error { return nil }, nil
	}

	// The path is the user's own --output value.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec
	if err != nil {
		return nil, nil, fmt.Errorf("cannot write %s: %w", path, err)
	}

	// O_CREATE only sets the mode of a file it creates; tighten one that exists.
	if st, err := f.Stat(); err == nil && st.Mode().IsRegular() {
		_ = f.Chmod(0o600)
	}

	return f, f.Close, nil
}

// writeJSONRows converts the server's NDJSON stream (one JSON array per row,
// values in column order) into a single JSON array of objects keyed by column
// name. Rows are streamed, so memory stays flat for large results, and values
// are copied verbatim so numbers keep their exact text.
func writeJSONRows(dst io.Writer, src io.Reader, columns []string) error {
	out := &stickyWriter{w: bufio.NewWriter(dst)}

	keys := make([][]byte, len(columns))
	for i, c := range columns {
		k, err := json.Marshal(c)
		if err != nil {
			return err
		}

		keys[i] = k
	}

	out.write("[")

	dec := json.NewDecoder(src)

	for n := 0; ; n++ {
		var row []json.RawMessage

		if err := dec.Decode(&row); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}

			return fmt.Errorf("the stored result is not valid NDJSON: %w", err)
		}

		if len(row) != len(columns) {
			return fmt.Errorf("row %d has %d values but the result has %d columns", n+1, len(row), len(columns))
		}

		if n > 0 {
			out.write(",")
		}

		out.write("\n  {")

		for i, v := range row {
			if i > 0 {
				out.write(",")
			}

			out.write(string(keys[i]), ":", string(v))
		}

		out.write("}")
	}

	out.write("\n]\n")

	return out.flush()
}

// stickyWriter remembers the first write error so the code above can stay
// linear and check once at the end.
type stickyWriter struct {
	w   *bufio.Writer
	err error
}

func (s *stickyWriter) write(parts ...string) {
	for _, p := range parts {
		if s.err == nil {
			_, s.err = s.w.WriteString(p)
		}
	}
}

func (s *stickyWriter) flush() error {
	if s.err != nil {
		return s.err
	}

	return s.w.Flush()
}

// wordsOrDash is a small helper for status output.
func wordsOrDash(s *string) string {
	if s == nil || strings.TrimSpace(*s) == "" {
		return "-"
	}

	return *s
}

// oneLine keeps server text in one table cell: tabs and line breaks would
// break the alignment, and other control characters could rewrite the
// terminal.
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}

		return r
	}, s)
}
