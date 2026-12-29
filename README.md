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
| `public_url` | `RIGHQ_PUBLIC_URL` | none; the address clients use. `admin team invite` needs it, or `--public-url`, to print an invite. An absolute `http` or `https` URL with no query or fragment; `http` only for a loopback host |
| `ui_url` | `RIGHQ_UI_URL` | none; the Rig UI base address. When set, `GET /v1/me?repo=KEY` adds `ui_url` (`<ui_url>/?repo=KEY`); when unset the member is omitted |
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

Scopes are `rig.events:write`, `rig.read`, `rig.read:org`, `rig.cost:read`,
`rig.admin`, `rig.repos:register`, `rig.teams:join` and `rig.notices:write`:

- `rig.read` reads every `GET` route, limited to the caller's teams.
- `rig.read:org` widens that to every team, but only together with `rig.read`;
  alone it grants nothing. `rig.admin` also reads every team.
- `rig.cost:read` guards money. It is never implied by `rig.read`, `rig.read:org`
  or any other scope. No route uses it yet, because there are no cost endpoints
  (see Usage and cost). Token counts are not money and stay visible under
  `rig.read`.
- `rig.repos:register` guards mapping a repo to a team (a non-member creates a
  pending request instead).
- `rig.teams:join` guards asking to join a team; the request stays pending until
  an admin approves it.
- `rig.notices:write` guards publishing an advisory notice to teams and acknowledging one.

None of the three write scopes (`rig.repos:register`, `rig.teams:join` and `rig.notices:write`) widens reads.

`--ttl` takes
`<n>d` or a Go duration; the default is 90 days and the maximum 366 days.
`create` prints the token once; it cannot be shown again. `list` shows id,
subject, name, scopes, created, expires and a status of `active`, `expired` or
`revoked`.

**Invites and relay tokens** (builtin mode only; OIDC mode answers 409
`MODE_UNSUPPORTED`). An admin issues an **invite** for one subject and one
team:

    rig-hq admin team invite TEAM --subject S [--expires 72h] [--public-url URL]
    rig-hq admin invite list
    rig-hq admin invite revoke ID

`team invite` prints the invite once, as `<public-url>#rhqi_…`, with both ways
to use it, and the invite's id and expiry. It is single use and lasts 72 hours
unless `--expires` says otherwise (`<n>d` or a Go duration, at most 366 days).
The server stores only its hash; `invite list` shows no codes. Redeeming it
(`POST /v1/invites/redeem`, which needs no bearer: the code is the credential)
adds the subject to the team and issues a **developer token**.

- A developer token belongs to the invited subject and carries `rig.read`,
  `rig.repos:register` and `rig.teams:join`. It lasts 90 days and is not
  renewed: when it expires, the admin issues a new invite. Revoke it with
  `rig-hq admin token revoke ID`.
- A **service token** is minted for one clone with `POST /v1/relay-tokens`
  (needs `rig.repos:register`) and is held by that clone's background service.
  It carries only `rig.events:write`, is bound to one repo key, and lasts 366
  days. It can write events for that repo and revoke itself
  (`DELETE /v1/relay-tokens/{id}`); every other route answers 403
  `REPO_TOKEN_RESTRICTED`, and a batch for another repo 403 `REPO_NOT_ALLOWED`.
  Each `install` mints a replacement and revokes the old one.
- A service token's **parent** is the developer token that minted it. Revoking
  the parent revokes its service tokens; revoking a service token leaves the
  parent valid. A parent that merely expires does not end its children.
- Failed redeems share a per-node rate limit; a request over it gets 429.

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
| `GET /v1/flow` | `rig.read` |
| `GET /v1/metrics/flow`, `/v1/metrics/flow/states` | `rig.read` |
| `GET /v1/workflows` | `rig.read` |
| `GET /v1/teams`, `/v1/developers`, `/v1/repos` | `rig.read` |
| `GET /v1/me` | `rig.read` |
| `POST /v1/repo-registrations` | `rig.repos:register` |
| `POST /v1/join-requests` | `rig.teams:join` |
| `POST /v1/invites/redeem` | none (the invite code) |
| `POST /v1/relay-tokens` | `rig.repos:register` |
| `DELETE /v1/relay-tokens/{id}` | the token itself, or a token of the same subject with `rig.repos:register`, or an admin |
| `POST /v1/notices` | `rig.notices:write` |
| `GET /v1/notices` | `rig.read` |
| `POST /v1/notices/{id}/ack` | `rig.notices:write` |

Reads are limited to the caller's teams; a task outside them answers 404. A
query parameter that is present but empty is a 400 `INVALID_PARAMETER`. A
JSON `null` task in an ingest item is a 422 `INVALID_EVENTS`.

**Flow and task status.** `GET /v1/flow` counts open tasks by workflow state,
person and reason, with the tasks that finished in the last 7 days and the
caller's own waiting tasks. It filters on `team`, `repo`, `developer`, `state`
and `workflow` (`<name> v<version>`). `GET /v1/tasks` also takes `status`
(`yours`, `stuck`, `unassessed`, `on_track`), `reason` (a key, or a bare kind),
`waiting_on`, `workflow` and `with_status=true`, which adds `status` and
`reasons` to each item. When any of those five is present, `repo` and
`developer` may repeat and match any of the values.

The statuses depend on workflow assessments, so enable
`rig-relay run --workflow-checks` on the clones sending task events. Without a
current assessment an open task is `unassessed`, unless another rule puts it in
`yours` or `stuck`.

`/v1/flow` takes a workflow's final states from its stored definition, while
flow metrics use `final_states`; a workflow with no definition uses
`final_states` in both. The `blocking_findings` reason counts open findings of
severity `P1`, `P2` or `blocking`, while a task's `openBlocking` counts only
`P1` and `P2`.

**Task coordinates.** Each task carries `coordinates`, where it is now: the
`developer` of its latest stored event and the `environment` label of that
event's clone (null when the clone never sent one). It also carries
`environments`, the distinct non-null labels of the clones it was worked in, in
order of first appearance. `GET /v1/tasks` filters on `?environment=LABEL`
(tasks whose `environments` contain it) and on
`?address=developer@environment:repo/slug`, which returns 0 to n tasks whose
current coordinates, repo and slug compose to exactly that string; a null
environment never matches, and an address without `@`, `:` and `/` is a 400
`INVALID_PARAMETER`. The task's identity is still its id and repo, not these
coordinates.

Labels are read through the clone at query time, with no per-event snapshot.
Changing a clone's label therefore relabels that clone's whole history. Tasks
ingested by relays older than 0.4.0 have a null environment until that clone
sends a label.

An ingest batch may touch at most 256 distinct task logs; more is a 413
`TOO_MANY_LOGS`, so a relay should send smaller batches.

**Onboarding.** `GET /v1/me?repo=KEY` reports a repo as `visible`,
`registered_empty` (mapped, no events yet), `pending` or `not_registered`.
`POST /v1/repo-registrations` with `{"repo": KEY, "team": NAME}` maps the repo
at once (201) when the caller is a member of the team and the repo is mapped to
no other team. Otherwise it records a request (202) and returns the command an admin runs:
`rig-hq admin repo approve TEAM KEY`. Approval takes effect at once, with no
relay reinstall. Ingesting events never maps a repo.

`POST /v1/join-requests` with `{"team": NAME}` records a pending request to join
a team (202; 200 when already a member). It grants nothing: the request shows in
`join_requests` on `GET /v1/me` until an admin decides it. Admins list pending
requests with `rig-hq admin join pending` and `rig-hq admin repo pending`, and
decide them with `rig-hq admin join approve|reject TEAM SUBJECT` and
`rig-hq admin repo approve|reject TEAM KEY`.

`GET /v1/events/stream` sends the same visible events as `GET /v1/events` as
server-sent events, starting live at the feed head. Each frame's `id` is the feed
cursor; reconnect with `Last-Event-ID` to resume without gaps, on any node. A
stream ends after at most 15 minutes and on server shutdown.

## Workflows

`GET /v1/workflows` needs `rig.read` and is scoped to the caller's teams. It
returns one item per workflow name and `version` (null for tasks that recorded
none), with the `states` with their current task counts and `final` flags, and
the `edges` with transition counts. Counts and definition are those of that
version only. Items are sorted by name, then version descending as a number,
with null last.

Without a stored definition the graph is what was observed: only states and
edges that tasks have been in or taken appear, and `final` comes from the
`final_states` configuration.

`/v1/flow` also takes final states from the definition; see "API".

With a stored definition for the item's version, the response adds
`initial` and the graph is the declared one:

- A transition that only a wildcard rule allows is reported with `from` `*`,
  and an explicit rule wins over a wildcard for the same traffic.
- Declared states and edges nobody used yet appear with count 0.
- `final` comes from the definition, not from `final_states`.

A stored definition that no longer parses is ignored and the graph falls back
to the observed one.

The definition is stored per realm, workflow name and version. The last writer
wins, so clones that edit a workflow without bumping its version overwrite each
other's definition.

## Flow metrics

`GET /v1/metrics/flow` and `GET /v1/metrics/flow/states` need `rig.read` and
are scoped to the caller's teams like every other read. Parameters, responses
and errors are in `docs/openapi.json`. All durations are seconds. Both routes
accept `team`, `repo` and `developer` filters; a present but empty parameter is
a 400 `INVALID_PARAMETER`, and a `team` the caller cannot see is a 404
`TEAM_NOT_FOUND`.

**Definitions.** A task is *started* at the first transition that leaves its
initial state, and *closed* at the first created or transition event that
enters a final state (see `final_states`). `started_at` and `closed_at` are
stored on the task. A task that never started has no cycle time.

- Cycle time is `closed_at` minus `started_at`.
- Lead time is `closed_at` minus the task's created event.
- Time in state sums the time a task spent in each state before it closed.
- Throughput is the number of tasks closed in the window.

**`/v1/metrics/flow`** measures the tasks closed in a window. It returns the
window, a `total`, `groups` (with `group_by=team|repo|developer`) and `buckets`
(with `bucket=day|week`). Each carries `throughput`, `cycleTime` and `leadTime`
as `{count, p50, p85, p95, mean}` (the rest are null when `count` is 0); the
total and each group also carry `timeInState`, per state `{p50, total}`. A task
in several visible teams counts once in each team group and once in `total`.
Cycle, lead and time in state are attributed to the developer of the created
event, throughput to the developer of the closing event, and the `developer`
filter follows the same split. Percentiles are linear-interpolated
(`percentile_cont`).

**Windows** are half-open, `[from, to)`, on `closed_at`, and are given as RFC
3339 times with the `Z` offset. With neither, the window is the last 30 days;
with only `from`, it ends now; with only `to`, it starts 30 days before `to`.
`from` must be before `to`, and a window is at most 366 days. Buckets are UTC
days, or ISO weeks starting on Monday; the first and last are clipped to the
window.

**`/v1/metrics/flow/states`** is a snapshot of work in progress now: for each
non-final state, the count of tasks in it and their age in that state
(`p50`, `p85`, `p95`, `max`), plus `generatedAt`.

Both answers carry an `ETag` and `Cache-Control: private, no-cache`, so a
client can revalidate with `If-None-Match` and get a 304. The ages in
`/states` are measured at the second, so conditional requests work within
the same second of data.

## Usage and cost

There are no cost endpoints in 0.2.0. What exists is the groundwork:

- Token usage arrives as `usage` events, an event kind of its own since
  rig-eventlog v0.6.0 (Andrew's decision of 2026-12-28).
  `GET /v1/tasks/{id}` returns the folded records as `task.usage`. Totals and
  prices come later: nothing here sums or prices them. Recording usage is rig's
  job, not this repository's. Upgrade in this order: deploy `rig-hq`, run
  `rig-hq admin reproject`, and only then let any rig record usage (see
  "Upgrading the task projection to rig-eventlog v0.6.0").
- The counter prefixes `usage.` and `cost.` stay reserved, since stored logs may
  hold such counters.
- Every task's counters are projected into `task_counters` (migration 0006),
  one row per counter name. Nothing reads the table yet, and the flow metrics
  never include usage counters.
- `internal/pricing` defines the pricing file: `{"currency": "EUR", "models":
  {"<model>": {"<metric>": {"amount_minor": 1500, "per": 1000000}}}}`, meaning
  `amount_minor` minor units per `per` units of the metric. It is validated
  when loaded, but no setting points at it and nothing applies it.

## Relay

`rig-relay` runs beside each developer's clone and forwards its rig events to
`rig-hq` (`docs/design.md`, "Ingestion"). Run `rig-relay` without arguments for
the full usage. With the `rig` plugin dispatch, `rig relay …` runs
`rig-relay …`. To onboard a clone, use `install` (below); to run in a terminal
instead, store a credential once with `rig-relay login`, then
`rig-relay run --repo DIR`.

An error from `rig-relay` starts with `rig-relay: ` and, for a subcommand, the
command name, for example `rig-relay: install: --repo is required`. A usage
error exits 2 and any other failure exits 1.

**Shared login.** Relays on one machine that send to the same server can share
one OIDC login: they renew it in turn, each reading the saved login again first.
All of them need this version; an older one still renews without waiting and can
stop and restart. While a renewed login cannot be saved (a locked keychain,
say), the relay holding it keeps working and retries the save, and the others
wait and send their events later; `install` and `status` give up after 30
seconds. If that relay stops before the save succeeds, run `rig-relay login`
again.

**Onboarding.** An admin invites a developer to a team (builtin mode):

    rig-hq admin team invite TEAM --subject S

The developer then runs, in a clone, either of the two forms the command
prints:

    rig relay install --invite -                  # paste the invite on stdin
    RIGHQ_RELAY_INVITE='<url>#rhqi_…' rig relay install   # the invite from the environment

(`<url>#rhqi_…` is the whole invite; its address is the server for that run.)
One `install` redeems the invite, signs the developer in, registers the repo
with the team (and asks to join the team when the developer is not a member),
mints this clone's service token, syncs the history, installs the service and
checks that the developer can see the repo. Without an invite it uses the
stored developer credential. The team is the first that applies of `--team`,
the clone's saved team, the invite's team, the saved default team and the
developer's only team; with several teams and none of these it exits 2 and
lists them. The repo key comes from `--remote`, else the clone's saved remote,
else `origin`; with no `origin` and other remotes it exits 2 naming `--remote`.
Saved choices live in the relay config file, never in the repository. A team the
developer has not joined, or a repo mapped to another team, needs admin
approval: `install` then ends in `approval_required` with the admin commands to
run. While the developer waits to join a team, events from a repo mapped to no
team still sync. A repo mapped to another team refuses the service token (403
`REPO_NOT_REGISTERED`): `install` stops before syncing or installing the
service, and must be run again after approval.

`rig relay status [--repo DIR] [--json]` shows the same picture without syncing
or writing anything: server, subject, developer credential, service token,
team and registration, service, last acknowledged sync and the one next action
when something blocks. `install --json` and `status --json` print exactly one
JSON document on stdout, whatever the exit code, and never prompt. No output
contains an invite or a token.

Running `install` again is the repair path: it stops the service, renews the
service token (revoking the replaced one), repeats a registration or join
request that is still pending, syncs and restarts. `rig relay uninstall --repo DIR` stops
and removes the service and revokes the clone's service token; it keeps the
synced history, team access, the checkpoint and the developer credential. If
the server cannot be reached, it keeps the token entry, prints the token id and
`rig-hq admin token revoke ID`, and exits 1; running `uninstall --repo DIR` again retries.

Every `install` and `status` ends in one state, with this exit code:

| State | Meaning | Exit |
|---|---|---|
| `ready` | the repo is visible and the checkpoint is acknowledged | 0 |
| `ready_empty` | the repo is registered and the clone has no events yet | 0 |
| `approval_required` | your registration or join request is pending; `next_action` lists the admin commands | 3 |
| `sign_in_required` | no developer credential, or it is expired, rejected or lacks `rig.read` | 4 |
| `sync_failed` | the sync failed, or (`status`) the service is not running | 5 |
| `not_visible` | the developer cannot see the repo's events yet: not registered, the mint was refused, or events are not yet synced; follow `next_action` | 6 |
| `not_installed` | `status` only: no service and no service token | 7 |

A usage error exits 2 (`--json` state `usage`) and any other failure exits 1
(state `error`).

**Install.** `rig-relay install [--repo DIR] [--invite INVITE|-] [--remote NAME]
[--team T] [--from-start] [--json] [--interval D | --timer D] [--rig PATH]
[--server URL] [--config FILE] [--store keychain|file] [--store-file PATH]`
keeps the relay running for one clone. It needs a developer credential for the
server (from an invite, or `rig-relay login` first) and a `rig` binary on
`PATH` or given with `--rig`. The service is named from the first 12 hex characters of
the SHA-256 of the clone's resolved path, so each clone has its own, and the
service is written with the resolved settings as explicit flags
(`--repo`, `--rig`, `--server`, `--config`, `--store`, `--store-file`,
`--credential` naming the clone's service token, and
`--interval` in loop mode), so it does not depend on your shell environment.
`--timer D` (at least `1m`) runs one scan every D instead of a long-running
loop and cannot be combined with `--interval`.

- Linux writes systemd user units under `~/.config/systemd/user` (or
  `$XDG_CONFIG_HOME/systemd/user`): `rig-relay-<id>.service`, with
  `Restart=on-failure` and a 30-second restart delay in loop mode, and in
  `--timer` mode a oneshot service plus `rig-relay-<id>.timer` (first run one
  minute after boot, then every D). It enables and starts the unit. If the
  user manager does not outlive your login, it prints the
  `loginctl enable-linger` command to run; it never runs it. Check with
  `systemctl --user status rig-relay-<id>.service` (or the `.timer`) and read
  logs with `journalctl --user -u rig-relay-<id>.service`. With
  `--store keychain` after a reboot, the keyring may be locked until you log
  in; use `--store file` for an unattended service.
- macOS writes a LaunchAgent,
  `~/Library/LaunchAgents/io.github.aindriub.rig-relay.<id>.plist`, with
  `RunAtLoad` and `KeepAlive` on unsuccessful exit in loop mode, or
  `StartInterval` in `--timer` mode. Output goes to
  `~/Library/Logs/rig-relay/<id>.log`, which is not rotated. Check with
  `launchctl print gui/$(id -u)/io.github.aindriub.rig-relay.<id>`. With
  `--store keychain` it asks you to run `rig-relay run --once --repo DIR` once
  in a terminal to approve keychain access. The macOS install was verified on a
  real Mac running macOS 27. macOS shows a "background activity" notice on
  install, and rig-relay must stay allowed under System Settings → General →
  Login Items & Extensions or launchd will not run it. Install fails, naming
  the label, when the agent does not load or is switched off there; allow
  rig-relay in that list and run install again.

**Environment.** The relay labels its machine so rig-hq can show where a task
was worked. Set it with `--environment LABEL` (on `run` and `install`), the
`RIGHQ_RELAY_ENVIRONMENT` variable, or `environment` in the relay config file,
in that order of precedence. With none of these the default is the machine's
`LocalHostName` on macOS and otherwise the hostname up to the first `.`. A
label is 1 to 128 bytes of valid UTF-8 with no NUL; `install` and `run` fail on
a bad explicit label. Both `install` and `run` print the label they will send
and where it came from. `install` writes `--environment` into the service only
when the label came from the flag or `RIGHQ_RELAY_ENVIRONMENT`; a label from
the config file or the hostname is not written, so editing the config file
takes effect on the running service without a reinstall.

**When the relay reads.** Every `--interval` the relay looks at the modified
time and size of a few files: rig's refs, the branches, and the workflow file,
`~/.rig/config.json` and the repository's git config. It runs rig only when one
of them has changed. It also scans for events on its first cycle, with
`--once` or `--from-start`, while no cursor is saved, five minutes after the
last scan, and after the machine has slept. A scan whose rig prints nothing for
60 seconds is stopped and retried.

**Workflow definition.** At start, and again when the workflow file,
`~/.rig/config.json` or the git config changes, the relay runs
`rig workflow show --json`, and sends the workflow name, version and declared
definition (`initial`, `transitions`, final states) in the ingest envelope's
`source.workflow`. rig's `$` pseudo-states, such as `$previous`, are left out.
It logs `workflow ... definition=sent`, or `definition=none reason=...` when
rig gives no usable definition. A missing or unusable definition never stops
the relay; only a missing workflow name or version does. rig-hq drops an
invalid definition with a warning and still commits the events. When one event
fits a batch only without the definition, it goes alone in a batch without it
and the relay logs a warning with `definition=none`.

Installing again for the same clone replaces the service with the new settings
and restarts it, and switching between loop and timer mode removes the other
mode's files. `rig-relay uninstall --repo DIR` stops and removes the service
(`not installed` if there is none) and revokes its service token, as described
under Onboarding. The developer credential and cursors stay, so a later install
resumes where the relay stopped.

## Upgrading to 0.2.0

0.2.0 adds migrations 0005 (`task_transitions`, `started_at`, `closed_at`) and
0006 (`task_counters`); `serve` and `migrate` apply them. They add tables and
columns but do not fill them from events already stored, so after deploying run
once:

    rig-hq admin reproject

Until then existing tasks have null `started_at` and `closed_at`, and the flow
metrics see nothing for them. `reproject` also sets `ingested_at` to the time it ran on every task it
refolds, so the task API's `ingestedAt` shows that time afterwards. New events are projected as they arrive.

Counter names and the created or transition states of an ingested event are now
limited to 256 bytes; a longer one is rejected with 422 `INVALID_EVENTS`.

## Upgrading to 0.4.0

**Breaking: upgrade rig-hq before the relays.** A 0.4.0 relay sends
`source.environment` on every batch, and an older rig-hq refuses the whole
batch with 400 `MALFORMED_BODY`. There is no relay fallback, so deploy the
server first and then upgrade the relays. Older relays keep working against
0.4.0; they just send no label.

`serve` and `migrate` apply migration 0008 (`sources.environment`, nullable)
and migration 0009 (`events_task_pos_idx`). Migration 0008 needs no
`admin reproject`. Migration 0009 builds its index without `concurrently`, so
it holds a write lock on `events` while it runs; ingest waits until it
finishes, which takes longer on a large events table. Run it in a quiet period.

Ingest now commits each batch in one transaction. After deploying this build,
run `rig-hq admin reproject` once.

## Upgrading to 0.5.0

**Upgrade rig-hq before the relays.** A 0.5.0 relay sends a
`source.workflow.definition` member, and an older rig-hq refuses the whole
batch with 400 `MALFORMED_BODY`, which stops the relay. Deploy the server
first, then the relays. Older relays keep working against 0.5.0; they just
send no definition.

`serve` and `migrate` apply migration 0010, which creates one small table,
`workflow_definitions`. It locks neither `events` nor `tasks`. No
`admin reproject` is needed. A definition appears on `/v1/workflows` only after
each relay has restarted on the new version.

## Upgrading to 0.8.0

0.8.0 adds migration 0015 (invites; `repo_key` and `parent_token_id` on
`tokens`); `serve` and `migrate` apply it. Set `RIGHQ_PUBLIC_URL` to use
`admin team invite`, and `RIGHQ_UI_URL` to get `ui_url` on `/v1/me`.

**Registration changed.** `POST /v1/repo-registrations` used to map a repo at
once for any member of the team. It now does so only when the repo is mapped to
no other team; a member registering a repo already mapped to another team gets
a pending request (202) that an admin approves. Existing mappings are
unchanged.

**Rolling back past 0.8.0:** an older `rig-hq` ignores `repo_key` and would
treat every service token as an unrestricted write token. Before rolling back,
revoke every token that has a `repo_key`, that is, every clone's service token
(they are named `relay:<repo>:<clone-id>` in `rig-hq admin token list`; revoke
each with `rig-hq admin token revoke ID`, or revoke the developer token that
minted them). Each clone then needs
`rig relay install` again after the server is upgraded.

## Upgrading the task projection to rig-eventlog v0.3.0

Upgrade every rig-hq instance that writes projections, then run the following
once with the server's database and final-state configuration.

    rig-hq admin reproject

This rebuilds existing tasks from stored events without changing the event
log. It also resets each rebuilt row's `ingestedAt` to the rebuild time.
Use `--repo KEY` to limit the rebuild to one repository. No schema migration
or relay replay is needed for events already stored by HQ.

Check a known task with `GET /v1/tasks/{id}?repo=KEY`. Its folded `task`
can now include `evals` (including superseded results) and the current
`claim` until release. Findings and notes retain their recorded `sha` when
present. Previously skipped, valid eval and claim events can advance
`updated` and affect stale-task counts. A recorded verdict alone does
not establish that a check passes at the current branch head.

## Upgrading the task projection to rig-eventlog v0.6.0

Upgrade in this order:

1. Deploy the new `rig-hq` on every instance that writes projections.
2. Run `rig-hq admin reproject` once, with the server's database and
   final-state configuration.
3. Only then let any rig record usage.

An older `rig-hq` counts `usage` events as skipped, which hides both workflow
checks and review requests for that task.

The reproject works as in the v0.3.0 upgrade above: it rebuilds tasks from the
stored events, resets `ingestedAt`, and needs no schema migration or relay
replay. `GET /v1/tasks/{id}` can then include:

| Field | Present when |
|---|---|
| `task.usage` | the log has a valid usage event |
| `task.external.seenParents` | a tracker sync showed the linked issue under a parent |
| `findings[].resolution` (`sha`, `reason`, `actor`, `at`, `amended`) | a finding was closed with a commit or a reason |

Two values can also change for a log that already holds newer events:

- A `finding-status` event with `amends` no longer changes the status, so a
  finding's `status` and `updated`, `openFindings` and `openBlocking` can differ.
- A valid usage event no longer adds to `task.skipped`, and it moves `updated`.
  An invalid one still counts as skipped, and so still hides workflow checks
  and review requests.

## Review requests in the task queue

A workflow can opt in by declaring `"reviewRequest": {"type": "string"}` under
`fields`. Use `rig workflow show --json` in the task checkout to confirm which
workflow is active. The helper requires Rig with `task situation` and `jq`. CI tests it with Rig v1.2.0.
Run it from the task checkout, using the exact HQ subject from the reviewer's
`GET /v1/me`. This identifier will be visible in the task log to everyone
who can read that task. Use only a subject suitable for that audience.

    /path/to/rig-hq/scripts/request-review TASK HQ_SUBJECT
    /path/to/rig-hq/scripts/request-review TASK --cancel

For a one-off pilot with a shared workflow, pass `--with-review-field` before
the task on both commands. This copies the active workflow to a temporary file
and adds the string field for that invocation only. The underlying workflow
and global config stay unchanged. The request itself persists in the task
log. A task needs a local commit on its configured task branch.

The helper reads the local task branch tip and declared stage results offline,
then records a versioned request using `rig task set`. The usual relay delivers
that field event to HQ. Repeating the command renews the request and its timer.
A replacement, cancellation or transition ends the previous request, including
when a task later returns to that step. Notes and claim changes leave it intact.
Use the command again to request review of a different revision.

### Optional branch observations

Upgrade HQ first (migration 0016). Run `rig-hq admin reproject` once for
pre-existing requests to bind them to their field event IDs. On the requesting
clone use `rig-relay run --review-heads` with the usual repo, credential and
server options. This is opt-in. The relay reads `rig task list --all --format json`
when one of the files above changes and at least every five minutes. In
between it sends the last result again every 30 seconds, as long as those files
are unchanged. A one-shot run reports once. Use an interval shorter than 90
seconds to maintain coverage.

Each separate empty-event batch carries task IDs, request fingerprints, local
branch tips and sample times. HQ requires the originating clone ID and writer
subject. It ignores late observations and expires reports after 90 seconds.
The reported clone tip can differ from a forge or another checkout. Branch
deletion, expiry and unavailable observations yield unknown freshness.
The request, wait timer and historical results survive branch changes.
A report failure never rewinds the event cursor.

### Workflow guidance

After migration 0017, enable `rig-relay run --workflow-checks` on the clone
sending task events. It works alongside `--review-heads`. The relay samples
`rig next --json`, without executing command gates, when one of the files above
changes and at least every five minutes, and sends the last result again every
30 seconds while they are unchanged. After a check that used much CPU, the next
waits 20 times as long, up to five minutes, so a change in a large repository
can take a while to show.

Only the latest event's clone and writer can report guidance for that task
and workflow. HQ drops it on the next event or after 90 seconds. It reports
the workflow action, role and reasons for individual blocked moves. Unknown
checks and claim failures make the result partial. Raw gate messages stay
local. An agent step does not establish that a process is running.

List, detail and child summaries expose `attention` only for valid active
requests. HQ matches the subject exactly after applying repository visibility.
A request can name an unknown subject and grants no access. The timer uses the
field event's writer timestamp. Incomplete folds and invalid requests are omitted.
A later evaluation or mismatched evidence reference suppresses the check summary
until a new request. Results are reported by the requesting writer and describe
that revision at request time. They never authorize a transition. The raw field
is history and can survive a transition, so clients should use `attention`.

Deploy the new HQ readers and projection writers before enabling the field.
New requests need no migration. Reproject any requests written with older
writers using the procedure above.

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
