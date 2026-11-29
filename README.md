# rig-hq

`rig-hq` is the server side of rig. It serves the operational endpoints,
migrates Postgres, authenticates `/v1/` and serves the `/v1` API: ingest of
rig event batches and read endpoints for tasks, the org feed, the summary and
the org model, plus a live SSE event stream that works across several `rig-hq`
nodes sharing one Postgres. The relay is `rig-relay` (see `docs/design.md`).

## Running

    rig-hq serve   [--config FILE]
    rig-hq migrate [--config FILE]
    rig-hq admin reproject [--repo KEY] [--config FILE]
    rig-hq version

`serve` needs a Postgres database. It applies the migrations, then listens.
`/healthz`, `/readyz` (which pings the database), `/metrics` and
`/openapi.json` need no token. `migrate` applies the migrations alone and
prints `migrations up to date (version N)`; it is safe to run repeatedly.

`admin reproject` refolds every task log (or only those of repo KEY) and
prints `reprojected N tasks`. Run it by hand after upgrading to a release that
changes the projection, and after changing `final_states`; it is safe to run
while `serve` is running.

## Configuration

Settings come from an optional JSON file (`--config FILE`, unknown keys are an
error). Environment variables override the file.

| File key | Environment | Default |
|---|---|---|
| `database_url` | `RIGHQ_DATABASE_URL` | none; required by every command above |
| `listen` | `RIGHQ_LISTEN` | `:8080` |
| `auth.mode` | `RIGHQ_AUTH_MODE` | `builtin` (or `oidc`) |
| `auth.oidc.issuer` | `RIGHQ_OIDC_ISSUER` | none |
| `auth.oidc.audiences` | `RIGHQ_OIDC_AUDIENCES` | none; comma-separated in the environment |
| `auth.oidc.client_ids` | `RIGHQ_OIDC_CLIENT_IDS` | none; comma-separated in the environment |
| `log.level` | `RIGHQ_LOG_LEVEL` | `info` |
| `shutdown_timeout` | `RIGHQ_SHUTDOWN_TIMEOUT` | `15s` |
| `final_states` | `RIGHQ_FINAL_STATES` | `{"default": ["merged", "done"]}`; per-workflow lists go under `workflows`, e.g. `{"default": ["merged", "done"], "workflows": {"kit-loop": ["merged"]}}`; the environment is a comma list that replaces `default` only |

A missing `database_url` exits 2. The database URL is never logged.

## Authentication

Clients send `Authorization: Bearer <token>`. A missing token gets 401
`UNAUTHENTICATED`, a bad or expired one 401 `INVALID_TOKEN`. When the token
cannot be checked (the OIDC issuer is down, or the database fails) the answer
is 503 `AUTH_UNAVAILABLE` with `Retry-After: 5`.

**builtin** mode checks personal access tokens stored (hashed) in Postgres.
Manage them with:

    rig-hq admin token create --subject S --scope rig.read [--scope ...] [--name N] [--ttl 90d]
    rig-hq admin token list
    rig-hq admin token revoke ID

Scopes are `rig.events:write`, `rig.read` and `rig.admin`. `--ttl` takes
`<n>d` or a Go duration; the default is 90 days and the maximum 366 days.
`create` prints the token once; it cannot be shown again. `list` shows id,
subject, name, scopes, created, expires and a status of `active`, `expired` or
`revoked`.

**oidc** mode verifies JWTs from the configured issuer (discovery runs at
startup, and `serve` exits 1 naming the issuer if it cannot). Tokens must
carry one of the configured audiences. Scopes are read from `scope` or `scp`,
as a space-separated string or an array. `admin token` is for builtin mode.

## API

The full contract, with parameters, responses and the problem body, is
`docs/openapi.json`; the running server serves it at `/openapi.json`. Errors
are `application/problem+json` with a stable `code`.

| Route | Scope |
|---|---|
| `POST /v1/events` | `rig.events:write` |
| `GET /v1/events` | `rig.read` |
| `GET /v1/events/stream` | `rig.read` |
| `GET /v1/tasks`, `/v1/tasks/{id}`, `/v1/tasks/{id}/events` | `rig.read` |
| `GET /v1/summary` | `rig.read` |
| `GET /v1/teams`, `/v1/developers`, `/v1/repos` | `rig.read` |

Reads are limited to the caller's teams; a task outside them answers 404. A
query parameter that is present but empty is a 400 `INVALID_PARAMETER`. A
JSON `null` task in an ingest item is a 422 `INVALID_EVENTS`.

`GET /v1/events/stream` sends the same visible events as `GET /v1/events` as
server-sent events, starting live at the feed head. Each frame's `id` is the feed
cursor; reconnect with `Last-Event-ID` to resume without gaps, on any node. A
stream ends after at most 15 minutes and on server shutdown.

## Install / releases

Releases come from annotated `vX.Y.Z` tags on `main`. A tag push runs the
tests, then builds the artefacts below: the binaries and `SHA256SUMS` go to a
draft GitHub release (published by hand), and the image is pushed to ghcr.io.
Re-running a failed job updates the draft; a published release is never edited.

- Binaries: the draft GitHub release for the tag (published by hand) carries
  `rig-hq-<os>-<arch>` and `rig-relay-<os>-<arch>` for linux/amd64,
  linux/arm64, darwin/amd64, darwin/arm64 and windows/amd64 (`.exe` on
  Windows), plus `SHA256SUMS`. Verify with `sha256sum -c SHA256SUMS`.
  `SHA256SUMS.sigstore.json` is its cosign keyless bundle:

  ```
  cosign verify-blob --bundle SHA256SUMS.sigstore.json \
    --certificate-identity-regexp '^https://github.com/AindriuB/rig-hq/.github/workflows/release.yml@refs/tags/v' \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com \
    SHA256SUMS
  ```
- Image: `ghcr.io/aindriub/rig-hq:<version>` (also `:<major>.<minor>` and
  `:latest`), for linux/amd64 and linux/arm64, signed by digest:

  ```
  cosign verify \
    --certificate-identity-regexp '^https://github.com/AindriuB/rig-hq/.github/workflows/release.yml@refs/tags/v' \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com \
    ghcr.io/aindriub/rig-hq:<version>
  ```
