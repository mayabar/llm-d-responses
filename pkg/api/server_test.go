package api_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-logr/logr"
	"github.com/llm-d/llm-d-responses/pkg/api"
	"github.com/llm-d/llm-d-responses/pkg/common"
	"github.com/llm-d/llm-d-responses/pkg/proxy"
	"github.com/llm-d/llm-d-responses/pkg/store"
	"github.com/llm-d/llm-d-responses/pkg/vllm"
)

// fakeVLLM is a minimal stand-in for vLLM's /v1/responses endpoint.
type fakeVLLM struct {
	mu       sync.Mutex
	requests []map[string]any
	idSeq    atomic.Int64
}

func (f *fakeVLLM) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		if err := json.Unmarshal(body, &req); err != nil {
			t.Fatalf("fake vllm got invalid JSON: %v", err)
		}
		f.mu.Lock()
		f.requests = append(f.requests, req)
		f.mu.Unlock()

		stream, _ := req["stream"].(bool)
		id := fmt.Sprintf("resp_%d", f.idSeq.Add(1))
		model, _ := req["model"].(string)
		elem, _ := json.Marshal([]map[string]any{
			{"type": "message", "role": "assistant", "content": fmt.Sprintf("answer-%s", id)},
		})
		output := []json.RawMessage{json.RawMessage(elem)}
		respObj := common.CreateResponse{
			ID:        id,
			CreatedAt: 1700000000,
			Status:    "completed",
			Model:     model,
			Output:    output,
		}

		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl, _ := w.(http.Flusher)
			payload, _ := json.Marshal(map[string]any{"type": "response.completed", "response": respObj})
			fmt.Fprintf(w, "event: response.completed\ndata: %s\n\n", payload)
			if fl != nil {
				fl.Flush()
			}
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(respObj)
	})
}

func newTestServer(t *testing.T) (*httptest.Server, *fakeVLLM, store.Store) {
	t.Helper()
	fake := &fakeVLLM{}
	vllmServer := httptest.NewServer(fake.handler(t))
	t.Cleanup(vllmServer.Close)

	logger := logr.Discard()
	mem := store.NewChainInMemoryStore(logger)
	p := proxy.New(mem, vllm.New(vllmServer.URL, nil, logger), logger)
	srv := httptest.NewServer(api.NewServer(p, logger).Handler())
	t.Cleanup(srv.Close)
	return srv, fake, mem
}

func postJSON(t *testing.T, url string, body any) *http.Response {
	t.Helper()
	b, _ := json.Marshal(body)
	resp, err := http.Post(url, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	return resp
}

func TestPostFirstTurnNonStreaming(t *testing.T) {
	srv, fake, mem := newTestServer(t)

	resp := postJSON(t, srv.URL+"/v1/responses", map[string]any{
		"model": "m",
		"input": "hello",
	})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var got map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	id, _ := got["id"].(string)
	if id == "" {
		t.Fatalf("no id in response: %+v", got)
	}

	// Stored.
	if _, err := mem.Get(t.Context(), id); err != nil {
		t.Fatalf("response not stored: %v", err)
	}

	// vLLM saw the call without previous_response_id, with input as an array.
	if len(fake.requests) != 1 {
		t.Fatalf("want 1 vllm call, got %d", len(fake.requests))
	}
	req := fake.requests[0]
	if _, has := req["previous_response_id"]; has {
		t.Fatalf("vllm should not see previous_response_id, got %+v", req)
	}
	arr, ok := req["input"].([]any)
	if !ok {
		t.Fatalf("vllm input should be array, got %T", req["input"])
	}
	if len(arr) != 1 {
		t.Fatalf("want 1 input item, got %d", len(arr))
	}
}

func TestPostContinuationReconstructsHistory(t *testing.T) {
	srv, fake, _ := newTestServer(t)

	// Turn 1.
	resp1 := postJSON(t, srv.URL+"/v1/responses", map[string]any{
		"model": "m",
		"input": "first question",
	})
	defer resp1.Body.Close()
	var r1 map[string]any
	_ = json.NewDecoder(resp1.Body).Decode(&r1)
	id1 := r1["id"].(string)

	// Turn 2.
	resp2 := postJSON(t, srv.URL+"/v1/responses", map[string]any{
		"model":                "m",
		"input":                "second question",
		"previous_response_id": id1,
	})
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("turn 2 status = %d", resp2.StatusCode)
	}

	if len(fake.requests) != 2 {
		t.Fatalf("want 2 vllm calls, got %d", len(fake.requests))
	}
	second := fake.requests[1]
	if _, has := second["previous_response_id"]; has {
		t.Fatalf("turn 2 vllm call should omit previous_response_id, got %+v", second)
	}
	arr, ok := second["input"].([]any)
	if !ok {
		t.Fatalf("turn 2 input should be array, got %T", second["input"])
	}
	// turn 1 input + turn 1 output + turn 2 input = 3 items
	if len(arr) != 3 {
		t.Fatalf("want 3 reconstructed items, got %d: %+v", len(arr), arr)
	}
}

func TestPostContinuationUnknownPreviousID(t *testing.T) {
	srv, _, _ := newTestServer(t)
	resp := postJSON(t, srv.URL+"/v1/responses", map[string]any{
		"model":                "m",
		"input":                "x",
		"previous_response_id": "resp_does_not_exist",
	})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("want 404, got %d", resp.StatusCode)
	}
}

func TestGetReturnsRawResponse(t *testing.T) {
	srv, _, _ := newTestServer(t)
	resp := postJSON(t, srv.URL+"/v1/responses", map[string]any{"model": "m", "input": "x"})
	var r map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&r)
	resp.Body.Close()
	id := r["id"].(string)

	getResp, err := http.Get(srv.URL + "/v1/responses/" + id)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d", getResp.StatusCode)
	}
	var got map[string]any
	_ = json.NewDecoder(getResp.Body).Decode(&got)
	if got["id"] != id {
		t.Fatalf("GET returned wrong id: %v", got["id"])
	}
}

func TestGetMissingReturns404(t *testing.T) {
	srv, _, _ := newTestServer(t)
	resp, err := http.Get(srv.URL + "/v1/responses/resp_missing")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("want 404, got %d", resp.StatusCode)
	}
}

func TestDelete(t *testing.T) {
	srv, _, _ := newTestServer(t)
	resp := postJSON(t, srv.URL+"/v1/responses", map[string]any{"model": "m", "input": "x"})
	var r map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&r)
	resp.Body.Close()
	id := r["id"].(string)

	req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/v1/responses/"+id, nil)
	delResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("DELETE: %v", err)
	}
	defer delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE status = %d", delResp.StatusCode)
	}

	getResp, err := http.Get(srv.URL + "/v1/responses/" + id)
	if err != nil {
		t.Fatalf("GET after delete: %v", err)
	}
	defer getResp.Body.Close()
	if getResp.StatusCode != http.StatusNotFound {
		t.Fatalf("want 404 after delete, got %d", getResp.StatusCode)
	}
}

func TestStreamingTwoTurnConversation(t *testing.T) {
	srv, fake, mem := newTestServer(t)

	resp1, err := http.Post(srv.URL+"/v1/responses", "application/json",
		strings.NewReader(`{"model":"m","input":"q1","stream":true}`))
	if err != nil {
		t.Fatalf("POST stream: %v", err)
	}
	body1, _ := io.ReadAll(resp1.Body)
	resp1.Body.Close()
	if !bytes.Contains(body1, []byte("event: response.completed")) {
		t.Fatalf("client did not see response.completed event: %s", body1)
	}

	// Find the saved id.
	var id1 string
	mem.Get(t.Context(), "x") // no-op, just to ensure ctx import not unused
	for _, r := range fake.requests {
		_ = r
	}
	// Walk store to find the (single) saved response.
	for _, candidate := range []string{"resp_1", "resp_2", "resp_3"} {
		if _, err := mem.Get(t.Context(), candidate); err == nil {
			id1 = candidate
			break
		}
	}
	if id1 == "" {
		t.Fatalf("turn 1 was not saved")
	}

	body, _ := json.Marshal(map[string]any{
		"model":                "m",
		"input":                "q2",
		"previous_response_id": id1,
		"stream":               true,
	})
	resp2, err := http.Post(srv.URL+"/v1/responses", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST stream 2: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if !bytes.Contains(body2, []byte("event: response.completed")) {
		t.Fatalf("turn 2 client did not see response.completed: %s", body2)
	}

	if len(fake.requests) != 2 {
		t.Fatalf("want 2 vllm calls, got %d", len(fake.requests))
	}
	arr, ok := fake.requests[1]["input"].([]any)
	if !ok || len(arr) != 3 {
		t.Fatalf("turn 2 vllm input should have 3 items, got %v", fake.requests[1]["input"])
	}
}
