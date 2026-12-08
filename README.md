# actual-opentodo-sync

[![GitHub License](https://img.shields.io/github/license/jeffjadulco/actual-opentodo-sync)](https://github.com/jeffjadulco/actual-opentodo-sync/blob/master/LICENSE)
[![CI](https://github.com/jeffjadulco/actual-opentodo-sync/actions/workflows/ci.yml/badge.svg)](https://github.com/jeffjadulco/actual-opentodo-sync/actions/workflows/ci.yml)
[![GitHub Release](https://img.shields.io/github/v/release/jeffjadulco/actual-opentodo-sync)](https://github.com/jeffjadulco/actual-opentodo-sync/releases/latest)

A small Go CLI that turns **Actual Budget schedules** into **OpenTodo tasks**,
and turns completed OpenTodo tasks back into **posted transactions in Actual**.

```mermaid
flowchart TB
    schedule["Actual: active schedule<br/>(name, amount, payee, account,<br/>next date, rule)"]
    task["OpenTodo: task labelled @payments<br/>(title, description, due date,<br/>repeat rule, origin link)"]
    posted["Actual: transaction posted<br/>for the occurrence"]
    done["OpenTodo: occurrence marked done"]
    advance["Actual: schedule advances"]

    schedule -->|"create / update"| task
    task -->|"user ticks the task"| posted
    posted -->|"completes"| done
    posted -->|"advances"| advance
    advance -.->|"next occurrence"| schedule
```

Nothing is ever deleted. The tool only creates tasks, edits them, completes
them and posts transactions.

## What it does

| Actual                                                                     | OpenTodo                                                                           |
| -------------------------------------------------------------------------- | ---------------------------------------------------------------------------------- |
| schedule with `completed = false`                                          | task with the `payments` label                                                     |
| schedule name (or payee)                                                   | task title                                                                         |
| payee, account, amount, schedule id                                        | task description                                                                   |
| `next_date`                                                                | task `due.date`                                                                    |
| `RecurConfig` (daily / weekly / monthly / yearly, interval, patterns, end) | task `recurrence` in OpenTodo's English rule grammar                               |
| link between the two                                                       | task `origin` = `{kind: "import", provider: "actual-schedule", id: <schedule id>}` |

- **Only active schedules are mirrored.** A schedule that is completed in
  Actual, or removed from it, gets its task closed. Completed schedules are
  never turned into new tasks.
- **Recurring schedules become recurring tasks.** `every day`, `every 2 weeks`,
  `every 15th`, `every last day`, `every 2nd tuesday`, `every last friday`,
  `until YYYY-MM-DD`, `for N times`, … A schedule without a repeat rule is
  mirrored without one.
- **Posting in Actual completes the task.** If Actual has a transaction linked
  to the schedule dated on the task's current due date (Actual's "Post
  transaction", or the automatic posting), the task's occurrence is completed
  in OpenTodo and the next occurrence is aligned with Actual's next date.
- **Completing the task posts the transaction.** When you tick the task,
  OpenTodo records the occurrence and moves a recurring task to its next date;
  the next sync posts the transaction in Actual for exactly that occurrence,
  which advances the schedule. Posting is idempotent: a transaction already
  linked to the schedule on that date is never posted twice.
- **No local state.** The link lives in the task's `origin` field, so the tool
  can run anywhere, on any schedule, without a database or state file. Creates
  use a deterministic `Idempotency-Key` derived from the schedule id, so two
  instances with full-scope tokens of the same OpenTodo account converge on one
  task per schedule instead of racing to create two.

## Requirements

- Go 1.24+ (to build) - the produced binary has no Go dependencies and is
  statically linked.
- **Node.js 22+ on the machine that runs the sync.** This is not optional:
  Actual Budget deliberately has [no HTTP API for budget data](https://actualbudget.org/docs/api/),
  so the only supported way to read schedules and post transactions is the
  official `@actual-app/api` package. The Go binary owns all sync logic and
  talks to a small helper (`helper/actual-api.mjs`) that holds that one
  dependency. Node is only a transport to Actual; everything else is Go.
- An Actual server with a budget-scoped **API key** (or the server password)
  and the budget's **Sync ID**.
- An OpenTodo server and a **full-scope API token**. The target account should
  not use end-to-end encryption (the REST API refuses plaintext writes on such
  accounts).

## Setup

```sh
# 1. Build the Go binary
go build -o bin/actual-opentodo-sync .

# 2. Install the helper's one dependency (once)
npm install --prefix helper

# 3. Configure
cp .env.example .env
$EDITOR .env

# 4. Verify, rehearse, run
./bin/actual-opentodo-sync check
./bin/actual-opentodo-sync sync --dry-run
./bin/actual-opentodo-sync sync
```

Credentials:

- **Actual API key**: Actual → Settings → General → Security → API keys → Add
  key. Copy the Sync ID from Settings → Show advanced settings.
- **OpenTodo token**: OpenTodo → Settings → Integrations → API tokens → New
  token, access _full_.

## Commands

```
actual-opentodo-sync [sync] [flags]   reconcile both sides (default)
actual-opentodo-sync check [flags]    validate config, credentials, versions; report task counts
actual-opentodo-sync version          print the version
```

| Flag              | Meaning                                                            |
| ----------------- | ------------------------------------------------------------------ |
| `--env-file PATH` | load a specific .env (default: `./.env` if present)                |
| `--dry-run`       | print what would change; write nothing anywhere                    |
| `--pull`          | only Actual → OpenTodo; never post transactions                    |
| `--push`          | only OpenTodo → Actual; never create or edit tasks                 |
| `--interval D`    | keep running and sync every `D` (`15m`, `1h`); unset means one run |
| `--verbose`       | debug logging on stderr                                            |

In one-shot mode the exit status is non-zero when any schedule failed, so
cron/systemd notice. In continuous mode the process stays up, logs failed runs
and retries at the next interval.

## Configuration

Everything is read from the environment, with an optional `.env` file that
never overrides real environment variables.

| Variable                        | Required | Default                                           | Meaning                              |
| ------------------------------- | -------- | ------------------------------------------------- | ------------------------------------ |
| `ACTUAL_SERVER_URL`             | yes      |                                                   | Actual server base URL               |
| `ACTUAL_SYNC_ID`                | yes      |                                                   | budget Sync ID                       |
| `ACTUAL_API_KEY`                | one of   |                                                   | budget-scoped API key                |
| `ACTUAL_PASSWORD`               | one of   |                                                   | server password                      |
| `ACTUAL_BUDGET_PASSWORD`        | no       |                                                   | end-to-end encryption password       |
| `ACTUAL_DATA_DIR`               | no       | user cache dir, else temp, else `./.actual-cache` | local budget cache                   |
| `OPENTODO_URL`                  | yes      |                                                   | OpenTodo base URL                    |
| `OPENTODO_TOKEN`                | yes      |                                                   | API token (full scope for writes)    |
| `OPENTODO_PROJECT_ID`           | no       |                                                   | project for newly created tasks      |
| `PAYMENT_LABEL`                 | no       | `payments`                                        | label owned by this tool             |
| `SYNC_INTERVAL`                 | no       | unset (one run)                                   | same as `--interval`, for containers |
| `ACTUAL_LOOKBACK_DAYS`          | no       | `180`                                             | transaction search window            |
| `ACTUAL_HELPER_TIMEOUT_SECONDS` | no       | `180`                                             | per-call Actual timeout              |
| `NODE_PATH`                     | no       | `node`                                            | Node executable                      |
| `ACTUAL_HELPER_PATH`            | no       | next to binary, then `./helper`                   | helper script                        |

## Run continuously

Add `--interval` (or `SYNC_INTERVAL`) and the process stays in the foreground,
syncing immediately and then every interval until it gets SIGINT/SIGTERM:

```sh
./bin/actual-opentodo-sync sync --interval 15m
```

Every iteration opens a fresh connection to Actual, so changes made in the
Actual or OpenTodo UI are picked up at the next tick. A failed run is logged and
retried after the interval instead of ending the process.

Docker is the easiest way to keep it running: `--restart unless-stopped` brings
the container back after a reboot or crash, and a volume keeps the downloaded
budget between runs.

```sh
docker build -t actual-opentodo-sync .
docker run -d --name actual-opentodo-sync \
  --restart unless-stopped \
  --env-file .env \
  -e SYNC_INTERVAL=15m \
  -e ACTUAL_DATA_DIR=/var/lib/actual-opentodo-sync/actual \
  -v actual-cache:/var/lib/actual-opentodo-sync/actual \
  actual-opentodo-sync sync
docker logs -f actual-opentodo-sync
```

Or use the included `docker-compose.yml`, which sets the restart policy,
interval and cache volume for you (`SYNC_INTERVAL` in `.env` overrides its
default of `15m`):

```sh
docker compose up -d --build
docker compose logs -f
```

The volume only caches the budget, so it is safe to delete; without it each run
downloads the budget again.

## Run it with an external scheduler

If you prefer one-shot runs, cron and systemd work too:

Cron:

```cron
*/15 * * * * cd /opt/actual-opentodo-sync && ./bin/actual-opentodo-sync sync >> /var/log/actual-opentodo.log 2>&1
```

systemd timer:

```ini
# /etc/systemd/system/actual-opentodo-sync.service
[Service]
Type=oneshot
WorkingDirectory=/opt/actual-opentodo-sync
ExecStart=/opt/actual-opentodo-sync/bin/actual-opentodo-sync sync
```

```ini
# /etc/systemd/system/actual-opentodo-sync.timer
[Timer]
OnCalendar=*:0/15
Persistent=true

[Install]
WantedBy=timers.target
```

Sync is convergent and idempotent, so running it often is safe and is the
intended way to pick up postings made in Actual.

## Docker

The image contains the static Go binary, Node 22 and the helper's installed
dependency:

```sh
docker build -t actual-opentodo-sync .
docker run --rm --env-file .env actual-opentodo-sync sync   # one run, then exit
```

## Troubleshooting

**`EPERM`/`ENOENT` creating the budget cache directory.** The sync picks a
writable cache directory automatically: `ACTUAL_DATA_DIR` if set, otherwise the
per-user cache dir, the temp dir, then `./.actual-cache`. If all are blocked
(common in sandboxes or locked-down Windows accounts), set `ACTUAL_DATA_DIR` to
a writable path, or in Docker mount a volume and point `ACTUAL_DATA_DIR` at it.

**`409 idempotency_conflict` on create.** OpenTodo derives a create's entity id
from the `Idempotency-Key`, the account and the collection. The sync uses the
deterministic key `actual-schedule-<schedule id>`, so a retry or another
instance replaying the same content gets the stored task instead of a second
one. A conflict means the key already belongs to a create with different
content: the task exists but the normal listing did not show it (it is in the
Trash, was written by an older build with a different `origin` shape, or the
other instance created it between this run's list and its create). The sync
recovers automatically: it lists tasks including the Trash, restores or adopts
the task whose `origin` (or `Schedule ID:` description line) names the
schedule, then aligns it. Only when the key belongs to a permanently purged task
does it create with deterministic fallback keys
(`actual-schedule-<id>-recovery-2`, then `-3`, `-4`); it never uses a random or
time-based key, so two instances cannot both create a task. The warning in the
output says which path was taken. If it keeps happening, run `check` to compare
the managed and duplicate counts on both machines.

**Duplicate tasks.** The sync never deletes tasks. If duplicates already exist,
it uses one per schedule (preferring an open task over a completed one) and warns
which task ids it leaves alone; `check` counts the extras so you can trash them
in OpenTodo. Running two instances (for example native Windows plus Docker) is
supported when both use full-scope tokens of the same OpenTodo account and the
same build. Different accounts cannot see each other's tasks, and an `agent`
token gets per-token idempotency keys, so each instance would create its own
task; the sync refuses `agent` tokens for that reason. Rebuild the Windows
binary and the container (`docker compose up -d --build`) after upgrading so
both sides run the fixed version.

## How the reconciliation stays correct

Each run, per active schedule `S` with OpenTodo task `T`:

1. **Mirror** - create `T` if missing (deterministic idempotency key
   `actual-schedule-<id>`; on a conflict, list tasks including the Trash and
   restore/adopt the task, or use a deterministic recovery key only when the key
   was permanently poisoned), otherwise update title/description/repeat
   rule/label/origin when they drift.
2. **Actual → OpenTodo** - if a transaction linked to `S` exists on
   `T.due`, complete that occurrence. The next occurrence is then set to
   `S.next_date`.
3. **OpenTodo → Actual** - if `T`'s series has a completed occurrence record on
   `S.next_date` and no transaction exists for it, post the transaction
   (`schedule/post-transaction`, the same handler the Actual UI uses). This
   advances `S.next_date`, and the loop repeats for any further completed
   occurrences.
4. **Align** - set `T.due = S.next_date`, so catches-ups and skips in Actual
   are reflected even if OpenTodo's own rule computed another date.
5. **Close** - schedules that became completed or disappeared close their
   task: the repeat rule is cleared first (so a recurring series does not just
   roll forward) and then the task is completed. Nothing is deleted.

`--dry-run`, `--pull` and `--push` skip the relevant steps.

## Limitations and notes

- **One task per schedule, not per occurrence.** OpenTodo's own recurring-task
  machinery records occurrences; the schedule is the unit that is mirrored.
- **OpenTodo cannot express every Actual rule.** Weekend shifting
  (`skipWeekend`), several days per month, and a monthly interval combined with
  day patterns have no exact equivalent. The closest rule is used and a warning
  is printed; because step 4 realigns the due date from Actual on every run,
  the task still fires on the right day.
- **Some one-off schedules are a single-occurrence rule.** Actual stores them
  as, for example, a yearly rule with one occurrence, so OpenTodo shows
  `every year for 1 time`; the task completes after that occurrence.
- **Actual is authoritative for presentation.** Renaming or rescheduling a
  mirrored task in OpenTodo is overwritten on the next sync; complete it there
  instead (or edit the schedule in Actual).
- **Only transactions linked to the schedule count.** A transaction typed in by
  hand, without the schedule link, does not complete the task.
- **OpenTodo tokens must be full-scope.** A `read` token works only with
  `--dry-run`; an `agent` token is refused because its idempotency keys are
  per-token and it cannot write every field the sync needs. `--pull` writes to
  OpenTodo, so it needs a token that can write too.
- **Existing duplicates are reported, not deleted.** The sync uses one task per
  schedule and warns about the others; `check` counts them. Trash the extras in
  OpenTodo when convenient.
- **Schedules without an account cannot be posted**; the tool warns and leaves
  the task alone.
- **No deletes.** Tasks are closed, never deleted; transactions are never
  deleted; schedules are never deleted.

## Development

```sh
go test ./...
go vet ./...
```

The test suite covers the recurrence translation and the full reconciliation
state machine against in-memory fakes of both APIs, including two concurrent
instances, Trash restoration and `409 idempotency_conflict` recovery.
