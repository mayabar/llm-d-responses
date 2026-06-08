package common

import (
	"encoding/json"
	"fmt"
)

type JsonError struct {
	Code    int
	Message string
}

func NewJsonError(code int, msg string) *JsonError {
	return &JsonError{Code: code, Message: msg}
}

// CreateRequest is the subset of the OpenAI Responses request body the proxy
// inspects. Unknown fields are preserved via the Raw field so they pass through
// to vLLM unchanged.
type CreateRequest struct {
	Model              string            `json:"model"`
	Input              []json.RawMessage `json:"input,omitempty"`
	PreviousResponseID string            `json:"previous_response_id,omitempty"`
	Stream             bool              `json:"stream,omitempty"`
	// Raw holds the full original request for round-tripping unknown fields.
	Raw map[string]json.RawMessage `json:"-"`
}

// CreateResponse is the subset of the vLLM /v1/responses JSON that the proxy
// reads to populate a stored turn.
type CreateResponse struct {
	ID        string            `json:"id"`
	CreatedAt int64             `json:"created_at"`
	Status    string            `json:"status"`
	Model     string            `json:"model"`
	Output    []json.RawMessage `json:"output"`
	// Raw holds the full original response for round-tripping unknown fields.
	Raw map[string]json.RawMessage `json:"-"`
}

// UnmarshalJSON populates both the typed fields and the Raw map.
func (c *CreateRequest) UnmarshalJSON(b []byte) error {
	raw := make(map[string]json.RawMessage)
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	c.Raw = raw

	if v, ok := raw["model"]; ok {
		if err := json.Unmarshal(v, &c.Model); err != nil {
			return fmt.Errorf("Failed to parse model: %w", err)
		}
	}
	if v, ok := raw["input"]; ok {
		var s string
		if err := json.Unmarshal(v, &s); err == nil {
			// String input: normalize to array with a single message
			normalized, err := json.Marshal(map[string]interface{}{
				"type": "message",
				"role": "user",
				"content": []map[string]interface{}{
					{"type": "input_text", "text": s},
				},
			})
			if err != nil {
				return fmt.Errorf("failed to normalize string input: %w", err)
			}
			c.Input = []json.RawMessage{json.RawMessage(normalized)}
		} else {
			var arr []json.RawMessage
			if err := json.Unmarshal(v, &arr); err != nil {
				return fmt.Errorf("input must be a string or array of objects: %w", err)
			}
			for i, elem := range arr {
				var obj map[string]json.RawMessage
				if err := json.Unmarshal(elem, &obj); err != nil {
					return fmt.Errorf("input[%d] must be a JSON object: %w", i, err)
				}
			}
			c.Input = arr
		}
	}
	if v, ok := raw["previous_response_id"]; ok {
		if err := json.Unmarshal(v, &c.PreviousResponseID); err != nil {
			return fmt.Errorf("Failed to parse previous_response_id: %w", err)
		}
	}
	if v, ok := raw["stream"]; ok {
		if err := json.Unmarshal(v, &c.Stream); err != nil {
			return fmt.Errorf("Failed to parse stream: %w", err)
		}
	}
	return nil
}

// UnmarshalJSON populates both the typed fields and the Raw map.
func (c *CreateResponse) UnmarshalJSON(b []byte) error {
	raw := make(map[string]json.RawMessage)
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	// store raw JSON for round-tripping unknown fields, even if we fail to parse known fields
	c.Raw = raw

	if v, ok := raw["id"]; ok {
		if err := json.Unmarshal(v, &c.ID); err != nil {
			return fmt.Errorf("Failed to parse id: %w", err)
		}
	}
	if v, ok := raw["created_at"]; ok {
		if err := json.Unmarshal(v, &c.CreatedAt); err != nil {
			return fmt.Errorf("Failed to parse created_at: %w", err)
		}
	}
	if v, ok := raw["status"]; ok {
		if err := json.Unmarshal(v, &c.Status); err != nil {
			return fmt.Errorf("Failed to parse status: %w", err)
		}
	}
	if v, ok := raw["output"]; ok {
		var arr []json.RawMessage
		if err := json.Unmarshal(v, &arr); err != nil {
			return fmt.Errorf("failed to parse output: %w", err)
		}
		c.Output = arr
	}
	return nil
}

type GetResponse struct {
	ID     string            `json:"id"`
	Object string            `json:"object"` // should always be "response" to match OpenAI semantics
	Status string            `json:"status"`
	Output []json.RawMessage `json:"output"`
}

type DeleteResponse struct {
	ID      string `json:"id"`
	Object  string `json:"object"` // should always be "response.deleted" to match OpenAI semantics
	Deleted bool   `json:"deleted"`
}

// BuildVLLMBody updates input field with the given rebuiltInput,
// strips proxy-only fields (previous_response_id, store) that vLLM should not see,
// and returns the marshaled body to send to vLLM.
func (req *CreateRequest) BuildVLLMBody(rebuiltInput []json.RawMessage) ([]byte, error) {
	out := make(map[string]json.RawMessage, len(req.Raw)+1)
	for k, v := range req.Raw {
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
