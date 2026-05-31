// Package proxy forwards Responses API calls to a stateless vLLM backend after
// reconstructing conversation history from the store.
package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/go-logr/logr"
	"github.com/llm-d/llm-d-responses/pkg/history"
	"github.com/llm-d/llm-d-responses/pkg/store"
)

// Proxy bundles the dependencies needed to handle a Responses API request.
type Proxy struct {
	Store       store.ResponseStore
	VLLMBaseURL string
	HTTPClient  *http.Client
	Logger      logr.Logger
}

// New returns a Proxy with sensible defaults.
func New(s store.ResponseStore, vllmBaseURL string, logger logr.Logger) *Proxy {
	return &Proxy{
		Store:       s,
		VLLMBaseURL: vllmBaseURL,
		HTTPClient:  &http.Client{Timeout: 0}, // no timeout: streams can be long
		Logger:      logger,
	}
}

// CreateRequest is the subset of the OpenAI Responses request body the proxy
// inspects. Unknown fields are preserved via the Raw field so they pass through
// to vLLM unchanged.
type CreateRequest struct {
	Model              string          `json:"model"`
	Input              json.RawMessage `json:"input,omitempty"`
	PreviousResponseID string          `json:"previous_response_id,omitempty"`
	Stream             bool            `json:"stream,omitempty"`
	// Raw holds the full original request for round-tripping unknown fields.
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
		c.Input = v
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

// HandleCreate executes a POST /v1/responses request. It writes the response
// body and headers to w. Errors returned here are 5xx-class; client-visible
// 4xx errors are written directly to w by this method.
func (p *Proxy) HandleCreate(ctx context.Context, w http.ResponseWriter, req *CreateRequest) error {
	if req.Model == "" {
		writeJSONError(w, http.StatusBadRequest, "missing required field: model")
		return nil
	}

	conv, err := p.Store.Get(ctx, req.PreviousResponseID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrBrokenChain) {
			writeJSONError(w, http.StatusNotFound,
				fmt.Sprintf("previous_response_id not found: %s", req.PreviousResponseID))
			return nil
		}
		return err
	}
	var priorItems json.RawMessage
	if conv != nil {
		priorItems = conv.Items
	}
	rebuiltInput, err := history.BuildInputItems(priorItems, req.Input)
	if err != nil {
		return err
	}

	upstreamBody, err := buildUpstreamBody(req.Raw, rebuiltInput)
	if err != nil {
		return err
	}

	upstreamReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		p.VLLMBaseURL+"/v1/responses", bytes.NewReader(upstreamBody))
	if err != nil {
		return fmt.Errorf("Failed to build upstream request: %w", err)
	}
	upstreamReq.Header.Set("Content-Type", "application/json")
	upstreamReq.Header.Set("Accept", contentTypeFor(req.Stream))

	resp, err := p.HTTPClient.Do(upstreamReq)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("upstream connection failed: %v", err))
		return nil
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		// Pass error body through verbatim; do not store.
		copyHeaders(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
		return nil
	}

	turn := &store.StoredResponse{
		PreviousResponseID: req.PreviousResponseID,
		InputItems:         normalizeForStore(req.Input),
		Model:              req.Model,
	}

	if req.Stream {
		return p.pipeAndStore(ctx, w, resp, turn)
	}
	return p.bufferAndStore(ctx, w, resp, turn)
}

// bufferAndStore handles the non-streaming path: read the full body, save it,
// then write it back to the client.
func (p *Proxy) bufferAndStore(ctx context.Context, w http.ResponseWriter,
	resp *http.Response, turn *store.StoredResponse) error {
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("Failed to read upstream response: %w", err)
	}
	if err := finalizeTurnFromResponse(turn, body); err != nil {
		p.Logger.Error(err, "Failed to finalize turn")
	} else if err := p.Store.Save(ctx, turn); err != nil {
		p.Logger.Error(err, "Failed to save response", "id", turn.ID)
	}
	copyHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, err = w.Write(body)
	return err
}

// HandleGet writes the stored RawResponse for id, or a 404. The store returns
// the full conversation; this handler writes back the raw upstream JSON of
// the requested turn (the last entry) to preserve OpenAI Responses semantics.
func (p *Proxy) HandleGet(ctx context.Context, w http.ResponseWriter, id string) error {
	conv, err := p.Store.Get(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrBrokenChain) {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("response %q not found", id))
			return nil
		}
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if len(conv.RawResponse) > 0 {
		_, err = w.Write(conv.RawResponse)
		return err
	}
	// Fallback: synthesize a minimal object if we somehow stored only metadata.
	out := map[string]any{
		"id":                   conv.ID,
		"object":               "response",
		"status":               conv.Status,
		"model":                conv.Model,
		"created_at":           conv.CreatedAt,
		"previous_response_id": conv.PreviousResponseID,
	}
	return json.NewEncoder(w).Encode(out)
}

// HandleDelete removes id from the store, or returns a 404.
func (p *Proxy) HandleDelete(ctx context.Context, w http.ResponseWriter, id string) error {
	err := p.Store.Delete(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("response %q not found", id))
			return nil
		}
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, err = fmt.Fprintf(w, `{"id":%q,"object":"response.deleted","deleted":true}`, id)
	return err
}

// buildUpstreamBody clones req.Raw, replaces input with rebuilt items, and
// strips previous_response_id and stored fields the upstream should not see.
func buildUpstreamBody(raw map[string]json.RawMessage, rebuiltInput []byte) ([]byte, error) {
	out := make(map[string]json.RawMessage, len(raw)+1)
	for k, v := range raw {
		switch k {
		case "previous_response_id", "store":
			continue
		}
		out[k] = v
	}
	out["input"] = rebuiltInput
	body, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("Failed to encode upstream body: %w", err)
	}
	return body, nil
}

// normalizeForStore returns the JSON array of input items to persist for this
// turn. Strings are wrapped into a one-message array.
func normalizeForStore(raw json.RawMessage) []byte {
	items, err := history.NormalizeInput(raw)
	if err != nil || len(items) == 0 {
		return []byte("[]")
	}
	b, err := json.Marshal(items)
	if err != nil {
		return []byte("[]")
	}
	return b
}

// finalizeTurnFromResponse parses the vLLM response JSON and populates turn
// fields from it (ID, CreatedAt, Status, Model, OutputItems, RawResponse).
func finalizeTurnFromResponse(turn *store.StoredResponse, body []byte) error {
	turn.RawResponse = append([]byte(nil), body...)
	var parsed struct {
		ID        string          `json:"id"`
		CreatedAt int64           `json:"created_at"`
		Status    string          `json:"status"`
		Model     string          `json:"model"`
		Output    json.RawMessage `json:"output"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return fmt.Errorf("Failed to parse upstream response: %w", err)
	}
	if parsed.ID == "" {
		return errors.New("Failed to parse upstream response: missing id")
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

func contentTypeFor(stream bool) string {
	if stream {
		return "text/event-stream"
	}
	return "application/json"
}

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

func writeJSONError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    http.StatusText(code),
			"code":    code,
		},
	})
}
