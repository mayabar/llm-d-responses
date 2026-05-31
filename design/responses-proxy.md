# llm-d-responses: Stateful Responses API Proxy for vLLM

## Overview

`llm-d-responses` is a Go service that exposes the OpenAI Responses API
([spec](https://platform.openai.com/docs/api-reference/responses)) as a
**stateful** endpoint, backed by vLLM's **stateless** `/v1/responses`
endpoint. Clients use `previous_response_id` for multi-turn conversations;
the proxy reconstructs the full message history from its own persistent store
before forwarding to vLLM, which sees each call as a fresh, self-contained
request.

This document covers v1 (simple, demo-ready) and flags where v2
(production-grade) extensions plug in.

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

## Goals for v1

- Support `POST /v1/responses` with and without `previous_response_id`.
- Support `GET /v1/responses/{id}` and `DELETE /v1/responses/{id}`.
- Support both streaming (`stream: true`) and non-streaming responses.
- Store full response objects in SQLite (single file, zero ops).
- Reconstruct complete multi-turn history before forwarding to vLLM.
- Clean interface for swapping the storage backend in v2.

### Non-goals for v1

- List responses / pagination (`GET /v1/responses`).
- Background responses (`background: true`).
- Input item listing (`GET /v1/responses/{id}/input_items`).
- Authentication / multi-tenancy.
- High-availability (no replication, no Redis).
- Token counting or usage aggregation across turns.

---

## Architecture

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
                   (full history, no prev_id)                   │   ResponseStore│
                            │                                   │               │
                   ┌────────▼──────────┐                        │  v1: SQLite   │
                   │       vLLM        │                        │  v2: Postgres │
                   │   (stateless)     │                        │      Redis    │
                   └────────┬──────────┘                        └───────────────┘
                            │
               SSE / JSON response
```

---

## Request Flow

### POST /v1/responses — no `previous_response_id` (first turn)

```
1. Receive request from client.
2. Validate required fields (model, input).
3. Forward request to vLLM /v1/responses as-is (streaming or not).
4. Collect full response (buffered if streaming; see "Streaming" below).
5. Store response object in ResponseStore.
6. Return response to client.
```

### POST /v1/responses — with `previous_response_id` (continuation)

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

---

## Data Model

### StoredResponse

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

### History Reconstruction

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
For v1, a simple loop suffices. For v2, load the full chain in a single
`SELECT ... WHERE id IN (...)` query to avoid N+1 DB round trips.

---

## Storage Abstraction

```go
// ResponseStore is the only interface the rest of the proxy uses.
// v1: SQLiteStore.  v2: PostgresStore, RedisStore.
type ResponseStore interface {
    // Save persists a completed response.
    Save(ctx context.Context, r *StoredResponse) error

    // Get retrieves a single response by ID.
    Get(ctx context.Context, id string) (*StoredResponse, error)

    // Delete removes a response by ID.
    Delete(ctx context.Context, id string) error
}
```

### v1: SQLite

- Single file (`responses.db`), configurable path.
- Schema with one table: `responses(id, created_at, model, status, previous_response_id, input_items, output_items, raw_response)`.
- `id` is the primary key; `previous_response_id` has a non-unique index for chain queries.
- `go-sqlite3` or the pure-Go `modernc.org/sqlite` driver (no CGO).

### v2: Extension Points

To swap storage, implement `ResponseStore` and inject via config:

```yaml
storage:
  backend: sqlite     # v1 default
  # backend: postgres
  # postgres_dsn: "postgres://user:pass@host:5432/responses"
  # backend: redis
  # redis_addr: "localhost:6379"
```

---

## Streaming Support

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

---

## Package Layout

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
│   │   └── sqlite.go         SQLite implementation (v1)
│   ├── history/
│   │   └── history.go        chain traversal + input reconstruction
│   └── config/
│       └── config.go         Config struct, env/flag loading
├── design/
│   └── responses-proxy.md    this document
└── Makefile
```

### Dependency Notes

| Package | Role |
|---|---|
| `net/http` | HTTP server (no framework needed for v1) |
| `encoding/json` | JSON encode/decode |
| `modernc.org/sqlite` | Pure-Go SQLite (no CGO) |
| `github.com/google/uuid` | Generate proxy-internal IDs (if needed) |

For v2, replace the SQLite dep with `lib/pq` (Postgres) or `go-redis/redis`.

---

## Configuration

```go
type Config struct {
    ListenAddr  string // default ":8080"
    VLLMBaseURL string // e.g. "http://vllm-service:8000"
    StoragePath string // SQLite file path, default "responses.db"
    LogLevel    string // "debug" | "info" | "warn" | "error"
}
```

All fields readable from environment variables (`LLM_D_LISTEN_ADDR`, etc.)
and command-line flags. Config is injected into handlers at startup; no
globals.

---

## API Endpoints (v1 scope)

| Method | Path | Description |
|---|---|---|
| `POST` | `/v1/responses` | Create a response (stateful or first-turn) |
| `GET` | `/v1/responses/{id}` | Retrieve stored response by ID |
| `DELETE` | `/v1/responses/{id}` | Delete response and its stored history |

### POST /v1/responses

The proxy accepts the full OpenAI Responses API request body. Fields not
needed for history reconstruction are forwarded verbatim to vLLM.

**Request** (relevant fields):

```json
{
  "model": "meta-llama/Llama-3-8b-instruct",
  "input": "What is the capital of France?",
  "previous_response_id": "resp_abc123",   // optional; omit for first turn
  "stream": false,
  "instructions": "Be concise.",
  "tools": [...],
  "temperature": 0.7
}
```

**Response**: standard OpenAI `Response` object with `id`, `output`,
`previous_response_id`, `usage`, etc.

### GET /v1/responses/{id}

Returns the stored `raw_response` JSON blob for the given response ID.
Returns HTTP 404 if not found.

### DELETE /v1/responses/{id}

Deletes the response record. Does **not** cascade (orphaned children in the
chain remain but their `previous_response_id` link becomes dangling; for v1
this is acceptable). Returns HTTP 200 on success, 404 if not found.

---

## Error Handling

| Scenario | Behavior |
|---|---|
| `previous_response_id` not found in store | HTTP 404, clear error message |
| vLLM returns non-2xx | Proxy the status code and body to client; do not store |
| vLLM connection refused | HTTP 502, log error |
| Streaming: vLLM error mid-stream | Flush error SSE event to client, store with status "failed" |
| SQLite write failure | HTTP 500, log error (non-fatal: client still gets the response) |

---

## Implementation Stages

### Stage 1 — v1 (this design)

- Core proxy with SQLite store.
- Non-streaming POST + GET + DELETE.
- Streaming POST (SSE pipe + buffer).
- Single-binary deployment (`go build`).
- Basic logging (structured, `log/slog`).
- Integration test: two-turn conversation via HTTP.

### Stage 2 — Production Hardening

- PostgreSQL/Redis `ResponseStore` implementations.
- Connection pooling, configurable timeouts, retries.
- Authentication (header forwarding, bearer tokens).
- Metrics (Prometheus: request count, latency, chain depth).
- List responses with cursor pagination.
- Background responses.
- TTL / response expiry.
- Kubernetes deployment manifests.
- Load testing with concurrent multi-turn conversations.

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
`previous_response_id`, `status`) are parsed.

### Why SQLite for v1?

- Zero external dependencies (no Postgres or Redis to deploy for demos).
- Single file, trivially backed up and wiped.
- The `ResponseStore` interface makes swapping it out a localized change
  (one file, one struct).

### Why `modernc.org/sqlite` over `go-sqlite3`?

Pure Go, no CGO — simpler cross-compilation and container builds.

### History chain traversal: loop vs. recursive?

A loop is used (traverse `previous_response_id` links iteratively). This
avoids stack overflow on long conversations and is easier to follow. For v2,
replace with a single IN-clause query once the full chain of IDs is known.
