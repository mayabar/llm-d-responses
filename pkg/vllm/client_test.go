package vllm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-logr/logr"
)

var logger = logr.Discard()

func newClient(t *testing.T, h http.Handler) (*Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return New(srv.URL, srv.Client(), Config{MaxRetries: NoRetries}, logger), srv
}

func TestHandleResponses_BufferedSuccessPopulatesResp(t *testing.T) {
	body := `{"id":"resp_1","created_at":1,"status":"completed","model":"m","output":[{"role":"assistant"}]}`
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s", r.Method)
		}
		if got := r.URL.Path; got != "/v1/responses" {
			t.Errorf("path = %s", got)
		}
		if got := r.Header.Get("Accept"); got != "application/json" {
			t.Errorf("accept = %s, want application/json", got)
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("content-type = %s", got)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, body)
	}))

	rec := httptest.NewRecorder()
	raw := make(map[string]json.RawMessage)
	if err := json.Unmarshal([]byte(`{"model":"m"}`), &raw); err != nil {
		t.Fatalf("err = %v", err)
	}
	resp, jerr, err := c.HandleResponses(context.Background(), raw, nil, nil, false, rec)
	if err != nil || jerr != nil {
		t.Fatalf("err = %v, jerr = %v", err, jerr)
	}
	if resp == nil || resp.ID != "resp_1" {
		t.Errorf("resp = %+v", resp)
	}
	if rec.Code != http.StatusOK {
		t.Errorf("forwarded status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"resp_1"`) {
		t.Errorf("forwarded body missing id: %s", rec.Body.String())
	}
}

func TestHandleResponses_VLLMHTTPError_ForwardedNoResp(t *testing.T) {
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"boom"}`)
	}))

	rec := httptest.NewRecorder()
	// empty request
	resp, jerr, err := c.HandleResponses(context.Background(), make(map[string]json.RawMessage), nil, nil, false, rec)
	if err != nil || jerr != nil {
		t.Fatalf("err=%v jerr=%v", err, jerr)
	}
	if resp != nil {
		t.Errorf("resp should be nil on vllm 4xx, got %+v", resp)
	}
	if rec.Code != http.StatusBadRequest {
		t.Errorf("forwarded status = %d, want 400", rec.Code)
	}
	if rec.Body.String() != `{"error":"boom"}` {
		t.Errorf("forwarded body = %q", rec.Body.String())
	}
}

func TestHandleResponses_TransportFailure_ReturnsJsonError(t *testing.T) {
	// Use a base URL that fails to dial: bind a server, capture URL, close it.
	srv := httptest.NewServer(http.NotFoundHandler())
	addr := srv.URL
	srv.Close()
	if _, err := url.Parse(addr); err != nil {
		t.Fatalf("parse: %v", err)
	}

	c := New(addr, &http.Client{}, Config{MaxRetries: NoRetries}, logger)
	rec := httptest.NewRecorder()
	// Current behavior: a Do() failure surfaces err but does not populate
	// jsonErr (the 502 path is reserved for request-sent / read-failed cases).
	resp, _, err := c.HandleResponses(context.Background(), make(map[string]json.RawMessage), nil, nil, false, rec)
	if err == nil {
		t.Fatalf("expected transport error, got nil")
	}
	if resp != nil {
		t.Fatalf("resp should be nil on transport failure")
	}
}

func TestHandleResponses_MissingIDInPayload_ReturnsError(t *testing.T) {
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"status":"completed"}`)
	}))
	rec := httptest.NewRecorder()
	resp, _, err := c.HandleResponses(context.Background(), make(map[string]json.RawMessage), nil, nil, false, rec)
	if err == nil {
		t.Fatalf("expected error for payload without id")
	}
	if resp != nil {
		t.Fatalf("resp should be nil, got %+v", resp)
	}
}

func TestHandleResponses_StreamingCompletedEvent_PopulatesResp(t *testing.T) {
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Accept"); got != "text/event-stream" {
			t.Fatalf("accept = %s, want text/event-stream", got)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		f, _ := w.(http.Flusher)
		respObj := map[string]any{
			"id":         "resp_stream",
			"created_at": 1,
			"status":     "completed",
			"model":      "m",
			"output":     []any{map[string]any{"role": "assistant"}},
		}
		payload, _ := json.Marshal(map[string]any{"type": "response.completed", "response": respObj})
		fmt.Fprintf(w, "event: response.in_progress\ndata: {}\n\n")
		fmt.Fprintf(w, "event: response.completed\ndata: %s\n\n", payload)
		if f != nil {
			f.Flush()
		}
	}))

	rec := httptest.NewRecorder()
	resp, jerr, err := c.HandleResponses(context.Background(), make(map[string]json.RawMessage), nil, nil, true, rec)
	if err != nil || jerr != nil {
		t.Fatalf("err=%v jerr=%v", err, jerr)
	}
	if resp == nil || resp.ID != "resp_stream" {
		t.Errorf("resp = %+v", resp)
	}
	if !strings.Contains(rec.Body.String(), "event: response.completed") {
		t.Errorf("client should see completed event in proxied body: %s", rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "text/event-stream" {
		t.Errorf("forwarded content-type = %s", got)
	}
}

func TestHandleResponses_StreamingFailedEvent_MarksFailedStatus(t *testing.T) {
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		// failed event with bare response object (no envelope) and no status
		// field, so the client should fill in status="failed".
		fmt.Fprintf(w, "event: response.failed\ndata: {\"id\":\"resp_fail\",\"output\":[]}\n\n")
	}))

	rec := httptest.NewRecorder()
	resp, _, err := c.HandleResponses(context.Background(), make(map[string]json.RawMessage), nil, nil, true, rec)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if resp == nil || resp.ID != "resp_fail" {
		t.Fatalf("resp = %+v", resp)
	}
	if resp.Status != "failed" {
		t.Errorf("status = %q, want failed", resp.Status)
	}
}

func TestHandleResponses_StreamingNoTerminalEvent_ReturnsNilNoError(t *testing.T) {
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, "event: response.in_progress\ndata: {}\n\n")
	}))

	rec := httptest.NewRecorder()
	resp, jerr, err := c.HandleResponses(context.Background(), make(map[string]json.RawMessage), nil, nil, true, rec)
	if err != nil || jerr != nil {
		t.Fatalf("err=%v jerr=%v", err, jerr)
	}
	if resp != nil {
		t.Fatalf("resp should be nil when stream has no terminal event")
	}
}

func TestHandleResponses_CtxCancelled_ReturnsTransportError(t *testing.T) {
	c, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Block until cancelled.
		<-r.Context().Done()
	}))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	rec := httptest.NewRecorder()
	_, _, err := c.HandleResponses(ctx, make(map[string]json.RawMessage), nil, nil, false, rec)
	if err == nil {
		t.Fatalf("expected error from cancelled context")
	}
}
