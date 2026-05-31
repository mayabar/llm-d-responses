package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/llm-d/llm-d-responses/pkg/store"
)

// pipeAndStore proxies an SSE stream to the client one event at a time while
// extracting the final response object from the `response.completed` event for
// storage. If the upstream stream ends without that event, the turn is saved
// with status "failed".
func (p *Proxy) pipeAndStore(ctx context.Context, w http.ResponseWriter,
	resp *http.Response, turn *store.StoredResponse) error {
	flusher, _ := w.(http.Flusher)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	// Forward upstream's request id / x-* headers if present.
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
		// Forward the event verbatim, preserving the trailing blank line.
		if _, err := w.Write(event); err != nil {
			return fmt.Errorf("Failed to write SSE event to client: %w", err)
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
		// Best effort: record the failure but don't bubble — client already saw the partial stream.
		p.Logger.Error(err, "Failed to read upstream stream")
	}

	switch {
	case completedPayload != nil:
		if err := finalizeTurnFromResponse(turn, completedPayload); err != nil {
			p.Logger.Error(err, "Failed to finalize streamed turn")
			return nil
		}
	case failedPayload != nil:
		_ = finalizeTurnFromResponse(turn, failedPayload)
		turn.Status = "failed"
	default:
		// Stream ended with no completed event; we have nothing to persist meaningfully.
		return nil
	}

	if turn.ID == "" {
		return nil
	}
	if err := p.Store.Save(ctx, turn); err != nil {
		p.Logger.Error(err, "Failed to save streamed response", "id", turn.ID)
	}
	return nil
}

// splitSSE is a bufio.SplitFunc that returns one SSE event at a time, with the
// terminating blank line included in the token (so it can be re-emitted as-is).
func splitSSE(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if len(data) == 0 && atEOF {
		return 0, nil, nil
	}
	// Look for the event terminator: a blank line. Prefer \r\n\r\n, fall back to \n\n.
	for i := 0; i+1 < len(data); i++ {
		if data[i] == '\n' && data[i+1] == '\n' {
			return i + 2, data[:i+2], nil
		}
		if i+3 < len(data) && data[i] == '\r' && data[i+1] == '\n' && data[i+2] == '\r' && data[i+3] == '\n' {
			return i + 4, data[:i+4], nil
		}
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}

// parseSSE returns (eventName, dataPayload) from a complete SSE event block.
// Multi-line `data:` fields are concatenated with newlines per the SSE spec.
func parseSSE(event []byte) (string, []byte) {
	var (
		name    string
		dataBuf strings.Builder
	)
	for _, line := range strings.Split(strings.TrimRight(string(event), "\r\n"), "\n") {
		line = strings.TrimRight(line, "\r")
		switch {
		case strings.HasPrefix(line, "event:"):
			name = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			if dataBuf.Len() > 0 {
				dataBuf.WriteByte('\n')
			}
			dataBuf.WriteString(strings.TrimPrefix(line, "data:"))
			// Trim a single leading space per SSE convention.
			// (Done implicitly via TrimSpace below in extractResponseField.)
		}
	}
	return name, []byte(dataBuf.String())
}

// extractResponseField pulls the `response` object out of a `response.completed`
// event payload. The OpenAI Responses streaming spec wraps the final object as
// `{"type":"response.completed","response":{...}}`. Some implementations send
// the bare response object instead; we accept either.
func extractResponseField(data []byte) []byte {
	trimmed := []byte(strings.TrimSpace(string(data)))
	if len(trimmed) == 0 {
		return nil
	}
	var envelope struct {
		Response json.RawMessage `json:"response"`
	}
	if err := json.Unmarshal(trimmed, &envelope); err == nil && len(envelope.Response) > 0 {
		return envelope.Response
	}
	return trimmed
}
