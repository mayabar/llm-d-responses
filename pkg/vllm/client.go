// Package vllm is the transport for the stateless vLLM Responses API. It owns
// the base URL, the http.Client, and the response-side plumbing: forwarding
// status codes / headers / body to a caller-supplied http.ResponseWriter, and
// extracting the payload to persist. It knows nothing about stores or history
// reconstruction.
package vllm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/llm-d/llm-d-responses/pkg/common"
	"github.com/llm-d/llm-d-responses/pkg/store"
)

// Client posts request bodies to a vLLM-compatible /v1/responses endpoint and
// streams the response back to a caller-supplied http.ResponseWriter.
type Client struct {
	baseURL    string
	httpClient *http.Client
	logger     logr.Logger
}

// New returns a Client targeting baseURL. If httpClient is nil, a default
// client with no timeout is used (streaming Responses calls can run for
// minutes; a request-level timeout would truncate them).
func New(baseURL string, httpClient *http.Client, logger logr.Logger) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 0}
	}
	return &Client{baseURL: baseURL, httpClient: httpClient, logger: logger}
}

// ProcessResponse POSTs body to baseURL+"/v1/responses", forwards the vLLM
// response to w (status, headers, buffered body or SSE events), and populates
// turn from the response payload so the caller can persist it.
// turn is left untouched when there is nothing to persist —
// vllm returned an HTTP error status, or a stream ended without a terminal event.
// Returns a *common.JsonError when no bytes have been written to w and the
// caller should surface a client-visible error (transport failure to vLLM).
// Returns a non-nil error for any other failure during processing — including
// client-write failures after vLLM responded successfully — for the caller to
// log; in that case w may already be partially written.
func (c *Client) ProcessResponse(ctx context.Context, body []byte, stream bool, w http.ResponseWriter, turn *store.StoredResponse) (*common.JsonError, error) {
	accept := "application/json"
	if stream {
		accept = "text/event-stream"
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.baseURL+"/v1/responses", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("Failed to build vllm request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", accept)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		copyHeaders(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
		return nil, nil
	}

	var payload []byte
	var failed bool

	if stream {
		payload, failed, err = c.pipeStream(w, resp)
	} else {
		payload, failed, err = c.bufferResponse(w, resp)
	}

	if err != nil {
		var jsonError *common.JsonError = nil

		// Distinguish transport errors (nothing written) from client-write
		// errors (response was received but couldn't be delivered). Without
		// a payload we have nothing useful to do beyond surfacing the error.
		if len(payload) == 0 {
			jsonError = common.NewJsonError(http.StatusBadGateway, fmt.Sprintf("vllm connection failed: %v", err))
		}
		return jsonError, err
	}

	if len(payload) == 0 {
		// vLLM HTTP error was forwarded, or stream ended without a
		// terminal event — nothing to persist.
		return nil, nil
	}
	if failed {
		turn.Status = "failed"
	}

	// Finalize the turn with fields from the vLLM response
	if err := c.finalizeTurn(turn, payload); err != nil {
		c.logger.Error(err, "Failed to finalize turn")
		return nil, err
	}

	return nil, nil
}

// bufferResponse reads the full vllm response, writes it back to w, and
// returns the body as the payload to persist.
func (c *Client) bufferResponse(w http.ResponseWriter, resp *http.Response) ([]byte, bool, error) {
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, false, fmt.Errorf("Failed to read vllm response: %w", err)
	}
	copyHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	if _, err := w.Write(body); err != nil {
		// Client write failed, but the payload from vllm is valid. Surface
		// both so the caller can still persist.
		return body, false, err
	}
	return body, false, nil
}

// pipeStream proxies an SSE stream to w one event at a time, capturing the
// response object from response.completed / response.failed for storage.
func (c *Client) pipeStream(w http.ResponseWriter, resp *http.Response) ([]byte, bool, error) {
	flusher, _ := w.(http.Flusher)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	for k, vs := range resp.Header {
		if strings.HasPrefix(strings.ToLower(k), "x-") {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
	}
	w.WriteHeader(resp.StatusCode)

	scanner := bufio.NewScanner(resp.Body)
	// SSE events can be large (full response payload); allow up to 8 MiB.
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	scanner.Split(splitSSE)

	var (
		completedPayload []byte
		failedPayload    []byte
	)
	for scanner.Scan() {
		event := scanner.Bytes()
		if _, err := w.Write(event); err != nil {
			return nil, false, fmt.Errorf("Failed to write SSE event to client: %w", err)
		}
		if flusher != nil {
			flusher.Flush()
		}
		eventName, dataLine := parseSSE(event)
		switch eventName {
		case "response.completed":
			completedPayload = extractResponseField(dataLine)
		case "response.failed", "error":
			failedPayload = extractResponseField(dataLine)
		}
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, io.EOF) {
		// Best effort: client already saw the partial stream.
		c.logger.Error(err, "Failed to read vllm stream")
	}

	switch {
	case completedPayload != nil:
		return completedPayload, false, nil
	case failedPayload != nil:
		return failedPayload, true, nil
	default:
		return nil, false, nil
	}
}

// ResponsePayload is the subset of the vLLM /v1/responses JSON that the proxy
// reads to populate a stored turn.
type ResponsePayload struct {
	ID        string          `json:"id"`
	CreatedAt int64           `json:"created_at"`
	Status    string          `json:"status"`
	Model     string          `json:"model"`
	Output    json.RawMessage `json:"output"`
}

// finalizeTurn parses the vLLM response JSON and populates turn fields from
// it (ID, CreatedAt, Status, Model, OutputItems, RawResponse).
func (c *Client) finalizeTurn(turn *store.StoredResponse, body []byte) error {
	turn.RawResponse = append([]byte(nil), body...)
	var parsed ResponsePayload
	if err := json.Unmarshal(body, &parsed); err != nil {
		return fmt.Errorf("Failed to parse vllm response: %w", err)
	}
	if parsed.ID == "" {
		return errors.New("Failed to parse vllm response: missing id")
	}
	turn.ID = parsed.ID
	turn.CreatedAt = parsed.CreatedAt
	if turn.CreatedAt == 0 {
		turn.CreatedAt = time.Now().Unix()
	}
	if parsed.Status != "" {
		turn.Status = parsed.Status
	} else {
		turn.Status = "completed"
	}
	if parsed.Model != "" {
		turn.Model = parsed.Model
	}
	if len(parsed.Output) > 0 {
		turn.OutputItems = append([]byte(nil), parsed.Output...)
	} else {
		turn.OutputItems = []byte("[]")
	}
	return nil
}

// copyHeaders copies non-hop-by-hop headers from src to dst.
func copyHeaders(dst, src http.Header) {
	for k, vs := range src {
		// Skip hop-by-hop headers; let net/http manage transfer encoding.
		switch k {
		case "Connection", "Transfer-Encoding", "Keep-Alive", "Trailer", "Upgrade":
			continue
		}
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}
