# llm-d-responses

A stateful proxy that adds conversation history to vLLM's stateless `/v1/responses` endpoint.

vLLM implements the [OpenAI Responses API](https://platform.openai.com/docs/api-reference/responses) but keeps prior-turn state in an in-memory map — ephemeral, non-shared across replicas, and lost on restart. `llm-d-responses` sits in front of vLLM, stores each turn in its own durable store, and reconstructs full conversation history before forwarding to vLLM. From the client's perspective it behaves like a standard stateful Responses API server.

## How it works

![System flow](docs/overview.png)

On every `POST /v1/responses` with a `previous_response_id`, the proxy:

1. Loads the full ancestor chain from its store.
2. Rebuilds the complete input list (all prior input + output items, oldest-first).
3. Sends a self-contained, stateless request to vLLM.
4. Stores the new turn and returns the response to the client.

vLLM is always called without `previous_response_id`, so it stays fully stateless from the proxy's point of view.

## API

| Method | Path | Description |
|---|---|---|
| `POST` | `/v1/responses` | Create a response (first turn or continuation) |
| `GET` | `/v1/responses/{id}` | Retrieve a stored response by ID |
| `DELETE` | `/v1/responses/{id}` | Delete a stored response |
| `GET` | `/healthz` | Health check |

### Creating a response

**First turn** — no `previous_response_id`:

```json
POST /v1/responses
{
  "model": "meta-llama/Llama-3-8b-instruct",
  "input": "What is the capital of France?"
}
```

**Continuation** — pass the previous response's `id`:

```json
POST /v1/responses
{
  "model": "meta-llama/Llama-3-8b-instruct",
  "input": "And what is its population?",
  "previous_response_id": "resp_abc123"
}
```

Both streaming (`"stream": true`) and non-streaming responses are supported. All other OpenAI Responses API fields (tools, instructions, temperature, etc.) are forwarded verbatim to vLLM.

## Storage modes

Two orthogonal knobs: **storage backend** and **store mode**.

### Backend

| Value | Description |
|---|---|
| `memory` (default) | In-process map; state lost on restart |
| `sqlite` | Pure-Go SQLite file; survives restarts |

### Store mode

| Value | Description |
|---|---|
| `chain` (default) | Each turn is stored as a linked node; history is reconstructed by traversing parent links |
| `snapshot` | Each turn stores the full conversation snapshot |

## Configuration

All settings are available as CLI flags or environment variables. Flags take precedence.

| Flag | Env var | Default | Description |
|---|---|---|---|
| `--listen` | `LLM_D_LISTEN_ADDR` | `:8080` | Address to listen on |
| `--vllm-base-url` | `LLM_D_VLLM_BASE_URL` | *(required)* | vLLM base URL |
| `--mode` | `LLM_D_MODE` | `chain` | Store mode: `chain` or `snapshot` |
| `--storage` | `LLM_D_STORAGE` | `memory` | Backend: `memory` or `sqlite` |
| `--db-path` | `LLM_D_DB_PATH` | `llm-d-responses.db` | SQLite file path (only used with `--storage=sqlite`) |
| `--log-level` | `LLM_D_LOG_LEVEL` | `info` | Log level: `trace`, `debug`, `info`, `warn`, `error` |

## Running

### Build and run locally

```bash
make build
./bin/llm-d-responses --vllm-base-url http://localhost:8000
```

With SQLite persistence:

```bash
./bin/llm-d-responses \
  --vllm-base-url http://localhost:8000 \
  --storage sqlite \
  --db-path ./responses.db
```

## Development

```bash
make test   # run tests (uses Ginkgo)
make lint   # run golangci-lint
make build  # build binary to bin/llm-d-responses
```

## Package layout

```
cmd/llm-d-responses/    entry point, flag parsing, wiring
pkg/
  api/                  HTTP handlers and middleware
  proxy/                core logic: history reconstruction + vLLM forwarding
  store/                Store interface + in-memory and SQLite implementations
  vllm/                 vLLM HTTP client and SSE parsing
  config/               Config struct, env/flag loading
  common/               Shared request/response types
```

