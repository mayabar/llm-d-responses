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
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/llm-d/llm-d-responses/pkg/common"
)

const (
	defaultMaxRetries            = 3
	defaultRetryBaseDelay        = 500 * time.Millisecond
	defaultDialTimeout           = 10 * time.Second
	defaultResponseHeaderTimeout = 30 * time.Second
	maxRetryDelay                = 30 * time.Second

	// NoRetries disables retry attempts when passed as Config.MaxRetries.
	NoRetries = -1
)

// Config controls retry and transport-timeout behaviour for the vLLM HTTP
// client. Zero fields are replaced by package defaults in New; pass NoRetries
// to disable retries entirely.
type Config struct {
	// MaxRetries is the maximum number of retry attempts on transport errors.
	// Use NoRetries (-1) to disable retries. Default: 3.
	MaxRetries int
	// RetryBaseDelay is the initial back-off delay, doubling on each attempt
	// up to maxRetryDelay (30 s). Default: 500 ms.
	RetryBaseDelay time.Duration
	// DialTimeout is the timeout for establishing a TCP connection to vLLM.
	// Default: 10 s.
	DialTimeout time.Duration
	// ResponseHeaderTimeout is the time to wait for response headers after
	// the full request is sent. Does not affect streaming body reads.
	// Default: 30 s.
	ResponseHeaderTimeout time.Duration
}

func (c Config) withDefaults() Config {
	if c.MaxRetries == 0 {
		c.MaxRetries = defaultMaxRetries
	} else if c.MaxRetries < 0 {
		c.MaxRetries = 0
	}
	if c.RetryBaseDelay == 0 {
		c.RetryBaseDelay = defaultRetryBaseDelay
	}
	if c.DialTimeout == 0 {
		c.DialTimeout = defaultDialTimeout
	}
	if c.ResponseHeaderTimeout == 0 {
		c.ResponseHeaderTimeout = defaultResponseHeaderTimeout
	}
	return c
}

// Client posts request bodies to a vLLM-compatible /v1/responses endpoint and
// streams the response back to a caller-supplied http.ResponseWriter.
type Client struct {
	baseURL    string
	httpClient *http.Client
	cfg        Config
	logger     logr.Logger
}

// New returns a Client targeting baseURL.
// If httpClient is nil, one is built with transport-level timeouts from cfg
// (DialTimeout, ResponseHeaderTimeout) so streaming bodies are never truncated
// by an overall request deadline.
// Zero fields in cfg are replaced by package defaults.
func New(baseURL string, httpClient *http.Client, cfg Config, logger logr.Logger) *Client {
	cfg = cfg.withDefaults()
	if httpClient == nil {
		httpClient = &http.Client{
			Timeout: 0, // No overall timeout; streaming Responses calls can run for minutes.
			Transport: &http.Transport{
				DialContext: (&net.Dialer{
					Timeout: cfg.DialTimeout,
				}).DialContext,
				ResponseHeaderTimeout: cfg.ResponseHeaderTimeout,
			},
		}
	}
	return &Client{baseURL: baseURL, httpClient: httpClient, cfg: cfg, logger: logger}
}

// HandleResponses combines priorItems with currentInput, builds the vLLM
// request body from raw (stripping proxy-only fields), POSTs to
// baseURL+"/v1/responses", and forwards the response to w (status, headers,
// buffered body or SSE events).
// Returns a *common.JsonError when no bytes have been written to w and the
// caller should surface a client-visible error (transport failure to vLLM).
// Returns a non-nil error for any other failure during processing — including
// client-write failures after vLLM responded successfully — for the caller to
// log; in that case w may already be partially written.
func (c *Client) HandleResponses(ctx context.Context, raw map[string]json.RawMessage,
	priorItems, currentInput []json.RawMessage, stream bool,
	w http.ResponseWriter) (*common.CreateResponse, *common.JsonError, error) {
	rebuiltInput := make([]json.RawMessage, 0, len(priorItems)+len(currentInput))
	rebuiltInput = append(rebuiltInput, priorItems...)
	rebuiltInput = append(rebuiltInput, currentInput...)

	requestBody, err := buildVLLMBody(raw, rebuiltInput)
	if err != nil {
		return nil, nil, err
	}

	accept := "application/json"
	if stream {
		accept = "text/event-stream"
	}

	c.logger.V(2).Info("Request sent to vLLM", "body", string(requestBody))

	header := make(http.Header)
	header.Set("Content-Type", "application/json")
	header.Set("Accept", accept)

	httpResp, err := c.doWithRetries(ctx, http.MethodPost, c.baseURL+"/v1/responses", requestBody, header)
	if err != nil {
		return nil, common.NewJsonError(http.StatusBadGateway,
			fmt.Sprintf("vllm connection failed: %v", err)), err
	}
	defer httpResp.Body.Close()

	if httpResp.StatusCode >= 400 {
		copyHeaders(w.Header(), httpResp.Header)
		w.WriteHeader(httpResp.StatusCode)
		_, _ = io.Copy(w, httpResp.Body)
		return nil, nil, nil
	}

	var payload []byte
	var failed bool

	if stream {
		payload, failed, err = c.pipeStream(w, httpResp)
	} else {
		payload, failed, err = c.bufferResponse(w, httpResp)
	}

	if err != nil {
		var jsonError *common.JsonError = nil

		// Distinguish transport errors (nothing written) from client-write
		// errors (response was received but couldn't be delivered). Without
		// a payload we have nothing useful to do beyond surfacing the error.
		if len(payload) == 0 {
			jsonError = common.NewJsonError(http.StatusBadGateway, fmt.Sprintf("vllm connection failed: %v", err))
		}
		return nil, jsonError, err
	}

	if len(payload) == 0 {
		// vLLM HTTP error was forwarded, or stream ended without a
		// terminal event — nothing to persist.
		return nil, nil, nil
	}

	var openaiResp common.CreateResponse
	if err := json.Unmarshal(payload, &openaiResp); err != nil {
		return nil, nil, fmt.Errorf("Failed to parse vllm response: %w", err)
	}
	if openaiResp.ID == "" {
		return nil, nil, errors.New("Failed to parse vllm response: missing id")
	}
	if failed && openaiResp.Status == "" {
		openaiResp.Status = "failed"
	}

	return &openaiResp, nil, nil
}

// doWithRetries sends method to url with body and header, retrying on transport
// errors up to c.cfg.MaxRetries times with exponential back-off (capped at
// maxRetryDelay). Retries are skipped when the caller's context is done.
func (c *Client) doWithRetries(ctx context.Context, method, url string, body []byte, header http.Header) (*http.Response, error) {
	var (
		lastErr error
		delay   = c.cfg.RetryBaseDelay
	)
	for attempt := 0; attempt <= c.cfg.MaxRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(delay):
			}
			delay = min(delay*2, maxRetryDelay)
			c.logger.V(1).Info("Retrying vllm request", "attempt", attempt, "error", lastErr)
		}
		req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("failed to build vllm request: %w", err)
		}
		for k, vs := range header {
			req.Header[k] = vs
		}
		resp, err := c.httpClient.Do(req)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			// Context cancelled or deadline exceeded; don't retry.
			return nil, lastErr
		}
	}
	return nil, lastErr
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

// buildVLLMBody clones raw, replaces input with rebuiltInput, and strips
// proxy-only fields (previous_response_id, store) that vLLM should not see.
func buildVLLMBody(raw map[string]json.RawMessage, rebuiltInput []json.RawMessage) ([]byte, error) {
	out := make(map[string]json.RawMessage, len(raw)+1)
	for k, v := range raw {
		switch k {
		case "previous_response_id", "store":
			continue
		}
		out[k] = v
	}
	inputJSON, err := json.Marshal(rebuiltInput)
	if err != nil {
		return nil, fmt.Errorf("failed to encode input: %w", err)
	}
	out["input"] = json.RawMessage(inputJSON)
	body, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("failed to encode vllm body: %w", err)
	}
	return body, nil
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
