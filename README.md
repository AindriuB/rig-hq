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
- The relay uses `POST /v1/relay-tokens` to mint a **service token** for
  a specific clone. This requires `rig.repos:register`.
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

The statuses depend on workflow assessments. The relay service sends them by
default. For a foreground relay, use `rig-relay run --repo DIR --workflow-checks`.
Without a current assessment an open task is `unassessed`, unless another rule
puts it in `yours` or `stuck`.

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

One background service per user on a machine runs `rig-relay serve`. It forwards
rig events from allowed repos to rig-hq. Each repo keeps a separate event
position for each server. A failed delivery retries without stopping other repos.

If you already run older relays, [switch services](#switch-from-older-relays)
first. For a new setup, put `rig` on your `PATH` or pass `--rig PATH` to
`install`. Run `rig-relay` with no arguments for the full usage.

### Add a repo

In builtin mode, an admin can run `rig-hq admin team invite TEAM --subject S`.
From the clone, run the following command and paste the whole invite on stdin.

    rig-relay install --repo . --invite -

The invite supplies the server and signs you in. You can also supply it through
`RIGHQ_RELAY_INVITE`. If you already have a login, omit the invite. To sign in
with a developer token, use `rig-relay login --server URL --token` and supply
the token on stdin. For OIDC use
`rig-relay login --server URL --device --issuer URL --client-id ID`.
After signing in, add the clone and check its first delivery.

    rig-relay install --repo DIR --server URL --team TEAM
    rig-relay status --repo DIR

`install --repo` adds an exact rule for the selected repo. It asks before
allowing other uncovered remote URLs. If you decline, the selected rule stays
but the repo is held. Once allowed, the relay registers the repo with the
team, syncs and sets up the service. If approval is needed, follow the printed
admin instructions. Retry without the invite. Clear `RIGHQ_RELAY_INVITE` if
you set it. Use `--from-start` only to replay the whole feed.

- `--remote NAME` chooses the repo key. Otherwise the relay uses the saved
  remote or `origin`. Choosing a remote does not exempt the others from the rules.
- The relay tries `--team`, the saved choice for this repo, the invite, the
  matching rule, the saved default and your only team, in that order.
  If several teams remain, pass `--team`. The default in `config.json` applies
  only to the server named there. If it names none, the default applies only
  while no store or allow rule names another server.
- `--review-heads` enables branch observations for this repo and server.
  Omitting it keeps the saved choice. Use `--review-heads=false` to turn it off.

### Choose which repos to send

To set up just the service, unset `RIGHQ_RELAY_INVITE` and run
`rig-relay install`. An invite, even from the environment, tells install
to add the current folder when you omit `--repo`. Clear it before scanning.

With rig 1.6.0 or later, rig records repos in `~/.rig/repos/` when it writes
tasks or notes. The service watches that directory. To find older repos that
already use rig, run `rig-relay install --scan DIR` once over their parent
folder. Discovery grants no permission to send. Temporary repos are skipped
unless you add one explicitly with `install --repo DIR`.

Set exceptions before allowing an owner. For example, to keep one private
repo local, add its deny rule first.

    rig-relay deny github.com/acme/private
    rig-relay allow 'github.com/acme/*' --server https://hq.example --team tools
    rig-relay allow git.example.com/notes --server https://hq.example --team tools

An allow rule names one repo (`host/owner/name` or `host/name`) or a whole
owner (`host/owner/*`). Quote the wildcard. You can allow the same repo on
two servers. Each server must have a login and its own rules.

**Every fetch and push URL of every remote must be allowed for that server**
after Git rewrites the URLs. A personal fork can therefore hold a work repo.
A deny match on any remote blocks the service from sending to any server.
Deny rules ignore letter case.
The service rechecks before sending. With no rule, no remote or an unusable
remote, it holds the repo locally. Even the repo name stays on the machine.

Use `rig-relay status` to see what is held and why. The running service picks
up rule changes. To delete a rule, repeat the command with `--remove`.
Check for other matching allow rules before removing a deny rule.

    rig-relay allow 'github.com/acme/*' --server https://hq.example --team tools --remove
    rig-relay deny github.com/acme/private --remove

### Check delivery or stop sending

`rig-relay status` reads the service state and the last local snapshot for all
repos. It makes no server request. `rig-relay status --repo DIR` checks one
repo in detail. Add `--server URL` to pick a destination. With `--json`,
`install` and `status` write one JSON document to stdout. The following states
apply when adding or checking a repo.

| State | Meaning | Exit |
|---|---|---|
| `ready` | Delivery is up to date | 0 |
| `ready_empty` | The repo is registered and has no events yet | 0 |
| `approval_required` | A registration or join request awaits approval | 3 |
| `sign_in_required` | Sign in again or obtain `rig.read` access | 4 |
| `sync_failed` | Delivery failed or the service is down | 5 |
| `not_visible` | The repo's events are not yet visible to you | 6 |
| `not_installed` | The repo is off, held or has no installation | 7 |

Usage errors exit 2. Other errors exit 1. Follow `next_action` when present.
If a suggestion spells `rig-relay` as two words, use the hyphenated executable
and keep the arguments.

`rig-relay uninstall --repo DIR` turns the repo off at its known servers and
revokes its service tokens where safe. It keeps the service, developer login,
history and event positions. An owner rule cannot turn it back on. Use
`install --repo DIR` or an explicit `allow` for that exact repo and server.
A deny rule still wins. If revocation fails, retry the command or follow
the printed instructions for the token ID. If another repo starts using
the login during uninstall, the final check keeps it and exits 1.
If an unreadable saved folder leaves token ownership uncertain, uninstall
keeps the token, names it, exits 1 and suggests retrying
`rig-relay uninstall --repo OLD_DIR` once the folder is readable.

`rig-relay uninstall` stops and removes the machine service. Settings,
credentials and event positions stay in place.

### Switch from older relays

1. Unset `RIGHQ_RELAY_INVITE` before running `rig-relay install` so it
   cannot redeem an invite. It lists old services and exits 1 before making
   changes if any can run or their state is uncertain. It names each one
   and prints the commands to stop it and keep it off.
2. Stop each old service and keep it off with the commands printed for it.
   Save the names and file paths if you may want to switch back. Stop any
   relay you started from a script or terminal yourself. The search misses
   those. While another sender holds the lock, the repo shows as
   `waiting_for_lock`. The service waits to avoid sending it twice.
3. Run `rig-relay install` again. It lists stopped services and leaves their
   files in place. Check the settings and run the suggested `install --repo`
   commands for repos you want to add. Check `rig-relay status`.

**Why an unrelated job can block installation.** If the relay cannot parse
a command as a relay invocation but finds `rig-relay` followed anywhere by
the word `run`, it asks the service manager about the job. Even `/run/app.pid`
counts. A job that can run blocks installation. A readable file that merely
mentions `rig-relay` may produce a warning or no output.

Use the actual label or units from the output. On macOS, disable the old
agent for future logins. Run the second command if it is loaded.

    launchctl disable "gui/$(id -u)/LABEL"
    launchctl bootout "gui/$(id -u)/LABEL"

On Linux, disable the service and any triggers listed with it. For example,
omit the timer here if the service ran continuously.

    systemctl --user disable --now rig-relay-ID.timer rig-relay-ID.service

Each repo resumes at its saved position. Where the server issues tokens per
repo, the relay requests one new token for each repo. A shared OIDC login
needs no new service token.

If the relay cannot tell whether an old service sends the repo, both
`status --repo DIR` and `uninstall --repo DIR` exit 1. For a confirmed sender,
`uninstall --repo DIR` also exits 1. In either case it changes nothing and
ends no login. For a confirmed sender, `status --repo DIR` reads local delivery
records. It reports `ready` (0) if the last delivery succeeded and
`sync_failed` (5) if it has no delivery more recent than the last failure.

**To switch back**, run `rig-relay uninstall` first. Restore the old binary
at the path in each saved service file if you replaced it. On macOS, use the
original label and plist.

    launchctl enable "gui/$(id -u)/LABEL"
    launchctl bootstrap "gui/$(id -u)" "$HOME/Library/LaunchAgents/LABEL.plist"

On Linux, run `systemctl --user enable --now rig-relay-ID.service` for a
continuous job. For a scheduled job, enable and start its timer instead with
`systemctl --user enable --now rig-relay-ID.timer`.

### Moved or copied folders

A clone ID belongs to one Git directory. If you move or copy that directory,
the service holds the new folder at every server. Check `rig-relay status`
for both paths and the reason. A held copy also makes `install --repo` and
`status --repo` exit 7. Give it its own ID before installing it.

    rig-relay new-id --repo DIR

If `new-id` is interrupted, run it again. It makes no server request.
It keeps the event position and leaves the original login alone. Open tasks
show no workflow checks until their next event. If two folders share an ID
with no recorded owner and only one is on, that one keeps the ID. The off
folder needs `new-id` before you reinstall it.

- Each server record keeps its own chosen remote. For missing choices, the
  relay first checks the old ID in `config.json` if it names this folder.
  Next it uses this folder's saved remotes if they agree, then the original
  folder's record, then the old ID's remote in `config.json`.
- Off settings carry over. If a remote was chosen and the original was off
  at one of two servers, the copy is off at both. `new-id` prints the command
  to turn it on. If the original has no local record, as with a copy from
  another machine, `new-id` says the copy inherited no off setting. Check the
  allow rules first.

**Stop old relays first, including those in other worktrees.** For a gone or
replaced folder recorded only in `config.json`, uninstall can miss an old
relay using the same Git directory from another worktree and revoke its login.
If the original folder is gone for good, run `rig-relay uninstall --repo OLD_DIR`
to end its old login.

### Service files and settings

The default settings directory is `~/Library/Application Support/rig-relay`
on macOS and `$XDG_CONFIG_HOME/rig-relay` (usually `~/.config/rig-relay`) on
Linux. With `--config FILE`, the other settings files sit beside that file.

- `machine.json` holds rules, repo settings and the choice of login store
  for each server. `status.json` holds the last service snapshot. Neither
  contains tokens. Only `new-id` adds to `config.json`. When there is a
  chosen remote, it saves that remote with the folder path under the new
  ID so older relays can find it.
- On macOS the LaunchAgent is
  `~/Library/LaunchAgents/io.github.aindriub.rig-relay.machine.plist`.
  Read `~/Library/Logs/rig-relay/machine.log`. Leave rig-relay allowed in
  System Settings → General → Login Items & Extensions.
- On Linux the user unit is `~/.config/systemd/user/rig-relay-machine.service`
  or `$XDG_CONFIG_HOME/systemd/user/rig-relay-machine.service`. Read the log
  with `journalctl --user -u rig-relay-machine.service`. To keep the user
  service running while logged out, run `loginctl enable-linger "$USER"`.

`install --timer` was removed. Use `rig-relay install --interval 30s` to
change the scan interval for all repos. For a single foreground sender,
use `rig-relay run --repo DIR` with a stored login. Add `--once` for one cycle.
Foreground `run` does not require an allow rule. It checks deny rules and
off settings only when `machine.json` supplies the server. A server from
`--server`, `RIGHQ_RELAY_SERVER` or `config.json` bypasses those checks.

**Shared login.** Repos on one server can share an OIDC login. If the relay
cannot save a renewal, it retries. If it stops before the save succeeds,
sign in again. The default store is the keychain. Use `--store file` with
`--store-file PATH` for a private file store.

**Environment.** The relay labels events with the machine's short hostname
by default (LocalHostName on macOS). To override it, set
`RIGHQ_RELAY_ENVIRONMENT` or the `environment` field in `config.json`.
The variable takes precedence. An explicit label must be 1 to 128 bytes
of valid UTF-8 with no NUL.

**When the relay reads.** Each cycle checks for changes to rig refs, branch
tips and settings. The relay scans for events on the first cycle, when the
rig refs change, when there is no saved position or when it detects sleep.
It also scans on the first cycle after five minutes without a scan. If rig
prints nothing for 60 seconds during a scan, the relay stops it and retries.

**Delivery and gaps.** Large scans use a private temporary file after roughly
4 MiB of buffered events. Allow space for the remaining scan in the system
temporary directory. The relay advances its cursor only after every batch
has a complete receipt. If a proxy returns a malformed success response,
a continuous run retries the same batch with backoff. A one-off run
(`--once`) exits 1 with the cursor unchanged. A receipt can list up to
4,096 missing ranges and stays under 1 MiB. `gapsTruncated: true` means more ranges exist.
Duplicate deliveries update source liveness and rebuild missing task rows. A task's `ingestedAt` changes
when new events are projected or an administrator runs `admin reproject`.

**Workflow definition.** At start, and again when the workflow file,
`~/.rig/config.json` or the git config changes, the relay runs
`rig workflow show --json`, and sends the workflow name, version and declared
definition (`initial`, `transitions`, final states) in the ingest envelope's
`source.workflow`. rig's `$` pseudo-states, such as `$previous`, are left out.
It logs `workflow ... definition=prepared`, or `definition=none reason=...` when
rig gives no usable definition. The relay needs a workflow name and version
to start sending, but the definition is optional. rig-hq drops an
invalid definition with a warning and still commits the events. When one event
fits a batch only without the definition, it goes alone in a batch without it
and the relay logs a warning with `definition=none`.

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
`rig-relay install --repo DIR` again after the server is upgraded.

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
pre-existing requests to bind them to their field event IDs. For the service, run
`rig-relay install --repo DIR --review-heads`. For a foreground sender, use
`rig-relay run --repo DIR --review-heads`. This is opt-in.

The relay reads `rig task list --all --format json`. A change to rig refs,
branches or settings makes a new read due, as does five minutes since the
last read. With no change, the last observations are due for a resend after
30 seconds. The relay checks these times on each cycle. A one-shot run
reports once. Use an interval well below 90 seconds to maintain coverage.

Each separate empty-event batch carries task IDs, request fingerprints, local
branch tips and sample times. HQ requires the originating clone ID and writer
subject. It ignores late observations and expires reports after 90 seconds.
The reported clone tip can differ from a forge or another checkout. Branch
deletion, expiry and unavailable observations yield unknown freshness.
The request, wait timer and historical results survive branch changes.
A report failure never rewinds the event cursor.

### Workflow guidance

After migration 0017, the service sends workflow checks by default.
For a foreground sender, use `rig-relay run --repo DIR --workflow-checks`.
It works alongside `--review-heads`. The relay reads `rig next --json`
without executing command gates. It uses the same read and resend schedule
as branch observations. For both, the relay delays the next read by 20 times
the CPU time of the last one, up to five minutes. Changes in a large repo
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
