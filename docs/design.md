# rig-hq design

Agreed 2026-11-28. This is the durable spec the planner reads. Every item under "Decisions" is decided; only the section "Open questions" is not.

## What rig is, and what rig-hq adds

rig (`github.com/AindriuB/rig`) is a harness-agnostic CLI for a branch-per-task agentic workflow. Each task is an append-only event log, stored locally as git refs in each developer's clone. Nothing outside that clone sees it.

rig-hq is an optional, self-hosted team view. Task state is read-only here; the only human writes are a few narrow, audited ones (see API). Every developer's rig pushes its event logs to one server, so a scrum master or project manager can see what each developer and their agent swarms are working on, and what is in flight, blocked or stale.

Two usage modes, both supported:

1. Beside Jira. A product owner or tech lead creates Jira issues and developers start the loop from them. rig already links a task to a tracker issue (`external`). The breakdown into designs, sub-tasks and findings lives in rig and shows in rig-hq.
2. Instead of Jira. Planning and tracking happen entirely in rig and are viewed in rig-hq.

This repo is the REST API only. A dashboard UI is a separate, later project that consumes the API. Task state has one writer: rig, through the relay. The API also accepts a few narrowly scoped, audited writes from authenticated developers (join requests, repo registrations, advisory notices, topic subscriptions; see API), which never change task state.

## Repositories

All public, Apache-2.0, under `github.com/AindriuB`. Public so GitHub Actions CI runs.

| Repo | Status | Holds |
|---|---|---|
| rig-eventlog | new | Go module `github.com/AindriuB/rig-eventlog`, package `eventlog`: event and payload types, fold of events into task state (task, findings, notes, counters), merge/dedupe, feed cursor. Stdlib only. Versioned independently. |
| rig | existing | Imports rig-eventlog for its event model. Keeps its git-refs Store backend. |
| rig-hq | new | `cmd/rig-hq` (API server), `cmd/rig-relay` (forwarder), `internal/{api,auth,ingest,projection,store/postgres,admin}`, `docs/` with the OpenAPI spec. |

rig-eventlog is extracted from rig's `internal/store` (`store.go:151-186` Store port, `event.go:42-75` Event, `feed.go` Cursor, `merge.go`), because `internal/` cannot be imported across modules. Its event format is part of a compatibility promise: a change that alters how existing events fold is a breaking change. rig's existing conformance tests (`internal/store/storetest`) must pass unchanged; they are the proof that extraction changed no behaviour.

## Ingestion

Decided: approach A, event-log replication.

- The server stores rig events verbatim, append-only, idempotent on the event ULID. They are keyed by (realm, repo key `host/path`, task id).
- Projections (current task state and so on) are folded with rig-eventlog, so rig-hq can never disagree with `rig task show`.
- Gaps are detected on the per-log `seq`.
- Each repo/server pair in the shared relay runs one `rig events --json --cursor-file` scan at a time against a scratch copy of its cursor, POSTs batches, and promotes the copy to the real cursor only after every batch is acknowledged. It does not use `--follow`: rig rewrites its cursor file after every scan, so a follow run would advance the cursor before the server acks.
- The relay's token lives in rig's secret store or the OS keychain, never in a repo file. The server URL follows rig's trust rule (as `tracker.url` does, see `internal/config/trust.go`): it is not read from a repo-tracked file.

Rejected alternatives:

- B, hook snapshots: loses history, has order races, and needs a hook on every developer's machine.
- C, server as rig's remote Store: too invasive, with network on every agent write. That is rig's own phase-4 `rig sync`. The event API should be shaped so it could later serve as a sync target.

## API

Versioned under `/v1`, described by OpenAPI, served at `/openapi.json`.

| Endpoint | Purpose | Scope |
|---|---|---|
| `POST /v1/events` | Ingest a batch: `{source: repo key, clone id, workflow name+version; events[]}`. Realm and developer come from the token, never the body. Response: accepted and duplicate counts, per-task gaps. | `rig.events:write` |
| `GET /v1/events` | Org feed; filters `since`, `kind`. | `rig.read` |
| `GET /v1/events/stream` | SSE live feed. Cross-node fan-out via Postgres LISTEN/NOTIFY. | `rig.read` |
| `GET /v1/tasks` | Paged; filters team, developer, repo, state, `external` (e.g. `jira:PROJ-123`), `updated_since`, `status`, `reason`, `waiting_on`, `workflow` (`<name> v<version>`); `with_status=true` adds `status` and `reasons` to each item. When any of those five is present, `repo` and `developer` repeat as any-of; otherwise only their first value counts. | `rig.read` |
| `GET /v1/flow` | Status counts of visible tasks per workflow state, per person and per reason, and the caller's waiting tasks; filters team, repo, developer, state, `workflow`. | `rig.read` |
| `GET /v1/tasks/{id}` | State, findings, notes, children, external link. | `rig.read` |
| `GET /v1/tasks/{id}/events` | That task's event log. | `rig.read` |
| `GET /v1/summary?team=` | Counts by state, in-flight per developer, blocked by open P1/P2 findings, stale, review rounds near the limit. | `rig.read` |
| `GET /v1/teams`, `/v1/developers`, `/v1/repos` | Org model listings. | `rig.read` |
| `GET /v1/metrics/flow` | Flow metrics of tasks closed in a half-open window (default 30 days, at most 366): throughput, cycle time, lead time, time in state; `group_by` team, repo or developer; `bucket` day or week. | `rig.read` |
| `GET /v1/metrics/flow/states` | Snapshot of open work: per non-final state, count and age percentiles. | `rig.read` |
| `GET /v1/me` | The caller's subject, realm, scopes, teams and pending join requests; `?repo=KEY` adds a visibility state. | `rig.read` |
| `POST /v1/join-requests` | Ask to join a team; stored pending until an admin approves. | `rig.teams:join` |
| `POST /v1/repo-registrations` | A team member maps a repo; anyone else creates a pending request. | `rig.repos:register` |
| `POST /v1/notices` | Publish an advisory notice to addresses (`team/<team>`, `topic/<name>`) given in `to`; with none given it goes to the sender's team (the repo's team when the sender is in several, or 422 AUDIENCE_REQUIRED otherwise). `audience` (team names) is deprecated and a non-empty `audience` cannot be sent with `to`. Posting to a team needs membership of it. | `rig.notices:write` |
| `GET /v1/notices?since=` | The caller's address set: their teams and the topics they or their teams subscribe to. The response lists `addresses`; each notice carries `to` and `via`. `?address=ADDR` reads one address instead, whatever the caller subscribes to (a team address needs membership; org-wide readers may read any). | `rig.read` |
| `POST /v1/notices/{id}/ack` | Acknowledge a visible notice. | `rig.notices:write` |
| `GET /v1/topics` | Live topics in the realm, with whether the caller and their teams subscribe. | `rig.read` |
| `PUT /v1/me/topics/{name}` | Subscribe yourself to a topic. Idempotent. | `rig.notices:write` |
| `DELETE /v1/me/topics/{name}` | Unsubscribe yourself. Idempotent. | `rig.notices:write` |
| `PUT /v1/teams/{team}/topics/{name}` | Subscribe a team to a topic; the caller must be a member. Records `subscribed_by`. Idempotent. | `rig.notices:write` |
| `DELETE /v1/teams/{team}/topics/{name}` | Unsubscribe a team; the caller must be a member. Idempotent. | `rig.notices:write` |
| `/healthz`, `/readyz`, `/metrics`, `/openapi.json` | Ops. Unauthenticated. `/metrics` is Prometheus. | none |

Decided: the ingest path is `/v1/events`, not `/v1/ingest`. Read results are scoped to the caller's teams unless the caller holds org-wide read. Org-wide read is `rig.read` together with `rig.read:org` (or `rig.admin`); `rig.read:org` alone grants nothing. Admin is CLI only (`rig-hq admin`: teams, membership, topics (`topic create|delete|list`, `team topic add|remove`), repo-to-team mapping, builtin tokens, `repo pending`, `repo approve TEAM KEY`, `repo reject TEAM KEY`, `join pending`, `join approve TEAM SUBJECT`, `join reject TEAM SUBJECT`); there is no admin HTTP.

Amended write rule (approved; it replaces "the API has no human write path"):

- Task state is still written only by folding ingested events. No new route changes task state, the events table, the feed or the SSE stream.
- The API accepts a human write only on a route with its own narrow scope. The route takes realm and identity from the token and records who did it and when.
- Admin (teams, membership, tokens, mapping, and approving or rejecting repo registrations and join requests) stays CLI only.
- A pending repo registration or join request grants no visibility. Only `team_repos` and `team_members`, written by a member's registration or an admin, grant it.
- A notice is advisory: never a lock, approval or workflow transition.
- Notices go to addresses: `team/<team>` or `topic/<name>`. Topics are opt-in and are created and retired only through the admin CLI. A person subscribes themselves, and a member may subscribe their team; the two add up.
- Posting to a team needs membership of that team. Cross-team announcements go through topics.
- The four subscription routes (`PUT|DELETE /v1/me/topics/{name}` and `PUT|DELETE /v1/teams/{team}/topics/{name}`) sit under `rig.notices:write`. A team subscription is allowed to any member, because it changes every teammate's inbox but no visibility (topics are realm-public). It records `subscribed_by`, and any member or the admin CLI can undo it.
- Sender responsibility: every topic reaches the whole realm. The server does not check what a notice says, so restricted details (for example a `subject.repo` or `subject.task` only some teams can see) must not go into broadly addressed notices.

`rig.teams:join` is its own scope so that `rig.read`, held by dashboards and CI readers, cannot create audit rows, and so an operator can grant it without `rig.repos:register`. None of the new scopes widens reads, and no read route accepts them in place of `rig.read`.

## Org model

One deployment is one organisation (for example a department), containing teams, which contain developers and repos. A repo may map to several teams. The server scales horizontally: N stateless `rig-hq` nodes behind a load balancer, one Postgres.

Realms are not in v1. Every row carries `realm_id` with a single default realm, so subdividing later needs no data migration. A realm will map to an issuer plus audience.

## Auth

rig-hq is an OAuth2 resource server. Two modes sit behind one principal model (subject, realm, scopes, teams).

| Mode | How it works |
|---|---|
| `oidc` | Validates JWTs from any standard issuer via discovery and JWKS. Accepted audiences and client IDs are configurable. Authorization comes from the `scope` claim, falling back to `scp` when `scope` is absent (`rig.events:write`, `rig.read`, `rig.admin`). Either claim may be a space-separated string or an array of strings. Team membership is held in rig-hq (admin CLI), not read from tokens. A configurable groups claim is a later option. |
| `builtin` | The out-of-the-box default, because cost data will later be commercially sensitive. rig-hq issues personal access tokens, stored hashed, scoped and expiring, managed by `rig-hq admin token create\|list\|revoke`. |

Scopes: `rig.events:write`, `rig.read`, `rig.read:org`, `rig.cost:read`, `rig.admin`, `rig.repos:register` (map a repo or request its mapping), `rig.teams:join` (ask to join a team), `rig.notices:write` (publish or acknowledge a notice, manage topic subscriptions). `rig.cost:read` guards money and is never implied by a read scope; token counts are not money and stay visible under `rig.read`. No route uses it yet (decided for 0.2.0, DECISIONS.md, 2026-11-29).

There is no anonymous access in any mode. Production guidance requires TLS.

Relay auth: in builtin mode, a PAT. In oidc mode, the device-code flow where the issuer supports it, otherwise a pasted issuer token.

Homelab PoC issuer: `https://auth.local/realms/home`, a custom Spring Authorization Server (RS256 JWT, JWKS at `/realms/home/oauth2/jwks`; grants authorization_code with PKCE S256, client_credentials, refresh, device_code, token-exchange). It needs only a client registration through its existing admin API, with no change to the auth project, which is parked. Its access tokens carry `sub`, `aud` (the client id) and `scope`, and `scope` is a JSON array of strings rather than the space-separated string most issuers send. rig-hq accepts both shapes (task 05, amendment 3). That is enough, since authorization uses `scope` and teams live in rig-hq.

## Flow metrics (0.2.0)

Flow metrics are computed from `task_transitions`, a projection of each task's created and transition events (migration 0005), plus `started_at` and `closed_at` on the task. A task starts at the first transition that leaves its initial state and closes at the first created or transition event that enters a final state. Final states are the `final_states` setting: `{"default": [...], "workflows": {"<name>": [...]}}`, default `merged` and `done`; a workflow entry replaces the default for that workflow, and `RIGHQ_FINAL_STATES` replaces only the default list. Cycle time is closed minus started, lead time is closed minus created, time in state sums the intervals before closing, and throughput counts closures. Windows are half-open on `closed_at`, buckets are UTC days or Monday-based ISO weeks, percentiles are 50, 85 and 95 (linear interpolation), and responses carry an ETag with `Cache-Control: private, no-cache`. `README.md` has the reading guide.

The projection changes with `final_states` or a release, so `rig-hq admin reproject [--repo KEY]` refolds every task log (or one repo's). It is manual: there is no automatic reprojection, so after upgrading to 0.2.0 an operator runs it once to backfill `task_transitions`, `started_at`, `closed_at` and `task_counters`.

## Cost (aspirational, not v1)

The model must leave room for it. rig is LLM- and harness-agnostic, so cost is a generic `usage` event attached to a task. Since rig-eventlog v0.6.0 token usage is an event kind of its own, `usage` (Andrew's decision of 2026-12-28). Each event carries the running total for one source, session, agent and model, and a later one replaces the record, so a total can be sent twice without counting twice, which `count` events cannot. `GET /v1/tasks/{id}` returns the records as `task.usage`; totals and prices come later. Upgrade in this order: deploy rig-hq, run `rig-hq admin reproject`, and only then let any rig record usage. Money, if ever, is integer minor units named `cost.<currency>.<source>`. The counter prefixes `usage.` and `cost.` stay reserved, since stored logs may hold such counters. Each task's counters are projected into `task_counters` (migration 0006), and `internal/pricing` defines the pricing file (`currency` and, per model and metric, `amount_minor` per `per` units). **There are no usage or cost endpoints yet**, nothing reads `task_counters`, and no setting loads the pricing file. The aspirational shape below stays the guide for totals and cost:

- source (for example `claude-code`, `codex`, `human`)
- metric (`tokens.input`, `tokens.output`, `time.active`, and so on)
- unit and amount
- optional `cost {currency, amount}`

Token spend and developer time are the same shape from different sources. Pricing (model price tables, developer hourly rates) is applied at read time from server config and is never hard-coded per harness. Developer-time costing is optional. Claude Code can export cost and token metrics through OpenTelemetry; that is one possible source, not a dependency.

## Stack

- Go, matching rig and rig-crew. Stdlib `net/http` with Go 1.22+ routing, no framework. rig's `go.mod` says go 1.24.0; this host has 1.27.4.
- pgx for Postgres. SQL migrations embedded in the binary.
- Preserve event bytes in `raw bytea` even when Postgres cannot populate the nullable `data jsonb` column. Store projections in typed tables.
- A standard OIDC/JWT library (go-oidc or lestrrat-go/jwx; see open questions).

## Shipping

- Distroless multi-arch (amd64, arm64) image `ghcr.io/aindriub/rig-hq`.
- `compose.yaml` with rig-hq and Postgres for one-command setup. Multi-node means several rig-hq against one Postgres.
- Releases signed with cosign keyless (not rigsign; DECISIONS.md, 2026-11-29, task 37), with manual publish.
- Homelab PoC: `rig.local` behind Caddy, `auth.local` as issuer.
- CI on GitHub Actions.

## Build order

| Phase | Content |
|---|---|
| 1 | Extract rig-eventlog and move rig onto it. |
| 2 | rig-hq skeleton, auth (both modes), event store. |
| 3 | Ingest, projections, read endpoints. |
| 4 | `rig-relay`. |
| 5 | SSE stream and multi-node. |
| 6 | Image, compose, homelab PoC. |

## Later (not v1)

- Usage totals, prices and cost endpoints (`usage` events, the reserved names, the pricing file shape and the `rig.cost:read` scope exist; see "Cost").
- Realms.
- OIDC groups claim.
- The dashboard UI, as a separate project.
- Possibly serving as rig's phase-4 sync target.
- rig-crew's PO and scrum-master roles (deferred, `README.md:34-40`) reading from rig-hq.

## Open questions

1. OIDC library: go-oidc or lestrrat-go/jwx.
2. The exact rig-eventlog API surface. Decide while extracting in phase 1.
3. Whether `rig-relay` later folds into rig as `rig sync`.
4. How rig's own `docs/plan`, kept untracked on whichever machine maintains rig, records the rig-side change.
5. Relay deployment is settled. One systemd user unit or macOS LaunchAgent serves the user's repositories. Per-clone units from 0.2.0 are migration inputs. Use `uninstall --repo DIR` to turn off one repository and handle its logins. Bare `uninstall` removes the shared service.
6. Notices: settled. A notice may not be sent to a team the sender does not belong to, and an acknowledgement is keyed by notice and caller. See `docs/plan/specs/2026-12-08-notice-addresses.md`.
