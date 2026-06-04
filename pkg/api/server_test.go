package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/llm-d/llm-d-responses/pkg/proxy"
	"github.com/llm-d/llm-d-responses/pkg/store"
	"github.com/llm-d/llm-d-responses/pkg/vllm"
)

const fakeVLLMBody = `{
	"id":"resp_1",
	"created_at":1,
	"status":"completed",
	"model":"m",
	"output":[{"type":"message","role":"assistant","content":[]}]
}`

var logger = logr.Discard()

// newStack wires a fresh in-memory store and vllm client against a fake vLLM
// backend, and returns an httptest.Server wrapping the Server handler.
func newStack(t *testing.T, vllmHandler http.Handler) *httptest.Server {
	t.Helper()
	fakeVLLM := httptest.NewServer(vllmHandler)
	t.Cleanup(fakeVLLM.Close)

	s := store.NewChainInMemoryStore(logger)
	vc := vllm.New(fakeVLLM.URL, fakeVLLM.Client(), vllm.Config{MaxRetries: vllm.NoRetries}, logger)
	p := proxy.New(s, vc, logger)
	srv := NewServer(p, logger)

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func vllmOK() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, fakeVLLMBody)
	})
}

func TestServer_Healthz(t *testing.T) {
	ts := newStack(t, vllmOK())
	resp, err := ts.Client().Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "ok" {
		t.Fatalf("body = %q, want ok", string(body))
	}
}

func TestServer_WrongMethodOnCollection(t *testing.T) {
	ts := newStack(t, vllmOK())
	resp, err := ts.Client().Get(ts.URL + "/v1/responses")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", resp.StatusCode)
	}
	if got := resp.Header.Get("Allow"); got != http.MethodPost {
		t.Fatalf("Allow = %q, want POST", got)
	}
}

func TestServer_InvalidJSONBody(t *testing.T) {
	ts := newStack(t, vllmOK())
	resp, err := ts.Client().Post(ts.URL+"/v1/responses", "application/json", strings.NewReader("not json"))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
}

func TestServer_MissingModel(t *testing.T) {
	ts := newStack(t, vllmOK())
	resp, err := ts.Client().Post(ts.URL+"/v1/responses", "application/json", strings.NewReader(`{"input":"hello"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
}

func TestServer_EmptyItemID(t *testing.T) {
	ts := newStack(t, vllmOK())
	resp, err := ts.Client().Get(ts.URL + "/v1/responses/")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
}

func TestServer_NestedItemPath(t *testing.T) {
	ts := newStack(t, vllmOK())
	resp, err := ts.Client().Get(ts.URL + "/v1/responses/a/b")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
}

func TestServer_WrongMethodOnItem(t *testing.T) {
	ts := newStack(t, vllmOK())
	req, _ := http.NewRequest(http.MethodPut, ts.URL+"/v1/responses/some-id", nil)
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", resp.StatusCode)
	}
	if got := resp.Header.Get("Allow"); got != "GET, DELETE" {
		t.Fatalf("Allow = %q, want GET, DELETE", got)
	}
}

func TestServer_GetNonExistent(t *testing.T) {
	ts := newStack(t, vllmOK())
	resp, err := ts.Client().Get(ts.URL + "/v1/responses/nonexistent-id")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
}

func TestServer_DeleteNonExistent(t *testing.T) {
	ts := newStack(t, vllmOK())
	req, _ := http.NewRequest(http.MethodDelete, ts.URL+"/v1/responses/nonexistent-id", nil)
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
}

// TestServer_CreateGetDeleteCycle exercises POST → GET → DELETE → GET (404).
func TestServer_CreateGetDeleteCycle(t *testing.T) {
	ts := newStack(t, vllmOK())

	// POST /v1/responses
	postResp, err := ts.Client().Post(
		ts.URL+"/v1/responses",
		"application/json",
		strings.NewReader(`{"model":"m","input":"hello"}`),
	)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer postResp.Body.Close()
	if postResp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(postResp.Body)
		t.Fatalf("create status = %d body = %s", postResp.StatusCode, raw)
	}

	var created map[string]json.RawMessage
	raw, _ := io.ReadAll(postResp.Body)
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatalf("unmarshal create response: %v\nbody: %s", err, raw)
	}
	var id string
	if err := json.Unmarshal(created["id"], &id); err != nil || id == "" {
		t.Fatalf("missing id in create response: %s", raw)
	}

	// GET /v1/responses/{id}
	getResp, err := ts.Client().Get(ts.URL + "/v1/responses/" + id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(getResp.Body)
		t.Fatalf("get status = %d body = %s", getResp.StatusCode, raw)
	}

	// DELETE /v1/responses/{id}
	delReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/v1/responses/"+id, nil)
	delResp, err := ts.Client().Do(delReq)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	defer delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(delResp.Body)
		t.Fatalf("delete status = %d body = %s", delResp.StatusCode, raw)
	}

	// GET after delete → 404
	getAfterDel, err := ts.Client().Get(ts.URL + "/v1/responses/" + id)
	if err != nil {
		t.Fatalf("get after delete: %v", err)
	}
	defer getAfterDel.Body.Close()
	if getAfterDel.StatusCode != http.StatusNotFound {
		t.Fatalf("status after delete = %d, want 404", getAfterDel.StatusCode)
	}
}

// TestServer_PanicRecovery verifies the recover middleware catches handler panics
// and returns 500 instead of crashing the process.
func TestServer_PanicRecovery(t *testing.T) {
	s := store.NewChainInMemoryStore(logger)
	vc := vllm.New("http://unused", nil, vllm.Config{MaxRetries: vllm.NoRetries}, logger)
	p := proxy.New(s, vc, logger)
	srv := NewServer(p, logger)

	ts := httptest.NewServer(srv.recover(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("simulated handler panic")
	})))
	t.Cleanup(ts.Close)

	resp, err := ts.Client().Get(ts.URL + "/anything")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", resp.StatusCode)
	}
}
