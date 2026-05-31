# Stage 1 — In-Memory Store, Option A: Linked-Chain (per-turn rows)

## Summary

This is the first deliverable of `llm-d-responses`. It implements the Stage 1
scope from [`responses-proxy_1.md`](./responses-proxy_1.md) (`POST` / `GET` /
`DELETE /v1/responses[/{id}]`, streaming, history reconstruction) backed by an
**in-process map**, not SQLite. SQLite arrives in a follow-up version.

Two storage layouts are being prototyped in parallel; this file describes
**Option A — the linked-chain layout**, where each turn is stored as its own
row that points at its parent. The companion file
[`stage1-inmemory-snapshot.md`](./stage1-inmemory-snapshot.md) describes the
alternative (Option B — cumulative snapshots).

## Complexity Profile

| Op | Cost | What happens |
|---|---|---|
| **Insert** | **O(1)** | Write one entry: the new turn plus its `previous_response_id` link. No copy of ancestors. |
| **Retrieve full conversation** | **O(K)** | Walk the chain from the leaf to the root. K = number of turns in the conversation. K lookups against the store. |
| **Storage footprint** | **O(N)** | Each turn is stored once. N = total turns across all conversations in the process. |

K is bounded by conversation depth, not total store size. For the demo target
(short conversations, single replica) this is the cheaper-to-write, smaller
option; the read cost is paid on every continuation.

## Goals (Stage 1, this option)

- `POST /v1/responses` with and without `previous_response_id`.
- `GET /v1/responses/{id}` returns the stored response object.
- `DELETE /v1/responses/{id}` removes a single turn (no cascade).
- Streaming and non-streaming.
- Reconstruct full multi-turn history by chain traversal before forwarding to vLLM.
- `ResponseStore` interface kept identical to the SQLite version that
  follows, so the swap is mechanical.

## Non-Goals

- Persistence across process restarts. The map dies with the process.
- Concurrent multi-replica deployment. Single process only.
- Anything in Stage 2 / Stage 3 of the parent doc (list, background, auth, multi-tenant).

## Architecture

```
  ┌────────┐   POST /v1/responses      ┌─────────────────────────┐
  │ Client │ ────────────────────────→ │    llm-d-responses      │
  │        │ ←──────────────────────── │    (this service)       │
  └────────┘    SSE / JSON response    └──────────┬──────────────┘
                                                  │
                            ┌─────────────────────┴────────────────────┐
                            │                                           │
                   POST /v1/responses                           ┌───────────────┐
                   (full reconstructed history,                 │  MemoryStore  │
                    no previous_response_id sent)               │   (Option A)  │
                            │                                   │               │
                   ┌────────▼──────────┐                        │ map[id]turn   │
                   │       vLLM        │                        │ + RWMutex     │
                   │   (stateless)     │                        │               │
                   └───────────────────┘                        └───────────────┘
```

## Data Model

A turn is the unit of storage. Each turn is one entry in the map, keyed by the
response ID issued by vLLM.

```go
// StoredResponse is one turn. Identical shape to the SQLite version that
// follows, so the same struct is used by both stores.
type StoredResponse struct {
    ID                 string  // response ID from vLLM, e.g. "resp_abc123"
    CreatedAt          int64   // unix seconds
    Model              string
    Status             string  // "completed" | "failed" | "incomplete"
    PreviousResponseID string  // "" for the first turn of a conversation
    InputItems         []byte  // JSON: input items sent to vLLM for THIS turn only
    OutputItems        []byte  // JSON: output items vLLM produced for THIS turn only
    RawResponse        []byte  // JSON: full vLLM response object (for GET)
}
```

`InputItems` here holds **only the new user input for this turn**, not the
reconstructed history. The chain itself is what represents the conversation.

## In-Memory Layout (Option A)

```go
type MemoryStore struct {
    mu sync.RWMutex
    // The whole store is a single map: response ID → turn.
    // Ancestors are reached by following PreviousResponseID across rows.
    turns map[string]*StoredResponse
}
```

Conceptually:

```
turns:
  resp_001 → { prev: "",         input: u1, output: a1 }
  resp_002 → { prev: "resp_001", input: u2, output: a2 }
  resp_003 → { prev: "resp_002", input: u3, output: a3 }
  resp_aXY → { prev: "",         input: u1', output: a1' }   // a different conversation
  ...
```

Each turn is stored exactly once. The conversation is reconstructed on demand
by following `prev` pointers — there is no separate "conversation" table.

## Operations

### Save (Insert) — O(1)

```text
1. Lock map (write).
2. turns[r.ID] = r          // single map assignment
3. Unlock.
```

No ancestor data is touched, copied, or read. This is the central reason the
write path is cheap.

### Get (single turn) — O(1)

```text
1. RLock map.
2. r := turns[id]; ok := r != nil
3. RUnlock.
4. Return r or NotFound.
```

This is what `GET /v1/responses/{id}` calls. It returns the leaf turn, not the
whole conversation.

### LoadChain (full conversation) — O(K)

Used internally on `POST /v1/responses` when `previous_response_id` is set,
to reconstruct what we need to send to vLLM.

```text
1. RLock map.
2. chain := []
3. cur := previous_response_id
4. While cur != "":
     r := turns[cur]
     if r == nil: return ErrBrokenChain  // dangling parent → 404 to client
     chain.prepend(r)                    // build oldest-first
     cur := r.PreviousResponseID
5. RUnlock.
6. Return chain.
```

K map lookups, all O(1) hash hits, all under the same RLock. K is the number
of turns already in this conversation. The lookups are all in-process — no
network, no syscall — so even a 50-turn conversation stays well under a
millisecond. The cost is real, but it is paid only on continuations and grows
linearly with conversation depth, not with the size of the store.

### Delete — O(1)

```text
1. Lock (write).
2. delete(turns, id)
3. Unlock.
```

No cascade. Children whose `PreviousResponseID` pointed at the deleted row are
left dangling; the next continuation that walks through them surfaces a
`NotFound` and the client sees HTTP 404. This matches the Stage 1 semantics in
the parent doc.

## Request Flow

### POST /v1/responses — first turn (no previous_response_id)

```text
1. Validate request (model, input).
2. Forward to vLLM /v1/responses (streaming or buffered, see "Streaming").
3. On vLLM completion:
     build StoredResponse{
       ID:         vllm_response.id,
       PreviousResponseID: "",
       InputItems: JSON(request.input),
       OutputItems: JSON(vllm_response.output),
       RawResponse: JSON(vllm_response),
       ...
     }
   store.Save(r)        // O(1)
4. Return vLLM response to client.
```

### POST /v1/responses — continuation (previous_response_id set)

```text
1. Validate request.
2. chain := store.LoadChain(request.previous_response_id)   // O(K)
   if err == NotFound: return HTTP 404
3. Build reconstructed input list (oldest → newest):
     items := []
     for each r in chain:
       items.append(r.InputItems)
       items.append(r.OutputItems)
     items.append(request.input)
4. Build vLLM request:
     same model, instructions, tools, sampling params as the client sent
     input = items
     previous_response_id is OMITTED — vLLM sees a fresh stateless call
5. Forward to vLLM.
6. On completion:
     store.Save(StoredResponse{
       ID: vllm_response.id,
       PreviousResponseID: request.previous_response_id,
       InputItems:  JSON(request.input),       // only this turn's new input
       OutputItems: JSON(vllm_response.output),
       RawResponse: JSON(vllm_response),
       ...
     })   // O(1)
7. Return vLLM response (its `id` is what the client uses next turn).
```

### GET /v1/responses/{id}

`store.Get(id)` → return `RawResponse` blob, 404 if missing.

### DELETE /v1/responses/{id}

`store.Delete(id)` → 200, or 404 if missing.

## Streaming

Same approach as the parent doc. Pipe SSE events to the client as they arrive
from vLLM, while a parallel goroutine buffers the stream to extract the
`response.completed` event payload. After the stream ends, that payload is
what gets passed to `store.Save`. Failures mid-stream save with
`Status="failed"`.

The store does not care whether the response came from streaming or buffered
mode — it sees the same `StoredResponse` struct either way.

## Storage Abstraction

The interface is identical to what SQLite will implement next:

```go
type ResponseStore interface {
    Save(ctx context.Context, r *StoredResponse) error
    Get(ctx context.Context, id string) (*StoredResponse, error)
    Delete(ctx context.Context, id string) error
}
```

The `LoadChain` traversal is **not** on the interface — it is built on top of
`Get`, in `pkg/history`, so SQLite and the in-memory store share the same
chain logic. Stage 3's `PostgresStore` will replace it with a recursive CTE
without changing callers.

## Concurrency

- Single `sync.RWMutex`. Saves take the write lock; gets and chain walks take
  the read lock. The whole chain walk is a single critical section so we never
  observe a half-applied delete mid-traversal.
- This is the simplest correct option. The expected workload is single-tenant
  demo traffic; lock contention is not a concern at this scale. If profiling
  ever shows it, the upgrade path is `sync.Map` or a sharded map — but that
  decision is deferred until SQLite lands and we have a real benchmark.

## Capacity & Eviction

There is no eviction. The map grows until the process restarts. For Stage 1
(demo, short-lived processes), this is fine. SQLite removes the bound entirely
and Stage 3 adds TTLs. If a demo run looks like it might hit memory pressure,
operators restart the process — the parent doc already commits to losing
history on restart for this stage.

## Trade-offs vs. Option B (snapshot)

| Dimension | Option A (this file) | Option B ([snapshot](./stage1-inmemory-snapshot.md)) |
|---|---|---|
| Insert | **O(1)**, one map write | O(1) amortized, but copies parent payload |
| Retrieve conversation | O(K) chain walk | **O(1)** single map read |
| Storage | **O(N)** | O(N²) per conversation depth |
| Memory pressure | Low; payload stored once | High; payload duplicated on every turn |
| Wins for | Long conversations, large input/output items | Short conversations, retrieve-heavy workloads |

The two options share the same `ResponseStore` interface signature, the same
`StoredResponse` struct, and the same handler code. Only the internal layout
of the store differs. Picking between them is a runtime config flag for the
in-memory backend; SQLite will pick the linked-chain shape (Option A) since
storage cost matters more on disk and the K-row read is a single indexed
query.

## Exit Criteria (this option)

- `POST` / `GET` / `DELETE` work end-to-end against an in-memory store.
- Two-turn streaming and non-streaming conversations pass an integration test.
- `ResponseStore` interface and `StoredResponse` struct match what the SQLite
  version will use, so swapping stores is a one-line change in `main.go`.
- Documented memory cost: per-turn input + output JSON blobs only; no
  ancestor duplication.
