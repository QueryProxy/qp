# qp

`qp` is the command-line client for [QueryProxy](https://queryproxy.com). It
files a query request through the REST API, waits for it to be approved and
run, and downloads the result - from a terminal or a CI pipeline, as one static
binary with no runtime to install.

`qp` can do only what the API allows. It cannot approve a request, and in
particular it cannot approve its owner's own request or override anything:
nothing runs until a reviewer approves it, exactly as for a request filed in
the web UI.

## Install

Download the archive for your platform from the
[releases page](https://github.com/QueryProxy/qp/releases) (Linux, macOS and
Windows, amd64 and arm64), and put `qp` on your `PATH`.

Verify the download. The checksum file is signed keylessly with
[cosign](https://github.com/sigstore/cosign) by this repository's release
workflow:

```sh
cosign verify-blob \
  --bundle checksums.txt.sigstore.json \
  --certificate-identity-regexp '^https://github.com/QueryProxy/qp/\.github/workflows/release\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  checksums.txt
sha256sum --ignore-missing -c checksums.txt
```

From source (Go 1.26 or newer): `go install github.com/QueryProxy/qp/cmd/qp@latest`.

## Authenticate

Create a personal access token in the QueryProxy web UI (Profile). A token has
scopes and an expiry; give it only what the pipeline needs:

| To use | The token needs |
| --- | --- |
| `qp submit` | `requests:submit` (also covers looking up a connection by name) |
| `qp submit --wait` | additionally `requests:read`, and `results:read` for the result |
| `qp status` | `requests:read` |
| `qp results` | `results:read`, plus `requests:read` for `--format json` |

```sh
export QP_URL=https://queryproxy.example.com
export QP_TOKEN='12|qp_...'
```

`--url` and `--token` override the environment. Prefer the environment: a flag
value shows up in the process list. `qp` never prints the token, and scrubs it
from error messages. A plain `http://` URL works (it is warned about unless it
points at the local machine) but sends the token unencrypted. `qp` does not
follow redirects: set `QP_URL` to the final address.

## Commands

### `qp submit`

```sh
qp submit --conn <id|name> --file report.sql --reason "monthly report" [--wait] [--timeout 30m]
```

| Flag | Meaning |
| --- | --- |
| `--conn` | Connection id, or its exact name (a number is always taken as an id) |
| `--file` | File with the SQL; `-` reads stdin |
| `--reason` | Why the statement is needed; shown to the approver |
| `--title` | Short title (optional) |
| `--wait` | Wait for the approval and the run, then print the result |
| `--timeout` | With `--wait`: give up after this long. Default `30m`; `0` waits forever |
| `--poll-interval` | With `--wait`: how often to ask the server. Default `3s` |
| `--format`, `--output` | With `--wait`: as for `qp results` |

Progress goes to stderr. Without `--wait`, stdout carries only the request id,
so `id=$(qp submit ...)` works. With `--wait`, stdout carries only the result.
A timeout or Ctrl-C stops the waiting; it does not cancel the request, which
stays on the server (`qp status <id>` follows it).

### `qp status <id>`

Prints the request (`--json` for the JSON form). It exits with the same codes
as `qp submit --wait` for a finished request.

### `qp results <id>`

Downloads the stored result of a completed request, already masked by the
connection's masking rules.

- `--format csv` (default): as the server sends it.
- `--format json`: one array of objects keyed by column name, streamed. Values
  keep their exact text; duplicate column names give duplicate keys.
- `--output <file>`: write to a file (mode `0600`, also when the file already exists) instead of stdout.

If the server cut the result at its row ceiling, `qp` says so on stderr.

### `qp version`

## Exit codes

| Code | Meaning |
| --- | --- |
| 0 | Completed successfully |
| 1 | Usage, configuration, network or API error (bad token, unknown connection, SQL refused by the guard, ...) |
| 2 | The request was rejected |
| 3 | The request failed to run, or was cancelled |
| 4 | `--timeout` elapsed before the request finished |
| 130 | Interrupted |

## In a pipeline

```yaml
- run: qp submit --conn prod-reporting --file sql/report.sql --reason "nightly report $GITHUB_RUN_ID" --wait --timeout 2h --output report.csv
  env:
    QP_URL: ${{ vars.QP_URL }}
    QP_TOKEN: ${{ secrets.QP_TOKEN }}
```

## Development

```sh
go test -race ./...
go vet ./...
golangci-lint run
go generate ./...       # regenerate internal/api/client.gen.go
goreleaser release --snapshot --clean   # build every release target locally
```

`api/openapi.yaml` is a verbatim copy of `docs/openapi.yaml` from the
QueryProxy server. To follow a new server release, replace it and run
`go generate ./...` (the code generator is pinned in `go.mod`); CI fails when
the checked-in client is stale. The server repository's `cli-e2e` workflow runs
this client against a live server.

## License

AGPL-3.0-only, like QueryProxy - see [LICENSE](LICENSE).
