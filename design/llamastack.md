When you use the Llama Stack **Responses API**, it handles the conversation persistency and tool-calling orchestration so the underlying inference engine doesn't have to. Here is exactly how Llama Stack manages the storage, lookup, and cleanup of these conversation states.

Project site: https://ogx-ai.github.io/

Project github: https://github.com/ogx-ai/ogx


## How It Works (The Orchestration Layer)

Llama Stack uses a mechanism called **`previous_response_id` chaining**. Instead of forcing the client application to manage and retransmit the entire array of previous messages, the API shifts that burden to the server.

1. **Initial Request:** You send the first prompt. Llama Stack passes it to vLLM, receives the answer, saves the full text history, and returns the generated text along with a unique identifier.
2. **Subsequent Requests:** You send the next turn containing only the new text and the `previous_response_id`.
3. **Reconstruction:** Llama Stack intercepts the request, fetches the historical JSON message array associated with that ID, and appends your new input.
4. **Stateless Forwarding:** It forwards the complete, reconstructed message array to vLLM's standard stateless endpoint (like `/chat/completions`). vLLM has no idea it's an ongoing conversation; it just sees a full prompt.
5. **Update:** Llama Stack captures the model's new answer, appends it to the history, updates its database, and returns the next response ID to the client.

## Where the Data is Saved

Llama Stack abstracts the conversation state into pluggable storage backends. The text history (roles, content, tool calls, and system prompts) is **not** saved in vLLM or LMCache. It is saved in the **Storage / KV layer** defined in your Llama Stack `run.yaml` configuration file.

The physical location depends on the backend provider you configure:

* **SQLite:** The default backend for local development and single-node setups. The JSON history is saved in a local `.db` file.
* **PostgreSQL:** The standard for production and enterprise deployments (for example, OpenShift AI mandates Postgres for Llama Stack). It stores the text history in relational tables.
* **Redis:** Used for high-performance, distributed deployments where multiple Llama Stack router replicas need to share the conversation state across a cluster.

## How Lookup is Executed

When a `/responses` request hits the Llama Stack server, the lookup is a straightforward database query:

1. The API router extracts the `previous_response_id`.
2. It queries the configured storage backend (e.g., executing a `SELECT` statement in Postgres or a direct key lookup in Redis) using the ID as the primary key.
3. The database returns the serialized JSON array representing the entire conversation history up to that point.
4. Llama Stack deserializes the data, injects the new input, and prepares the payload for the inference engine.

## How Storage is Cleaned

Because Llama Stack relies on external database providers for persistency, the cleanup strategy depends entirely on the backend you choose:

* **TTL (Time-To-Live) Expiration:** When using Redis as the state backend, conversation keys are typically assigned a TTL. If a conversation is inactive for a specific duration (e.g., 24 hours), Redis automatically evicts the text history.
* **API Deletion:** Llama Stack provides API endpoints to manually delete sessions or memory banks. Your client application can call these endpoints to purge the data immediately when a user explicitly closes a chat or deletes a thread.
* **Automated Database Pruning:** For persistent SQL databases (SQLite or PostgreSQL), Llama Stack does not aggressively delete old records by default. It assumes you want a persistent log of the conversations. System administrators usually implement automated cron jobs, SQL retention policies, or table partitioning to prune stale conversation rows and prevent the database from bloating indefinitely.