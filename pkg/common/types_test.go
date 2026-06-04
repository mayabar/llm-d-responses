package common

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestCreateRequest_UnmarshalJSON_StringInputNormalized(t *testing.T) {
	body := []byte(`{"model":"m1","input":"hello world","stream":true,"temperature":0.5}`)

	var req CreateRequest
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if req.Model != "m1" {
		t.Fatalf("model = %q, want m1", req.Model)
	}
	if !req.Stream {
		t.Fatalf("stream = false, want true")
	}
	if len(req.Input) != 1 {
		t.Fatalf("input len = %d, want 1", len(req.Input))
	}

	var msg map[string]any
	if err := json.Unmarshal(req.Input[0], &msg); err != nil {
		t.Fatalf("input[0] not a JSON object: %v", err)
	}
	if msg["type"] != "message" || msg["role"] != "user" {
		t.Fatalf("normalized input wrong: %+v", msg)
	}
	content, ok := msg["content"].([]any)
	if !ok || len(content) != 1 {
		t.Fatalf("content not a 1-elem array: %+v", msg["content"])
	}
	first, _ := content[0].(map[string]any)
	if first["type"] != "input_text" || first["text"] != "hello world" {
		t.Fatalf("content[0] wrong: %+v", first)
	}

	// Raw must round-trip the unknown temperature field.
	if v, ok := req.Raw["temperature"]; !ok || string(v) != "0.5" {
		t.Fatalf("raw[temperature] = %v, want 0.5", v)
	}
}

func TestCreateRequest_UnmarshalJSON_ArrayInput(t *testing.T) {
	body := []byte(`{
		"model":"m",
		"input":[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"a"}]},
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"b"}]}
		],
		"previous_response_id":"resp_prior"
	}`)

	var req CreateRequest
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if req.PreviousResponseID != "resp_prior" {
		t.Fatalf("previous_response_id = %q", req.PreviousResponseID)
	}
	if len(req.Input) != 2 {
		t.Fatalf("input len = %d, want 2", len(req.Input))
	}
}

func TestCreateRequest_UnmarshalJSON_RejectsScalarArrayElement(t *testing.T) {
	body := []byte(`{"model":"m","input":[1,2,3]}`)
	var req CreateRequest
	if err := json.Unmarshal(body, &req); err == nil {
		t.Fatalf("expected error for non-object input element, got nil")
	}
}

func TestCreateRequest_UnmarshalJSON_RejectsBadInputType(t *testing.T) {
	body := []byte(`{"model":"m","input":42}`)
	var req CreateRequest
	if err := json.Unmarshal(body, &req); err == nil {
		t.Fatalf("expected error for numeric input, got nil")
	}
}

func TestCreateRequest_UnmarshalJSON_RejectsBadModel(t *testing.T) {
	body := []byte(`{"model":7}`)
	var req CreateRequest
	if err := json.Unmarshal(body, &req); err == nil {
		t.Fatalf("expected error for non-string model, got nil")
	}
}

func TestCreateRequest_UnmarshalJSON_EmptyAndOptional(t *testing.T) {
	body := []byte(`{"model":"m"}`)
	var req CreateRequest
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if req.Stream {
		t.Fatalf("stream should default to false")
	}
	if len(req.Input) != 0 {
		t.Fatalf("input should be empty, got %d", len(req.Input))
	}
	if req.PreviousResponseID != "" {
		t.Fatalf("previous_response_id should be empty")
	}
	if req.Raw == nil {
		t.Fatalf("Raw should always be populated")
	}
}

func TestCreateResponse_UnmarshalJSON_PopulatesIDAndOutput(t *testing.T) {
	body := []byte(`{
		"id":"resp_42",
		"created_at":1700000000,
		"status":"completed",
		"model":"m",
		"output":[
			{"type":"message","role":"assistant","content":"a1"},
			{"type":"message","role":"assistant","content":"a2"}
		],
		"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}
	}`)

	var resp CreateResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.ID != "resp_42" {
		t.Fatalf("id = %q, want resp_42", resp.ID)
	}
	if len(resp.Output) != 2 {
		t.Fatalf("output len = %d, want 2", len(resp.Output))
	}
	if _, ok := resp.Raw["usage"]; !ok {
		t.Fatalf("Raw should preserve unknown fields like usage")
	}
}

func TestCreateResponse_UnmarshalJSON_RejectsBadID(t *testing.T) {
	body := []byte(`{"id":42}`)
	var resp CreateResponse
	if err := json.Unmarshal(body, &resp); err == nil {
		t.Fatalf("expected error for numeric id, got nil")
	}
}

func TestCreateResponse_UnmarshalJSON_RejectsBadOutput(t *testing.T) {
	body := []byte(`{"id":"x","output":"not-an-array"}`)
	var resp CreateResponse
	if err := json.Unmarshal(body, &resp); err == nil {
		t.Fatalf("expected error for non-array output, got nil")
	}
}

func TestLatestTurn_AsString_ContainsBothSides(t *testing.T) {
	lt := &LatestTurn{
		Input:  []json.RawMessage{json.RawMessage(`{"role":"user"}`)},
		Output: []json.RawMessage{json.RawMessage(`{"role":"assistant"}`)},
	}
	s := lt.AsString()
	if !strings.Contains(s, "Input:") || !strings.Contains(s, "Output:") {
		t.Fatalf("AsString missing labels: %q", s)
	}
	if !bytes.Contains([]byte(s), []byte("user")) {
		t.Fatalf("AsString missing input content: %q", s)
	}
	if !bytes.Contains([]byte(s), []byte("assistant")) {
		t.Fatalf("AsString missing output content: %q", s)
	}
}

func TestNewJsonError_FieldsCopied(t *testing.T) {
	e := NewJsonError(418, "tea time")
	if e.Code != 418 || e.Message != "tea time" {
		t.Fatalf("NewJsonError fields wrong: %+v", e)
	}
}
