# Stage 1 — In-Memory Store, Option B: Cumulative Snapshots (per-turn full history)

## Summary

This is the first deliverable of `llm-d-responses`. It implements the Stage 1
scope from [`responses-proxy_1.md`](./responses-proxy_1.md) (`POST` / `GET` /
`DELETE /v1/responses[/{id}]`, streaming, history reconstruction) backed by an
**in-process map**, not SQLite. SQLite arrives in a follow-up version.

Two storage layouts are being prototyped in parallel; this file describes
**Option B — the cumulative-snapshot layout**, where each turn is stored
together with the full conversation that produced it. The companion file
[`stage1-inmemory-chain.md`](./stage1-inmemory-chain.md) describes the
alternative (Option A — linked chain).

## Complexity Profile

| Op | Cost | What happens |
|---|---|---|
| **Insert** | **O(1)** store calls | One map read for the parent's snapshot, one map write for the new snapshot. The new snapshot includes parent.history + new turn. |
| **Retrieve full conversation** | **O(1)** | A single map read returns the snapshot, which already contains the entire conversation up to this turn. |
| **Storage footprint** | **O(N²)** per conversation | A conversation of length L stores 1 + 2 + … + L items worth of payload across L snapshots. Across the whole store this is O(sum of L²). |

The trade is explicit: pay memory linearly with conversation depth on every
turn so that reads — including the read that builds the next vLLM request —
are constant time and require no traversal. For short conversations and
retrieve-heavy demos, this is the cheaper option to operate. For long
conversations or large item payloads, the quadratic cost dominates fast.

## Goals (Stage 1, this option)

- `POST /v1/responses` with and without `previous_response_id`.
- `GET /v1/responses/{id}` returns the stored response object.
- `DELETE /v1/responses/{id}` removes a single snapshot (no cascade).
- Streaming and non-streaming.
- Reconstruct full multi-turn history with a **single store read** before
  forwarding to vLLM.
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
                   POST /v1/responses                           ┌────────────────┐
                   (history pulled in 1 read,                   │  MemoryStore   │
                    sent stateless to vLLM)                     │   (Option B)   │
                            │                                   │                │
                   ┌────────▼──────────┐                        │ map[id]snapshot│
                   │       vLLM        │                        │ + RWMutex      │
                   │   (stateless)     │                        │                │
                   └───────────────────┘                        └────────────────┘
```

## Data Model

The unit of storage is a **snapshot**: the full conversation as it stands
right after the turn identified by `ID` completes.

```go
// StoredResponse is one snapshot. Identical wire shape to Option A and to the
// SQLite version that follows; only the meaning of the JSON blobs differs.
type StoredResponse struct {
    ID                 string  // response ID from vLLM, e.g. "resp_abc123"
    CreatedAt          int64   // unix seconds
    Model              string
    Status             string  // "completed" | "failed" | "incomplete"
    PreviousResponseID string  // "" for the first turn of a conversation
    InputItems         []byte  // JSON: ALL input items of the conversation, oldest→newest
    OutputItems        []byte  // JSON: ALL output items of the conversation, oldest→newest
    RawResponse        []byte  // JSON: full vLLM response object FOR THIS TURN ONLY (for GET)
}
```

The key difference from Option A: `InputItems` and `OutputItems` are the
**cumulative** lists, not just this turn's contribution. `RawResponse` is
still per-turn, because that is what `GET /v1/responses/{id}` is contracted
to return.

## In-Memory Layout (Option B)

```go
type MemoryStore struct {
    mu sync.RWMutex
    // Each snapshot already contains the full history up to its own turn,
    // so there is nothing to traverse at read time.
    snapshots map[string]*StoredResponse
}
```

Conceptually, for a 3-turn conversation the map holds:

```
snapshots:
  resp_001 → { input: [u1],         output: [a1] }                              // history of length 1
  resp_002 → { input: [u1,u2],      output: [a1,a2] }                           // history of length 2
  resp_003 → { input: [u1,u2,u3],   output: [a1,a2,a3] }                        // history of length 3
```

The same `u1`/`a1` payload appears in three snapshots; `u2`/`a2` in two;
`u3`/`a3` in one. That is the O(N²) cost stated above.

## Operations

### Save (Insert) — O(1) calls, larger payload

To insert turn T whose parent is P:

```text
1. RLock map.
2. parent := snapshots[P.PreviousResponseID]   // 1 lookup, may be nil for first turn
3. RUnlock.
4. Build new snapshot:
     newInput  := append(parent.InputItems  decoded, currentTurn.NewInputItems...)
     newOutput := append(parent.OutputItems decoded, currentTurn.NewOutputItems...)
   (concretely: decode parent JSON arrays, append, re-encode — or splice JSON
   directly if the parent blob is well-formed and we want to skip a re-encode)
5. Lock map.
6. snapshots[T.ID] = &StoredResponse{
     ID, CreatedAt, Model, Status,
     PreviousResponseID: P.PreviousResponseID,  // we still keep the link, see below
     InputItems:  newInput,
     OutputItems: newOutput,
     RawResponse: rawForThisTurn,
   }
7. Unlock.
```

Two store operations, both O(1). The work *inside* the insert is the
append/encode of the cumulative payload, which is linear in conversation
depth — but it is local CPU/memory work, no extra map calls. The complexity
contract being claimed is on store calls: **one read of the parent, one write
of the child**.

`PreviousResponseID` is still recorded. We do not need it for history
reconstruction in this option (the snapshot has everything), but keeping it
preserves the parent-child link for diagnostics, deletion semantics, and an
eventual switch to Option A's layout in SQLite.

### Get / Retrieve full conversation — O(1)

```text
1. RLock map.
2. r := snapshots[id]
3. RUnlock.
4. Return r.
```

A single map lookup gives us either:

- the JSON blob to return for `GET /v1/responses/{id}` (use `RawResponse`),
- or the full reconstructed history to feed vLLM on the next turn (use
  `InputItems` + `OutputItems` directly — no traversal).

This is the central reason for picking this layout: the post-handler hot path
(`POST` continuation) becomes a single hash hit.

### Delete — O(1)

```text
1. Lock (write).
2. delete(snapshots, id)
3. Unlock.
```

No cascade. Children's snapshots already contain a self-sufficient copy of
the conversation, so deleting a parent does not corrupt them — they remain
fully usable for further continuations off the child. This is a side benefit
of the snapshot layout.

(Compare with Option A: deleting a middle turn there breaks the chain for all
descendants.)

## Request Flow

### POST /v1/responses — first turn (no previous_response_id)

```text
1. Validate request.
2. Forward to vLLM /v1/responses (streaming or buffered).
3. On vLLM completion, build snapshot:
     InputItems  = JSON(request.input)
     OutputItems = JSON(vllm_response.output)
     RawResponse = JSON(vllm_response)
   store.Save(snapshot)            // O(1)
4. Return vLLM response to client.
```

### POST /v1/responses — continuation (previous_response_id set)

```text
1. Validate request.
2. parent := store.Get(request.previous_response_id)    // O(1)
   if not found: return HTTP 404
3. Build vLLM request:
     model, tools, instructions, sampling params: from current request
     input = parent.InputItems ++ parent.OutputItems ++ request.input
     previous_response_id: OMITTED — vLLM is stateless from our side
4. Forward to vLLM.
5. On completion, build new snapshot:
     InputItems  = parent.InputItems  ++ JSON(request.input)
     OutputItems = parent.OutputItems ++ JSON(vllm_response.output)
     PreviousResponseID = request.previous_response_id
     RawResponse = JSON(vllm_response)
   store.Save(snapshot)            // O(1)
6. Return vLLM response to client.
```

The "1 call to retrieve previous request" mentioned in the requirements is
step 2. Everything we need to drive vLLM and to build the next snapshot is
contained in that one read.

### GET /v1/responses/{id}

`store.Get(id)` → return the per-turn `RawResponse` blob (not the cumulative
input/output), 404 if missing. This matches OpenAI's contract for the
endpoint, which returns the response object for that specific turn.

### DELETE /v1/responses/{id}

`store.Delete(id)` → 200, or 404 if missing. Children remain self-contained.

## Streaming

Same as Option A and the parent doc. Pipe SSE events to the client; buffer in
parallel; on `response.completed`, build the snapshot from the buffered
output (concatenated with the parent snapshot's payload) and call
`store.Save`. Mid-stream errors save with `Status="failed"` — the failed
snapshot still contains the cumulative input, but its output is whatever
arrived before the error.

## Storage Abstraction

```go
type ResponseStore interface {
    Save(ctx context.Context, r *StoredResponse) error
    Get(ctx context.Context, id string) (*StoredResponse, error)
    Delete(ctx context.Context, id string) error
}
```

Identical to Option A and to what SQLite will implement. The handler code
sees no difference between the two memory layouts — only the meaning of
`InputItems` / `OutputItems` differs (per-turn vs. cumulative).

To keep both options behind one interface, the snapshot-vs-chain choice is a
contract carried by the store implementation, surfaced through one boolean on
the store:

```go
// HistoryMode reports whether InputItems/OutputItems on a StoredResponse are
// per-turn (chain mode) or cumulative (snapshot mode). The handler uses this
// to decide whether it needs to walk the chain or just read once.
type HistoryMode int
const (
    HistoryPerTurn HistoryMode = iota   // Option A
    HistoryCumulative                   // Option B (this file)
)
type ResponseStore interface { /* ... */ ; Mode() HistoryMode }
```

`pkg/history` branches on `Mode()` exactly once — chain walk vs. single read
— and is otherwise oblivious to the underlying store.

## Concurrency

- Single `sync.RWMutex`. Saves take the write lock; gets take the read lock.
- The "read parent then write child" pattern in Save is split across an RLock
  and a Lock. That is fine for Stage 1's single-client demo workload: a
  concurrent insert that produces a duplicate `id` is impossible (vLLM
  generates `id`), and a concurrent delete of the parent between the two
  locks just produces a child snapshot referencing a now-missing parent —
  the same outcome as Option A's dangling chain, and equally acceptable for
  Stage 1.
- If the workload ever turns concurrent enough to matter, the obvious upgrade
  is to do the read+write under a single write lock; the cost is one extra
  exclusive critical section per save, no algorithmic change.

## Capacity & Eviction

There is no eviction. Two cost factors matter here that did not matter for
Option A:

- **Quadratic memory.** A conversation of length L holds ~L² item-payloads
  across the L snapshots. Long conversations bloat memory fast — large
  multimodal items (images, big tool-call payloads) make this bite earlier.
- **Per-turn allocation cost.** Each save copies the parent's cumulative
  payload. That is fine for short demo conversations; it becomes the
  dominant CPU cost for deep chains.

The mitigations live outside Stage 1:

- SQLite version: pick Option A as the persistent shape — disk cost matters,
  and a recursive CTE makes the read O(K) but in one round trip.
- Stage 3: TTLs prune old conversations.

For Stage 1, restarting the process is the eviction strategy, same as Option A.

## Trade-offs vs. Option A (linked chain)

| Dimension | Option A ([chain](./stage1-inmemory-chain.md)) | Option B (this file) |
|---|---|---|
| Insert | O(1) one map write | O(1) calls; one map read + one map write; CPU/memory linear in depth |
| Retrieve conversation | O(K) chain walk | **O(1)** single map read |
| Storage | O(N) | **O(N²)** per conversation |
| Delete safety | Breaks descendant chains | Children remain self-sufficient |
| Wins for | Long conversations, large items, write-heavy workloads | Short conversations, retrieve-heavy workloads, demos |

Both options share the same `ResponseStore` interface, the same
`StoredResponse` struct, and the same handler code. The choice between them
is a config flag for the in-memory backend.

## Exit Criteria (this option)

- `POST` / `GET` / `DELETE` work end-to-end against an in-memory snapshot store.
- Two-turn streaming and non-streaming conversations pass an integration test;
  the continuation request makes exactly one store read for history.
- `ResponseStore` interface and `StoredResponse` struct match what the SQLite
  version will use, so swapping stores is a one-line change in `main.go`.
- Documented memory cost: cumulative input+output JSON per turn; growth is
  quadratic in conversation depth.
