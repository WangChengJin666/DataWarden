# Security Policy

**English** | [简体中文](SECURITY.md)

> This is the English translation of [`SECURITY.md`](SECURITY.md). The Chinese version is the
> authoritative one; if the two ever disagree, the Chinese file and the code win.

## Reporting a Vulnerability

**Please do not report security vulnerabilities through public issues.**

### Channels

**Preferred: [GitHub private vulnerability reporting](https://github.com/WangChengJin666/DataWarden/security/advisories/new)**
(`Security` tab → `Report a vulnerability`)

Advantages: only maintainers can see the report, the fix can be coordinated inside the advisory,
a CVE can be published together with the disclosure, and you can be credited.

Backup channel: email `648730598@qq.com` with `[SECURITY]` in the subject.

**Do not** discuss unfixed vulnerabilities in issues, pull requests, discussions or any other
public channel.

### What to include

1. Vulnerability type and impact (what can be read, what can be changed, what role is required)
2. Reproduction steps (**sanitized** requests / statements / screenshots)
3. Suggested fix (optional)
4. How you would like to be credited (optional)

### Response times

| Stage | Target |
|---|---|
| Acknowledge receipt | Within 3 business days |
| Initial assessment (is it a vulnerability, what is the impact) | Within 7 business days |
| Fix and release | Depends on severity; progress is reported continuously |

This is a personally maintained open-source project, so the above are **best-effort targets**,
not contractual commitments. If you hear nothing within 10 business days, please follow up by
email — the message may have landed in spam.

### Disclosure principles

- Details are published only after a fix ships; until then, give the maintainer time
- If a vulnerability is already being exploited in the wild, an interim mitigation is prioritized
  (which may be documentation-level configuration guidance)
- Credit is given in the release notes and the advisory (unless you ask to stay anonymous)

## Supported Versions

| Version | Security updates |
|---|---|
| Latest release (currently [`v0.6.0`](https://github.com/WangChengJin666/DataWarden/releases/tag/v0.6.0)) | ✅ Supported |
| Latest commit on `main` | ⚠️ Best effort, no backports guaranteed |
| Older tags / old forks | ❌ Not supported; please upgrade |

This project has not reached 1.0. During the 0.x series, APIs and configuration are not
guaranteed to be backward compatible. **Read the release notes for the version you are upgrading
to, especially for releases that include database migrations.**

All releases: <https://github.com/WangChengJin666/DataWarden/releases>

## Security-Sensitive Areas

DataWarden connects to production databases. The following areas receive extra security review;
be especially careful when changing them.

### 1. Datasource credentials and connection privileges

The platform holds the **connection account and password** of every datasource (encrypted at rest,
decrypted in-process) and uses
it to run queries and change tickets (see section 7).

- Configure accounts per purpose: **read-only** accounts for query-only datasources;
  **datasources that accept change tickets must have a writable account**, otherwise execution
  after approval always fails
- Grant the write account least privilege — only the databases and tables that will actually
  change; never reuse the main application account
- Once a datasource has a writable account, any developer holding a grant on that datasource can
  submit tickets against it (approval is the only gate)
- Tickets can only execute allowlisted statements (`internal/changesvc/sqlddl.go` and friends);
  any change that widens the allowlist needs security review

### 2. Pre-change snapshots of tickets

At submission, the original values of the rows that will be modified are stored in the platform
metadata database (`change_ticket_item.snapshot`). This is a copy of production data, not a full
mirror.

- The snapshot is meaningful only while the ticket is retained; retention cleanup is required
  (currently it becomes moot naturally after the DBA rolls back)
- The platform database must have the same security level and backup policy as the business
  databases — the snapshot contains business data
- The snapshot is `json:"-"` and never serialized to the frontend
  (`model.ChangeTicketItem.Snapshot`). Do not put it in a response "to make troubleshooting
  easier"; previews must be masked first
- **An incomplete snapshot always fails closed**: if the capture is incomplete the submission is
  rejected rather than generating statements that only look rollbackable

### 2.1 Environment labels are not a security boundary

Environment labels (`datasource_env`) are **display and colour only**:

- The `sort` column only orders dropdowns and lists; it validates nothing
- Labels do not restrict promotion: the only hard constraint is that datasource types match. The
  platform does not check "is this a lower environment"
- Do not build access control, approval routing or alerting on top of label names — a DBA can
  rename or relabel a datasource at any time, and a datasource may have no label at all

### 3. Redis command constraints

**The `KEYS` command is forbidden.** It is O(N) and blocks Redis's single-threaded main loop; one
call in production can take an entire instance down.

- Only `SCAN` cursor iteration is allowed
- A fuzzy pattern's literal prefix must be at least 2 characters long
- The number of results must be capped
- This constraint is enforced by the AST-scanning guard in `internal/redisq/safety_test.go`

### 4. SQL read-only validation

The query entry point only allows read-only statements (`SELECT` / `SHOW` / `DESC` / `EXPLAIN`).

- Validation is an allowlist, not a denylist
- Writable CTEs such as `WITH ... UPDATE/DELETE` must be rejected
- Changes never go through the query channel; they must go through ticket approval

### 4.1 Boundaries of frontend live validation (`POST /sql/validate`)

The query page and the ticket page call this endpoint on every edit, but it **is not an
authorization gate** and cannot replace validation at the execution entry points:

- The database probe runs only when the caller holds a `read` grant on `ds:<id>:<database>:*`;
  otherwise it degrades to the offline check (`probed=false` + `probed_reason`). Reason: database
  error messages distinguish "table does not exist" from "syntax error", so allowing it freely
  would turn the endpoint into a table/database-name oracle — and that path writes no business audit
- The probe **does not execute** the statement (PostgreSQL uses `PREPARE` + `DEALLOCATE`, MySQL
  uses `EXPLAIN`), so there is no path where "just validating" modifies data
- `adapter.ProbeSyntax` **performs no authorization check**; that happens in the handler layer
  (the same rule as "authorization does not go into adapters")
- Probes have a 3s timeout and a 6s budget per batch, with one connection pool built per batch.
  Limits are 100 statements per request / 100,000 characters per statement, so the endpoint cannot
  become an amplification surface
- The endpoint **writes no business audit** (it fires every few keystrokes); failures are logged
  server-side only

### 5. Where authorization is decided

Authorization must be decided in the `querysvc` layer. The `adapter` and `redisq` packages do not
know about permissions and should not import `authz`.

For cross-table queries, each table is checked individually; if any table is unauthorized the
whole query is rejected, and the error does not reveal which table (to avoid probing for existence).

Additional invariants:

- Role checks go through `model.Role.IsPrivileged()`; do not write
  `role == "dba" || role == "superadmin"` anywhere else
- Casbin policies live in memory. `SyncGrants` wipes the whole `p` section, so
  **`reAddBuiltinPolicies` must be called after every `syncAuthz`** — otherwise DBAs and
  superadmins lose access entirely
- Built-in policy objects must be the four-segment form `ds:*:*:*`. Writing `ds:*` silently breaks
  when the object segment count changes

### 6. Integrity boundary of the audit log

**There is no tamper-proofing trigger on `audit_log`** (removed in `v0.2.0`, see migration `0022`).

Early versions had a `BEFORE UPDATE OR DELETE` trigger that raised an exception. It was removed
because:

- It **does not stop anyone who actually has privileges**. `TRUNCATE` ignores row-level triggers,
  so any account holding `DELETE` can empty the whole table with one `TRUNCATE`
- It forced anyone cleaning up test data, correcting a bad record, or deleting expired data for
  compliance to `DISABLE TRIGGER` first and re-enable afterwards — once that hole is opened the
  protection is already gone, and the only change is going from "delete" to "disable, then delete",
  which is easy to forget to undo
- It gave a false sense of "the audit log cannot be lost"

**The integrity boundary is now database account privileges, and this is the one thing deployment
must do:**

```sql
-- The application account only needs INSERT and SELECT
REVOKE DELETE, TRUNCATE ON audit_log FROM your_app_user;
```

At the platform level there are two more constraints: writes go only through
`internal/audit.Logger` (INSERT only), and no endpoint deletes audit records
(`store.AuditStore` declares read methods only).

If you need a strong "audit records are immutable" guarantee (for a compliance audit, say),
implement it on the database side with a dedicated account and backup policy rather than relying on
a table trigger.

### 7. Datasource password storage and its boundaries

`datasource.password_enc` holds the connection password as **AES-256-GCM ciphertext**
(migration `0041`). The master key comes from the `DATAWARDEN_MASTER_KEY` environment variable
(32 bytes, base64, **required** — a missing or wrong-length key fails startup, because a built-in
default would mean every deployment shares one key and the encryption buys nothing).
Encryption and decryption are confined to `internal/secret` and `store.DatasourceStore`;
adapters, queries and change tickets never see it.

**What it does and does not protect against:**

- It protects against: read-only access to the metadata database, leaked backups / `pg_dump`
  snapshots, SQL-injection dumps, and an operator casually running `SELECT * FROM datasource`
- It does **not** protect against someone with server process privileges: the master key usually
  lives on the same machine as the database, and the plaintext must exist in memory to hand to the
  driver. Closing that gap requires a KMS / HSM
- The audit log can prove "who used which datasource and when", but it **cannot prove the password
  was never read**

**Operational requirements:**

- Keep the master key as carefully as the database credentials and **back it up separately**:
  lose it and no datasource password can be decrypted (it surfaces as "account or password is
  wrong"), so a DBA has to re-enter every one of them in the UI
- After a key rotation the old ciphertext can no longer be decrypted and **the UI tags those rows
  "password cannot be decrypted, please re-enter"**: list / detail still return 200 with
  `password_undecryptable`, Update without a new password returns 409, and the execution side
  (queries / tickets / test connection) returns a generic 500. The decryption detail (including the
  `kid` stored in the ciphertext) goes to the server log — do not expect to read "key mismatch"
  from a response body
- ⚠ Until the password is re-entered, **no other field of such a datasource can be changed either**
  (including revoking the "open query" switch): Update is rejected with 409. To revoke access
  urgently, re-enter the password first or handle it directly in the database
- **Recovery is through the UI, not by editing the database**: after a wrong key change the
  datasource page still opens, the affected rows are tagged "password cannot be decrypted, please
  re-enter", and typing a new password in the edit dialog overwrites the old ciphertext. The
  execution side (queries / tickets / test connection) still **fails hard** on an undecryptable
  password and never connects with an empty one
- The startup log prints the master key fingerprint `kid` (never the key itself); use it to confirm
  the expected key is in use
- On upgrade, legacy plaintext rows are encrypted into `password_enc` and the plaintext column is
  cleared by `BackfillPasswords` at startup. The backfill is idempotent and re-runnable, and
  **a failure fails startup** (running on with plaintext left behind means the encryption did
  nothing)
- `SELECT` on the `datasource` table still goes only to the platform's service account; backups no
  longer contain plaintext passwords but remain sensitive
- Configure **read-only accounts** for query-only datasources: even if a password leaks, the attack
  surface stays limited to reads. But **datasources that accept change tickets must have a writable
  account**, otherwise tickets fail at execution after approval
- Never reuse the same password between the platform database and business databases

**Exposure boundaries in the API and UI:**

- Every datasource endpoint (including `GET /datasources` and `GET /datasources/:id`) is DBA /
  superadmin only; developers go through "Request access" and never get the datasource list or
  connection details
- **No endpoint returns a password**, not even the detail endpoint for a DBA: echoing plaintext
  would ship it through the browser and the network every time the edit dialog opens, giving back
  half of what the encryption bought
- In the edit dialog, **leaving the password empty means "do not change"**; `has_password` tells
  the UI whether one is configured
- "Test connection" with an empty password still falls back to the stored one (decrypted on the
  server); that behaviour is unchanged

### 8. Security boundary of the datasource "open query" switch

A datasource can have "Open query" turned on (`datasource.open_query`, migration `0040`), after
which **every developer can query that datasource without requesting access**. This is a
deliberate relaxation with the following boundaries:

- **Equivalent to a full-datasource grant**: the policy is identical in shape to a normal grant
  (`developer, ds:<datasource-id>:*:* , read`), so queries, schema metadata, Redis key candidates,
  ticket submission and **result export** are all allowed. Turning it on hands the full read
  permission of that datasource to every developer — use it only for test or dictionary databases.
- **No grant record is created**: the switch writes nothing to `grant_record`; that table still
  records only approved requests. Authorization goes through the same path as a normal grant, so
  there is no second source of truth, and expiry / revocation semantics are unaffected.
- **No privilege escalation, no write access**: it applies to `developer` only (DBAs and
  superadmins are already exempt via the built-in policy), and writes still require a change
  ticket approved by a DBA.
- **Disabled / deleted accounts are excluded**: the policy takes effect through role bindings,
  which are built only for accounts with `status = 'active'`.
- **Turning it off takes effect promptly**: a toggle triggers an immediate policy rebuild. If that
  rebuild fails (e.g. a metadata database blip), the periodic `AUTHZ_REFRESH_SEC` refresh (60s by
  default) catches up within one interval, and the write itself is unaffected.
- **Audited**: every toggle is written to the audit log with the before / after values, so you can
  answer "who opened which datasource, and when".
- **The request entry point does not open up**: such a datasource is greyed out on the Request
  access page, and the backend answers its grant requests with 409.

## DingTalk QR Login (implemented)

The following are the **actual behaviours of the current code**; changes need security review:

- **The binding key is `unionId`, not the phone number.** Phone numbers get recycled by carriers:
  when a departed colleague's number changes hands, the new owner would scan in and inherit the old
  account and all its grants. `unionId` is stable and never reused within a tenant, so it is the
  identity; the phone number only seeds the initial `username` and is **not updated when DingTalk
  changes** (renaming would make audit and ticket history inconsistent, and could collide with
  another account)
- **QR-provisioned accounts are always `developer`** and inherit no grants. The new account has no
  password and must set one after logging in via QR. The set-password endpoint requires an
  authenticated session, so "knowing someone's phone number" cannot take over an account
- **The API never echoes credentials**: only `has_app_key` / `has_app_secret`. Changes are written
  to the `dingtalk.config` audit entry, recording only "present / absent / changed", never values.
  Configuration is superadmin-only — these credentials can exchange for organizational member
  identity and are more sensitive than a group webhook, so DBAs do not get them either
- **Disabling on departure cuts both ways**: the nightly directory sync (default 02:00,
  disableable) sets accounts that **are bound to DingTalk but no longer in the active roster** to
  `disabled`. Accounts that never bound DingTalk are never touched. **The disable takes effect
  immediately** (the database is checked on every request), but it **does not revoke that account's
  data grants** — if the person comes back and is re-enabled, the grants are still there. For
  someone who truly left, revoke grants separately after the sync disables the account
- **The sync has two fail-safes**: when the new roster is **less than half** the last successful
  sync, it is treated as a truncated response — **no account is disabled** and an error is
  reported. When the baseline criterion is broken (`last_sync_at` set but `last_sync_count` zero)
  sync keeps failing until a superadmin clicks "Reset baseline". **Both fail-safes are visible only
  in the UI and the audit log and push no group message** (the bot only carries grant requests and
  ticket submissions), so "sync failure goes unnoticed" is a real risk — include
  `dingtalk.sync` / `dingtalk.sync_failed` in your alerting
- **`state` is single-use**: the QR flow's `state` is stored in the database (not in memory, so it
  does not fail randomly with multiple replicas) and consumed with `DELETE … RETURNING`. The public
  endpoint `/auth/dingtalk/config` writes one row per successful call, so it and
  `/auth/dingtalk/login` **have independent per-IP rate limiters** — sharing one bucket would let
  someone flooding `config` starve legitimate code exchanges. Rate limiting is per source IP, and
  without `TRUSTED_PROXIES` it degrades to one bucket for the whole organization (see the
  deployment checklist)

**Credential storage**: `app_key` / `app_secret` are stored **in plaintext in the
`dingtalk_login_settings` table** (single row, `id` always 1), maintained by a superadmin on the
"System → DingTalk login" page and effective immediately on save. The trade-off is identical to
`notify_settings` and `datasource.password`: the platform must have the original value to exchange
for a `userAccessToken`, and application-level encryption does not stop host-level access while
adding a key that can be lost. Therefore:

- **Restrict `SELECT` on `dingtalk_login_settings` to the same level as `notify_settings`**
- **Encrypt backups and pg_dump output**
- DingTalk login configuration **does not use environment variables**: the `DINGTALK_*` group is
  for the group bot; do not mix them

## Messaging Notifications (implemented)

Delivered. The following boundaries are the **current behaviour** of the code:

- Message bodies contain only ticket number / datasource name / target database / item count /
  status / link, plus the **requester name** and (for approval events only) the **reviewer name**:
  `display_name` first, falling back to the login name; the line is omitted when the account
  cannot be resolved. Names are display-only and never take part in any decision.
  **No SQL text, no change description or rejection reason, no connection information**
- A send failure only logs and audits; **it must never roll back or slow down an approval or
  execution**. Panics in the notification and audit paths are isolated (`httpapi.Safe`, `recover`
  in `audit_helper`), so an approval that already took effect is never reported as a 500
- Notifications are reminders, not authorization: nobody can bypass login through a group link

**Credential storage (important, differs from early versions)**: the webhook and signing secret are
**stored in plaintext in the metadata database's `notify_settings` table**, maintained by a
superadmin on the "System → Notifications" page and effective immediately. The reason is
operational: changing a channel must not require a restart, while the env-var approach required
touching the machine.

This is **not** the same trade-off as datasource passwords, which are stored encrypted (see
section 7). Here the platform must hold the original value to sign with, and application-level
encryption would not stop someone with host access — it only adds a key that can be lost.
Protection responsibilities therefore increase:

- **`SELECT` on `notify_settings` must be restricted separately** (more strictly than `datasource`:
  it decides where the platform sends messages, and a tampered value could silently redirect
  pending-action messages to an external group)
- **Backups and pg_dump output must be encrypted** — the credentials sit in the table in plaintext
- The API never echoes credentials: only `has_webhook` / `has_secret`, and changes appear only in
  the audit log as "present / absent", never values
- Configuration is superadmin-only (router and handler both check). Not DBAs: whoever can change the
  webhook decides who receives pending-action messages, which conflicts with "approvals must be
  seen"
- `DINGTALK_WEBHOOK` / `DINGTALK_SECRET` / `NOTIFY_BASE_URL` are now **only used for the initial
  import** (when the database configuration is empty, it is imported once). Production deployments
  may remove them from the environment after the first start. The same reasoning applies to these
  plaintext credentials: **restrict `SELECT` on `notify_settings` separately**, **encrypt backups and
  `pg_dump` output**, and never echo values through the API (only `has_*` flags).

## MCP Server and Personal Access Tokens (implemented)

The following boundaries are the **current behaviour** of the code:

- **Authorization follows the person**: the MCP credential is a personal access token and
  represents only its holder. There is no platform-level token and no "MCP-only" bypass
- **The write capability stops at submitting a ticket**: no approve / execute / rollback tool is
  exposed. Being able to submit is not being able to change the database
- **Read constraints are unchanged**: allowlist, row limit, timeout, audit.
  Result masking is governed by `querysvc.DefaultRules`, which is currently empty (unmasked,
  values returned verbatim)
- **Tokens are checked against the database on every call** — owner deletion, superadmin disable,
  disabled account, deleted account. Unlike JWTs (12 hours), revocation is immediate
- **A superadmin sees the platform-wide token list** (with each token's owner username and display
  name, never the plaintext or the hash) on the "Access tokens" page for leak triage, and can
  disable / delete anyone's token from there

**Result masking (must-know before deploying)**:

By product requirement, the platform currently performs **no masking at all** on query results
(`querysvc.DefaultRules` returns an empty rule set; web SQL / MongoDB queries, export and
MCP all share it; Redis never masked to begin with). Phone numbers, ID cards, emails, bank cards and every other field are returned
**verbatim** to anyone holding query permission. The old column-name masking mechanism is still
in the code (`Rules` / `MaskResult` / `maskEmail`) but is disabled by default — there is no
masking backstop on the default path. Even if `DefaultRules` is repopulated, rules match only by
column name (`SELECT phone AS p`, `CONCAT(...)` would still slip through).
These limits also apply to web queries, but MCP hands results to a **third-party model service**,
adding a recipient of the data — the risk is different in kind.

For sensitive data, the correct boundary is the **target database account privileges** and the
grant scope, not platform masking. If a model client would send content to an external service
against organizational policy, disable MCP for those datasources entirely (`MCP_ENABLED=false`,
or narrow grants so no sensitive database is included).

## Pre-Deployment Checklist

- [ ] **`DATAWARDEN_MASTER_KEY` generated with `openssl rand -base64 32`** and **backed up
      separately** from the database credentials. Without it the service refuses to start;
      losing it means no datasource password can be decrypted and every one must be re-entered
- [ ] The startup log line `datasource password master key loaded (kid=...)` **matches the value
      recorded at first deployment** (`kid` = hex of the first 4 bytes of `sha256(master key)`,
      see `secret.NewCipher`). **Record that log line on the first deployment** and compare on every
      upgrade — `config.LoadFromOS` silently fills gaps from `.env*` files found while walking up
      from the working directory, so a missing variable can quietly pick up a key of unknown origin
- [ ] `JWT_SECRET` replaced with a sufficiently long random string (`openssl rand -base64 48`)
- [ ] **Behind nginx / an LB, `TRUSTED_PROXIES` is configured** with the address of the **hop
      directly in front of the backend** (not `0.0.0.0/0`, and do not lazily use a whole subnet).
      The failure mode is silent: per-IP rate limiting on public endpoints degrades to "one bucket
      of 10 requests/minute for the whole organization", and the source IP in the audit log
      degrades to the proxy's IP; the startup log shows `WARNING: TRUSTED_PROXIES 未配置`.
      **Subnet-based trust (e.g. `172.28.0.0/24`) also trusts the bridge gateway** — connections
      arriving on the backend's direct port appear as the gateway address inside the container, so
      anyone can forge a source IP with `X-Forwarded-For`, defeating both rate limiting and
      auditing. The official compose default is therefore `172.28.0.10/32` (the nginx container's
      fixed IP), and the backend's direct port binds only to `127.0.0.1`. Upgrading an old
      environment requires `docker compose down` to recreate the network (Docker does not allow
      appending `ipam` to an existing network).
      **Note that binding the backend's direct port to `127.0.0.1` is a breaking change**: from
      this version on, port 8080 is unreachable from outside the host, so remote debugging and
      external monitoring that relied on "connecting to 8080" stop working. Switch to nginx (443)
      or probe locally on the host before upgrading
- [ ] All connection strings use TLS (`sslmode=require`, not `disable`)
- [ ] The platform metadata database is a separate instance, not co-located with business databases
- [ ] **`SELECT` on `datasource` / `notify_settings` / `dingtalk_login_settings` is restricted, and
      backups are encrypted** (datasource passwords are encrypted at rest; both DingTalk credential
      sets are still stored in plaintext)
- [ ] **The application account has lost `DELETE` and `TRUNCATE` on `audit_log`** (the table no
      longer has tamper-proofing triggers; privileges are the only boundary, see section 6)
- [ ] Datasource accounts are least-privilege: read-only accounts for queries, minimal write
      permission for tickets
- [ ] `CHANGE_SNAPSHOT_MAX_ROWS` and `CHANGE_EXEC_TIMEOUT_SEC` tuned to the actual workload
- [ ] **Before enabling DingTalk QR login, `TRUSTED_PROXIES` is confirmed correct**: the two public
      endpoints are rate-limited per source IP, and a wrong or missing value degrades both rate
      limiting and the audit source IP
- [ ] **When enabling the nightly directory sync, it is understood that "disabling an account ≠
      revoking grants"**: for people who left, revoke grants separately
- [ ] **It is confirmed that query results are currently not masked (returned verbatim)**, and
      sensitive tables have been narrowed at the target account privilege and grant-scope level
- [ ] You can answer "who can execute write statements against production" (answer: whoever holds
      a grant on that datasource, plus DBA approval)
- [ ] **You have reviewed which datasources have "Open query" turned on** (Datasources page),
      and production datasources keep it off — turning it on hands the full read permission of
      that datasource (result export included) to every developer
