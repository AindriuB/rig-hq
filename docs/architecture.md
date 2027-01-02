# Architecture

rig-hq is an optional team view over rig's per-task event logs. The full spec, including decisions and open questions, is `docs/design.md`; this file only orients.

## Components

| Component | Directory | Port | Owns |
|---|---|---|---|
| rig-hq (API server) | `cmd/rig-hq`, `internal/api` | `:8080` by default | The `/v1` REST API, ops endpoints, SSE stream, `rig-hq admin` CLI. Stateless. |
| rig-relay | `cmd/rig-relay` | none | One service per user on the machine. Each repo/server pair runs one `rig events --json --cursor-file` scan at a time on a scratch cursor copy (no `--follow`), POSTs batches, promotes the copy only after every batch is acked. `rig-relay install` keeps the shared service running (`internal/relay/install`: systemd user unit or macOS LaunchAgent). |
| flow metrics | `internal/metricsapi` | n/a | `GET /v1/metrics/flow` and `/flow/states`, read from the `task_transitions` projection. |
| auth | `internal/auth` | n/a | `oidc` and `builtin` modes behind one principal model. |
| ingest and projection | `internal/ingest`, `internal/projection` | n/a | Verbatim idempotent event store and folded task state, including `task_transitions` (with `started_at`, `closed_at`) and `task_counters`. |
| Postgres store | `internal/store/postgres` | 5432 | Original events in `raw bytea`, optional queryable `data jsonb`, and typed projection tables. Preserve the bytes when Postgres rejects the JSONB representation. |
| admin | `internal/admin` | n/a | Teams, membership, repo-to-team mapping, builtin tokens. |
| team names | `internal/teamname` | n/a | `Valid`, the team-name check (`^[a-z0-9][a-z0-9-]{0,62}$`) shared by the CLI-only `internal/admin` and the HTTP packages, so HTTP packages need not import `admin`. |

## Repository topology

Three public repositories under `github.com/AindriuB`, each its own repo and Go module. Sibling directories under `/srv/dev/projects/` are untracked from each other's side, not submodules.

| Repo | Role |
|---|---|
| rig-hq | This repo: the API server and relay. |
| rig-eventlog | Shared event model and fold (`github.com/AindriuB/rig-eventlog`). Imported by rig and rig-hq. |
| rig | The CLI that writes the event logs. |

```
git clone https://github.com/AindriuB/rig-hq.git
git clone https://github.com/AindriuB/rig-eventlog.git
git clone https://github.com/AindriuB/rig.git
```

Use SSH remotes instead if you push from this host.

## How they talk

- rig writes events locally (git refs). The relay, run by each developer, reads them through the `rig events` CLI and POSTs to `rig-hq` over HTTPS (`POST /v1/events`). The relay calls the server; the server never calls out to developers.
- rig-relay also sends an optional `source.environment` label for its machine. rig-hq keeps it on `sources` (nullable, never overwritten with null) and joins events to sources at read time to serve task coordinates and `environments`; there is no per-event snapshot, so relabelling a clone relabels its history. rig and rig-eventlog are unchanged; the developer stays derived from the token.
- rig-relay also sends the workflow's declared definition (`source.workflow.definition`, read from `rig workflow show --json` on startup and after changes to the workflow file, Git config or `~/.rig/config.json`). rig-hq stores it in `workflow_definitions`, keyed by realm, workflow name and version, last writer wins, and `GET /v1/workflows` uses it for the declared graph.
- rig-hq nodes share only Postgres; cross-node SSE fan-out uses LISTEN/NOTIFY.
- The contract is the OpenAPI spec in `docs/`, and the event format owned by rig-eventlog.
- Consumers (a later dashboard, rig-crew roles) call the read endpoints.

## Boundaries that must not be crossed

- rig-hq never writes task state except by folding ingested events with rig-eventlog. No other code computes task state.
- No route other than `POST /v1/events` changes task state, the events table, the feed or the SSE stream.
- The API accepts a human write only on a route with its own narrow scope (`rig.repos:register`, `rig.teams:join`, `rig.notices:write`). The route takes realm and identity from the token and records who did it and when. The routes are `POST /v1/join-requests`, `POST /v1/repo-registrations`, `POST /v1/notices` and `POST /v1/notices/{id}/ack` (both `rig.notices:write`; the ack also needs the notice visible), plus four subscription routes under `rig.notices:write`: `PUT|DELETE /v1/me/topics/{name}` and `PUT|DELETE /v1/teams/{team}/topics/{name}`. A team subscription is allowed to any member, records `subscribed_by` and changes no visibility, since topics are realm-public. Posting a notice to a team needs membership of it. `GET /v1/me`, `GET /v1/notices` and `GET /v1/topics` read back.
- Admin stays CLI only, with no admin HTTP: teams, membership, tokens, mapping, and approving or rejecting repo registrations (`admin repo pending|approve|reject`) and team-join requests (`admin join pending|approve|reject`).
- A pending repo registration or join request grants no visibility. Only `team_repos` and `team_members` grant it, written by a member's registration or an admin.
- Realm and developer identity come from the token, never the request body.
- No anonymous access in any mode, except the ops endpoints.
- The server URL and tokens never come from a repo-tracked file, following rig's trust rule.
- Every row carries `realm_id`.
- `rig.cost:read` is never implied by a read scope, and money never appears in a response guarded only by `rig.read`.

## Decisions worth knowing

See `docs/design.md` (all dated 2026-11-28). Notably: event-log replication was chosen over hook snapshots and over a remote Store backend.

The relay ships the workflow definition, and rig-hq drops an invalid one with a warning instead of refusing the batch. The events are already committed and a 4xx would stop the relay loop; a missing definition only means `/v1/workflows` falls back to the observed graph.

## Operations

- Run rig-hq on its own Postgres cluster, or on one that has no long-running transactions. The events feed (`GET /v1/events`) bounds its cursor by `pg_snapshot_xmin`, which is cluster-wide: an open transaction in any database on the same cluster delays feed visibility until it ends. Events are delayed, never lost. Andrew accepted this on 2026-11-28.
- After a release that changes the projection, or a change to `final_states`, run `rig-hq admin reproject [--repo KEY]` by hand; it is safe while `serve` runs and is not automatic. 0.2.0 needs it once, to backfill `task_transitions`, `started_at`, `closed_at` and `task_counters` for tasks ingested before the upgrade. It sets `ingested_at` to the time it ran.
- `rig-relay install --repo DIR` adds a repo to the shared service. Legacy per-clone services are migration inputs. `rig-relay uninstall --repo DIR` turns off that repo and handles its tokens. Bare `rig-relay uninstall` removes the shared service.
