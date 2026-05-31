# Plan — Add Option B (Cumulative-Snapshot) Alongside Option A

This plan adds the snapshot layout described in
[stage1-inmemory-snapshot.md](./stage1-inmemory-snapshot.md) to the codebase
without removing the existing linked-chain layout from
[stage1-inmemory-chain.md](./stage1-inmemory-chain.md). The two stores live
behind the same `ResponseStore` interface and are selected at startup.

## 1. Extend the `ResponseStore` interface with a `Mode()` discriminator

- **Overview**: The two layouts share the same `StoredResponse` shape but the
  **meaning** of `InputItems`/`OutputItems` differs (per-turn vs. cumulative).
  Callers in `pkg/history` and `pkg/proxy` must be able to ask the store which
  contract it follows so the read path can branch exactly once.
- **Main points of change**: In [pkg/store/store.go](../pkg/store/store.go),
  add a `HistoryMode` enum (`HistoryPerTurn`, `HistoryCumulative`) and a
  `Mode() HistoryMode` method on `ResponseStore`. Implement `Mode()` on the
  existing `MemoryStore` returning `HistoryPerTurn`. Document on
  `StoredResponse` that field semantics are governed by the store's mode.

## 2. Add a new `SnapshotMemoryStore` implementation

- **Overview**: A second `ResponseStore` whose insert is "read parent →
  append cumulative payload → write child" and whose read is a single map
  lookup. `Save` becomes the place where cumulative `InputItems`/`OutputItems`
  are produced; `Get`/`Delete` stay O(1) and structurally identical to the
  chain store.
- **Main points of change**: New file `pkg/store/snapshot.go` with
  `SnapshotMemoryStore` (RWMutex + `map[string]*StoredResponse`),
  `NewSnapshotMemoryStore()`, and `Save/Get/Delete/Mode()`. `Save` must look
  up `r.PreviousResponseID`, decode parent's cumulative input/output JSON,
  append `r.InputItems`/`r.OutputItems` (which the *caller* still passes as
  the new turn's contribution), re-encode, and store. Defensive copy on read,
  same as Option A. Concurrency note from the design doc: read-then-write
  under separate locks is acceptable for Stage 1; document it.

## 3. Teach `pkg/history` to branch on `Mode()`

- **Overview**: Today `LoadChain` blindly walks `PreviousResponseID`. With
  snapshots, a single `Get` returns everything — no traversal. The proxy's
  continuation path should look the same regardless of which store is wired
  up.
- **Main points of change**: In
  [pkg/history/history.go](../pkg/history/history.go), introduce a single
  entry point (e.g. `LoadHistory(ctx, store, prevID) ([]*StoredResponse, error)`)
  that returns a 1-element slice for `HistoryCumulative` and walks the chain
  for `HistoryPerTurn`. Keep `LoadChain` as the per-turn helper.
  `BuildInputItems` already concatenates each turn's input then output — it
  works unchanged for both modes (1-element slice in snapshot mode produces
  the same JSON). Update `pkg/history/history_test.go` to cover both modes.

## 4. Wire mode selection through config and `main.go`

- **Overview**: Operators pick the layout at startup; everything downstream
  is interface-driven, so the choice is one factory call.
- **Main points of change**: In
  [pkg/config/config.go](../pkg/config/config.go), add a `StoreMode` field
  plus `--store-mode=chain|snapshot` flag and `LLM_D_STORE_MODE` env var
  (default `chain` to preserve current behavior). In
  [cmd/llm-d-responses/main.go](../cmd/llm-d-responses/main.go), switch on
  `cfg.StoreMode` to construct either `store.NewMemoryStore()` or
  `store.NewSnapshotMemoryStore()`. Update the package comment in `main.go`
  and `pkg/store/store.go` to stop claiming "Option A only". Update the
  proxy call site at
  [pkg/proxy/proxy.go:87](../pkg/proxy/proxy.go#L87) to use the new
  `LoadHistory` entry point from step 3.

## 5. Tests, docs, and parity verification

- **Overview**: The two stores must be observably equivalent end-to-end
  (same HTTP behavior for `POST`/`GET`/`DELETE`, same vLLM request payloads
  on continuation), differing only in internal layout and the snapshot's
  "delete-safe descendants" property.
- **Main points of change**: Add `pkg/store/snapshot_test.go` (Save/Get/Delete,
  cumulative-payload growth, parent-not-found on save). Refactor
  [pkg/api/server_test.go](../pkg/api/server_test.go) so the existing
  two-turn streaming/non-streaming integration tests run as a table over both
  modes. Add one snapshot-only test asserting that deleting a parent leaves
  the child usable (Option B's stated benefit). Update
  [AGENTS.md](../AGENTS.md) and the package doc on `pkg/store` to describe
  both modes and the flag; cross-link
  [design/stage1-inmemory-snapshot.md](./stage1-inmemory-snapshot.md) from
  `main.go`'s header comment.
