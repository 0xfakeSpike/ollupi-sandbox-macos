# ollupi-sandbox-macos

Go runner using macOS Seatbelt. Its workspace API serves both local and remote Ollupi servers. It also serves locally configured jobs.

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

Keep the settings file outside the workspace. Commands use Ollupi's
workspace-write mode with networking disabled. `denyRead` adds paths
the commands must not read. This is not a general read allowlist: review
other readable locations and keep private data out of the service account.

Set `OLLUPI_SANDBOX_TOKEN` to a secret generated with `openssl rand -hex 32`.
Run `./ollupi-sandbox-macos runner.json`. The default listener is `127.0.0.1:59191`.
All routes require `Authorization: Bearer <token>`:

- `GET /health` checks that the HTTP server responds.
- `GET /v1/file?path=README.md` reads a workspace-relative UTF-8 file via
  a read-only Seatbelt subprocess. Files resolved outside the workspace are refused.
- `POST /v1/jobs/smoke` runs the job configured locally under that name.
  Request bodies cannot supply commands or arguments. Command output is
  bounded by Ollupi's output limit and the process group is stopped after 30 seconds
  or if the client disconnects.

Before enabling LAN access, verify the configured isolation policy, including
denials against fixture files outside the workspace. For LAN operation set
`host` to the Mac's private IP and `tls` to an object containing `cert` and
`key` file paths. Use a cert trusted by the NAS, restrict the listener to the
NAS with a firewall, and keep the endpoint off the public internet.

## NAS integration

Pass `OLLUPI_MAC_SANDBOX_URL` (for example `https://mac-mini.lan:59191`)
and `OLLUPI_MAC_SANDBOX_TOKEN` to the Ollupi container to save or update its
`mac` row in `data/sandbox-settings.sqlite`. Subsequent starts can use the
stored row. The token must match the runner. Install the issuing CA in the
container if needed.
For GitHub project workspaces, set `"manageWorkspaces": true` in the runner
configuration and `OLLUPI_MAC_SANDBOX_MODE=workspace` in the Ollupi container.
Choose **Mac Sandbox** when adding an Ollupi environment. The runner makes a
folder under `workspace/<profile>/<environment>` and checks out previously
unused projects beneath `repositories/<owner>/<repository>`. Set up GitHub
access under the runner's macOS account for private repositories.

Managed commands use Seatbelt with networking disabled. The runner fetches
GitHub repositories through its dedicated checkout operation. The managed API
supports workspace files and commands. The configured jobs API continues to
take a job name and use its configured root.

For trusted deployments, `"allowTerminal": true` enables interactive login
shells through the same managed API. The shell runs with the service account's
permissions, subject to denied paths. `"allowHostAccess": true` permits
imported workspaces outside the managed environment directory, host filesystem
operations allowed by the sandbox, and commands that request full access.
Both options are off by default. Enable either only when holders of the runner
token can be trusted with the resulting host access.

If you offer both Mac and Cloudflare providers, set `--default-sandbox mac`
or `--default-sandbox cloudflare`.

On macOS, `TEST_OLLUPI_PROVIDER=1 node smoke.mjs` builds and starts a temporary runner
and exercises both Go Providers, including the managed workspace terminal,
along with authentication, filesystem, loopback network denial, and cancellation checks. Node.js is
needed only for this test harness.

The Provider integration test uses the sibling `Ollupi` checkout. The
regular NAS build (`go build -tags sqlite_fts5 ./cmd/ollupi` in Ollupi)
does not need this repository or import its Go package. It connects over
HTTP. Desktop packages the same regular Ollupi binary and builds the
runner as a separate executable.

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
