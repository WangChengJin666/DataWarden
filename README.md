# DataWarden

**English** | [简体中文](README.zh-CN.md)

A data audit and change-ticket platform for engineering teams. It gives developers
**controlled, read-only access** to production databases; every write must go through an
**approval ticket**, and the platform generates the rollback statements automatically from
the pre-execution snapshot. Everything is logged and auditable.

Supported data sources: MySQL, PostgreSQL, Redis, MongoDB.

> DataWarden connects to — and can modify — production databases. Read
> [SECURITY.md](SECURITY.md) before deploying.

## Table of Contents

- [Features](#features)
- [UI and Roles](#ui-and-roles)
- [Getting Started](#getting-started)
- [Workflow](#workflow)
- [Key Concepts](#key-concepts)
- [Security Notes](#security-notes)
- [API](#api)
- [Tech Stack](#tech-stack)
- [Documentation and License](#documentation-and-license)

## Features

| Feature | Description |
|---|---|
| Read-only queries on four data source types | SQL (MySQL / PostgreSQL), MongoDB, Redis. Statement allowlist, enforced row limits, timeouts, result handling (currently unmasked) |
| Change tickets | Submit → DBA approval → automatic execution. Rollback statements are generated from the pre-execution snapshot; a failure triggers automatic reverse-order rollback |
| Scheduled execution | Optionally set a planned time at submission (platform-local time, max 30 days ahead); after approval the background worker executes it on time, with a 24-hour catch-up window |
| Cross-datasource promotion | A successfully executed ticket can be promoted to **any other datasource of the same type** (e.g. staging → production), producing a new ticket that still needs approval |
| Environment labels | Datasources can be tagged Test / Staging / Production (`/envs`, maintained by DBAs). Labels are display-only and take part in no validation |
| Live statement validation | The query page and the ticket page validate as you type: `POST /sql/validate` runs a zero-cost offline check, then asks the target database to parse the statement if you have a grant. Blocking errors disable the Execute / Submit button |
| Grant requests and approval | Grants are per datasource; the approver sets the expiry and the export permission. Grants take effect immediately and expire automatically |
| Excel export | Approved per (grant, datasource). Datasources without an approved export can only be viewed online |
| Login and identity | Username/password login; optional DingTalk QR login, where organization members are auto-provisioned (as `developer`). A nightly directory sync disables accounts of people who have left |
| Notifications | Grant requests and ticket events are pushed to a DingTalk group. Configuration is superadmin-only |
| MCP server | AI clients and scripts connect with a personal access token. The write capability stops at "submit a ticket" |
| End-to-end audit | Queries, changes, approvals, account operations, tokens and notifications are all recorded and searchable by superadmins |
| Accounts and roles | Developer / DBA / Superadmin. Account management is superadmin-only. Accounts may carry a display name (display only, never used for authorization) |

## UI and Roles

The sidebar is organized as two levels (category → page) and is filtered by role:

| Category | Page | Route | Visible to |
|---|---|---|---|
| Daily query | Query | `/query` | All |
| Daily query | Request access | `/apply` | Developers (admin roles are exempt from grants, so the entry is not rendered) |
| Data change | New ticket | `/changes/new` | All |
| Data change | My tickets | `/changes/mine` | All |
| Data change | Ticket review | `/changes/review` | DBA / superadmin |
| Security | Grant review | `/review` | DBA / superadmin |
| Security | Grants | `/grants` | DBA / superadmin |
| Security | Datasources | `/datasources` | DBA / superadmin |
| Security | Environments | `/envs` | DBA / superadmin |
| System | Access tokens | `/tokens` | All |
| System | Users | `/users` | Superadmin |
| System | Groups | `/groups` | Superadmin |
| System | Notifications | `/settings/notify` | Superadmin |
| System | DingTalk login | `/settings/dingtalk` | Superadmin |
| System | Audit log | `/audit-logs` | Superadmin |

> **"Grant review" (`/review`) and "Ticket review" (`/changes/review`) are two different pages**:
> the first approves query grants, the second approves data change tickets.

Developers see only "Daily query" and "Data change"; DBAs additionally see "Security".
The "System" category is visible to every role, with pages filtered by role.

## Getting Started

### Option 1: Docker (recommended, quickest look)

You only need Docker and Docker Compose.

```bash
cp .env.docker.example .env.docker
openssl rand -base64 48        # put the output into JWT_SECRET, and set POSTGRES_PASSWORD
openssl rand -base64 32        # put the output into DATAWARDEN_MASTER_KEY (required; encrypts datasource passwords)
docker compose --env-file .env.docker up -d --build
docker compose --env-file .env.docker ps   # wait until backend is healthy
```

Open http://localhost:8081 and log in with a demo account:

| Username | Password | Role |
|---|---|---|
| `admin` | `admin123` | superadmin |
| `dba` | `dba123` | dba |
| `dev` | `dev123` | developer |

> ⚠️ These are **public demo accounts, for local evaluation only**. For production,
> follow the checklist in [SECURITY.md](SECURITY.md): change the passwords, enable TLS,
> and give every datasource a least-privilege account.
> The seed script uses `ON CONFLICT DO NOTHING`, so changing a password will not be reverted;
> to start over, run `docker compose --env-file .env.docker down -v`.

Default ports: frontend `8081`, backend `8080`, PostgreSQL `5432`. If they conflict, change
`FRONTEND_PORT` / `BACKEND_PORT` / `POSTGRES_PORT` in `.env.docker`.

### Option 2: Run from source

**Prerequisites**: Go 1.27+ (`go.mod` declares `go 1.27.4`), PostgreSQL 16, Redis 7, Node.js 20+.

```bash
# Backend
cp .env.example .env.local     # fill in DATABASE_URL / TEST_DATABASE_URL / TEST_REDIS_ADDR / DATAWARDEN_MASTER_KEY
openssl rand -base64 32        # put the output into DATAWARDEN_MASTER_KEY (required; startup fails without it)
go run ./cmd/server            # migrations run automatically; listens on :8080

# Frontend (in a second terminal)
cd web && npm install && npm run dev   # :5173, /api is proxied to :8080
```

**Create the first account** (the application itself never creates accounts):

```bash
# A. Let migrations create the schema, then insert a superadmin by hand (recommended)
createdb -h <host> -U <user> datawarden
psql -h <host> -U <user> -d datawarden -c "
INSERT INTO app_user (username, email, password_hash, role, status)
VALUES ('admin', 'admin@example.com', '<bcrypt-hash>', 'superadmin', 'active');"

# B. Use scripts/init.sql (requires superuser; creates the database, schema and demo accounts)
psql -h <host> -p 5432 -U <superuser> -f scripts/init.sql
```

Once you have a superadmin, create all other accounts from the "Users" page — no more SQL needed.

**Common commands**:

```bash
go build ./...                 # build
go vet ./...                   # static analysis
go test ./...                  # full test suite (integration tests skip when PG / Redis are unset)
go test ./... -short           # unit tests only, no external dependencies
cd web && npm run lint         # actually tsc --noEmit
cd web && npm run build        # output in web/dist
```

> `go test` does not read `.env.local`; run `source .env.local` before integration tests.
> `TEST_DATABASE_URL` must differ from `DATABASE_URL` — the tests create and drop tables.

### Smoke test

```bash
# Without a token this must return 401
curl -s -o /dev/null -w "%{http_code}\n" http://localhost:8080/api/v1/datasources

TOKEN=$(curl -s -X POST http://localhost:8080/api/v1/login \
  -H "Content-Type: application/json" \
  -d '{"username":"admin","password":"<your-password>"}' | jq -r .token)

curl -s http://localhost:8080/api/v1/datasources -H "Authorization: Bearer $TOKEN"
```

## Workflow

1. **Superadmin creates groups and accounts**: Users → New user, pick a role and a group; the initial password is shown once
2. **DBA configures a datasource**: Datasources → New, fill in the connection, enable "open for requests" and set a maximum duration
3. **Developer requests access**: Request access → pick a datasource → enter duration and reason → submit (no database selection)
4. **DBA approves**: Grant review → approve → the grant takes effect immediately, no restart
5. **Developer queries**: Query → pick datasource and database → execute (all tables in that database are readable)
6. **When data must change**: New ticket → DBA approves and executes → results and the rollback entry live on the ticket

## Key Concepts

### The grant granularity is the datasource, not the database or table

Approval grants read access to every database and table under that datasource. The stored
scope is fixed to `*`, producing the Casbin policy `ds:<datasource-id>:*:*`. Rationale: which
tables exist is decided by the database, and applying per database only turns a typo in a
database name into "403 after switching databases", which neither side can explain — while
giving no stronger security guarantee.

The `tables` field in a SQL request body is **optional audit metadata and does not participate
in authorization** — the tables a SQL statement actually touches are decided by the database,
and authorizing by request body would let a user under-report one table to bypass checks.

### When a grant expires

Casbin policies live in memory and are maintained through two paths:

| Scenario | Trigger | Latency |
|---|---|---|
| Expiry | Background full rebuild from `grant_record` (`AUTHZ_REFRESH_SEC`, default 60s) | ≤ 1 minute |
| Immediate revocation | "Revoke" on the Grants page | Immediate |
| Open-query switch turned off | "Open query" switched off on the Datasources page (policies are rebuilt) | Immediate (at most one refresh interval if the rebuild fails) |

### The open-query switch (off by default)

A datasource carries an "Open query" switch that DBAs toggle on the Datasources page. Once it
is on, **every developer can query that datasource without requesting access**, exactly as if
they held a full-datasource grant: queries, schema completion, Redis key candidates, ticket
submission and result export are all allowed.

Boundaries that are easy to get wrong:

- **No grant record is written**: `grant_record` still records only one source of truth —
  an approved request. The switch is a property of the datasource itself and is implemented
  as a role-based policy (`developer, ds:<datasource-id>:*:* , read`), so it goes through the
  same authorization path as a normal grant. There is no second source of truth.
- **Developers only**: DBAs / superadmins are already exempt from grants, and any future
  non-privileged role will not automatically inherit open access.
- **Disabled / deleted accounts are excluded**: the policy takes effect through role
  bindings, and bindings are built only for accounts with `status = 'active'`.
- **The request button is greyed out**: on the Request access page such a datasource shows
  "No request needed", and the backend refuses submissions for it as well.
- **Think before turning it on**: it hands the full query permission of that datasource
  (export included) to every developer. Use it for test or dictionary databases, not for
  production. Every toggle is written to the audit log.

### Environment labels and cross-datasource promotion

> "Cross-environment promotion" is the old name used while the feature was being built, and
> the code comments and migrations still use it. It means **cross-datasource promotion**: the
> target only has to be of the same type, not in a different environment. The target can be
> another database in the same environment, or one with no environment label at all.

A datasource carries an **environment label** (`datasource_env`, values defined by DBAs, e.g.
Test / Staging / Production). The `sort` column **only controls display order and takes part in
no validation** — the platform does not decide "which environment should come first"; the
operator picks the target.

Promotion requires **no** grouping or pairing relationship: the target can be any datasource,
and the only hard constraint is that the **type must match**.

- **Same type**: a MySQL change statement and the MySQL-shaped rollback generated by the
  platform would not run against a PostgreSQL target — neither the syntax nor the rollback
  form. So the type must match (checked in `promoteTicket`).
- **No matching by name**: no instance groups, no environment names, no database names are
  used to infer "these two are the same system". Two databases with the same name in one
  environment are normal, and matching by name would promote Team A's staging ticket into
  Team B's production database. "Should this go to that database" is a judgement for the
  operator and the approver.
- **Environment labels are display only**: the ticket list and dialogs show trajectories like
  "Staging → Production" to help approvers spot risk; labels take part in no validation.

Promotion rules:

| Item | Rule |
|---|---|
| Preconditions | All statements of the source ticket succeeded, no child ticket was ever rolled back, it has not been promoted before, and the target datasource has the same type |
| Result | A new **pending-approval** ticket on the target datasource. It is not executed immediately |
| Rollback statements | **Regenerated** against the target database, not copied from the source snapshot (that is a different machine) |
| Duplicate promotion | Forbidden. The unique constraint on `change_ticket_promotion.source_ticket_id` is the single source of truth |
| Note | The platform appends a line such as "Promoted from ticket #N (Test → Production)"; it does not accept this from the client |
| Concurrent collision | When two requests promote the same ticket at once, only one succeeds (unique constraint on `source_ticket_id`); the duplicate ticket created by the other request is immediately discarded, and if that discard **fails** (the ticket was pushed past approval into execution within milliseconds, or a transient database error) the response is **201 + `warning` + `duplicate: true`** — the new ticket does exist, and returning 500 would only invite the operator to click again, which is the real hazard |
| Audit | Success records `change.promote` (including the `warning` field, so both degradations leave a trace); **rejected promotions are also recorded**, as `change.promote_denied`, never mixed into success records |

### Live statement validation (query page / ticket page)

As you type SQL, the editor shows whether the statement is well-formed, and **a blocking
problem disables the Execute / Submit button**. Validation has two layers, and it is important
to state what it is **not**: it is not an authorization gate and not the only line of defence —
`/query/sql` and `/change-tickets` still perform their own final validation, so calling the API
directly cannot bypass anything.

| Layer | Trigger | What it does |
|---|---|---|
| Offline check | Always runs, zero cost | Reports only shapes that are **necessarily** wrong: unbalanced quotes / block comments / dollar-quoting / parentheses, a missing item around parentheses or commas, empty content after `FROM` / `WHERE`. Anything undecidable (typos, wrong table names) is let through |
| Database check | Datasource type known, a database selected, and you **hold a read grant on that database** | PostgreSQL uses `PREPARE` + `DEALLOCATE`, MySQL uses `EXPLAIN`. **Neither executes the statement**; the database's own parser confirms syntax and object existence |

- **Being unable to reach the target database is not a statement error**: when probing fails
  (timeout, no grant, connection factory failure) the response has `probed=false` plus a
  `probed_reason`, and the UI says "basic checks passed" rather than "validation passed" —
  the two promise different things and must not collapse into one green check.
- **The database is contacted only when a grant exists**, reusing the same gate as the query
  page (the `read` action on `ds:<id>:<database>:*`). Otherwise database error messages, which
  distinguish "table does not exist" from "syntax error", would let any logged-in user probe
  `datasource_id` values as a table/database-name oracle — and that path writes no business audit.
- Probing **does not execute** the statement and writes no business audit: users trigger it
  every few keystrokes, and recording it would drown out real operations.
- Limits: 100 statements per request, 100,000 characters per statement; beyond that returns 400.

### Export permission follows the individual grant

Not the person: if the same person has export approved on datasource A but not on B, the
button disappears on B and the backend refuses as well. Multiple active grants on the same
datasource are combined with OR. If the approver does not tick the box it defaults to off, and
**all pre-existing grants are off** — silently enabling it later would hand out a capability
nobody reviewed.

On export the backend **re-executes** the query instead of accepting a table from the client:
the client-side copy is the current page and can be tampered with, whereas re-execution makes
the exported content reproducible and auditable; export and query share the same querysvc rules (currently unmasked).
Row limits default to 5000 and cap at 20000; when truncated, the response carries
`X-Export-Truncated: 1`.

### Change tickets

One ticket can contain up to 20 statements, executed in written order, approved once and
rolled back once. The UI has three pages: **New ticket**, **My tickets**, and **Ticket review**
(DBA / superadmin only).

| Constraint | Description |
|---|---|
| Supported statements | SQL: `UPDATE` / `DELETE` / `INSERT` (including multi-table update and delete) and "additive" DDL (`ADD COLUMN` / `ADD INDEX` / `ADD PRIMARY KEY` / `CREATE TABLE` / `CREATE INDEX`)<br>MongoDB: `insert*` / `update*` / `replaceOne` / `delete*` / `drop` / `createIndex`<br>Redis: allowlisted commands such as `SET` / `HSET` / `DEL` / `LPUSH` / `ZADD` / `INCR` |
| Rejected statements | Anything the platform cannot roll back: dropping or retyping a column, `TRUNCATE`, `DROP`, index changes, `ON DUPLICATE KEY UPDATE`, `REPLACE INTO`, `RETURNING`, `updateMany` / `deleteMany` without a filter, more affected rows than the rollback limit… all rejected **at submission** with an explanation |
| Execution order | Stops at the first error and **rolls back the already-applied statements in reverse order**; the ticket ends as `rolled_back` and the requester fixes and resubmits |
| Rollback statements | **Generated by the platform; nobody can type them.** SQL restores rows by primary key, MongoDB restores documents by `_id`, Redis rebuilds values and TTLs by key. Statements that cannot be generated are rejected at submission |
| Who can submit | Developers need a query grant on the target database; DBAs / superadmins are exempt |
| Who can approve / roll back | DBA / superadmin only. Rollback does not go through approval and happens at most once per ticket |
| Scheduled execution | Optional. Set a planned time at submission (platform-local time, must be in the future, max 30 days ahead); after approval it is **not executed immediately** but run by the background worker at that time. Any role may schedule |
| Key settings | `CHANGE_EXEC_TIMEOUT_SEC` (default 300s), `CHANGE_SNAPSHOT_MAX_ROWS` (default 50000), `CHANGE_SCHEDULE_SEC` (scheduler poll interval, default 30s, minimum 5) |

**A rollback is not a row mirror.** It restores the values captured **at submission time**: if
those rows were changed by someone else during approval, the rollback restores the
submission-time state, not the state an instant before execution. The snapshot is therefore
meaningful only while the ticket is retained — it is not a backup. For larger batches, use your
backup and restore process.

**A ticket is not a transaction**: statements run one by one, so when statement 3 fails,
statements 1 and 2 have already been applied — that is exactly why automatic reverse-order
rollback exists.

**Execution failure is not a 500**: the statements have already run against the target database,
so the API returns 200 with the ticket's final state and the target's error message. Returning
500 would make people think nothing ran and click again.

#### Scheduled execution

At submission you may set a planned execution time (`scheduled_at`). After approval the ticket
**stays in "approved, waiting to execute"** and the background poller (`CHANGE_SCHEDULE_SEC`,
default 30s) executes it when due. **No new ticket status is introduced** — the scheduling
semantics are expressed entirely by `scheduled_at` / `scheduled_fired_at`, so cancellation,
revocation and status recomputation all keep working unchanged.

| Situation | Behaviour |
|---|---|
| Still pending approval when the time arrives | Not executed. If approval lands after the time but within 24 hours, the next poll catches up |
| Time passed, beyond the 24-hour window | The platform **stops auto-executing**; the ticket stays pending-execution with a warning and someone must click Execute |
| Changing the planned time | Not supported. **Cancel and resubmit** — reusing a three-day-old intent against production is riskier than stopping and waiting for a human |
| Process killed during execution | After claiming, the ticket is reclaimed within at most 30 minutes (`ReleaseStaleClaims` grace) and never stuck forever |

The time base is the **platform server's timezone**, not the browser's local time (the
submission page says so under the time input). Approval notices and DingTalk messages include
"execution time: scheduled X" and explain the situation by case — "will execute automatically
after approval" / "already due, will catch up within the window" / "window passed, click Execute
manually" — so nobody assumes the statements already ran.

### Account deletion is soft deletion

Deleting a user only sets `status = 'deleted'` and rewrites the username as
`<name>#deleted#<id>`: historical grants, approvals and audit entries are all kept by `user_id`
and can never be misattributed, and the username becomes immediately reusable. Inspect deleted
accounts with `SELECT * FROM v_deleted_user;`. **Do not** run `DELETE FROM app_user`.

**Disabling and deleting are not immediate ejections**: data queries return 403 immediately
(policies are rebuilt at once), but an already-issued JWT still passes the auth middleware for
its 12-hour lifetime. Immediate ejection currently means waiting for the token to expire.

### Groups carry no data permissions

A group is a purely organizational unit (like a department) and generates no Casbin policy.
What a user can query depends only on their own `grant_record`.

### Deliberately out of scope

The platform connects to production databases, so the following are **deliberately not
provided**, not merely missing:

| Not provided | Reason |
|---|---|
| Executing writes while bypassing ticket approval | Approval is the only gate for writes |
| "Submit-and-execute" for MCP / automation | Being able to submit a ticket equals being able to modify the database, which removes the gate |
| Handing datasource passwords to a KMS / HSM | Evaluated and rejected (single-instance deployment, no KMS infrastructure; it would add a network dependency and a new startup failure mode). Passwords are still encrypted at the application layer — see "Security Notes" and [SECURITY.md](SECURITY.md) section 7 |
| Redis `KEYS` instead of `SCAN` | `KEYS` is O(N) and blocks the single-threaded main loop |
| Authorizing by the table names in a request body | See "Grant granularity" above |
| A built-in default admin in production deployments | A built-in weak password is a public backdoor. The demo accounts in the Docker trial environment are local-only |

## Security Notes

This project connects to production databases. Before deploying:

- **Datasource passwords are stored encrypted** (AES-256-GCM, master key in the required
  `DATAWARDEN_MASTER_KEY` env var): this protects against read-only access to the metadata
  database, leaked backups and dumps, but **not** against someone with server process privileges
  (the key lives on the same machine). Losing the key means no password can be decrypted and every
  datasource has to be re-entered in the UI — back it up separately.
  Full analysis in [SECURITY.md](SECURITY.md)
- **Use separate accounts per purpose**: read-only accounts for query-only datasources;
  **datasources that accept change tickets must have a writable account**, otherwise execution
  after approval will always fail
- **Redis queries never use `KEYS`**, only `SCAN`; this constraint is enforced by a test guard
- **Do not use a production database as a test database** — the tests create and drop tables
- **Account management is superadmin-only**: DBAs can already change datasources and approve, and
  giving them account management would allow self-escalation
- **Approvers may approve their own tickets**: for single-person operations this gate is a paper
  trail, not a two-person check. If you need dual control, agree that "self-submitted tickets are
  approved by another admin role" and periodically query `change_ticket` for
  `reviewer_id = user_id`

## API

All endpoints live under `/api/v1`. Except for `POST /login`, they require
`Authorization: Bearer <token>`.

| Method | Path | Permission | Description |
|---|---|---|---|
| POST | `/login` | Public | Exchange credentials for a JWT |
| GET | `/auth/dingtalk/config` | Public | DingTalk QR login switch and callback URL (`enabled=false` when unconfigured); rate-limited per source IP when `TRUSTED_PROXIES` is set |
| POST | `/auth/dingtalk/login` | Public | Exchange the QR code for a session. The first scan auto-provisions the account, which must then call `/auth/dingtalk/password` |
| POST | `/auth/dingtalk/password` | Authenticated | Set your own password after first-time QR provisioning (accounts that already have a password use `/me/password`) |
| POST | `/me/password` | Authenticated | Change your own password |
| GET | `/datasources` | DBA / superadmin | Datasource list (returns only `has_password`) |
| GET | `/datasources/:id` | DBA / superadmin | Datasource detail (**no password**, only `has_password`; leave empty in the edit form to keep the existing one) |
| POST / PUT / DELETE | `/datasources`, `/datasources/:id` | DBA / superadmin | Create / update / delete a datasource |
| POST | `/datasources/test` | DBA / superadmin | Test a connection (writes nothing) |
| GET / POST / PUT / DELETE | `/datasource-envs`, `/datasource-envs/:id` | DBA / superadmin | Environment labels |
| GET | `/datasources/:id/databases` | Authenticated | List visible databases |
| GET | `/datasources/:id/tables?db=` | Authenticated | List visible tables in a database |
| GET | `/datasources/:id/columns?db=&table=` | Authenticated | List columns of a table (editor completion) |
| GET | `/datasources/:id/schema?db=` | Authenticated | Whole-database schema (editor completion) |
| POST | `/sql/validate` | Authenticated | Validate statement syntax (executes nothing, writes no business audit); degrades to the offline check without a read grant on that database |
| POST | `/query/sql`, `/query/mongo` | Requires a database grant | Execute a read-only query |
| POST | `/query/redis` | Requires a key-prefix grant | Execute a Redis query (exact key or SCAN) |
| POST | `/query/export` | Requires a grant **and** export approved on that datasource | Re-execute the query and export xlsx |
| GET | `/grants` | DBA / superadmin | Active grants |
| GET | `/grants/mine` | Authenticated | Datasources you currently have access to |
| POST | `/grants/:id/revoke` | DBA / superadmin | Revoke a grant immediately |
| POST | `/grants/:id/export` | DBA / superadmin | Toggle export for a single grant |
| GET | `/grant/applyable` | Authenticated | Datasources open for requests |
| GET / POST | `/grant/requests`, `/grant/requests/mine` | Authenticated | Submit / list your grant requests |
| GET | `/grant/requests?status=` | DBA / superadmin | List requests by status |
| POST | `/grant/requests/:id/approve`, `/reject`, `/cancel` | See router permissions | Approve / reject / requester cancels |
| POST | `/change-tickets` | Authenticated (developers need a grant on the target) | Submit a ticket, 1..20 statements; **rollback statements are not accepted** |
| GET | `/change-tickets/mine`, `/change-tickets?status=` | Authenticated / DBA | My tickets / all tickets |
| GET | `/change-tickets/:id` | Requester or DBA | Ticket detail (404 for anyone else) |
| POST | `/change-tickets/:id/approve`, `/reject`, `/cancel` | See router permissions | Approve and execute / reject / cancel |
| POST | `/change-tickets/:id/promote` | Requester or DBA | Promote to any other datasource of the **same type**, creating a new pending ticket |
| POST | `/change-tickets/:id/execute` | DBA / superadmin | First run, or continue after a failure |
| POST | `/change-tickets/:id/rollback` | DBA / superadmin | Roll back the whole ticket in reverse order (no approval, once only) |
| POST | `/change-tickets/:id/items/:seq/recover` | DBA / superadmin | Put a statement stuck in "executing" back to pending |
| POST | `/change-tickets/:id/items/:seq/skip-rollback` | DBA / superadmin | Mark a statement with an indeterminate outcome as not needing rollback |
| GET / POST / DELETE | `/tokens/mine`, `/tokens`, `/tokens/:id` | Authenticated | List / create / delete your own access tokens |
| GET | `/admin/tokens` | Superadmin | Platform-wide token list (with owner, for troubleshooting) |
| POST / DELETE | `/admin/tokens/:id/disable`, `/admin/tokens/:id` | Superadmin | Disable (re-enable later) / delete someone else's token |
| ANY | `/users`, `/groups` and sub-paths | **Superadmin** | Account and group management |
| GET | `/audit-logs`, `/audit-logs/actions` | Superadmin | Audit log search / available action types |
| GET / PUT | `/notify/config` | Superadmin | Notification settings (credentials are never echoed; only `has_*`) |
| POST | `/notify/test` | Superadmin | Send a test message |
| GET / PUT | `/dingtalk-login/settings` | Superadmin | DingTalk QR login settings (credentials never echoed; only `has_app_key` / `has_app_secret`) |
| POST | `/dingtalk-login/sync` | Superadmin | Sync the DingTalk directory now (manual entry point, **ignores the daily-sync switch**; separate 10-minute timeout) |
| POST | `/dingtalk-login/reset-baseline` | Superadmin | Clear the sync baseline. When a sudden headcount drop blocks the sync, or the baseline criterion is broken, sync keeps failing — this is the only way out in the UI |
| ANY | `/mcp` | Personal access token | MCP endpoint (outside the JWT auth group) |

**Developers and DBAs use different datasource endpoints**: `GET /datasources` is DBA-only (it
includes host/port/username); developers use `GET /grants/mine` to see what they can query.

**Business-level rejections return 409, not 403**: the frontend clears the session and redirects
to login on any 403, which would misreport "this identity does not need this operation" as
"your session expired".

### Datasource configuration notes

| Type | Account | Password | Database / db number | Auth database |
|---|---|---|---|---|
| PostgreSQL | Required | Required | Optional (**bootstrap database**, empty falls back to `postgres`; the queried database comes from the request) | — |
| MySQL | Required | Required | Optional (empty means connect without selecting a database) | — |
| MongoDB | Required | Required | **Required** | Empty = `admin` (same as mongosh) |
| Redis | Optional (ACL accounts supported) | Depends on the instance | **Not bound to a db**; pick the db number at query / ticket time | — |

**Advanced connection parameters** pass through a whitelist: MongoDB supports `replicaSet` /
`directConnection` / `tls*` / `readPreference` / `authMechanism` / `appName`; PostgreSQL supports
`sslmode`; MySQL supports `tls`. Unknown keys raise an error instead of being silently ignored.
⚠ PostgreSQL **no longer supports `connect_db`**: it used to override which database a query
actually landed on, making the authorization object and the execution target disagree. Use the
database whitelist instead (see below).

**PostgreSQL multi-database and the database whitelist**: a PG connection binds to exactly one
database, while an account often has access to several. A datasource can carry a **database
whitelist** (`databases`):

- **Empty = auto-discover** every database the account can `CONNECT` to;
- **Non-empty = only these databases**, and metadata no longer probes the instance.

Queries / metadata / export / statement validation / change tickets all carry the target database
**in the request**; the whitelist gate is enforced in the connection factory. The authorization
object is five segments for PG (`ds:<id>:<db>:<schema>:<table>`) and four for other types;
whole-datasource grants `ds:<id>:*:*` still match five-segment objects, so **existing grants need
no migration**.

### Redis queries

Redis has no tables, so authorization uses key prefixes and the grant granularity is still the
datasource. Prefix grants cover descendants: after being granted `user:1001` you can read
`user:1001:name` but not `user:1002:name`.

```json
{ "datasource_id": 2, "db": 3, "key": "user:1001:name" }
{ "datasource_id": 2, "db": 3, "pattern": "user:1001:*" }
```

Fuzzy queries use `SCAN` cursor iteration, and a pattern with fewer than 2 characters after
removing separators is rejected, so it cannot degrade into a near-full keyspace scan. **A Redis
datasource is not bound to a db**: one datasource covers the whole instance, the db number is
chosen at query / export / ticket time, and connections are cached per (datasource, db).

### MCP server

`POST /api/v1/mcp` (Streamable HTTP, stateless). The credential is a **personal access token**
created under "System → Access tokens" (requires your current password; the plaintext is shown
once).

```json
{
  "mcpServers": {
    "datawarden": {
      "type": "http",
      "url": "https://datawarden.example.com/api/v1/mcp",
      "headers": { "Authorization": "Bearer dw_xxxxxxxx_yyyy..." }
    }
  }
}
```

Thirteen tools are exposed:

- Metadata: `list_datasources`, `list_databases`, `list_schemas` (PostgreSQL only;
  other types have no schema layer and return an empty list **when you are
  authorized for that database** — without that authorization the call is rejected,
  same as the web UI), `list_tables`, `describe_table`
- Query: `query_sql`, `query_mongo`, `query_redis`
- Change: `submit_change_ticket`
- Grant requests: `list_applyable_datasources`, `request_grant`, `list_grant_requests`,
  `cancel_grant_request` (only your own pending requests; approval and revocation still
  happen on the web UI by a DBA)

PostgreSQL has three levels (database → schema → table): call `list_schemas` after
`list_databases`; `list_tables` / `describe_table` / `query_sql` / `submit_change_ticket`
all require `schema` (a missing schema is rejected, never defaulted). `submit_change_ticket`
additionally requires `db_name` (the target database).

`query_mongo` accepts either the structured form (`collection` + `filter`) or a raw mongosh
command via `command` (e.g. `db.users.find({}).sort({"_id":-1}).limit(10)`; chaining supports
`.sort(...)` / `.limit(...)` / `.skip(...)` / `.batchSize(...)` / `.comment(...)` /
`.hint(...)` / `.allowDiskUse(...)`, plus cosmetic helpers like `.pretty()` / `.toArray()` /
`.noCursorTimeout()` (recognized and ignored; `.explain()` / `.collation()` / `.maxTimeMS()`
change query semantics and are rejected); `count*` accepts only the filter (chained sort/limit/skip is
rejected); `distinct` accepts chained sort/limit/skip too (applied to the distinct value list);
`aggregate` accepts chained sort/limit/skip after its pipeline (appended as trailing
stages). A chained limit above the `row_limit` cap is truncated to the cap; when
both forms are given, `command` wins).

Boundaries:

- **Authorization follows the person** and goes through exactly the same code path as the web UI.
  There is no "MCP-only" bypass and no platform-level token
- **Every read-channel constraint still applies**: allowlist, row limits, timeouts, audit (result masking is governed by `querysvc.DefaultRules`, currently empty = unmasked)
- **The write capability stops at "submit a ticket"**: no approve / execute / rollback
- **Tokens take effect immediately**: deletion by the owner, disabling or deletion by a
  superadmin, disabled accounts and deleted accounts are all checked against the database on
  every call — unlike a JWT, which lasts 12 hours
- Row limit `MCP_MAX_ROWS` (default 200); `MCP_ENABLED=false` disables the endpoint entirely

## Tech Stack

| Layer | Choice |
|---|---|
| Backend | Go 1.27+ / Gin |
| Metadata database | PostgreSQL 16 |
| Data source drivers | pgx v5, go-sql-driver/mysql, go-redis v9, mongo-driver v2 |
| Authorization | Casbin v2 |
| Authentication | golang-jwt v5 + bcrypt |
| MCP | modelcontextprotocol/go-sdk |
| Frontend | React 18 + TypeScript + Ant Design 5 + CodeMirror 6 + Vite |

> **There is no Trino.** Early planning mentioned cross-database federated queries; no related
> dependency or implementation exists in the code. Cross-database queries within one datasource
> can be written manually as `database.table`.

## Documentation and License

| File | Contents |
|---|---|
| [`README.zh-CN.md`](README.zh-CN.md) | Chinese README |
| [`SECURITY.md`](SECURITY.md) | Security policy, risk analysis, deployment checklist, vulnerability reporting |
| [`SECURITY.en.md`](SECURITY.en.md) | English version of the security policy (summary) |
| [`CONTRIBUTING.md`](CONTRIBUTING.md) | Contribution workflow, code standards, commit format (**authoritative source for code standards**, Chinese only) |
| [`CHANGELOG.md`](CHANGELOG.md) | Version history and upgrade notes (Chinese only) |
| [`public-docs/README.md`](public-docs/README.md) | Index of public documents and the documentation language policy |

Deployment files: `docker-compose.yml` (local trial environment), `Dockerfile` and
`web/Dockerfile` (multi-stage images), `docker/nginx.conf` (SPA fallback + `/api` reverse proxy),
`docker/seed-users.sql` (demo accounts), `.env.docker.example` (trial environment template).

Released under the [Apache License 2.0](LICENSE). Copyright 2026 WangChengJin.
Commercial use, modification and distribution are permitted; you must retain the copyright and
license notices and state which files you changed. It includes a patent grant but **no trademark
grant**, and comes with no warranty — **this project connects to and may modify production
databases; assess the risk before deploying.**
