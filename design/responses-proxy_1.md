# llm-d-responses: Stateful Responses API Proxy for vLLM

## Overview

`llm-d-responses` is a Go service that exposes the OpenAI Responses API
([spec](https://platform.openai.com/docs/api-reference/responses)) as a
**stateful** endpoint, backed by vLLM's **stateless** `/v1/responses`
endpoint. Clients use `previous_response_id` for multi-turn conversations;
the proxy reconstructs the full message history from its own persistent store
before forwarding to vLLM, which sees each call as a fresh, self-contained
request.

This document covers the full delivery plan in three stages:

- **Stage 1** — Core stateful proxy (simple, demo-ready).
- **Stage 2** — API surface completeness (listing, background, input items, usage).
- **Stage 3** — Production hardening (HA, auth, multi-tenancy).

---

## Why a Proxy?

vLLM stores previous response parts in an **in-memory map** (`request_id →
content`). This is fast but ephemeral:

- History is lost on vLLM restart or pod eviction.
- In a multi-replica vLLM deployment, conversation state is not shared.
- vLLM's own stateful support is an implementation detail that may change.

The proxy owns the source of truth for conversation history and isolates
clients from vLLM's internal state management.

---

## Spec Reference

| Resource | URL |
|---|---|
| OpenAI Responses API | https://platform.openai.com/docs/api-reference/responses |
| OpenAI Responses spec (YAML, vendored) | `docs/static/openai-spec-2.3.0.yml` (in OGX repo) |
| vLLM Responses API | https://docs.vllm.ai/en/latest/serving/openai_compatible_server.html |

---

## Delivery Stages — Summary

| Stage | Scope | Storage | Deployment |
|---|---|---|---|
| **1** | `POST` / `GET` / `DELETE /v1/responses[/{id}]`, streaming, history reconstruction | SQLite (single file) | Single binary, single replica |
| **2** | `GET /v1/responses` (list, pagination), `background: true`, `GET /v1/responses/{id}/input_items`, usage aggregation across turns | Same as Stage 1 (SQLite stays viable; schema extended) | Single binary, single replica |
| **3** | High availability, replication, auth, multi-tenancy, TTLs, rate limiting | Postgres + Redis | Multi-replica K8s deployment |

Each stage is fully shippable on its own. The `ResponseStore` interface and
config layer are designed so Stage 2 and Stage 3 do not require rewrites of
Stage 1 code.

---

## Stage 1 — Core Stateful Proxy

### Goals

- Support `POST /v1/responses` with and without `previous_response_id`.
- Support `GET /v1/responses/{id}` and `DELETE /v1/responses/{id}`.
- Support both streaming (`stream: true`) and non-streaming responses.
- Store full response objects in SQLite (single file, zero ops).
- Reconstruct complete multi-turn history before forwarding to vLLM.
- Clean interface for swapping the storage backend in later stages.

### Out of scope for Stage 1

Everything in Stage 2 and Stage 3.

### Architecture

```
  ┌────────┐   POST /v1/responses      ┌─────────────────────────┐
  │        │ ──────────────────────→   │                         │
  │ Client │                           │    llm-d-responses      │
  │        │ ←──────────────────────   │    (this service)       │
  └────────┘    SSE / JSON response    │                         │
                                       └──────────┬──────────────┘
                                                  │
                            ┌─────────────────────┴────────────────────┐
                            │                                           │
                   POST /v1/responses                           ┌───────────────┐
                   (full history, no prev_id)                   │ ResponseStore │
                            │                                   │               │
                   ┌────────▼──────────┐                        │  SQLite       │
                   │       vLLM        │                        │               │
                   │   (stateless)     │                        │               │
                   └────────┬──────────┘                        └───────────────┘
                            │
               SSE / JSON response
```

### Request Flow

#### POST /v1/responses — no `previous_response_id` (first turn)

```
1. Receive request from client.
2. Validate required fields (model, input).
3. Forward request to vLLM /v1/responses as-is (streaming or not).
4. Collect full response (buffered if streaming; see "Streaming" below).
5. Store response object in ResponseStore.
6. Return response to client.
```

#### POST /v1/responses — with `previous_response_id` (continuation)

```
1. Receive request from client.
2. Validate required fields.
3. Load ancestor chain from ResponseStore by traversing previous_response_id
   links from the given ID up to the root (chain is built oldest-first).
4. Build reconstructed input list:
     for each response in chain (oldest → newest):
       append response.input_items
       append response.output_items
     append current request input
5. Build a new vLLM request:
     same model, tools, instructions, etc. as the current request
     input = reconstructed input list (step 4)
     previous_response_id = omitted (vLLM sees a fresh, stateless call)
6. Forward to vLLM /v1/responses.
7. Collect full response.
8. Store response with:
     previous_response_id = request.previous_response_id  (preserves chain link)
9. Return response to client (response object includes previous_response_id).
```

The client always gets back a response with the new `id`; it passes that id as
`previous_response_id` in the next turn.

### Data Model

#### StoredResponse

```go
// StoredResponse is what the proxy persists for each completed response.
type StoredResponse struct {
    ID                 string    // response ID assigned by vLLM (e.g. "resp_abc123")
    CreatedAt          int64     // unix timestamp
    Model              string
    Status             string    // "completed" | "failed" | "incomplete"
    PreviousResponseID string    // empty string if first turn
    InputItems         []byte    // JSON: []ResponseInputItem (full input sent to vLLM)
    OutputItems        []byte    // JSON: []ResponseOutputItem (output from vLLM)
    RawResponse        []byte    // JSON: full vLLM response object (for GET /v1/responses/{id})
}
```

`InputItems` and `OutputItems` store the raw JSON arrays from the OpenAI
Responses API schema. The proxy does not parse individual item types; it treats
them as opaque JSON so that new item types (tool calls, images, reasoning) are
handled without code changes.

#### History Reconstruction

```
Chain for request with previous_response_id = "resp_003":

  resp_001  (prev=nil)      root
      ↓
  resp_002  (prev=resp_001)
      ↓
  resp_003  (prev=resp_002)  ← client's previous_response_id
      ↓
  [new request]              ← we build this turn's vLLM call

Traversal (resp_003 → resp_002 → resp_001 → nil):
  gathered = [resp_001, resp_002, resp_003]  (reversed to oldest-first)

Input sent to vLLM:
  [
    ...resp_001.InputItems,
    ...resp_001.OutputItems,
    ...resp_002.InputItems,
    ...resp_002.OutputItems,
    ...resp_003.InputItems,
    ...resp_003.OutputItems,
    ...currentRequest.Input,  // new turn's user messages
  ]
```

The chain traversal is bounded by the number of turns in the conversation.
For Stage 1, a simple loop suffices. Stage 3 will load the full chain in a
single `SELECT ... WHERE id IN (...)` query to avoid N+1 DB round trips.

### Storage Abstraction

```go
// ResponseStore is the only interface the rest of the proxy uses.
// Stage 1: SQLiteStore.  Stage 3: PostgresStore + RedisStore.
type ResponseStore interface {
    // Save persists a completed response.
    Save(ctx context.Context, r *StoredResponse) error

    // Get retrieves a single response by ID.
    Get(ctx context.Context, id string) (*StoredResponse, error)

    // Delete removes a response by ID.
    Delete(ctx context.Context, id string) error
}
```

#### SQLite (Stage 1)

- Single file (`responses.db`), configurable path.
- Schema with one table: `responses(id, created_at, model, status, previous_response_id, input_items, output_items, raw_response)`.
- `id` is the primary key; `previous_response_id` has a non-unique index for chain queries.
- `modernc.org/sqlite` driver (no CGO).

### Streaming Support

When `stream: true`, the client expects Server-Sent Events. The proxy must:

1. Open SSE connection to vLLM.
2. Write each `data: ...` line to the client as it arrives (zero-copy pipe).
3. Simultaneously buffer the SSE stream to extract the final response object
   from the `response.completed` event for storage.
4. After the stream ends, store the buffered response.
5. If vLLM returns an error mid-stream, store status as "failed".

For non-streaming, the proxy buffers the full JSON response body, stores it,
and returns it to the client.

```
vLLM SSE stream
  │
  ├─→ pipe to client (concurrent goroutine)
  │
  └─→ buffer events
        │
        on "response.completed" event:
          extract response object
          call store.Save(...)
```

### API Endpoints (Stage 1 scope)

| Method | Path | Description |
|---|---|---|
| `POST` | `/v1/responses` | Create a response (stateful or first-turn) |
| `GET` | `/v1/responses/{id}` | Retrieve stored response by ID |
| `DELETE` | `/v1/responses/{id}` | Delete response and its stored history |

#### POST /v1/responses

The proxy accepts the full OpenAI Responses API request body. Fields not
needed for history reconstruction are forwarded verbatim to vLLM.

**Request** (relevant fields):

```json
{
  "model": "meta-llama/Llama-3-8b-instruct",
  "input": "What is the capital of France?",
  "previous_response_id": "resp_abc123",
  "stream": false,
  "instructions": "Be concise.",
  "tools": [],
  "temperature": 0.7
}
```

**Response**: standard OpenAI `Response` object with `id`, `output`,
`previous_response_id`, `usage`, etc.

#### GET /v1/responses/{id}

Returns the stored `raw_response` JSON blob for the given response ID.
Returns HTTP 404 if not found.

#### DELETE /v1/responses/{id}

Deletes the response record. Does **not** cascade (orphaned children in the
chain remain but their `previous_response_id` link becomes dangling; for
Stage 1 this is acceptable). Returns HTTP 200 on success, 404 if not found.

### Error Handling

| Scenario | Behavior |
|---|---|
| `previous_response_id` not found in store | HTTP 404, clear error message |
| vLLM returns non-2xx | Proxy the status code and body to client; do not store |
| vLLM connection refused | HTTP 502, log error |
| Streaming: vLLM error mid-stream | Flush error SSE event to client, store with status "failed" |
| SQLite write failure | HTTP 500, log error (non-fatal: client still gets the response) |

### Package Layout

```
llm-d-responses/
├── cmd/llm-d-responses/
│   └── main.go               entry point, flag parsing, wiring
├── pkg/
│   ├── api/
│   │   ├── handler.go        HTTP handlers for /v1/responses endpoints
│   │   ├── middleware.go     request ID, logging, recovery
│   │   └── server.go         net/http server setup, routes
│   ├── proxy/
│   │   ├── proxy.go          core logic: history reconstruction + vLLM forwarding
│   │   └── streaming.go      SSE pipe + buffering
│   ├── store/
│   │   ├── store.go          ResponseStore interface + StoredResponse type
│   │   └── sqlite.go         SQLite implementation
│   ├── history/
│   │   └── history.go        chain traversal + input reconstruction
│   └── config/
│       └── config.go         Config struct, env/flag loading
├── design/
│   └── responses-proxy.md
└── Makefile
```

### Configuration

```go
type Config struct {
    ListenAddr  string // default ":8080"
    VLLMBaseURL string // e.g. "http://vllm-service:8000"
    StoragePath string // SQLite file path, default "responses.db"
    LogLevel    string // "debug" | "info" | "warn" | "error"
}
```

### Exit Criteria

- All three endpoints (POST/GET/DELETE) work end-to-end.
- Streaming and non-streaming both pass an integration test with a two-turn
  conversation via HTTP.
- Single binary builds with `go build`, no CGO required.

---

## Stage 2 — API Surface Completeness

Stage 2 fills in the remaining Responses API endpoints and operational
features that clients expect. It does **not** change the deployment model:
still single-binary, still SQLite, still single-replica.

### Goals

1. **List responses with pagination** — `GET /v1/responses`.
2. **Background responses** — `background: true` in `POST /v1/responses`.
3. **Input item listing** — `GET /v1/responses/{id}/input_items`.
4. **Token counting / usage aggregation** across the full turn chain.

### 2.1 List Responses (`GET /v1/responses`)

Cursor-based pagination, matching the OpenAI spec.

**Request**:

```
GET /v1/responses?limit=20&after=resp_xyz&order=desc
```

**Query params**:

| Param | Default | Description |
|---|---|---|
| `limit` | 20 | Max items, capped at 100 |
| `after` | — | Cursor: return items after this response ID |
| `before` | — | Cursor: return items before this response ID |
| `order` | `desc` | `asc` or `desc` by `created_at` |

**Response**:

```json
{
  "object": "list",
  "data": [ /* StoredResponse rendered as Response object */ ],
  "first_id": "resp_001",
  "last_id":  "resp_020",
  "has_more": true
}
```

**Storage impact**:

- New method on `ResponseStore`:

  ```go
  type ListOpts struct {
      Limit  int
      After  string // response ID cursor
      Before string
      Order  string // "asc" | "desc"
  }
  type ListResult struct {
      Items   []*StoredResponse
      HasMore bool
  }
  ResponseStore interface {
      // ...existing methods...
      List(ctx context.Context, opts ListOpts) (*ListResult, error)
  }
  ```

- SQLite implementation: existing index on `created_at` (add it in this stage)
  is enough for ordering; cursors resolve to `(created_at, id)` pairs to
  break ties deterministically.

### 2.2 Background Responses (`background: true`)

When the request body has `"background": true`, the proxy returns immediately
with a response in `status: "queued"` (or `"in_progress"`) and runs the vLLM
call asynchronously. Clients poll `GET /v1/responses/{id}` to see status
transition to `completed` / `failed`.

**Flow**:

```
1. Receive request with background=true.
2. Generate response ID locally (or accept vLLM's once issued).
3. Persist a StoredResponse with status="queued", empty output, raw input.
4. Return the queued response object to client (HTTP 202 or 200 per spec).
5. Asynchronously (goroutine + bounded worker pool):
     a. Reconstruct history (same as foreground flow).
     b. Forward to vLLM.
     c. On completion: update StoredResponse with output + status="completed".
     d. On error: update status="failed", store error info.
```

**Storage impact**:

- `StoredResponse.Status` already covers `"queued" | "in_progress" |
  "completed" | "failed" | "incomplete"`.
- Add `ErrorInfo []byte` (JSON) to capture vLLM error payloads for failed
  background runs.
- New method:

  ```go
  ResponseStore interface {
      // ...existing methods...
      UpdateStatus(ctx context.Context, id string, status string,
                   output []byte, raw []byte, errInfo []byte) error
  }
  ```

**Worker pool**:

- Configurable concurrency (`BackgroundWorkers`, default `8`).
- In-process queue for Stage 2 (no Redis yet). On crash, queued items remain
  in the DB with status `"queued"`; a startup sweep marks stale `"queued"` /
  `"in_progress"` rows as `"failed"`. Durable queueing is a Stage 3 concern.

### 2.3 Input Item Listing (`GET /v1/responses/{id}/input_items`)

Returns the **input items** of a single response (the items sent in to
produce it), with cursor pagination.

**Request**:

```
GET /v1/responses/resp_abc/input_items?limit=20&after=item_xyz&order=desc
```

**Response**:

```json
{
  "object": "list",
  "data": [ /* InputItem objects */ ],
  "first_id": "item_001",
  "last_id":  "item_020",
  "has_more": false
}
```

**Implementation**:

- The `StoredResponse.InputItems` blob is already a JSON array; parse it,
  apply cursor + limit + order in memory, and return.
- For very large inputs, an optional optimization is to store items as
  individual rows in a child table (`response_input_items(id, response_id,
  position, payload)`). Defer this until profiling shows a need.

### 2.4 Usage Aggregation Across Turns

Each vLLM response contains a `usage` block (`input_tokens`,
`output_tokens`, `total_tokens`). The OpenAI Responses API returns per-call
usage. We additionally expose **chain-level** aggregated usage so clients
can see total tokens spent on a conversation.

**Storage impact**:

- Add columns / fields to `StoredResponse`:

  ```go
  type StoredResponse struct {
      // ...existing...
      InputTokens  int64
      OutputTokens int64
      TotalTokens  int64
  }
  ```

- Populate from `raw_response.usage` at save time.

**Surface**:

- Per-response usage is already returned by the OpenAI schema (no change).
- New endpoint:

  ```
  GET /v1/responses/{id}/usage
  ```

  Walks the chain from `id` to root and sums tokens.

  Response:

  ```json
  {
    "object": "usage.aggregate",
    "response_id": "resp_abc",
    "turns": 4,
    "input_tokens": 1280,
    "output_tokens": 512,
    "total_tokens": 1792
  }
  ```

- New method:

  ```go
  ResponseStore interface {
      // ...existing methods...
      ChainUsage(ctx context.Context, leafID string) (turns int,
                 inTok, outTok, totalTok int64, err error)
  }
  ```

  SQLite: a recursive CTE on `previous_response_id` returns the sum in one
  query.

### Stage 2 Exit Criteria

- All four features implemented behind the same `ResponseStore` interface.
- Integration tests cover: list pagination, background polling lifecycle,
  input item pagination, and chain usage accuracy across ≥3 turns.
- No regressions in Stage 1 endpoints.

---

## Stage 3 — Production Hardening

Stage 3 turns the single-replica demo service into a deployable production
component. Functional API surface stays the same as the end of Stage 2; the
work is in availability, security, and isolation.

### Goals

1. **High availability** — multi-replica deployment, no single point of failure.
2. **Replication** — durable, replicated storage (Postgres) for response
   history; Redis for fast shared state and the background-job queue.
3. **Authentication** — bearer-token auth at the edge of the proxy.
4. **Multi-tenancy** — per-tenant isolation of stored responses, listing,
   and usage.

### 3.1 High Availability

Targets:

- N replicas of `llm-d-responses` behind a service / load balancer.
- Any replica can serve any request (no sticky sessions).
- Rolling restarts cause no data loss and no client-visible errors beyond
  in-flight request termination.

Implications:

- All shared state must move out of process: SQLite is replaced by Postgres,
  background-job queue moves to Redis.
- SSE streaming requests are bound to a single replica for their lifetime
  (no mid-stream failover); clients retry on connection drop using
  `previous_response_id`.

### 3.2 Replicated Storage

#### Postgres for response history

- New `PostgresStore` implements the same `ResponseStore` interface plus the
  Stage 2 extensions (`List`, `UpdateStatus`, `ChainUsage`).
- Schema mirrors the SQLite schema, with:
  - `tenant_id` column (see 3.4).
  - `(tenant_id, created_at, id)` composite index for listing.
  - `(tenant_id, id)` primary key (or `id` PK with `(tenant_id, id)` unique).
  - `previous_response_id` index for chain traversal.
- Chain traversal uses a recursive CTE in one round trip:

  ```sql
  WITH RECURSIVE chain AS (
    SELECT * FROM responses WHERE id = $1 AND tenant_id = $2
    UNION ALL
    SELECT r.* FROM responses r
      JOIN chain c ON r.id = c.previous_response_id
      WHERE r.tenant_id = $2
  ) SELECT * FROM chain ORDER BY created_at;
  ```

- Connection pooling via `pgx`. Configurable max conns, statement timeouts,
  retry on transient errors.

#### Redis for shared state

Used for:

- **Background job queue** — replaces the in-process channel from Stage 2.
  Any replica can pop and run a queued response.
- **Streaming presence / coordination** — optional: a key per in-flight
  streaming `response_id` so polling clients hitting a different replica
  know it's still in progress.
- **Rate limiting counters** (see 3.3).
- **Idempotency keys** for `POST /v1/responses` if `Idempotency-Key` header
  is sent.

Stage 3 introduces a thin `Coordinator` interface so the rest of the code
does not depend directly on Redis:

```go
type Coordinator interface {
    Enqueue(ctx context.Context, job BackgroundJob) error
    Dequeue(ctx context.Context) (BackgroundJob, error)
    AcquireLock(ctx context.Context, key string, ttl time.Duration) (bool, error)
    Incr(ctx context.Context, key string, ttl time.Duration) (int64, error)
}
```

### 3.3 Authentication

- Bearer token in `Authorization: Bearer <token>` header.
- Validated by middleware before handlers run.
- Two pluggable validators behind an interface:

  ```go
  type Authenticator interface {
      Authenticate(ctx context.Context, token string) (*Principal, error)
  }
  type Principal struct {
      TenantID string
      Subject  string  // user/service id
      Scopes   []string
  }
  ```

  - **Static tokens** — config-loaded list, fine for self-hosted demos.
  - **JWT** — verifies signature against a JWKS URL; claims map to
    `tenant_id`, `sub`, `scopes`. Suitable for production.

- Failures return HTTP 401 with a sparse JSON error body (no information
  leakage).
- Per-tenant rate limits (token-bucket in Redis) enforced after auth.

### 3.4 Multi-Tenancy

Every stored response is scoped to a `tenant_id` derived from the
authenticated `Principal`. Tenants cannot read, list, or delete each other's
responses.

Enforcement points:

- `POST /v1/responses`:
  - The new response inherits the caller's `tenant_id`.
  - When `previous_response_id` is given, the proxy verifies the parent
    belongs to the same tenant — otherwise HTTP 404 (deliberately not 403,
    so cross-tenant probing leaks nothing).
- `GET /v1/responses/{id}` and `DELETE /v1/responses/{id}` filter by
  `tenant_id`; mismatched tenant ⇒ 404.
- `GET /v1/responses` lists only the caller's tenant.
- `GET /v1/responses/{id}/input_items` and `/usage` likewise.

Storage interface change — every method takes a `tenantID`:

```go
type ResponseStore interface {
    Save(ctx context.Context, tenantID string, r *StoredResponse) error
    Get(ctx context.Context, tenantID, id string) (*StoredResponse, error)
    Delete(ctx context.Context, tenantID, id string) error
    List(ctx context.Context, tenantID string, opts ListOpts) (*ListResult, error)
    UpdateStatus(ctx context.Context, tenantID, id string, ...) error
    ChainUsage(ctx context.Context, tenantID, leafID string) (...)
}
```

Migration: the Stage 2 SQLite store can either be deprecated (Postgres
becomes the only supported store) or kept as a single-tenant demo backend
that hardcodes `tenant_id = "default"`.

### 3.5 Operational Concerns

| Concern | Stage 3 plan |
|---|---|
| Metrics | Prometheus `/metrics`: request count, latency histogram, chain depth, queue depth, vLLM error rate. |
| Tracing | OpenTelemetry HTTP middleware, propagated to vLLM calls. |
| Logging | Structured `slog` with request ID, tenant ID, response ID. |
| Health | `/healthz` (liveness), `/readyz` (checks Postgres + Redis + vLLM reachability). |
| Deployment | Helm chart / Kustomize manifests for K8s. HPA on CPU + queue depth. |
| Backups | Postgres point-in-time recovery; Redis treated as ephemeral cache + queue. |
| TTLs | Optional per-tenant retention policy; background sweep deletes expired chains. |

### Stage 3 Exit Criteria

- Multi-replica deployment passes a load test with concurrent multi-turn
  conversations across N replicas.
- A killed replica during a non-streaming background job results in the job
  being picked up by another replica and completing successfully.
- Cross-tenant probing in tests returns 404 for every endpoint.
- Auth-failure path covered by tests; JWT path verified against a JWKS.

---

## Configuration Across Stages

```yaml
listen_addr: ":8080"
vllm_base_url: "http://vllm-service:8000"
log_level: "info"

storage:
  backend: sqlite              # stages 1 & 2
  sqlite_path: "responses.db"
  # backend: postgres          # stage 3
  # postgres_dsn: "postgres://user:pass@host:5432/responses"

coordinator:
  backend: inproc              # stages 1 & 2
  # backend: redis             # stage 3
  # redis_addr: "redis:6379"

background:
  workers: 8

auth:
  mode: none                   # stages 1 & 2
  # mode: static               # stage 3
  # static_tokens: ["..."]
  # mode: jwt                  # stage 3
  # jwks_url: "https://issuer/.well-known/jwks.json"
  # required_audience: "llm-d-responses"
```

---

## Key Design Decisions

### Why not forward `previous_response_id` to vLLM directly?

vLLM's in-memory map is not durable. After a restart or in a multi-pod
deployment, the in-memory state is gone. By always reconstructing history
from our store and sending a stateless call to vLLM, the proxy is the single
source of truth and vLLM is fully stateless from our perspective.

### Why opaque JSON blobs for input/output items?

The OpenAI Responses API input/output schema is large and evolving (tool
calls, images, reasoning items, MCP calls, etc.). Storing and forwarding raw
JSON avoids schema drift and means new item types work without proxy code
changes. Only the fields needed for storage metadata (`id`,
`previous_response_id`, `status`, `usage`) are parsed.

### Why SQLite through Stage 2?

- Zero external dependencies; great for demos and single-tenant deploys.
- Schema additions in Stage 2 (status updates, usage columns) are trivial.
- The `ResponseStore` interface makes the eventual swap to Postgres a
  localized change.

### Why split background queue from response storage?

Background jobs are operationally different from response history:
short-lived, queue-shaped, contended across replicas. Putting them in Redis
in Stage 3 keeps Postgres free of high-churn `UPDATE`s on a hot row and
gives us fair multi-replica dequeue semantics for free.

### Why tenant scoping at the storage layer, not just middleware?

A single forgotten check at the handler level would leak cross-tenant data.
Pushing `tenant_id` into every `ResponseStore` method makes it impossible to
accidentally read or write outside the caller's tenant — the type system
enforces it.

### History chain traversal: loop vs. recursive CTE?

Stage 1 uses an iterative loop (simple, debuggable). Stage 3 switches to a
single recursive CTE in Postgres to remove N round trips on long chains.
Both produce the same result; the interface hides which is in use.
