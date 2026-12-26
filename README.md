# qp

`qp` is the command-line client for [QueryProxy](https://queryproxy.com). It
files a query request through the REST API, waits for it to be approved and
run, and downloads the result - from a terminal or a CI pipeline, as one static
binary with no runtime to install. It also requests migration runs and shows the
state of a migration target.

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
| `qp migrate status` | `migrations:read` |
| `qp migrate apply` | `migrations:apply`, plus `migrations:read` for names and to tell a locked target (`3`) or nothing pending (`0`) from other refusals |
| `qp migrate apply --wait` | `migrations:apply` and `migrations:read` |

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

### `qp migrate status`

```sh
qp migrate status --project <id|name> --conn <id|name> [--json]
```

Shows what is applied to one target of a migration project, what is pending
there, the open run and, for a locked target, the migration that locked it. It
is read from QueryProxy's records; the target database is not contacted. It
exits `3` when the target is locked, so a pipeline stops there.

The migration commands need QueryProxy 0.5.0 or later with migration management
enabled on the server (`QUERYPROXY_MIGRATIONS_ENABLED`).

### `qp migrate apply`

```sh
qp migrate apply --project <id|name> --conn <id|name> [--to N] [--reason "release 42"] [--wait] [--timeout 30m]
```

| Flag | Meaning |
| --- | --- |
| `--project` | Migration project id, or its exact name |
| `--conn` | Connection id of the target, or its exact name |
| `--to` | Number of the last pending migration to apply. Default: every pending one |
| `--reason` | Why the run is needed; shown to the approver (optional) |
| `--wait` | Wait for the approval and the run |
| `--timeout` | With `--wait`: give up after this long. Default `30m`; `0` waits forever |
| `--poll-interval` | With `--wait`: how often to ask the server. Default `10s` |

`apply` requests a run; nothing runs until a reviewer approves it, and `qp`
cannot approve it. Without `--wait`, stdout carries only the run id. With
`--wait`, progress goes to stderr and the exit code tells the outcome: `0` every
migration of the run was applied, `2` rejected, `3` failed, stopped, cancelled
or left with an `unknown` outcome. A failed migration locks the target until a
dba resolves it in the web UI; a locked target takes no run, and `apply` exits
`3` there with or without `--wait`, also when nothing is pending.

When nothing is pending, `apply` prints `nothing to apply` to stderr and exits
`0` without opening a run, so a deploy that ships no migration goes on; stdout
stays empty, so there is no run id to capture. With `--to N`, `N` must then be
an applied migration. A run the server refuses for any other reason - another
open run, a `--to` that names no pending migration - exits `1`. `qp` reads the
target to tell these cases apart, so a token without `migrations:read` gets the
server's refusal (`1`) for all of them.

A target holds one open run at a time. A timeout or Ctrl-C only stops the
waiting: the run stays on the server and keeps the target until it is approved,
rejected or cancelled in the web UI.

Migrations are written, published and rolled back in the web UI; `qp` does not
do any of that.

### `qp version`

## Exit codes

| Code | Meaning |
| --- | --- |
| 0 | Completed successfully, or there was nothing to apply |
| 1 | Usage, configuration, network or API error (bad token, unknown connection, SQL refused by the guard, migration run refused, ...) |
| 2 | The request or migration run was rejected |
| 3 | The request or run failed, was stopped or cancelled, or the migration target is locked |
| 4 | `--timeout` elapsed before the request or run finished |
| 130 | Interrupted |

## In a pipeline

```yaml
- run: qp submit --conn prod-reporting --file sql/report.sql --reason "nightly report $GITHUB_RUN_ID" --wait --timeout 2h --output report.csv
  env:
    QP_URL: ${{ vars.QP_URL }}
    QP_TOKEN: ${{ secrets.QP_TOKEN }}
# Exits 0 when the deploy ships no migration.
- run: qp migrate apply --project billing --conn prod-billing --reason "deploy $GITHUB_SHA" --wait --timeout 2h
  env:
    QP_URL: ${{ vars.QP_URL }}
    QP_TOKEN: ${{ secrets.QP_MIGRATION_TOKEN }}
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
