package vllm

import (
	"encoding/json"
	"strings"
)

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
