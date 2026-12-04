# ollupi-sandbox-macos

Go runner using macOS Seatbelt. It exposes two deliberately different
interfaces to Ollupi:

- **Managed workspaces** give each Ollupi profile environment its own directory,
  file operations, sandboxed commands, optional terminals, and controlled GitHub
  checkouts.
- **Configured jobs** expose only the fixed commands named in `runner.json` and
  read-only files below one workspace root.

The same binary serves a loopback Desktop installation or an independent Mac
runner reached by a remote Ollupi server. Ollupi connects to the runner over
HTTP; it does not import this repository as a Go package.

## Local setup

Use a dedicated non-admin macOS account, Go 1.26+, and a disposable
workspace containing no credentials. Run `go build -o ollupi-sandbox-macos .`.
The runner and its `sandbox/` package build without an Ollupi checkout.
Save this example as `runner.json` and use actual absolute paths:

```json
{
  "workspace": "/Users/runner/work",
  "denyRead": ["/Users/runner/private"],
  "jobs": { "smoke": ["/bin/echo", "sandbox-ok"] }
}
```

Keep the settings file outside the workspace and make it private, for example
with `chmod 600 runner.json`. Commands use Ollupi's workspace-write mode with
networking disabled. `denyRead` adds paths that limited and full-access commands
must not read or write; limited commands also apply the sandbox's built-in
credential denials. This is not a general read allowlist: review other readable
locations and keep private data out of the service account.

Set `OLLUPI_SANDBOX_TOKEN` to a secret generated with `openssl rand -hex 32`.
Run `./ollupi-sandbox-macos runner.json`. The default listener is `127.0.0.1:59191`.
The token must be exactly 64 lowercase hexadecimal characters and is read from
the environment, not from the JSON file.

### `runner.json` reference

| Field | Required/default | Meaning |
| --- | --- | --- |
| `workspace` | Required | Existing absolute directory used by configured jobs and as the base for managed environments. It cannot be `/`, the service account's home, or an ancestor of that home. |
| `denyRead` | `[]` | Additional absolute paths withheld from commands, including commands allowed full access. |
| `jobs` | `{}` | Map from a lowercase name (`a-z`, digits, and dashes) to a fixed argv. The executable in argv position 0 must be absolute. |
| `host` | `127.0.0.1` | Exact address to bind. Any value other than `127.0.0.1` or `::1` requires `tls`. |
| `port` | `59191` | TCP port. Port `0` asks the OS for an ephemeral port and is mainly useful in tests. |
| `tls` | Unset | Object with absolute or working-directory-relative `cert` and `key` PEM paths. Required outside loopback. |
| `manageWorkspaces` | `false` | Enables `/v1/workspaces/*` and per-profile environment directories. |
| `allowTerminal` | `false` | Enables interactive login shells for managed workspaces. |
| `allowHostAccess` | `false` | Lets managed requests address allowed host paths and request full-access commands. `denyRead` still applies. |

The runner must start as a non-root user on macOS. It exits on an invalid
workspace, token, job, listener, or TLS configuration. It handles `SIGINT` and
`SIGTERM` with a four-second HTTP shutdown window.

## HTTP surface and health checks

Every route, including health, requires `Authorization: Bearer <token>`:

- `GET /health` checks that the HTTP server responds.
- `GET /v1/file?path=README.md` reads a workspace-relative UTF-8 file via
  a read-only Seatbelt subprocess. Files resolved outside the workspace are refused.
- `POST /v1/jobs/smoke` runs the job configured locally under that name.
  Request bodies cannot supply commands or arguments. Command output is
  bounded by Ollupi's output limit and the process group is stopped after 30 seconds
  or if the client disconnects.
- `/v1/workspaces/*` is the internal managed-workspace contract used by the
  matching Ollupi engine. It is enabled only by `manageWorkspaces`; it is not a
  stable hand-written REST API for other clients.

Use placeholders or shell variables so the token does not enter shell history:

```sh
curl --silent --show-error --output /dev/null --write-out '%{http_code}\n' \
  -H "Authorization: Bearer $OLLUPI_SANDBOX_TOKEN" \
  https://mac-mini.lan:59191/health
```

An authenticated health request returns `200`; a missing or incorrect token
returns `401`. The configured-jobs interface returns `404` for an unavailable
file or unknown operation, `409` while another configured job/file operation is
running, and `422` when a sandbox operation fails. Managed-workspace errors are
returned as structured `422` replies.

Before enabling LAN access, verify the configured isolation policy, including
denials against fixture files outside the workspace. For LAN operation set
`host` to the Mac's private IP and `tls` to an object containing `cert` and
`key` file paths. The certificate's SAN must match the hostname in Ollupi's
runner URL. Use a certificate authority trusted by the Ollupi host/container,
restrict the listener to the Ollupi host with a firewall, protect the private
key, and keep the endpoint off the public internet. Ollupi accepts plain HTTP
only for `127.0.0.1` or `::1` and does not follow redirects.

## NAS integration

Pass `OLLUPI_MAC_SANDBOX_URL` (for example `https://mac-mini.lan:59191`)
and `OLLUPI_MAC_SANDBOX_TOKEN` to `ollupi serve`. The token must match the
runner. Install the issuing CA in the Ollupi host/container if needed.

Ollupi resolves the Mac endpoint as follows:

1. When `OLLUPI_MAC_SANDBOX_URL` is set, that URL, token, and selected mode are
   used. By default the validated endpoint configuration replaces the `mac` row
   in `<Ollupi home>/data/deployment.sqlite`.
2. Set `OLLUPI_MAC_SANDBOX_EPHEMERAL=1` to use the explicit connection for only
   that process. Desktop uses this for its managed loopback runner.
3. When the URL is unset, Ollupi loads the saved `mac` row. Token or mode
   variables without an explicit URL do not partially override that row.

`deployment.sqlite` contains the endpoint token and therefore must remain a
regular file with mode `0600`; Ollupi also creates its data directory with mode
`0700`. Do not copy or publish the database as ordinary configuration.

For GitHub project workspaces, set `"manageWorkspaces": true` in the runner
configuration and `OLLUPI_MAC_SANDBOX_MODE=workspace` in the Ollupi container.
Choose **Mac Sandbox** when adding an Ollupi environment. The runner makes a
folder under `<workspace>/<profile>/<environment>` and checks out projects
beneath that environment's `repositories/<owner>/<repository>`. Only GitHub
HTTPS and SSH repository URLs are accepted. Set up non-interactive GitHub
access under the runner's macOS account for private repositories.

Managed commands use Seatbelt with networking disabled. The runner fetches
GitHub repositories through a dedicated checkout operation with prompts and
checkout hooks disabled. The managed API supports workspace files and commands.
The configured-jobs API continues to take a job name and use its configured
root. Closing or deleting an Ollupi environment closes its live sandbox but
does not delete the directory; workspace data remains for manual recovery or
cleanup.

For trusted deployments, `"allowTerminal": true` enables interactive login
shells through the same managed API. The shell runs with the service account's
permissions, subject to denied paths. `"allowHostAccess": true` permits
imported workspaces outside the managed environment directory, host filesystem
operations allowed by the sandbox, and commands that request full access.
Both options are off by default. Enable either only when holders of the runner
token can be trusted with the resulting host access.

If you offer both Mac and Cloudflare providers, set `--default-sandbox mac`
or `--default-sandbox cloudflare`. With exactly one external provider Ollupi
selects it automatically; with multiple providers startup fails until a valid
default is selected.

On macOS, `TEST_OLLUPI_PROVIDER=1 node smoke.mjs` builds and starts a temporary runner
and exercises both Go Providers, including the managed workspace terminal,
along with authentication, filesystem, loopback network denial, and cancellation checks. Node.js is
needed only for this test harness.

The Provider integration test uses the sibling `Ollupi` checkout. The
regular NAS build (`go build -tags sqlite_fts5 ./cmd/ollupi` in Ollupi)
does not need this repository or import its Go package. It connects over
HTTP. Desktop packages the same regular Ollupi binary and builds the
runner as a separate executable.

This repository does not publish a standalone installer or service definition.
Desktop builds and packages the runner with `scripts/build-engine.mjs` in the
sibling Desktop repository. A standalone deployment builds this repository
from source and supplies its own service manager; that manager must preserve
the JSON path, `OLLUPI_SANDBOX_TOKEN`, service-account home, Git/SSH agent
environment if used, and TLS files.

## Desktop local mode

Run `node scripts/build-engine.mjs` in the sibling Desktop checkout to
build both bundled executables. Use `OLLUPI_DIR` and
`OLLUPI_MAC_RUNNER_DIR` if the sources are in other directories.
**Start on this Mac** starts the runner on `127.0.0.1:59191`, verifies its
authenticated health endpoint, and starts Ollupi on `127.0.0.1:59188`.
Desktop connects only to Ollupi. Selecting a remote server stops the
local pair. An occupied port prevents startup.

Desktop configures the managed workspace API with a base directory of
`<Ollupi home>/users` to retain existing checkout paths. It enables terminal
and host workspace access on the loopback runner and denies access to the
Ollupi data directory.
Use a separate Electron user-data directory and an empty `OLLUPI_HOME`
to test a fresh install. Unpackaged development builds may override ports
with `OLLUPI_DEV_ENGINE_PORT` and `OLLUPI_DEV_SANDBOX_PORT`.
