package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/QueryProxy/qp/internal/client"
)

// connFlags are the flags every command that talks to the server shares.
type connFlags struct {
	url   string
	token string
}

func (f *connFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&f.url, "url", "", "base URL of the QueryProxy installation (default $QP_URL)")
	fs.StringVar(&f.token, "token", "", "personal access token (default $QP_TOKEN; prefer the environment variable)")
}

// newFlagSet builds a flag set that reports problems through errors rather
// than printing and exiting.
func (a *App) newFlagSet(name, synopsis string) *flag.FlagSet {
	fs := flag.NewFlagSet("qp "+name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {
		out := a.Stderr
		fmt.Fprintf(out, "Usage: qp %s\n\nFlags:\n", synopsis)
		fs.SetOutput(out)
		fs.PrintDefaults()
		fs.SetOutput(io.Discard)
	}

	return fs
}

// parse reads flags that may appear before or after the positional arguments
// (the standard library stops at the first positional one).
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string

	for {
		before := args

		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, err
			}

			return nil, usageError{err.Error()}
		}

		args = fs.Args()

		// "--" ends flag parsing: whatever follows is positional, even "--json".
		if consumed := before[:len(before)-len(args)]; endedByDoubleDash(fs, consumed) {
			return append(positional, args...), nil
		}

		if len(args) == 0 {
			return positional, nil
		}

		positional = append(positional, args[0])
		args = args[1:]
	}
}

// client resolves the URL and token (flag first, then environment) and builds
// the API client.
func (a *App) newClient(f *connFlags) (*client.Client, error) {
	rawURL := firstNonEmpty(f.url, a.Getenv("QP_URL"))
	token := firstNonEmpty(f.token, a.Getenv("QP_TOKEN"))

	if rawURL == "" {
		return nil, usageError{"no server URL: set QP_URL or pass --url"}
	}

	if token == "" {
		return nil, usageError{"no token: set QP_TOKEN or pass --token"}
	}

	a.secret = token

	base, err := normalizeURL(rawURL)
	if err != nil {
		return nil, usageError{err.Error()}
	}

	if base.Scheme == "http" && !isLoopback(base.Hostname()) {
		a.logf("qp: warning: %s is not HTTPS; the token travels unencrypted", base.Host)
	}

	hc := a.HTTPClient
	if hc == nil {
		hc = defaultHTTPClient()
	}

	return client.New(base.String(), token, "qp/"+a.versionString(), hc)
}

// normalizeURL accepts the installation's base URL and rejects anything that
// could leak the token or point somewhere unexpected.
func normalizeURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return nil, errors.New("the server URL is not a valid absolute URL (for example https://queryproxy.example.com)")
	}

	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, errors.New("the server URL must start with https:// (or http://)")
	}

	if u.User != nil {
		return nil, errors.New("the server URL must not contain credentials; use QP_TOKEN")
	}

	u.RawQuery, u.Fragment = "", ""
	u.Path = strings.TrimRight(u.Path, "/")

	return u, nil
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}

	ip := net.ParseIP(host)

	return ip != nil && ip.IsLoopback()
}

func defaultHTTPClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 60 * time.Second

	return &http.Client{Transport: tr, CheckRedirect: client.NoRedirect}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}

	return ""
}

// endedByDoubleDash reports whether the arguments the flag package consumed end
// in a "--" terminator, as opposed to a "--" that is the value of a flag.
func endedByDoubleDash(fs *flag.FlagSet, consumed []string) bool {
	n := len(consumed)
	if n == 0 || consumed[n-1] != "--" {
		return false
	}

	if n >= 2 {
		prev := consumed[n-2]
		if strings.HasPrefix(prev, "-") && !strings.Contains(prev, "=") {
			if f := fs.Lookup(strings.TrimLeft(prev, "-")); f != nil {
				if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); !ok || !bf.IsBoolFlag() {
					return false // "--reason --": the "--" is the flag's value
				}
			}
		}
	}

	return true
}
