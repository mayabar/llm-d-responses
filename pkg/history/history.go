// Package history builds the input list the proxy sends to vLLM for a
// continuation turn, by appending the new turn's input to the rolled-up
// conversation items returned by the store.
package history

import (
	"encoding/json"
	"fmt"
)

// BuildInputItems appends the new turn's normalized input items onto the
// previously-merged conversation items and returns the combined JSON array
// suitable for the `input` field of a stateless vLLM /v1/responses call.
//
// priorItems is the JSON array from store.Conversation.Items (oldest-first);
// pass nil for a brand-new conversation. newInput may be nil, a JSON string,
// or a JSON array of items. A bare string is normalized into a one-element
// array containing a user message.
func BuildInputItems(priorItems json.RawMessage, newInput json.RawMessage) ([]byte, error) {
	prior, err := decodeItems(priorItems)
	if err != nil {
		return nil, fmt.Errorf("Failed to decode prior items: %w", err)
	}
	newItems, err := NormalizeInput(newInput)
	if err != nil {
		return nil, err
	}
	out := make([]json.RawMessage, 0, len(prior)+len(newItems))
	out = append(out, prior...)
	out = append(out, newItems...)
	return json.Marshal(out)
}

// NormalizeInput converts the request `input` field into a JSON array of items.
// Strings become a single user message; arrays are passed through; nil becomes
// an empty array.
func NormalizeInput(raw json.RawMessage) ([]json.RawMessage, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var arr []json.RawMessage
	if err := json.Unmarshal(raw, &arr); err == nil {
		return arr, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		msg := map[string]any{
			"type":    "message",
			"role":    "user",
			"content": s,
		}
		b, err := json.Marshal(msg)
		if err != nil {
			return nil, fmt.Errorf("Failed to encode normalized user message: %w", err)
		}
		return []json.RawMessage{b}, nil
	}
	return []json.RawMessage{append(json.RawMessage(nil), raw...)}, nil
}

func decodeItems(b []byte) ([]json.RawMessage, error) {
	if len(b) == 0 {
		return nil, nil
	}
	var arr []json.RawMessage
	if err := json.Unmarshal(b, &arr); err != nil {
		return nil, err
	}
	return arr, nil
}
