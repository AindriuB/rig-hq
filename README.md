# rig-hq

`righq` is the server side of rig. Phases 1 and 2 are built: the binary
serves the operational endpoints, migrates Postgres and authenticates `/v1/`.
There are no `/v1` endpoints yet, so an authenticated request to `/v1/` gets
404. Ingest and the read endpoints are phase 3 (see `docs/design.md`).

## Running

    righq serve   [--config FILE]
    righq migrate [--config FILE]
    righq version

`serve` needs a Postgres database. It applies the migrations, then listens.
`/healthz`, `/readyz` (which pings the database), `/metrics` and
`/openapi.json` need no token. `migrate` applies the migrations alone and
prints `migrations up to date (version N)`; it is safe to run repeatedly.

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

A missing `database_url` exits 2. The database URL is never logged.

## Authentication

Clients send `Authorization: Bearer <token>`. A missing token gets 401
`UNAUTHENTICATED`, a bad or expired one 401 `INVALID_TOKEN`. When the token
cannot be checked (the OIDC issuer is down, or the database fails) the answer
is 503 `AUTH_UNAVAILABLE` with `Retry-After: 5`.

**builtin** mode checks personal access tokens stored (hashed) in Postgres.
Manage them with:

    righq admin token create --subject S --scope rig.read [--scope ...] [--name N] [--ttl 90d]
    righq admin token list
    righq admin token revoke ID

Scopes are `rig.events:write`, `rig.read` and `rig.admin`. `--ttl` takes
`<n>d` or a Go duration; the default is 90 days and the maximum 366 days.
`create` prints the token once; it cannot be shown again. `list` shows id,
subject, name, scopes, created, expires and a status of `active`, `expired` or
`revoked`.

**oidc** mode verifies JWTs from the configured issuer (discovery runs at
startup, and `serve` exits 1 naming the issuer if it cannot). Tokens must
carry one of the configured audiences. Scopes are read from `scope` or `scp`,
as a space-separated string or an array. `admin token` is for builtin mode.
