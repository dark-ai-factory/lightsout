# Control-plane state, ingestion and the first HTTP surface (WI-10)

Status: accepted after a Codex review, 2026-11-21. WI-10 lands as three sub-items, in order:

- **WI-10a store:** `internal/store` interfaces, PostgreSQL and in-memory implementations, the PostgreSQL `audit.Backend` (two chains), `authz.Tx`, checkpoints, and atomic delivery receipt with enqueue plus the lease contract.
- **WI-10b ingest:** webhook ingestion over an OpenAPI-first chi HTTP surface (webhook endpoint, health and readiness).
- **WI-10c loop:** the event loop. It runs one authorization path (NFR-5), routes decisions through `authz.Authorize`, fences leases, and reconciles forge writes.

## Principles

- **One transaction per state change.** These happen together in one `READ COMMITTED` transaction: the caller's state change, `authz.Tx.Consume`, the grant's audit append and the audit head advance.
  - **Invariants** come from explicit conditions, not from serializable isolation:
    - `Consume` is a unique key. Only that key's conflict maps to `ErrReplayed`.
    - A state update is conditional on both the observed row version **and** `Grant.Target.Revision` (CAS).
    - Each audit chain has a pre-existing head row, locked `FOR UPDATE`. `SealFunc` is called once, the successor is validated, and it is inserted while the head is advanced in the same transaction.
  - **No transparent retries.** `Authorize` does live lookups and writes denials independently, so a callback isn't pure. The caller retries the whole operation explicitly.
  - **Multi-row predicates** that come later (WI-33 quotas) get a lockable row or a narrowly scoped serializable transaction. WI-33 uses lockable rows: a team's `quota` row and a change's `ci-rate` row, changed by compare-and-swap (see `quota.md`).
- **Two audit chains.** The *decision chain* is written in state transactions. The *denial chain* is written in its own short transactions over a **reserved connection pool**. A denial can therefore persist while every worker connection is busy, and a caller's rollback can't erase it. Example: one transaction holds the grant-chain head for the first owner's approval and must audit the second owner's denial before rolling back.
- **Checkpoints outside the log.** Each chain's committed head (chain ID, seq, hash) is checkpointed to an external sink every N entries and at shutdown. At startup, `VerifyAgainst` runs on both chains and refuses to start on a mismatch. Only the checkpointed prefix is protected against deliberate truncation (NFR-4). WI-10a ships a file sink.
- **Invariants live in columns, payloads in JSONB.** Columns with constraints hold:
  - the stable issue node ID and current repo
  - the CAS row version
  - the approved revision digest
  - replay keys
  - lease generation
  - the payload schema version

  The schema version, the CAS version and the approval digest are kept distinct. An evolving payload is versioned JSONB. A field is promoted to a column when SQL must enforce uniqueness, a relationship or a transition precondition.
- **Atomic receipt.** Recording a delivery `(forge, delivery ID, body digest)` and enqueuing its work item happen in **one** transaction, so a crash can't leave a delivery recorded with its only work item lost. Receipts are **keyed by the SHA-256 of the verified body** (receipt ID `sha256-<hex>`), not by the forge's delivery ID, because `X-GitHub-Delivery` and `X-GitHub-Event` are not signed:
  - A captured signed body replayed under fresh delivery IDs, or with a swapped event header, is an idempotent 2xx and enqueues once.
  - Squatting a real delivery's ID with other bytes cannot block the real delivery, and conflicts can't grow the audit log.
  - The GitHub GUID and event are kept as work-payload metadata only.
  - The unsigned event header picks the parser, so a replayed body can at most create a spurious re-read hint. A hint is never authority, and the loop re-reads and re-authorizes everything.
  - A conflict (the same receipt ID with a different digest) can only mean a SHA-256 collision. The 409 and audit path stays because the store contract allows it.
- **Events are hints, never authority.** A work item says only "re-read X". The loop re-reads the authoritative forge objects (WI-08) before acting:
  - For a comment or review: its author, location, edit state and the author's current role.
  - For an approving review: also its current verdict and reviewed SHA.
  - The decision ID consumed is the canonical forge object ID, never the delivery ID.
- **Webhook signatures.**
  - `X-Hub-Signature-256` is verified in constant time over the bounded raw bytes, *before* any decoding.
  - The cap is 25 MiB, GitHub's own payload limit. A larger delivery is refused and recovered via redelivery (WI-12).
  - Event and delivery headers are routing and deduplication inputs only.
  - The signed installation and repository must match the install config.
- **One authorization path (NFR-5).**
  - Comment and review decisions are re-read forge objects.
  - API and admin-CLI decisions need a credential-backed identity: the API client's authenticated principal.
  - Checks and callbacks are scoped service identities (WI-30) and never human decisions.
- **Never purge.** The consumed-decision and delivery tables are append-only for the life of the installation.
- **Testing.**
  - **One conformance suite** (`internal/store/storetest`) runs against both stores.
  - **The in-memory store** keeps `make check` fast and offline.
  - **The PostgreSQL store** runs the suite when `LIGHTSOUT_TEST_POSTGRES_URL` is set, plus engine-specific tests that use real concurrency: two connections with barriers, uniqueness waits, rollback, `SKIP LOCKED`, lease takeover, a terminated worker, and restart on migrated data.
  - **A passing real-PostgreSQL run is a merge condition for WI-10a.** Locally that's a pinned `postgres:16-alpine` container with no external network.
  - **In CI it needs a required job that fails when PostgreSQL is unavailable.** Today CI runs plain `make test`, where the env-gated suite would skip and stay green forever. That CI change needs human approval in this repo (`.github/workflows` edits prompt), so it's tracked separately.

## Store (WI-10a)

As built (`internal/store`, with `memstore`, `pgstore`, `checkpoint` and the `storetest` conformance suite):

```go
type Store interface {
    Tx(ctx, fn func(ctx, tx Txn) error) error   // READ COMMITTED; no automatic retry; a Txn is single-goroutine and dead after fn returns
    Denials() audit.Backend                     // denial chain, reserved pool, one transaction per append
    Decisions() audit.Backend                   // read-only view of the decision chain (AppendNext fails with ErrReadOnly)
    Lease(ctx, owner string, maxItems int, ttl time.Duration) ([]Lease, error) // SKIP LOCKED, oldest first, bumps generation
    Close() error
}
type Txn interface {
    RecordDelivery(ctx, forge, deliveryID string, digest Digest, work WorkItem) (new bool, err error) // receipt+enqueue, atomic
    Get(ctx, kind Kind, id string) (Row, error)                  // Kind: issue, change, feature, train, repo, switch
    Put(ctx, row Row, expect Version, expectRevision string) (Version, error)
    Enqueue(ctx, WorkItem) error
    GetSubject / PutSubject / DirtySubjects                     // WI-10c: durable per-subject re-read scheduling (CAS on version)
    Complete(ctx, Lease) error                                   // fenced
    Reschedule(ctx, Lease, notBefore time.Time) error            // fenced; clears the lease, attempts++
    DeadLetter(ctx, Lease, reason string) error                  // fenced; never leased again
    authz.Tx                                                     // Consume (unique, never purged) + Append (decision chain)
}
func VerifyChains(ctx, st Store, sink checkpoint.Sink, opts VerifyOptions) error
func WriteCheckpoints(ctx, st Store, sink checkpoint.Sink, opts VerifyOptions) error
```

- **Generic rows.** One `state_rows` table holds all four kinds (`Get`/`Put` over a `Kind`) instead of per-kind methods.
  A transfer is a `Put` that changes `Repo`: the node ID is the key and the version bumps.
- **Four distinct revision-ish columns:** the CAS `version`, the payload `schema_version`, `current_revision` and
  `approved_revision`.
  - `current_revision` is the subject's current proposal or head revision. The action handler resolves
    `authz.Target.Revision` from it **in the same `Txn`** that applies the grant, and `Put(row, expect,
    expectRevision)` compares `expectRevision` with the stored `current_revision`. A proposal that moved after the check
    is therefore an `ErrConflict`, so an approval binds to the exact current proposal (CON-8, SEC-10). The new current
    revision is whatever the caller sets on the row.
  - `approved_revision` records the last approved revision as evidence. It is not compared.
- **Payloads** are JSON objects. The store rejects, identically in both stores, what PostgreSQL's jsonb refuses:
  `\u0000`, unpaired surrogate escapes, invalid UTF-8 and numbers outside numeric's range (`ErrInvalid`). SQLSTATE
  22P05, 22P02, 22021 and 22003 map to `ErrInvalid` as a backstop. Numbers keep full precision.
- **Leases are fenced twice.** `Complete`, `Reschedule` and `DeadLetter` need the current generation **and** an unexpired
  lease by the store's clock, so a slow holder is fenced out as soon as `Expires` passes even if nobody re-leased
  the item. A rescheduled item waits until `notBefore`. `Lease.Attempts` counts reschedules. A dead-lettered item is
  parked for good. WI-10c owns retry policy, backoff and jitter.
- **Seal checks.** Both stores validate every sealed entry with `audit.CheckSuccessor` (the audit package's own
  link, record and hash rules) and call `seal` exactly once.
- **Multi-decision transactions.** A `Tx` that authorizes several decisions by itself (it `Consume`s IDs, then calls
  `Append`) must `Consume` every decision ID, in sorted order, before its first `Append`. `Append` holds the decision
  head lock until the transaction ends, so interleaving can deadlock. Two `authz.Authorize` calls in one `Tx` cannot
  follow that rule, because each consumes and then appends before it returns, so such a transaction can deadlock with
  another one. PostgreSQL then aborts one (40P01), the store maps it to `store.ErrRetry` (also 40001 and lock
  timeouts), nothing is committed, and the caller may rerun the whole operation, authorization included. Prefer one
  `Authorize` per `Tx`.
- **Operator flow: migrate as the owner, run as the runtime role.**
  - `pgstore.Migrate(ctx, ownerURL, runtimeRole)` is an explicit operator step. It takes the advisory lock, applies
    pending migrations in their own transactions, verifies every applied checksum and (re)grants the runtime role.
    The service never runs it.
  - `pgstore.Open` only checks, read-only, and creates nothing. It refuses (`ErrSchema`) a database that is
    unmigrated, newer than the binary, has an altered migration, or has any protective trigger missing or disabled. It
    refuses (`ErrPrivilege`) a runtime credential that is a superuser, that owns or is in the owner group of the
    schema, the database or their objects, or that holds any privilege beyond the allowlist below, unless `Config.AllowOwnerRuntime` is set, which needs a logger and warns on every `Open`. The opt-out is for
    tests and development.
  - Every pooled connection pins `search_path` to the migrated schema and sets `lock_timeout` (default 5s) and
    `idle_in_transaction_session_timeout` (default 60s), both configurable.
- **Roles and appends.**
  - The runtime role does not own the tables, the schema or the database, and is not in their owner group. It has SELECT on the audit entries and chain heads, SELECT and INSERT on
    the consumed set and the receipts, and read-write on state and work.
  - Appends go through two SECURITY DEFINER functions that run as the owner, with `search_path` pinned (`pg_temp` last)
    and EXECUTE granted to the runtime role only. `audit_lock_head` locks and returns the head. `audit_append` checks
    `seq = head.seq + 1` and `prev_hash = head.hash` under the head lock, then inserts the entry and advances the head in
    one step. The role therefore cannot move a head, plant an entry ahead of it or wedge a chain, and the Go backend also
    runs `audit.CheckSuccessor` before calling the function.
  - Triggers keep the audit entries, consumed decisions and receipts append-only, and a chain head can only advance by
    one and is never deleted. An owner or superuser can drop triggers, which is what `Open`'s trigger check and the
    checkpoints are for.
  - **Residual risk, stated plainly.** A holder of the runtime credential can still append a correctly hashed, forged
    entry of its own choosing, because the hash chain is unkeyed. Detecting that needs an external signer, which is a
    later work item. Checkpoints only protect the prefix they cover.
  - The same credential can also append a correctly linked but malformed entry (one that verification rejects). Startup
    verification then fails, and the service refuses to start. That fails closed, but it is a lasting denial of service
    until an operator repairs the chain, so treat the runtime credential as able to halt the factory.
  - **Threat model.** `Open` catches a misconfigured runtime role or schema, once, at startup. It cannot see a grant
    made after it ran, and it cannot stop a malicious superuser, who can do anything. The store database must be
    **dedicated to the factory**, with exactly one store schema: several rules below are database-wide, so two store schemas in one database refuse each other (each one's `audit_append` is an extra SECURITY DEFINER function to the other).
  - `Open` compares the role's **effective** privileges (direct, inherited, through PUBLIC or by column) to an exact
    allowlist, not to a list of forbidden ones. One Go table (`runtimeTableGrants`, `runtimeFunctionGrants`) generates
    `Migrate`'s GRANT statements, is checked by `Migrate` after granting (together with the who-the-role-is rules, so a
    role `Open` would refuse fails at `Migrate`), and is what `Open` compares against:
    - **Tables.** For every table, view or foreign table in the schema, and each of SELECT, INSERT, UPDATE, DELETE,
      TRUNCATE, REFERENCES and TRIGGER (and MAINTAIN on PostgreSQL 17), `has_table_privilege` equals the allowlist
      exactly. An extra privilege is `ErrPrivilege`. A missing one is `ErrSchema` (the grants were not applied).
    - **Columns.** For each table and each of SELECT, INSERT, UPDATE and REFERENCES, `has_any_column_privilege` must
      equal the table-level expectation, so a `GRANT UPDATE (col)` no longer slips past a table-level check. No
      table, column, function or schema privilege may carry WITH GRANT OPTION.
    - **Functions and sequences.** EXECUTE is held on `audit_append` and `audit_lock_head` and on no other function in
      the schema, except trigger functions (PUBLIC has EXECUTE on those by default, and a trigger function cannot be
      called outside a trigger). No sequence privilege is allowed: the identity column is filled under INSERT.
    - **Who the role is.** The role must be the credential that logged in (`session_user`, `current_user` and the
      authenticated user in `pg_stat_activity` agree), so a `role=` or `session_authorization=` parameter or an
      `ALTER ROLE/DATABASE ... SET role` default on a stronger credential is refused. It must be a member of **no**
      role at all (a group granted `WITH INHERIT FALSE`, a `NOINHERIT` role or an ADMIN-only grant reaches privileges
      by `SET ROLE` that the effective-privilege check cannot see). It must not be a superuser or have CREATEROLE,
      CREATEDB, REPLICATION or BYPASSRLS, and must not be in `pg_write_all_data`, `pg_write_server_files` or
      `pg_execute_server_program`.
    - **No ownership.** The role must own nothing in the database or the cluster (`pg_shdepend`: a function behind a
      constraint or event trigger, an inheritance child, a schema, a database), must not be a member of the owner of
      the store schema, the database (which includes `pg_database_owner`) or any relation, function or type in the
      schema, and must not hold CREATE on the schema or the database. An owner can drop or alter the protection
      triggers.
    - **Database-wide.** Outside the store schema (the system catalogs, which only a superuser can modify, aside) the
      role holds no write privilege (INSERT, UPDATE, DELETE, TRUNCATE, TRIGGER, REFERENCES, table or column) on any
      relation, and has no CREATE on any schema, no CREATE or TEMP on the database, no USAGE on a foreign server or user
      mapping, no SET or ALTER SYSTEM privilege on any parameter (`session_replication_role` changes which triggers
      fire) and no default privilege (`pg_default_acl`) granted to it or to PUBLIC. TEMP matters because a temporary
      table or function is searched before the real ones and can shadow what another owner's code refers to. PUBLIC has
      TEMP on every database by default, so `Migrate` runs `REVOKE TEMPORARY ON DATABASE <db> FROM PUBLIC` when its
      credential owns the database (and always revokes TEMP and CREATE from the runtime role). If it does not own the
      database, the operator must run that REVOKE as the owner, or `Migrate`'s verification fails.
    - **Code that runs as someone else.** The database must contain **no event trigger**, **no subscription** and **no
      SECURITY DEFINER function other than `audit_append` and `audit_lock_head`**, in any schema (`pg_catalog` and
      `information_schema` included), whether or not the role can EXECUTE it: a trigger or event trigger runs its
      function as the owner without checking EXECUTE. Each is `ErrSchema`, and `AllowOwnerRuntime` does not waive it.
    - **Exact protection set.** The schema holds exactly the expected tables (an unexpected table, view or foreign
      table is `ErrSchema`), with no rewrite rules, no row-level security (enabled, forced or with policies) and no
      inheritance, dependent view or foreign key crossing the schema boundary. Triggers are exactly the migrations':
      no extra trigger on any table, and each expected one `ENABLE ALWAYS` (migration 0002, so
      `session_replication_role = replica` cannot switch it off) with the expected table, timing and events, no WHEN
      clause, no column list and no arguments. Each protected function must have the migrations' exact body and its
      expected language, security mode, volatility, strictness, leakproofness, parallel safety, result and argument
      types, and a `proconfig` that is exactly the pinned `search_path` for the SECURITY DEFINER functions and empty
      for the others.
    - **Exact columns, constraints and indexes.** For every relation, `Open` compares each column (type, nullability,
      default expression, generated and identity kind, collation), constraint (type, validated, definition), index
      (definition) and sequence to `schema.golden`, an embedded description generated from a fresh `Migrate`
      (`go test ./internal/store/pgstore -run TestSchemaGolden -update`, never by hand; the file is
      `internal/store/pgstore/testdata/schema.golden`). Columns print their collation schema-qualified with provider,
      determinism and locale, and tables their access method, so a look-alike or non-deterministic collation or another
      access method is caught. Storage options (`reloptions`: fillfactor, autovacuum) are not compared. A dropped unique
      key, an added CHECK or a changed default is `ErrSchema` naming the first differing object. The golden is generated
      on PostgreSQL 16 and **v1 supports PostgreSQL 16 only**: a new major version needs a regenerated golden and its
      own CI job.
    - **Planted entries.** In one statement (so one snapshot, immune to a racing append), `Open` refuses an audit entry
      whose `seq` is past its chain's head (`ErrSchema`, wrapping `audit.ErrBrokenChain`).

    `Config.AllowOwnerRuntime` waives only the who-the-role-is reasons (superuser, ownership, memberships, attributes,
    CREATE, a session mismatch, privileges beyond the allowlist), with a warning, for tests and development. It never
    waives a structural or missing-privilege failure.
- **Reserved pool.** It is used for denial appends only (denial reads go over the worker pool). It keeps `ReservedConns` connections open (default 2) and `Open` fails if they cannot
  be established. The server's `max_connections` and the role's `CONNECTION LIMIT` must cover
  `MaxConns + ReservedConns + HoldoutConns` for every process (defaults 10 + 2 + 4 = 16). The holdout pool (`Config.HoldoutConns`,
  see holdouts.md "Pools and the connection budget") is established and held from `Open` on, even before anything uses the
  holdout store. The worker pool is not pinned and fills lazily, so the startup check covers only `ReservedConns + HoldoutConns` (plus the connection the schema check uses). A `CONNECTION LIMIT` below the full `MaxConns + ReservedConns + HoldoutConns` shows up later, as worker-pool connection failures under load, so a clean start does not prove the budget is big enough.
- **Startup verification and checkpoints (owned by WI-10c, which also schedules checkpoint writes).**
  - `VerifyChains` reads each chain's head first, walks the chain once up to that sequence number against its
    checkpoint using the audit package's rules, and requires the last entry's hash to equal the head's, which catches a
    moved head row. Entries appended after the head was read are ignored, so it is safe under load.
  - A chain with entries but **no checkpoint** is refused (`ErrNoCheckpoint`) unless `VerifyOptions{Bootstrap: true}`
    is passed. Bootstrap is a deliberate operator action (first start with checkpoints, or adopting a database), never
    a default, so deleting the checkpoint file does not reset protection.
  - `WriteCheckpoints` verifies each chain the same way and saves exactly the head that walk verified, so a rewrite
    between reads cannot capture the checkpoint. The file sink assumes a single writer process and refuses to move backwards.
- **Driver:** `github.com/jackc/pgx/v5`, the one new runtime dependency (pure Go, no cgo). Its requirements raise
  `golang.org/x/text` from v0.14.0 to v0.41.0. A test pins that `x/text/unicode/norm`, `x/text/cases` and `unicode`
  agree on the Unicode version, which `internal/contract` relies on.

## HTTP surface (WI-10b)

- **Spec:** `api/openapi.yaml` (OpenAPI 3.0.3) defines `POST /v1/webhooks/{forge}`, `GET /healthz` and `GET /readyz`.
- **Generated code:** oapi-codegen chi strict-server output goes in `internal/api/gen` (DO NOT EDIT) via `go generate`. `make gen-check` (part of `make check`) regenerates it with the same `go:generate` line and diffs.
- **Dependencies:** oapi-codegen is pinned in `tools/go.mod`, with `github.com/go-chi/chi/v5` and `github.com/oapi-codegen/runtime` at runtime.
- **Raw-body handling:** the signature is checked by middleware that reads the bounded raw body *before* the generated handler decodes it. Tests drive signed bytes through the generated chi router.
- **Errors:** RFC 9457 problem details with fixed messages.
- **Status codes:**
  - 202 for a new delivery, and also for an event type with no parser, for which nothing is recorded.
  - 200 for an idempotent repeat of a recorded delivery, and for `ping` (nothing recorded).
  - 400 for a malformed payload, a supported event without its installation or repository, or a bad `X-GitHub-Event` or `X-GitHub-Delivery` shape.
  - 401 for a missing, malformed or wrong signature, including one made with a rotated-out secret.
  - 403 when the signed installation or repository is not this install's. The scope check fails closed: an error is a 503.
  - 404 for an unknown forge, 409 for a receipt ID seen with a different digest (a SHA-256 collision, audited) or a work key held by another producer, 411 without a `Content-Length` (chunked is refused), 413 above 25 MiB, 415 for a content type other than `application/json`, and 503 for a store, secrets, scope or audit failure.
- **Work item:** key `delivery/<forge>/sha256-<hex body digest>`, kind `forge-event`, payload `{v, forge, delivery_id, hint}`.
  - The `delivery/` key prefix is reserved for ingest. Another producer holding a key gives a 409 and a log line.
  - The hint (`forge.EventHint`, filled by `internal/forge/github`) is IDs only: the installation, repositories and subject. It carries no raw body and no author, verdict or role.
  - **Scope:** every repository the hint names (the signed one plus related ones, such as a sub-issue's) must pass `Scope.Allowed`. An installation-level event (no repository) is checked by installation alone. WI-10c must scope-check every object it re-reads from a hint too.
  - **Revocation and membership events** (`installation`, `installation_repositories`, `member`, `membership`, `repository`) are recorded as hints and the repositories they name (`repository_ids`, `added_repository_ids`, `removed_repository_ids`) are listed in the hint as evidence only. They never widen scope. A `sub_issues` payload naming a sub-issue or parent issue must carry its repository (else 400). Authorization is always re-read at execution, whatever a hint says (SEC-10, NFR-5).
  - **Strict parsing:** `encoding/json/v2` rejects duplicate keys at any depth, and keys match case-sensitively. Refs must pass `git check-ref-format` rules and 255 bytes.
- **Header-binding precedence:** the generated router binds headers before the signature middleware runs. A request missing a routing header gets 400 before any signature check, and a missing or duplicated signature header gets 401 before the forge, content-type and size checks.
- **Unauthenticated cost bounds:**
  - The signature header and the secrets (at most 4; more is a 503 configuration error) are checked before the body is read, so a malformed signature reads zero body bytes.
  - The body streams once into a buffer sized from `Content-Length` while every secret's HMAC is computed incrementally.
  - A semaphore (`Deps.MaxConcurrentBodies`, default 16) bounds how many requests are in the authentication step (secrets lookup, body read, HMAC) at once. The secrets lookup happens under a slot, so unauthenticated requests cannot hammer the secrets backend.
  - A request waits at most `Deps.SlotWait` (default 1 s, from the injected `Clock`) for a slot, then gets 503, and the wait also ends with the request context. The slot is released before scope and store processing.
  - A read deadline (`Deps.BodyReadTimeout`, default 10 s) is set before the body is read, so an idle or slow body ends instead of holding a slot.
  - `Content-Length` is required (411), so the buffer is sized once and a chunked body cannot stream past the cap before it is refused.
- **New modules and why:**
  - `github.com/go-chi/chi/v5` (runtime): the one REST router (AGENTS.md). The generated chi server is built on it.
  - `github.com/oapi-codegen/runtime` (runtime): the helpers the oapi-codegen output imports (parameter binding and JSON body binding). Its indirect dependencies are `github.com/apapsch/go-jsonmerge/v2` and `github.com/google/uuid`.
  - `github.com/oapi-codegen/oapi-codegen/v2` (tools only, in `tools/go.mod`): the pinned generator, run by `make gen` and checked by `make gen-check`. It is not part of the shipped binary.

## Event loop (WI-10c)

As built: `internal/loop` (workers, dispositions, coalescing, command routing) and `internal/server` (serving lifecycle).

**What NFR-5 covers here.** WI-10c's coverage of NFR-5 is the **comment-command path**: a comment is re-read, parsed, authorized through `authz.Authorize` and applied with a CAS in one transaction. Issue events are re-read by the intake state machine (WI-19) and pull-request, review, check, job, run, merge-group and ref events by the verify orchestrator (WI-18) when they are wired (`EventsDeps.Issues`, `EventsDeps.Verify`); with none wired they are re-read **placeholders** (recorded as handled, so their subjects settle) until the intake state machine (WI-19) and the verify orchestrator (WI-18) give them handlers.

### Workers and the transaction

- **Ownership:** `loop.Loop`, `loop.Events` and `loop.Router` keep a private copy of their dependencies (nothing the caller changes after `New` reaches them). `loop.Loop` runs under one `errgroup`: a dispatcher, one goroutine per leased item, and the periodic tasks. `Run(ctx)` stops leasing on cancel and **drains**: in-flight handlers run on a context detached from the cancel, so each still ends within its own lease deadline. `Step(ctx)` runs one lease-and-process round for tests and one-shot tools.
- **Lease only what can start now.** The dispatcher holds one slot per busy worker and leases `min(LeaseBatch, idle workers)` items.
- **Deadline.** A handler's context ends `Reserve` (default a fifth of the TTL) before `Lease.Expires`, so there is time to reschedule or dead-letter. The clock, the sleeper (`Sleep(ctx, d)`) and the jitter source are all injected, so no test sleeps.
- **The loop owns the transaction.** A `Handler.Handle(ctx, item)` re-reads forge state outside any transaction and returns an `Outcome`: `loop.Apply(fn)` or `loop.NoOp()` (the zero value is invalid and dead-letters with `no-outcome`). The loop runs `fn(ctx, tx)` and `tx.Complete(lease)` in **one** `Store.Tx`. The state change, `Consume`, the grant's audit append and the completion therefore commit together, fenced by the lease generation: a holder whose lease lapsed before `Complete` gets `ErrLeaseLost`, everything rolls back, and the loop drops the item (the takeover produces exactly one effect). A handler never holds a `Txn` outside `fn`.
- **Refusals.** If `fn` fails with an error wrapping `loop.ErrRefused` (a command that was denied, replayed or stale) and the outcome has a `WithFallback`, the loop rolls back and runs the fallback and the completion in a second transaction. That is how a re-read still records "done" after its command was refused, with no grant, no consumed decision and no state change left behind.

- **Forge writes:** the loop writes nothing to the forge yet, so there is nothing to reconcile. When a handler first posts a comment or pushes (WI-18, WI-19), an ambiguous write (a timeout after the push) is reconciled by re-reading before retrying, using the same `RetryError`/re-read path.

### Dispositions

Chosen from typed errors only, never from error text. Each is written in its own fenced transaction (`Reschedule`, or `DeadLetter` plus the handler's optional `Dead` hook in the same transaction).

| Error | Disposition |
| --- | --- |
| `store.ErrLeaseLost` | drop (another holder owns the item) |
| `*loop.RetryError{After}` | reschedule after `After` (zero: backoff); counts an attempt |
| `*loop.RetryError{After, Deferred: true}` | **defer** with `Txn.Defer` at `After` (zero: backoff): the same fenced write as a reschedule, but the attempt count does not move, so a long wait (a rate-limit turn, a halt) can never use up `MaxAttempts` and a transient error after it is retried like a first one (WI-36) |
| `*forge.RateLimitError` | reschedule at `RetryAfter`, capped at `MaxRetryAfter` |
| `forge.ErrIncomplete`, `store.ErrRetry`, `store.ErrConflict` (CAS race), a deadline, any untyped error | exponential backoff from `BackoffBase` to `BackoffMax`, jittered into the upper half |
| `*loop.PermanentError{Code}`, `store.ErrInvalid`, `store.ErrDuplicateWork`, `ErrRefused` without a fallback | dead letter with a short fixed reason code |
| `forge.ErrForbidden` (a 401 maps here), as a refusal tree (`loop.ForgeRefusal`) | dead letter `forge-forbidden` on the first attempt. The subject stays dirty, so the repair scan re-reads it: the auth transport returns 401s without a fresh mint for 30 s after a double refusal, and an owner may accept a pending permission grant without restarting. The repair scan waits `RefusalRepairPasses` passes (default 10, about 5 minutes at the default `RepairEvery`) before it re-reads the subject. A webhook, or a delivery that was coalesced into the failing run, still wakes it at once |
| `forge.ErrInvalid`, `forge.ErrUnsupported`, as a refusal tree | dead letter `forge-invalid` or `forge-unsupported` on the first attempt. The subject is settled |
| `forge.ErrNotFound`, as a refusal tree | the normal retries (it may be replication lag), then the dead letter `forge-not-found` at `MaxAttempts` instead of `max-attempts`. The subject stays dirty, and the repair scan waits `RefusalRepairPasses` passes (default 10) before it re-reads it. A webhook, or a delivery coalesced into the failing run, still wakes it at once |
| a refusal joined with a transient marker (`ErrIncomplete`, rate limit, conflict, retry, lease lost, a cancelled or expired context, `io.EOF`, `io.ErrUnexpectedEOF`, any `net.Error`), a `RetryError`, or a child the loop has no type for | stays transient: a lookup that failed for an unknown reason is not the forge's final word |
| `*authz.DeniedError` | dead letter `denied` only when it is a real denial (the error tree is the denial alone). A denial joined with another error is **transient**: `ReasonRoleError` (the role lookup failed) or a denial that could not be audited. It is retried |
| a panic in any handler-supplied callback (Handle, Apply, the fallback, the Dead hook, a verb's Apply, TargetChoice or Paths) | recovered; the transaction it ran in rolls back and the item is dead-lettered `panic` (a panicking Dead hook is retried once without the hook). An errgroup does not recover a goroutine's panic, so nothing handler-supplied runs unguarded |

A retry whose attempt count reaches `MaxAttempts` becomes a dead letter `max-attempts` (`forge-not-found` when the cause is a not-found refusal); a deferral is never counted. Reason codes are fixed strings and never contain error text. The failure's text is logged only at debug, as `work_failure_detail` with the reason of a dead letter, escaped and cut at 2048 bytes (SEC-1).

### Verify subjects (WI-18)

A `pull_request` hint with a canonical, non-zero number is keyed `{pr, n<number>}` (otherwise by its ID, which the re-read
settles without acting). A `pull_request_review` keeps its own subject and, in the same transaction, also wakes `{pr, n<number>}`
when its hint carries a number. `check_run`, `check_suite`, `workflow_job`, `workflow_run`, `merge_group` and `push` keep their keys and,
when they are re-read, wake `{verify, repo}` (`loop.VerifySubject`); the re-read of that subject is the repository pass
(`VerifyRereader.RereadRepo`), which wakes every member of an active merge group, in group order. `EventsDeps.Verify` is optional: nil keeps
the placeholders. All of them are fenced while halted (below).

### Halt fence (WI-36, SEC-6)

`loop.Fence` (`Halted(ctx, tx)`, `HaltedNow(ctx)`) says whether the installation is halted; the `halt` package's gate is the
implementation (`halt.md`). `EventsDeps.Fence` and `RouterDeps.Fence` are optional (nil means unfenced). While halted:

- A re-read of any subject but a comment checks `HaltedNow` after the snapshot and the scope check and **before any forge
  read or `RereadIssue`**, and returns a deferral. The transaction function it returns is wrapped so `Halted(ctx, tx)` is read
  first inside the loop's transaction: a halt that commits between the pre-check and the commit makes the transaction roll back
  with the same deferral (a deferral is not `ErrRefused`, so no fallback runs). Comment subjects are never fenced: the resume is one.
- `Route` checks `HaltedNow` right after a successful parse, before the rate limiter, the issue read or any handler, for every
  verb but a **control verb** (`IssueVerb.Control`; only halt and resume set it), and wraps the returned function the same
  way. Comment subjects are exempt from the pre-read fence (above), so a halted command's comment is still re-read with
  `GetComment` on every `FenceRecheck` (default 30 s) before `Route` defers it. `Route` itself then makes no further forge
  call, no handler call, no `Consume`, no grant and no rate-limit charge, and the deferral does not count an attempt. Plain comments with no command are not fenced.
- A fence that cannot be read defers as if halted (fail closed) and logs `fence_unreadable` with the error type only.
- A control verb runs while halted. It is charged to the principal's bucket only, so other principals exhausting the
  repository's bucket cannot lock the admins out, and it also receives comments on pull requests, which its handler must deny
  and audit.

### Durable per-subject coalescing

A deduplicated delivery (receipts are keyed by body digest) must never lose a re-read that is still needed, so scheduling state is durable: a `subject_sched` table (migration 0003, additive) keyed by `store.SubjectKey{Forge, Repo, Type, ID}` (`ID` is the forge's own object ID from the hint) with `wanted`, `done`, `allocated`, the `outstanding` work key and a CAS `version`. Counters never move backwards (`Put` refuses it, both stores). `Txn.GetSubject`, `PutSubject` and `DirtySubjects` are the interface.

- **Write order.** The subject's CAS (`PutSubject`) is always written **before** the re-read is enqueued. On PostgreSQL two transactions racing to allocate the same key then lose on the subject's version (`ErrConflict`, a retry), never on the work item's unique key (which would dead-letter a delivery as a "duplicate").
- **`forge-event`** (`loop.Events`): strict payload decode (unknown or duplicate keys, wrong version or forge are `invalid`/`wrong-forge` dead letters; a repository-bound event with no repository is `invalid`); **every** repository the hint names, or the installation alone if it names none, is checked against the injected `loop.Scope`; then, in one `Apply`, `wanted++` and, if nothing is outstanding, enqueue `reread/<forge>/<repo>/<type>/<id>/<n>` and record it as outstanding. `n` only grows, so a work key is never reused for the life of the installation. Out of scope is a dead letter `out-of-scope` that creates no state. `loop.StaticScope` is a config-backed `Scope` in which an empty repository ID answers from the installation set alone and never matches a repository entry.
- **`reread`**: snapshot `wanted` (before any read); check the subject's repository against scope; re-read the authoritative objects through `loop.Reader` (consumer-defined, satisfied by the forge fake); re-check the object's *actual* repository against scope (a transfer can have moved it out); dispatch by subject type. Comments go to the command router. Issues go to the intake state machine when `EventsDeps.Issues` is set (below). Every other type (and issues with `Issues` unset) is a recorded **placeholder**, to be filled by the verify orchestrator (WI-18). Then, in `Apply`, `done = max(done, snapshot)`, and if `wanted > done` the successor is enqueued atomically and becomes outstanding, otherwise outstanding is cleared. Increments that arrived after the snapshot are preserved.
- **Dead-lettered re-read:** the `Dead` hook (which also receives the cause) clears `outstanding` in the same transaction as the dead letter. After `max-attempts` the subject **stays dirty**, and `Events.Repair` (the `repair-subjects` task in `Loop.Run`, on the injected sleeper) allocates a fresh key without another webhook. After a *permanent* failure (out of scope, malformed, a panic) re-reading cannot help until something changes, so the subject is settled **only up to the failing run's snapshot of `wanted`**: a delivery coalesced into the run after its snapshot is still owed a re-read, and its successor is enqueued by the same hook. The scan also treats an `outstanding` key whose work item is dead as clear, so a subject cannot wedge. (Completion always clears `outstanding` in the same transaction, so a completed item is never left outstanding.) The in-memory cursor is lost on restart, so a process that restarts more often than one full rotation could still starve a subject; tracked in [#29](https://github.com/elliott-davis/lightsout/issues/29). One subject's repair failure is logged and skipped; it never aborts the pass. The scan **pages with a cursor** in byte order of the key (`DirtySubjects(after, limit)`), kept between passes and reset at the end, so a subject behind a full batch of failing ones is reached in a bounded number of passes. Its SQL is two index-driven arms (a partial index on dirty subjects with nothing outstanding, in `COLLATE "C"` order, and a probe from subjects that have something outstanding to their dead work item), checked by an `EXPLAIN` test to use no sequential scan of `subject_sched`.
- **Not yet carried:** the subject row holds no hint context, so a re-read knows only the key. WI-18 and WI-19 need more than that for issues and pull requests (a PR number for a review, a node ID for an issue). They add a context column to `subject_sched` when they get there.

### Issue subjects and the intake hook (WI-19)

- **Keys by number.** An `issues` hint whose `subject.number` is a canonical positive decimal is keyed `issue/n<number>` (the repository is already part of the key): an issue number is immutable and never reused within a repository, a transfer gives a new number, and so a new key. An `issues` hint with only an ID keeps the ID key as before. `sub_issues` hints are their own type, `sub-issue`, which stays a placeholder (WI-19d).
- **Re-read.** With `EventsDeps.Issues` (a `loop.IssueRereader`) set, a re-read of `issue/n<number>` calls `RereadIssue(repo, number)` and runs the function it returns as the re-read's action. Any other ID (a database-ID key from before intake was enabled, a settled placeholder) settles as a no-op with the debug log `issue_reread_legacy_key`, never an error, so such subjects drain and no other number is touched. With `Issues` nil the placeholder is unchanged. Issues opened before enablement enter on their next event.
- **`loop.WantReread(ctx, tx, key)`** is `Events`' own coalescing in package form: `wanted++`, and enqueue a re-read only when none is outstanding, the subject written before the work item. A state machine that needs another look at a subject after its own write calls it, **before** it reads or writes any row it also locks, so every transaction takes the subject first. **Subject order (NFR-5, P6).** A re-read always takes its own subject first (`Events` settles it before running the act). After that, every transaction that takes more than one subject (today `Events.handleEvent` for an issue event and verify's repository pass `applyRepo`) takes the others in this order: pull request subjects, then issue subjects, then acceptance subjects, each group in ascending number. The rule is not yet global: verify's pull request re-read can still take the verify subject or other pull request subjects after its own, and a resulting deadlock (40P01) is retried through `store.ErrRetry`.
- **Plain comments.** When `Issues` is set and `Route` says a comment holds no command (`no-command`, and only that reply), the re-read of the comment also calls `WantReread` for the comment's issue, so the ideator's conversation reaches intake. Bad syntax, an unknown verb, bad arguments, a rate-limited or a refused comment never do.

- **Audit subjects use the node.** An issue audit subject's ID is the issue node ID everywhere, including the holdout store (WI-21h), never the issue number. The `issue/n<number>` keys of `subject_sched` are scheduling keys, not audit subjects.

### Decision routing (comments)

`loop.Router` handles a re-read comment, in this order:

1. **Closed grammar, strictly.** GitHub renders a comment, so a line-based scan cannot know what the human saw (a lazy blockquote continuation, an HTML comment, `<details>`, a link-reference title, a fence indented 1-3 spaces or with a mismatched fence all hide or quote a line). The rule is therefore: the whole comment, after trimming trailing whitespace and leading blank lines, is **exactly one line** `/lightsout <verb> <revision> [<choice>]` at column 0, tokens separated by exactly one space. Anything else (text above or below, a quote, an indented line, a line break inside, a bare CR) is no command. Only registered verbs exist, each with a fixed argument schema (a 40- or 64-digit lowercase hex revision, and for a choice verb a 64-digit hex digest). Unknown verbs, extra or missing arguments, an oversized body, invalid UTF-8 and any control or format character in a comment that starts with the command mean **no action**, with a fixed `ReplyCode` that never echoes the text. The grammar is exported (`loop.Grammar`, `NewGrammar`, `Parse`), so another package (contract activation) can re-read a comment by ID at execution and parse it exactly as the router does. Plain issue verbs are test verbs only; the real issue commands are `RouterDeps.IssueVerbs` (below).
2. **Rate limit** per principal and per repository on the injected clock, **before** anything durable, since every denial is an audit write. The limiter is a token bucket that lets reservations go into debt, like `rate.Limiter.Reserve`, so a deferred command's wait is its own place in a first-in-first-out queue:
   - **Deferred, not dropped.** The router returns a `RetryError{After: its own slot, Deferred: true}`: the item retries once, at its turn, and a deferral never counts toward `MaxAttempts` (the loop never dead-letters on one). Re-reads of one comment per backlog are therefore bounded (one deferral, then its turn).
   - **Capped.** A command that would wait longer than `MaxDeferral` (default 1 hour, on the injected clock) is **refused** with the fixed `rate-limited` reply and its subject settles, so a flood cannot leave anything dirty forever. A refused command spends no tokens.
   - **Charged once per work item, not per decision ID.** The item's own retries (a CAS conflict, a role-lookup failure) find their slot and are free, but an edit of a comment keeps its decision ID yet causes a new re-read item, which is charged again: editing cannot write audited denials for free. Slot memory is bounded separately from the buckets and is evicted in expiry order.
   - **The author is known only from the re-read.** The signed hint names no author, so nothing can be limited by author before the comment is read; the limit uses only the re-read author and repository, and is never authorization.
   Parse failures and rate-limited requests are **not** audited: the limiter protects the audit backend.
3. **Re-read.** The comment (author, location, edit state) and its issue come from the forge. The authz `Location` is built only from what the forge says now (the comment's repository, the issue's, and the repository the delivery named) and compared by `Authorize` with the `Target` from the store row. A comment in another repository than the hint names, an issue that moved, or a transferred row is therefore denied as `wrong-place`, and a missing row (no revision) as `malformed`, **by `Authorize` itself, and audited on the denial chain** like any other denial. Not audited: a deleted comment (it was never parsed, so it is not a command we can name) and an issue that cannot be re-read at all.
4. **Decision** from the re-read comment. `Authenticated` is set because the comment was just re-read through the factory's authenticated forge client: the author, repository, edit state and time are the forge's own answer, not the webhook's (which only said "re-read X"). ID `<forge>:issue-comment:<comment ID>` (never the delivery ID), `ChannelIssueComment`, integrity from the edit state (`EditUnknown` and edited deny), the author's stable ID.
   - **Comments through an app (#27).** A comment with `ViaApp` set is not its author's word, so the principal's kind is `app` whatever the author's actor kind, and `Authorize` denies it as `not-a-person` and audits it on the denial chain like any other denial.
   - **Exported builder.** `loop.CommentDecision(forge, comment, location, operation, command)` is the router's own builder. `Authenticated` is correct only for a comment just re-read through the factory's authenticated forge client, so a caller must never pass a comment from a payload.
   - **Issue commands (`IssueVerbs`).** `RouterDeps.IssueVerbs` registers verbs that act through a `loop.IssueHandler` (intake's `confirm-classification` and `decide-split`). They share one namespace with `Verbs` and `ChangeVerbs` (a duplicate is an error), and the grammar's choice argument comes from the verb. After the same parse, rate limit and issue re-read, an issue verb on an issue with `IsPullRequest` is refused with no audit and the handler is not called (intake reads issues only). Otherwise the handler gets an `IssueCommand` (comment, the freshly read issue, command and a decision with subject `{issue, repo, issue node ID}`) and returns the function for the loop's transaction. Both handlers share one wrapper: a real (non-transient) denial becomes `ErrRefused`, a handler error wrapping `ErrRefused` is no action, and no function is a permanent `invalid`.
   - **Change commands on pull requests.** `RouterDeps.ChangeVerbs` registers verbs (sharing the namespace with issue verbs, no choice) whose `ChangeHandler` builds its own target per execution. After the same parse, rate limit and issue re-read, a change verb on an issue that is not a pull request is no action (`refused`, not audited: nothing names a change). Otherwise the handler gets a `ChangeCommand` (comment, PR, command and a decision with subject `{change, repo, PR node ID}`) and returns the function the loop runs in its transaction. A real (non-transient) denial from that function becomes `ErrRefused`; an `ErrRefused` or any other error passes through, and a handler error wrapping `ErrRefused` is no action. A panic in the handler or the function is contained by the re-read's guard and dead-lettered `panic`.
5. **Inside the loop's one transaction:** resolve the `authz.Target` from the store row (revision from `current_revision`), call `Authorize` with that `Txn`, then `Put` the new row with the expected version **and** `Target.Revision`. A revision that moved after the check is `ErrConflict`: everything rolls back and the retry denies the now-stale decision. A real denial, a replay or a missing row is `ErrRefused`; the reply code is the single `refused`, so "stale" cannot be told from "no role". `DeniedError.Reason` is never logged or echoed (it is in the denial chain).

### Row kind `halt` (WI-36)

`KindHalt` (migration `0009_halt_kind.sql`, additive) is the installation's halt state: ID and Repo are both the install ID
(`Row.Validate` requires it, like `KindRepo`). The payload is the halt package's (`halt.md`).

### Row kind `acceptance` (WI-24)

`KindAcceptance` (migration `0011_acceptance_kind.sql`, additive) is the acceptance scheduler's state (PIP-3). Repo is
the repository for all three ID shapes:

- `f:<issue node ID>`: a feature's acceptance state (state, repair budget, the run in flight, the last eight runs);
- `m:<issue node ID>@<repo>#<issue number>`: the feature's merge ledger at one place (at most 64 merges, each with its Verify pass flag);
- `open:<repo>`: the repository's open set, the features whose acceptance needs another look and when (at most 256).

The payloads are versioned JSON decoded strictly (`docs/design/acceptance.md`). The loop routes `{acceptance, n<number>}`
subjects to `EventsDeps.Acceptance` the way it routes issue subjects, under the same halt fence (SEC-6): with none
wired the re-read is a recorded placeholder, and a non-canonical ID is recorded as handled without being read.

### Row kind `breaker` (WI-34)

`KindBreaker` (migration `0014_breaker_kind.sql`, additive; `0013` is the recipe kind) is one change's circuit-breaker state
(COST-4, COST-7). The ID is 64 hex digits, `sha256(uvarint-prefixed "lightsout.breaker.v1", repo, change node ID)`, and Repo
is the repository. `CurrentRevision` stays empty: the head lives in the payload. The payload is versioned JSON decoded
strictly (`docs/design/breaker.md`). The library is not wired into the loop yet.

### HTTP serving and lifecycle (`internal/server`)

- `server.New` builds the `http.Server` for WI-10b's handler with `ReadHeaderTimeout` (5 s), `ReadTimeout`, `WriteTimeout` (30 s), `IdleTimeout` (60 s) and `MaxHeaderBytes` (64 KiB) set by default. The ingest handler bounds body size and concurrency but not slow clients.
- `server.Readiness` is the handler's `Readiness`: never ready until startup verification passed, then a check (a cheap store round trip) at most once per TTL on the injected clock, with a failure cached too. The check runs on a context of its own with its own timeout, never a probe's, so a disconnecting probe cannot poison the cache; concurrent probes share one result and each waits only as long as its own context allows.
- `Server.Run(ctx)`: (1) `store.VerifyChains` against the checkpoints, refusing to start on a mismatch or a chain without a checkpoint (`Bootstrap` is a deliberate opt-in), then one `store.WriteCheckpoints` that writes the baseline (a failure returns with no listener and no worker), all before any listener, readiness or worker. `Bootstrap` applies only to that startup verify and baseline: the periodic and final checkpoints use `VerifyOptions{}`, so a checkpoint lost later fails with `ErrNoCheckpoint` instead of being re-baselined; (2) the HTTP server, the loop and a periodic checkpoint writer under one `errgroup`; (3) on cancel the HTTP server stops accepting and finishes in-flight requests, the loop drains, and only then is the final checkpoint written, so it covers everything the workers committed. `cmd/factory serve` is wired (WI-12b): see "Serve wiring" in `docs/design/github.md` for the flags and the startup order, which is tokens, then audit chains (in `Run`), then the listener.
