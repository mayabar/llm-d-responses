# llm-d-responses: Storage Design

Companion to [responses-proxy.md](responses-proxy.md). This document fixes the
on-disk and in-memory layout for stored responses, the access-complexity
contract, the pluggable backend interface, and the cleanup policy.

The proxy's only job at the storage layer is: given a `response_id`, return its
`StoredResponse` fast, and given a chain (`leaf_id` → root via
`previous_response_id`), return every link fast. Everything below is in
service of those two operations.

---

## 1. Goals

| # | Goal | Notes |
|---|---|---|
| 1 | `Save(response)` runs in **O(1)** storage ops | One `Get(parent)` to copy the snapshot, one `Put(new)`. No scans, no shared-row rewrites. The data transferred is O(K) bytes (the snapshot grows with chain depth) but the number of round trips is constant. |
| 2 | `Get(id)` runs in **O(1)** | Hash-keyed lookup. |
| 3 | `LoadChain(leaf_id)` runs in **O(1)** storage ops | A single `Get(leaf_id)` returns the embedded chain snapshot. Time to deserialize is still O(K) in chain length — the inherent lower bound of returning K items — but there are no extra round trips. |
| 4 | Same logical structure across backends | In-memory, SQLite, Postgres, Redis all expose the same key/value shape and the same indexes. |
| 5 | Pluggable | One `Store` interface; backends are injected via config. No backend-specific types leak above `pkg/store`. |
| 6 | Persistent in production | In-memory is dev/test only. The structural choices below assume the persistent backend is the source of truth. |
| 7 | Bounded growth | Cleanup policy below. The proxy must not accumulate dead conversations forever. |
| 8 | **Trade space for latency.** | Each leaf duplicates its ancestors' turns, so chain storage is O(K²) per chain in the worst case. Accepted explicitly to keep both `Save` and `LoadChain` to a single storage hop. |

### Non-goals

- Search/full-text over response bodies.
- Cross-chain analytics (handled outside the proxy if needed).
- Strict transactional guarantees across multiple chains.

---

## 2. Logical Data Model

The store is a keyed collection of `StoredResponse` records plus three small
secondary indexes. Every backend implements exactly these structures — only
the physical encoding differs.

### 2.1 Primary record

```text
key:   response_id            (string, e.g. "resp_abc123")
value: StoredResponse {
    id                  string
    created_at          int64        // unix seconds, immutable
    last_accessed_at    int64        // unix seconds, updated on read of this chain
    model               string
    status              string       // "completed" | "failed" | "incomplete" | "queued" | "in_progress"
    previous_response_id string      // "" if root
    root_id             string       // id of the chain root; equals id for roots
    chain_depth         int          // 0 for root, parent.chain_depth + 1 otherwise
    input_items         bytes        // opaque JSON array — this turn only
    output_items        bytes        // opaque JSON array — this turn only
    chain_snapshot      bytes        // ordered JSON array of every turn from root → this response
                                     //   (each entry: {id, input_items, output_items}).
                                     //   Self-contained: LoadChain(this.id) reads only this field.
    raw_response        bytes        // opaque JSON (full vLLM response, for GET /v1/responses/{id})
    input_tokens        int64        // populated from raw_response.usage; 0 if unknown
    output_tokens       int64
    total_tokens        int64
}
```

**Why `chain_snapshot` is denormalized onto every row:**

- `LoadChain(leaf_id)` becomes a single primary-key fetch — no parent walk, no
  index probe + batch fetch. This is the whole point of the design: trade
  space for one fewer round trip on the read path.
- `Save` reads the parent's `chain_snapshot` (one O(1) `Get`), appends the
  current turn, and writes the new row. Two storage operations, no shared row
  to contend on, no race between concurrent forks of the same parent.
- Storage cost: a chain of length K stores 1+2+…+K = O(K²) turn-copies. This
  is accepted; see Goal #8.

**Why `root_id` and `chain_depth` are also stored, not computed:**

- Written **once at Save time** by copying from the parent — no traversal.
- `root_id` keeps cleanup O(K) per chain (probe `idx_root`, delete all rows)
  and lets `Touch` find the root in O(1).
- `chain_depth` is useful for ordering, monitoring, and bounding pathological
  chain growth.

### 2.2 Secondary indexes

| Index | Key → Value | Purpose | Required ops |
|---|---|---|---|
| `idx_prev` | `previous_response_id → set<id>` | Find children of a node (orphan detection on delete). | exact lookup |
| `idx_root` | `root_id → set<id>` | Enumerate every response in a chain (chain delete, chain usage). | exact lookup |
| `idx_lru`  | sorted by `last_accessed_at` over **roots only** | Pick the oldest chain to evict during cleanup. | min / range scan |

`idx_lru` is keyed only on root rows so cleanup picks **whole chains**, never
half-chains. The size of this index is bounded by the number of distinct
conversations, not the number of turns.

### 2.3 Access complexity (the contract)

| Operation | Complexity (storage ops) | How |
|---|---|---|
| `Save(r)` | **O(1)** | One `Get(prev)` to read `chain_snapshot` + `root_id` + `chain_depth`, then one primary write + at most three index entry adds (`idx_prev`, `idx_root` if non-root, `idx_lru` if root). Bytes written grow with K (snapshot size); round trips do not. |
| `Get(id)` | **O(1)** | Primary key lookup. |
| `LoadChain(leaf_id)` | **O(1)** | Single primary key lookup; the embedded `chain_snapshot` is the chain. Deserialization is O(K) in chain length but happens in-process. |
| `Delete(id)` | O(1) | Primary delete + index entry removals. |
| `Touch(root_id, t)` | O(1) | Update `last_accessed_at` on the root row + reposition in `idx_lru`. |
| `EvictOldestChain()` | O(K) | Pop min from `idx_lru` → enumerate via `idx_root` → delete K rows. Cannot avoid: deleting K rows is inherently Ω(K). |

The K factor on chain reconstruction is paid once, at write time, by copying
the parent's snapshot and appending the current turn — never on read.
Reads, which dominate request volume in this workload, are a single hop.

---

## 3. The Store Interface

One Go interface, used everywhere above `pkg/store`. Stage 1 ships with two
implementations (`MemoryStore`, `SQLiteStore`); later stages add `PostgresStore`
and `RedisStore` without touching callers.

```go
package store

type StoredResponse struct {
    ID                 string
    CreatedAt          int64
    LastAccessedAt     int64
    Model              string
    Status             string
    PreviousResponseID string
    RootID             string
    ChainDepth         int
    InputItems         []byte // this turn only
    OutputItems        []byte // this turn only
    ChainSnapshot      []byte // ordered JSON array of all turns root → this response
    RawResponse        []byte
    InputTokens        int64
    OutputTokens       int64
    TotalTokens        int64
}

type Store interface {
    // Save persists a completed response. O(1) storage operations.
    // Implementations must populate RootID, ChainDepth, and ChainSnapshot
    // from the parent (one Get of PreviousResponseID) before writing —
    // callers pass them unset. ChainSnapshot is the parent's snapshot with
    // this response's (id, input_items, output_items) appended.
    Save(ctx context.Context, r *StoredResponse) error

    // Get retrieves a single response by ID. O(1). Returns ErrNotFound if absent.
    Get(ctx context.Context, id string) (*StoredResponse, error)

    // Delete removes one response. O(1). Does not cascade to children — the
    // proxy's DELETE handler is responsible for the policy.
    Delete(ctx context.Context, id string) error

    // Touch updates LastAccessedAt for a chain's root. O(1).
    // Called by the proxy after a successful chain reconstruction.
    Touch(ctx context.Context, rootID string, at int64) error

    // LoadChain returns every response from the root through leafID, ordered
    // oldest → newest. O(1) storage operations: a single Get(leafID) returns
    // the embedded ChainSnapshot, which is the chain.
    // The returned slice is materialized from the snapshot; per-row metadata
    // not stored in the snapshot (e.g. created_at on intermediate turns) is
    // not populated — callers that need it should Get(id) directly.
    LoadChain(ctx context.Context, leafID string) ([]*StoredResponse, error)

    // DeleteChain removes every response sharing rootID. O(K).
    // Used by the cleanup loop and (optionally) by DELETE if cascading is enabled.
    DeleteChain(ctx context.Context, rootID string) error

    // EvictOldest removes the chain whose root has the smallest LastAccessedAt
    // and returns the rootID and number of rows deleted. Used by the cleaner.
    // Returns ErrNotFound when the store is empty.
    EvictOldest(ctx context.Context) (rootID string, removed int, err error)

    // Stats returns counters used by the cleaner (size-based triggers).
    Stats(ctx context.Context) (Stats, error)

    // Close releases any backend resources. Idempotent.
    Close() error
}

type Stats struct {
    Responses     int64 // total rows
    Chains        int64 // distinct root_ids
    BytesEstimate int64 // rough storage footprint; backend-defined
}
```

**Errors** are normalized to a small set in `pkg/store`: `ErrNotFound`,
`ErrAlreadyExists`, `ErrConflict`. Backend-specific errors are wrapped, never
leaked.

**No `tenant_id` here yet** — Stage 3 adds it as the first parameter on every
method (see [responses-proxy.md §3.4](responses-proxy.md)). The cleanup
contract is unchanged: cleanup is per-tenant once tenancy lands.

---

## 4. Backend Implementations

### 4.1 MemoryStore (Stage 0 / dev / tests)

Pure Go. Same logical structures as the persistent backends — this is the
point of having an interface, not a shortcut. `chain_snapshot` is a `[]byte`
on the row like any other field; `LoadChain` reads `rows[id].ChainSnapshot`
and decodes.

```go
type MemoryStore struct {
    mu       sync.RWMutex
    rows     map[string]*StoredResponse           // primary
    idxPrev  map[string]map[string]struct{}       // prev_id → set of child ids
    idxRoot  map[string]map[string]struct{}       // root_id → set of ids in chain
    idxLRU   *btree.BTreeG[lruEntry]              // ordered by (last_accessed_at, root_id)
}

type lruEntry struct {
    LastAccessedAt int64
    RootID         string
}
```

- `rows`, `idxPrev`, `idxRoot` are Go maps → all keyed ops are O(1) in the
  average case.
- `idxLRU` is a B-tree keyed on `(last_accessed_at, root_id)`. Insert / update
  / delete-min are O(log C) where C = number of chains. This is the only
  non-O(1) op, and only the cleaner uses it. We accept O(log C) for eviction;
  the contract above only promises O(1) on `Save` / `Get` / `Touch`.
- A single `sync.RWMutex` is sufficient for v1. Sharded locks are an
  optimization deferred until profiling shows contention.

**Persistence:** none. Process restart = empty store. Used only for tests and
the very first iteration before SQLite lands.

### 4.2 SQLiteStore (Stage 1)

Driver: `modernc.org/sqlite` (pure Go, no CGO).

```sql
CREATE TABLE responses (
    id                   TEXT PRIMARY KEY,
    created_at           INTEGER NOT NULL,
    last_accessed_at     INTEGER NOT NULL,
    model                TEXT NOT NULL,
    status               TEXT NOT NULL,
    previous_response_id TEXT NOT NULL DEFAULT '',
    root_id              TEXT NOT NULL,
    chain_depth          INTEGER NOT NULL DEFAULT 0,
    input_items          BLOB NOT NULL,
    output_items         BLOB NOT NULL,
    chain_snapshot       BLOB NOT NULL,    -- self-contained ordered chain; LoadChain reads only this
    raw_response         BLOB NOT NULL,
    input_tokens         INTEGER NOT NULL DEFAULT 0,
    output_tokens        INTEGER NOT NULL DEFAULT 0,
    total_tokens         INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID;

CREATE INDEX idx_responses_prev ON responses(previous_response_id) WHERE previous_response_id <> '';
CREATE INDEX idx_responses_root ON responses(root_id);
CREATE INDEX idx_responses_lru  ON responses(last_accessed_at) WHERE id = root_id;  -- roots only
```

Notes on the contract:

- SQLite's PK is a B-tree, so `Get(id)` is technically O(log N) — but with
  page caching this is a constant 2–3 page reads in practice. We treat this
  as "effectively O(1)" and document the caveat. If true asymptotic O(1) is
  required, swap to a backend with hash indexes (Postgres, Redis).
- `WITHOUT ROWID` keeps records clustered on the PK, halving the read
  amplification for `Get` — and `Get` now also serves `LoadChain`, so this
  matters more than before.
- `chain_snapshot` is a BLOB (compressed JSON or msgpack — encoding TBD).
  Page-out cost grows with chain depth; expect leaf rows on long chains to
  span many pages. SQLite reads them sequentially in a single `Get`.
- The `WHERE id = root_id` partial index keeps `idx_responses_lru` small —
  only one row per chain.
- `PRAGMA journal_mode=WAL; PRAGMA synchronous=NORMAL;` — durable enough for
  this workload, much better write throughput than the default rollback
  journal.
- Single `*sql.DB` with `MaxOpenConns=1` for writes (SQLite is single-writer
  anyway) and a separate read pool. Or use the `_txlock=immediate` query
  string and let the driver serialize.

### 4.3 PostgresStore (Stage 3)

Driver: `pgx`.

Same schema as SQLite plus `tenant_id`, `(tenant_id, id)` PK, hash index on
`id` for true O(1) `Get`, and a `WHERE id = root_id` partial index on
`(tenant_id, last_accessed_at)` for per-tenant LRU eviction.
`chain_snapshot` is `BYTEA` (or `JSONB` if we want server-side queryability
on the snapshot — TBD; default `BYTEA` to avoid the JSONB overhead). Chain
reconstruction is a single primary-key `SELECT chain_snapshot FROM responses
WHERE id = $1` — no recursive CTE needed.

### 4.4 RedisStore (alternative Stage 3 backend)

Natively O(1) for everything except the LRU pop, which uses a sorted set
(`ZADD root_id score=last_accessed_at` + `ZPOPMIN`).

| Logical structure | Redis primitive |
|---|---|
| primary row | `HASH resp:{id}` with all fields including `chain_snapshot` |
| `idx_prev` | `SET prev:{prev_id}` — child ids |
| `idx_root` | `SET root:{root_id}` — all ids in chain |
| `idx_lru`  | `ZSET lru` — root_id scored by last_accessed_at |

Trade-off: Redis is fast and fits the access pattern exactly, but the
opaque-JSON blobs (`raw_response` and now `chain_snapshot` on long chains)
can be large. With the snapshot approach a leaf at chain depth K stores
~K turns' worth of input/output; deep chains push individual hashes into the
megabytes. For big conversations Postgres is the safer durable backend and
Redis is reserved for the background-job queue (see Stage 3 plan).

---

## 5. Cleanup Policy

### 5.1 Do we need to clean up? — **Yes.**

Three reasons:

1. **Conversations are abandoned far more often than completed.** Most chains
   reach a leaf and are never touched again. Without eviction the store grows
   monotonically.
2. **Per-turn growth is super-linear in practice.** Reconstructed-history
   responses tend to embed copies of older inputs; long chains have large
   leaf rows. A bounded store keeps backups and migrations tractable.
3. **Privacy / retention.** Some deployments will need a hard upper bound on
   how long a conversation lives at rest.

### 5.2 Cleanup unit: **whole chain, not single response.**

Deleting a single response in the middle of a chain breaks future
reconstructions for any descendant. Always evict by `root_id` so descendants
are removed atomically and `previous_response_id` links never dangle. This is
why we store `root_id` on every row.

### 5.3 Triggers

A hybrid: **TTL as the primary policy, size cap as a safety net.** Both are
configurable; either alone is insufficient.

| Trigger | What it catches | What it misses |
|---|---|---|
| **TTL on `last_accessed_at`** | Forgotten conversations. Default: evict any chain whose root hasn't been touched in 7 days. | A burst of activity that fills the disk faster than the TTL clock. |
| **Size cap (rows or bytes)** | Capacity blowouts. Default: evict oldest chains when `Stats.Responses > MaxResponses` or `BytesEstimate > MaxBytes`. | Long-lived idle chains that fit under the cap forever (the TTL handles those). |
| **Hard retention** *(Stage 3)* | Compliance. Cap on `created_at` regardless of activity. | — |

Pick the eviction victim with `EvictOldest`, which uses `idx_lru` and is
O(log C) per eviction.

### 5.4 Where the cleaner runs

A single goroutine (`pkg/store/cleaner`), started by `main`, runs a loop:

```text
every CleanupInterval (default 1m):
    if size_cap_exceeded:
        while size_cap_exceeded and budget_left:
            EvictOldest()
    for each root with last_accessed_at < now - TTL:
        DeleteChain(root)
        respect a per-tick budget so cleanup never starves request handling
```

A per-tick budget (default: 1000 rows or 100 ms) prevents a backlog from
blocking the request path. The cleaner is best-effort: if it doesn't catch up
in one tick, it will in the next.

For the persistent backends, the cleaner is **stateless** — it always re-reads
`idx_lru`. Multiple replicas (Stage 3) elect a leader via Redis lock so the
cleaner runs once cluster-wide.

### 5.5 Tracking last-accessed time — yes, on the chain root.

We need it; the question is what to update and when.

- **What:** only the **chain root's** `last_accessed_at`, not every node in
  the chain. Touching the root is enough to keep the whole chain alive,
  because eviction is by root.
- **When:** after a successful chain reconstruction (the chain was just used
  to serve a request). We do not touch on `Save` of a non-root — `Save` is
  on the write path and a fresh row already implicitly recent because the
  root will be touched by the next read or the leaf is itself the new
  activity. Concretely:
  - On `POST /v1/responses` with `previous_response_id`: after `LoadChain`
    succeeds, call `Touch(root_id, now)`.
  - On `GET /v1/responses/{id}`: optional. Default off — reads of the raw
    response shouldn't extend a conversation's lifetime if it's not being
    continued. Configurable.
- **Cost control:** every chain reconstruction issuing a write is fine for
  SQLite/Postgres but wasteful at high QPS. Mitigation: the in-process
  `Touch` coalesces — a chain touched within the last `TouchCoalesce`
  interval (default 30 s) is skipped. This is a memory-only optimization; it
  doesn't change the on-disk schema.

### 5.6 Configuration

```yaml
storage:
  backend: sqlite                # or memory / postgres / redis
  sqlite_path: "responses.db"

cleanup:
  enabled: true
  interval: "1m"                 # cleaner tick
  ttl: "168h"                    # 7d; chains older than this since last access are evicted
  max_responses: 1000000         # size cap (rows); 0 = unlimited
  max_bytes: 0                   # size cap (bytes, est.); 0 = unlimited
  per_tick_budget: 1000          # max deletes per tick
  touch_coalesce: "30s"          # skip Touch if last touch was within this window
  touch_on_get: false            # whether GET /v1/responses/{id} extends lifetime
```

---

## 6. Rejected alternatives

- **Normalized chains (one row per turn, no snapshot).** Reads would have to
  walk the chain — either K successive `Get`s, or one `idx_root` probe + K
  primary fetches. Even with a single-round-trip recursive CTE on Postgres,
  it's still K rows of work on the read path, paid on every continuation
  request. Rejected because reads dominate the workload; we'd rather pay K
  bytes of duplication on the write path than K row fetches per read.

- **One row per chain (mutable shared blob).** A single row keyed by
  `root_id` containing the whole chain. Would also give O(1) `LoadChain`,
  but every `Save` rewrites the row (concurrent forks of the same parent
  race for the same row — last writer wins, lost updates). The
  per-leaf snapshot in §2.1 gets the same read performance without the
  contention: each new leaf is a fresh row keyed by its own `id`.

- **Cleanup driven by application code on each request.** Tempting (no extra
  goroutine) but mixes latency budgets and creates pathological cases where a
  big eviction batch lands inside a user request. A separate cleaner with a
  per-tick budget is simpler to reason about.

- **Walk to the root on every cleanup decision.** Storing `root_id` is one
  integer/string per row; it removes a O(K) walk on every eviction and every
  chain enumeration. Worth the few bytes.

- **Bloom filter on `previous_response_id`.** Considered for cheap "does this
  parent exist" checks. Skipped: the parent lookup is an O(1) `Get` we'd do
  anyway to copy `root_id` and `chain_snapshot` into the new row, so the
  filter saves nothing.

---

## 7. Open questions

- **Per-tenant TTL overrides** (Stage 3): single global TTL, or a column on a
  `tenants` table? Defer until tenancy lands.
- **Bytes accounting accuracy.** `Stats.BytesEstimate` is per-backend best
  effort. SQLite's `dbstat` virtual table is exact but slow; Postgres has
  `pg_total_relation_size`. Whether to expose exact bytes or sampled bytes is
  an operational tuning decision.
- **Soft-delete vs. hard-delete.** Current design hard-deletes on
  `DeleteChain`. If audit trails are needed, swap to a `deleted_at` column
  and a separate purge task. No code outside `pkg/store` should care.
