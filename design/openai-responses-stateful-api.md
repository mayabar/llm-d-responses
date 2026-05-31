# OpenAI `/v1/responses` API — Stateful Mode

This document describes the **stateful** mode of OpenAI's
[Responses API](https://platform.openai.com/docs/api-reference/responses) as it
is relevant to `llm-d-responses`: the structure of requests, how multi-turn
conversations are chained via `previous_response_id`, and how each stateful
chain maps to an equivalent series of **stateless** requests (the form vLLM
actually receives after the proxy reconstructs history).

The companion doc [responses-proxy.md](responses-proxy.md) covers how the proxy
implements the stateful → stateless translation.

---

## 1. Stateful vs. Stateless: The Core Idea

The Responses API can be used in two modes that are observationally equivalent
from the model's point of view, but very different from the client's:

| Mode | Who tracks history? | Client sends each turn |
|---|---|---|
| **Stateful** | The server (OpenAI / proxy) | Only the new user input + a `previous_response_id` pointing at the prior turn. |
| **Stateless** | The client | The full transcript of every prior turn (inputs + assistant outputs) on every call. |

In stateful mode, the server stores the response object for each turn, keyed by
its `id` (e.g. `resp_abc123`). On the next turn the client only sends the new
user message and a reference to the previous response; the server re-materializes
the full history before running the model.

In stateless mode the model sees a self-contained transcript every call. There
is no `previous_response_id`; the client must include all prior `input` items
and all prior assistant `output` items in the new request.

`llm-d-responses` accepts stateful requests from clients and produces stateless
requests to vLLM.

---

## 2. Request Structure

The endpoint is `POST /v1/responses`. The request body is JSON. Below are the
fields most relevant to stateful conversations; see the [official
spec](https://platform.openai.com/docs/api-reference/responses/create) for the
exhaustive list.

### 2.1 Top-level fields

| Field | Type | Stateful semantics |
|---|---|---|
| `model` | string | Model name. Carried through to vLLM. |
| `input` | string \| array of input items | The **new** turn's input. In stateful mode this is just the new user message — *not* the full transcript. |
| `previous_response_id` | string \| null | The `id` of the response this turn continues from. `null`/absent on the first turn of a conversation. |
| `instructions` | string \| null | System-level instructions. May be set per turn; the server uses the value from the current request, not inherited from the previous response. |
| `store` | boolean | If `true` (default in stateful usage), the server persists the resulting response so future turns can reference it via `previous_response_id`. If `false`, the response is returned but not stored — it cannot be the parent of a future turn. |
| `stream` | boolean | If `true`, the response streams as Server-Sent Events. Orthogonal to statefulness. |
| `tools` | array | Tool definitions available for this turn. Not inherited; must be re-declared each turn if needed. |
| `tool_choice` | string \| object | How the model should pick a tool this turn. |
| `temperature`, `top_p`, `max_output_tokens`, … | various | Standard sampling controls. Per-turn. |
| `metadata` | object | Free-form key/value tags stored on the response. |

### 2.2 The `input` field

`input` can be:

- **A plain string** — shorthand for a single user message containing one text part.
- **An array of input items** — explicit message objects, function-call outputs, or other typed items.

A typical message item:

```json
{
  "role": "user",
  "content": [
    { "type": "input_text", "text": "What's the capital of France?" }
  ]
}
```

Other notable input item types:

- `input_image` — image part inside a message's `content`.
- `function_call_output` — the result of a tool call the model made on a previous turn, fed back to the model.

### 2.3 Response object (what comes back)

The relevant fields for chaining:

| Field | Meaning |
|---|---|
| `id` | The response id (e.g. `resp_abc123`). This is what later turns pass as `previous_response_id`. |
| `object` | Always `"response"`. |
| `previous_response_id` | The parent this turn was built on (echoed back). |
| `status` | `completed`, `in_progress`, `failed`, etc. |
| `output` | Array of output items the model produced (assistant messages, tool calls, …). |
| `usage` | Token counts for this turn only. |

Each turn's `output` array is what the next turn's history reconstruction needs
to inject as the assistant side of the conversation.

---

## 3. Worked Examples

Each example shows a chain of **stateful** requests as a client would issue
them, alongside the **equivalent stateless** request the proxy would forward to
vLLM on the *final* turn (after walking the chain). The stateless form is the
self-contained transcript — exactly what the model would need to see to produce
the same answer.

> The `id` values (`resp_001`, …) are illustrative.

### 3.1 Example A — Two-turn Q&A

**Stateful chain**

Turn 1 — client → proxy:

```json
POST /v1/responses
{
  "model": "gpt-4o-mini",
  "input": "What's the capital of France?"
}
```

Server response:

```json
{
  "id": "resp_001",
  "object": "response",
  "previous_response_id": null,
  "status": "completed",
  "output": [
    {
      "type": "message",
      "role": "assistant",
      "content": [{ "type": "output_text", "text": "Paris." }]
    }
  ]
}
```

Turn 2 — client → proxy:

```json
POST /v1/responses
{
  "model": "gpt-4o-mini",
  "previous_response_id": "resp_001",
  "input": "And its population?"
}
```

**Stateless equivalent of turn 2** (what the proxy forwards to vLLM):

```json
POST /v1/responses
{
  "model": "gpt-4o-mini",
  "input": [
    {
      "role": "user",
      "content": [{ "type": "input_text", "text": "What's the capital of France?" }]
    },
    {
      "role": "assistant",
      "content": [{ "type": "output_text", "text": "Paris." }]
    },
    {
      "role": "user",
      "content": [{ "type": "input_text", "text": "And its population?" }]
    }
  ],
  "store": false
}
```

Note `previous_response_id` is gone, and `input` now carries the full
transcript. `store: false` is set because vLLM's own state tracking is not used
— the proxy is the source of truth.

---

### 3.2 Example B — Three-turn chain with `instructions`

**Stateful chain**

Turn 1:

```json
POST /v1/responses
{
  "model": "gpt-4o-mini",
  "instructions": "You are a terse assistant. Reply in <=10 words.",
  "input": "Summarize the plot of Hamlet."
}
```

Returns `id: resp_010` with output `"Prince avenges father's murder; tragedy ensues."`.

Turn 2:

```json
POST /v1/responses
{
  "model": "gpt-4o-mini",
  "previous_response_id": "resp_010",
  "input": "Who kills Hamlet?"
}
```

Returns `id: resp_011` with output `"Laertes, with a poisoned blade."`.

Turn 3:

```json
POST /v1/responses
{
  "model": "gpt-4o-mini",
  "previous_response_id": "resp_011",
  "input": "And who survives?"
}
```

**Stateless equivalent of turn 3**:

```json
POST /v1/responses
{
  "model": "gpt-4o-mini",
  "instructions": "You are a terse assistant. Reply in <=10 words.",
  "input": [
    { "role": "user",      "content": [{ "type": "input_text",  "text": "Summarize the plot of Hamlet." }] },
    { "role": "assistant", "content": [{ "type": "output_text", "text": "Prince avenges father's murder; tragedy ensues." }] },
    { "role": "user",      "content": [{ "type": "input_text",  "text": "Who kills Hamlet?" }] },
    { "role": "assistant", "content": [{ "type": "output_text", "text": "Laertes, with a poisoned blade." }] },
    { "role": "user",      "content": [{ "type": "input_text",  "text": "And who survives?" }] }
  ],
  "store": false
}
```

Two things to notice:

- **`instructions` is propagated from the root of the chain.** The Responses API
  does not auto-inherit `instructions` from a prior response; the proxy must
  remember and re-attach the instructions that were active when the chain was
  established (or whatever per-turn override the client most recently set).
- **The transcript is interleaved user/assistant** in the order turns occurred.

---

### 3.3 Example C — Multi-modal + structured input

A turn whose input is not just a string:

**Stateful chain**

Turn 1:

```json
POST /v1/responses
{
  "model": "gpt-4o-mini",
  "input": [
    {
      "role": "user",
      "content": [
        { "type": "input_text",  "text": "What is in this picture?" },
        { "type": "input_image", "image_url": "https://example.com/cat.png" }
      ]
    }
  ]
}
```

Returns `id: resp_020`, output text `"A tabby cat on a windowsill."`.

Turn 2:

```json
POST /v1/responses
{
  "model": "gpt-4o-mini",
  "previous_response_id": "resp_020",
  "input": "What breed?"
}
```

**Stateless equivalent of turn 2**:

```json
POST /v1/responses
{
  "model": "gpt-4o-mini",
  "input": [
    {
      "role": "user",
      "content": [
        { "type": "input_text",  "text": "What is in this picture?" },
        { "type": "input_image", "image_url": "https://example.com/cat.png" }
      ]
    },
    {
      "role": "assistant",
      "content": [{ "type": "output_text", "text": "A tabby cat on a windowsill." }]
    },
    {
      "role": "user",
      "content": [{ "type": "input_text", "text": "What breed?" }]
    }
  ],
  "store": false
}
```

The image part is preserved verbatim in the reconstructed transcript — the
proxy does not need to re-fetch or re-encode it; it just replays the original
input items.

---

### 3.4 Example D — Tool use across turns

Tools complicate reconstruction because a single turn can produce a tool call
that is only resolved on a subsequent turn. The transcript must include both
the model's `function_call` output item and the corresponding
`function_call_output` input item.

**Stateful chain**

Turn 1 — user asks something requiring a tool:

```json
POST /v1/responses
{
  "model": "gpt-4o-mini",
  "tools": [
    {
      "type": "function",
      "name": "get_weather",
      "description": "Get current weather for a city.",
      "parameters": {
        "type": "object",
        "properties": { "city": { "type": "string" } },
        "required": ["city"]
      }
    }
  ],
  "input": "What's the weather in Paris?"
}
```

Server response (`id: resp_030`) — model emitted a function call:

```json
{
  "id": "resp_030",
  "output": [
    {
      "type": "function_call",
      "call_id": "call_xyz",
      "name": "get_weather",
      "arguments": "{\"city\":\"Paris\"}"
    }
  ]
}
```

Turn 2 — client runs the tool and sends the result back:

```json
POST /v1/responses
{
  "model": "gpt-4o-mini",
  "previous_response_id": "resp_030",
  "input": [
    {
      "type": "function_call_output",
      "call_id": "call_xyz",
      "output": "{\"temp_c\":14,\"conditions\":\"cloudy\"}"
    }
  ]
}
```

Returns `id: resp_031` with assistant text `"It's 14°C and cloudy in Paris."`.

**Stateless equivalent of turn 2**:

```json
POST /v1/responses
{
  "model": "gpt-4o-mini",
  "tools": [
    {
      "type": "function",
      "name": "get_weather",
      "description": "Get current weather for a city.",
      "parameters": {
        "type": "object",
        "properties": { "city": { "type": "string" } },
        "required": ["city"]
      }
    }
  ],
  "input": [
    {
      "role": "user",
      "content": [{ "type": "input_text", "text": "What's the weather in Paris?" }]
    },
    {
      "type": "function_call",
      "call_id": "call_xyz",
      "name": "get_weather",
      "arguments": "{\"city\":\"Paris\"}"
    },
    {
      "type": "function_call_output",
      "call_id": "call_xyz",
      "output": "{\"temp_c\":14,\"conditions\":\"cloudy\"}"
    }
  ],
  "store": false
}
```

Key points:

- **`tools` must be re-declared.** Like `instructions`, it is not inherited
  across `previous_response_id`; the proxy attaches the tool set the chain was
  established with (or the most recent override).
- **The `function_call` output item** from turn 1 appears in the reconstructed
  `input` array — it is part of the conversation, not just turn-1 metadata.
- **`call_id` matches** the function_call to its function_call_output, so the
  model can correlate them.

---

## 4. Reconstruction Algorithm (Summary)

To turn a stateful turn into a stateless one, the proxy:

1. Look up the response object identified by `previous_response_id`.
2. Walk backward through the chain via each response's own
   `previous_response_id`, collecting them root-first.
3. For each response in chain order, append:
   - the `input` items from the *request* that produced it (user side), then
   - the `output` items from the *response* itself (assistant / tool-call side).
4. Append the current turn's new `input` items at the end.
5. Re-attach `instructions`, `tools`, and any other non-inherited per-chain
   settings using the policy described in
   [responses-proxy.md](responses-proxy.md).
6. Forward to vLLM with `store: false` and no `previous_response_id`.

The model's view in stateful mode and in the reconstructed stateless mode is
identical — that equivalence is what lets the proxy be transparent.

---

## 5. Subtleties and Gotchas

- **`store: false` breaks the chain.** A response created with `store: false`
  has no persisted record, so no later turn can use its `id` as
  `previous_response_id`. Useful for one-shot calls; never use it for a turn
  the client expects to continue from.
- **`instructions` and `tools` do not auto-inherit.** They are properties of
  the request, not the conversation. The proxy must decide a policy (e.g.
  inherit from chain root unless overridden); see
  [responses-proxy.md](responses-proxy.md).
- **Sampling parameters are per-turn.** `temperature`, `top_p`,
  `max_output_tokens` apply only to the current turn; they are not part of
  history reconstruction.
- **Branching is allowed.** Two different turns can both use the same
  `previous_response_id`, producing a tree rather than a linear chain. Each
  branch is its own valid conversation; the proxy must walk only the parent
  pointers, not children.
- **`metadata` is per-response.** Don't conflate it with conversation-level
  state.
- **Chain length is unbounded.** Reconstruction cost grows linearly with depth;
  long chains may need history compaction (out of scope for v1).

---

## 6. References

- OpenAI Responses API reference — https://platform.openai.com/docs/api-reference/responses
- OpenAI Responses guide (conversation state) — https://platform.openai.com/docs/guides/conversation-state
- vLLM OpenAI-compatible server — https://docs.vllm.ai/en/latest/serving/openai_compatible_server.html
- Proxy implementation design — [responses-proxy.md](responses-proxy.md)
