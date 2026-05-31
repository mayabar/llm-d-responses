# OGX `/responses` Storage — How a Conversation Is Persisted

This document describes how the OGX project (at `/Users/mayab/Work/AI/Routing/LLM-D/ogx`) persists `/v1/responses` state. It is based on a read of the inline `builtin` responses provider, the shared `ResponsesStore` utility, and the request/response flow in `openai_responses.py`. Chat Completions are out of scope.

## TL;DR — Answers to the Three Questions

1. **Is data stored as a "chain" of parts, or as one fully-merged record?**
   It is stored **as a chain**. When a new `/responses` request arrives with `previous_response_id` set, OGX writes a **new row** that contains **only that turn's new input items** plus a `previous_response_id` link to the parent row. It does **not** load the parent, concatenate everything, and re-write a single fat record. The full input is reconstructed at **read** time by walking the chain backward.

2. **Where is the model's response stored?**
   In the **same row** as the input for that turn. There is no separate "request row" + "response row". A single SQL row's `response_object` JSON column holds the full `OpenAIResponseObject` (which includes the model's `output`, `usage`, `status`, etc.) **and** the `input` items for that turn **and** the chat-completion-shape `messages`.

3. **First request in a conversation — what is written?**
   **One row.** That row contains both the user's input *and* the model's output, in a single `response_object` JSON blob. It has `previous_response_id = NULL` and `input_storage_mode = NULL` (i.e. a full snapshot of that turn). When streaming, this same row is **upserted** several times during the turn (at `response.in_progress`, on each `response.output_item.done`, and at `response.completed`/`.incomplete`/`.failed`) so a polling client can observe progress, but it remains one row.

## Storage Layer

`/responses` persistence sits on top of OGX's SQL store abstraction in [src/ogx/core/storage/](../../ogx/src/ogx/core/storage/), wrapped by `authorized_sqlstore` to enforce ABAC access control on every read/write. The concrete backend (e.g. SQLite, Postgres) is selected by a `ResponsesStoreReference` declared in the run config under `persistence.responses` ([builtin/config.py:140-145](../../ogx/src/ogx/providers/inline/responses/builtin/config.py#L140-L145)). There is **no key-value store** in this path; everything is SQL rows with JSON columns for the rich payloads.

The store class is `ResponsesStore` in [responses_store.py](../../ogx/src/ogx/providers/utils/responses/responses_store.py).

## Schema

`ResponsesStore.initialize` ([responses_store.py:131-164](../../ogx/src/ogx/providers/utils/responses/responses_store.py#L131-L164)) ensures two tables.

### Table 1: `responses` (table name configurable)

Defined at [responses_store.py:135-145](../../ogx/src/ogx/providers/utils/responses/responses_store.py#L135-L145):

| Column                 | Type    | Purpose                                                                       |
|------------------------|---------|-------------------------------------------------------------------------------|
| `id`                   | STRING  | Primary key — the response id (`resp_…`).                                     |
| `created_at`           | INTEGER | Unix timestamp; used for `list_responses` ordering.                           |
| `model`                | STRING  | Filterable index for list queries.                                            |
| `previous_response_id` | STRING  | Parent response id for chain reconstruction; nullable.                        |
| `input_storage_mode`   | STRING  | `"incremental"` or NULL; signals whether `input` is per-turn or a full snapshot. |
| `response_object`      | JSON    | The full serialized response, **including** `input`, `messages`, and metadata. |

`add_column_if_not_exists` calls handle in-place schema migration for older deployments.

### Table 2: `conversation_messages`

A small companion keyed by `conversation_id` ([responses_store.py:158-164](../../ogx/src/ogx/providers/utils/responses/responses_store.py#L158-L164)) that stores the chat-completion-shape message list (`OpenAIMessageParam`) produced by the most recent turn. It is populated only when the request used the `conversation` parameter and lets the next turn re-feed the model without redoing the response→message conversion.

## What's Inside the `response_object` JSON Blob

Both `_write_response_object` ([responses_store.py:269-296](../../ogx/src/ogx/providers/utils/responses/responses_store.py#L269-L296)) and `upsert_response_object` ([responses_store.py:182-265](../../ogx/src/ogx/providers/utils/responses/responses_store.py#L182-L265)) take the Pydantic dump of the `OpenAIResponseObject` and fold three additional fields into the same JSON blob before writing:

- `input` — list of `OpenAIResponseInput` items for this turn (full or incremental, see below).
- `messages` — the materialized chat-completions messages (`list[OpenAIMessageParam]`). An internal subclass `_OpenAIResponseObjectWithInputAndMessages` ([responses_store.py:102-113](../../ogx/src/ogx/providers/utils/responses/responses_store.py#L102-L113)) carries this through code; it is **not** exposed on the public API surface.
- `input_storage_mode` — duplicates the column for self-describing blobs.

The model's actual output (`response_object.output`, `usage`, `status`, `model`, `id`, …) is already part of the dumped `OpenAIResponseObject`, so a single row is self-contained enough to render `GET /v1/responses/{id}` without any JOIN. There is **no separate "items" or "output" table**.

## Write Flow: From Request Arrival to Stored Row

Every `/responses` request goes through `_create_streaming_response` ([openai_responses.py:1048-1218](../../ogx/src/ogx/providers/inline/responses/builtin/responses/openai_responses.py#L1048-L1218)) (non-streaming requests reuse the same generator and just collect the final event). The persistence story has two main shapes.

### Shape A — first turn (no `previous_response_id`)

1. `_prepare_input_items_for_storage(all_input)` is called with the **full** input (the user's prompt + any prepended state from a `conversation`). `incremental` is `False` because there is no parent to chain from.
2. As streaming events flow, `_persist_streaming_state` ([openai_responses.py:523-614](../../ogx/src/ogx/providers/inline/responses/builtin/responses/openai_responses.py#L523-L614)) calls `responses_store.upsert_response_object(...)` at each significant transition:
   - `response.in_progress` → INSERT row with empty `output`, `input_storage_mode = NULL`.
   - `response.output_item.done` → UPDATE same row with the accumulated `output` so far.
   - `response.completed` / `.incomplete` / `.failed` → UPDATE same row with the final `output`, `usage`, `status`, and the resolved `messages`.
3. The result: **one row** for that turn, holding both the user's input and the model's full output.

If the request supplied `conversation`, after the terminal event the provider also writes the chat-completions `messages` into `conversation_messages` keyed by `conversation_id` ([openai_responses.py:1216](../../ogx/src/ogx/providers/inline/responses/builtin/responses/openai_responses.py#L1216)).

### Shape B — follow-up turn (`previous_response_id` set)

1. `incremental = bool(previous_response_id) and not compacted_history_applied` ([openai_responses.py:1174](../../ogx/src/ogx/providers/inline/responses/builtin/responses/openai_responses.py#L1174)). The comment is explicit: "Store only new input when building on a previous response (O(n) vs O(n²) storage)."
2. `_prepare_input_items_for_storage(input)` is called with **only the new turn's input** (not the merged history). The merged history is still computed in memory to send to the model, but it is **not** persisted on this row.
3. `upsert_response_object(..., incremental_input=True)` writes the new row with:
   - `previous_response_id` → the parent response's id (column + inside the JSON blob).
   - `input_storage_mode = "incremental"`.
   - `input` → only the new items.
   - `response_object.output` (within the JSON blob) → this turn's model output, written incrementally as the stream progresses, just like Shape A.
4. Net result: **one new row per turn**, linked to the previous row by `previous_response_id`. Each row holds *its own* input and *its own* output. The previous row is **not** read, mutated, or re-written.

There is one exception: if auto-compaction rewrote the history (`compacted_history_applied`), the row is stored as a full snapshot anyway so subsequent `previous_response_id` turns continue from the compacted context rather than from a now-stale chain.

### Background mode

For `background=True` requests, `_create_background_response` ([openai_responses.py:820-932](../../ogx/src/ogx/providers/inline/responses/builtin/responses/openai_responses.py#L820-L932)) immediately inserts a single row with `status="queued"` and empty `output`, then enqueues work for a background worker that drives the same streaming path, which upserts the row through `in_progress` → `completed`. Still **one row per turn**.

## Read Flow: Reconstructing a Chain

On read (`GET /v1/responses/{id}` and `list_responses`), if the requested row has `input_storage_mode == "incremental"` and a non-null `previous_response_id`, `_reconstruct_full_input_with_cache` ([responses_store.py:410-497](../../ogx/src/ogx/providers/utils/responses/responses_store.py#L410-L497)) walks the ancestry to materialize the full input the caller expects.

The composition rule is, for each step from anchor down to the leaf ([responses_store.py:471-474](../../ogx/src/ogx/providers/utils/responses/responses_store.py#L471-L474)):

```
full_input(child) = full_input(parent) + parent.output + child.input
```

That is: at read time, `parent.output` (the previous turn's model output) is spliced into the child's input view. This is why each row only needs to keep its own delta on disk.

The walk:

1. Walks `previous_response_id` backward to the first non-incremental ancestor (or a missing parent), building a chain of rows.
2. Detects cycles via an `active_response_ids` set; falls back to the stored input on cycle.
3. Memoizes per-id results across a list operation via `full_input_cache` so listing N chained responses is not O(N²).

`list_response_input_items` ([responses_store.py:633-695](../../ogx/src/ogx/providers/utils/responses/responses_store.py#L633-L695)) builds on the same reconstruction and additionally hides `compaction` items (matching OpenAI behavior).

## Deletion: Materializing Children Before Removing a Parent

`delete_response_object` ([responses_store.py:560-579](../../ogx/src/ogx/providers/utils/responses/responses_store.py#L560-L579)) cannot just drop a row — that would silently truncate every descendant's reconstructed input. Before the delete, `_materialize_incremental_children` ([responses_store.py:499-558](../../ogx/src/ogx/providers/utils/responses/responses_store.py#L499-L558)) rewrites each direct incremental child:

- Inlines `parent.input + parent.output + child.input` into the child's stored `input`.
- Re-points the child's `previous_response_id` to the grandparent if the parent itself was incremental, otherwise nulls it out and clears `input_storage_mode` (the child becomes a fresh anchor).

This rewrite uses the **underlying** SQL store (bypassing the authorized layer) so children hidden from the deleting principal by READ policy are still rewritten — otherwise a delete would leave dangling chains. The DELETE permission check is performed beforehand on the parent.

A defensive branch in `upsert_response_object` ([responses_store.py:208-245](../../ogx/src/ogx/providers/utils/responses/responses_store.py#L208-L245)) handles the race where a streaming writer for an in-progress child still references the old parent after the parent has been deleted and the child rewritten: the materialized snapshot is preserved instead of being clobbered.

## Conversations Parameter (for completeness)

A `/responses` request can carry `previous_response_id` (chains via the `responses` table as described above) **or** `conversation` (delegates ordered item storage to a separate `Conversations` service backed by its own tables: `openai_conversations` + `conversation_items`). Only one is allowed per request. The two surfaces are independent: chained `previous_response_id` storage is what's documented above; `conversation` storage details live with the Conversations service in [src/ogx/core/conversations/conversations.py](../../ogx/src/ogx/core/conversations/conversations.py) and are out of scope here.

## Summary in One Paragraph

A `/responses` turn is persisted as **exactly one SQL row** whose `response_object` JSON column holds the full `OpenAIResponseObject` (model output, usage, status) **plus** that turn's `input` items **plus** a chat-completions `messages` list. Multi-turn conversations are stored as a **chain of such rows**: each follow-up row keeps only its own new `input` and links back to the parent via `previous_response_id` and `input_storage_mode = "incremental"`. The previous row is not read, merged, or re-written when a new turn arrives. At read time the chain is walked and the full input is reconstructed using `full_input(child) = full_input(parent) + parent.output + child.input`. There is never a separate "request row" and "response row" — they are always the same row, and that row is upserted in place during streaming so polling clients can observe in-progress state.
