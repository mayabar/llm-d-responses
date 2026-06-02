// Package proxy forwards Responses API calls to a stateless vLLM backend after
// reconstructing conversation history from the store.
package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/go-logr/logr"
	"github.com/llm-d/llm-d-responses/pkg/common"
	"github.com/llm-d/llm-d-responses/pkg/history"
	"github.com/llm-d/llm-d-responses/pkg/store"
	"github.com/llm-d/llm-d-responses/pkg/vllm"
)

// Proxy bundles the dependencies needed to handle a Responses API request.
type Proxy struct {
	store  store.ResponseStore
	vllm   *vllm.Client
	logger logr.Logger
}

// New returns a Proxy wired to the given store and vllm client.
func New(s store.ResponseStore, v *vllm.Client, logger logr.Logger) *Proxy {
	return &Proxy{
		store:  s,
		vllm:   v,
		logger: logger,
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
		writeJSONError(w, common.NewJsonError(http.StatusBadRequest, "missing required field: model"))
		return nil
	}

	// MAYAB - add a shorter function that returns only latest response
	conv, err := p.store.Get(ctx, req.PreviousResponseID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrBrokenChain) {
			writeJSONError(w, common.NewJsonError(http.StatusNotFound,
				fmt.Sprintf("previous_response_id not found: %s", req.PreviousResponseID)))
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

	vllmBody, err := buildVLLMBody(req.Raw, rebuiltInput)
	if err != nil {
		return err
	}

	turn := &store.StoredResponse{
		PreviousResponseID: req.PreviousResponseID,
		InputItems:         normalizeForStore(req.Input),
		Model:              req.Model,
	}

	jsonErr, err := p.vllm.ProcessResponse(ctx, vllmBody, req.Stream, w, turn)
	if err != nil {
		// Distinguish transport errors (nothing written) from client-write
		// errors (response was received but couldn't be delivered). Without
		// a payload we have nothing useful to do beyond surfacing the error.
		if jsonErr != nil {
			writeJSONError(w, jsonErr)
			return nil
		}
		p.logger.Error(err, "Failed to forward vllm response to client")
	}

	if turn.ID == "" {
		return nil
	}
	if err := p.store.Save(ctx, turn); err != nil {
		p.logger.Error(err, "Failed to save response", "id", turn.ID)
	}
	return nil
}

// HandleGet writes the stored RawResponse for id, or a 404. The store returns
// the full conversation; this handler writes back the raw vllm JSON of the
// requested turn (the last entry) to preserve OpenAI Responses semantics.
func (p *Proxy) HandleGet(ctx context.Context, w http.ResponseWriter, id string) error {
	conv, err := p.store.Get(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrBrokenChain) {
			writeJSONError(w, common.NewJsonError(http.StatusNotFound, fmt.Sprintf("response %q not found", id)))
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
	err := p.store.Delete(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSONError(w, common.NewJsonError(http.StatusNotFound, fmt.Sprintf("response %q not found", id)))
			return nil
		}
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, err = fmt.Fprintf(w, `{"id":%q,"object":"response.deleted","deleted":true}`, id)
	return err
}

// buildVLLMBody clones req.Raw, replaces input with rebuilt items, and
// strips previous_response_id and stored fields vllm should not see.
func buildVLLMBody(raw map[string]json.RawMessage, rebuiltInput []byte) ([]byte, error) {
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
		return nil, fmt.Errorf("Failed to encode vllm body: %w", err)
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

func writeJSONError(w http.ResponseWriter, jsonErr *common.JsonError) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(jsonErr.Code)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"message": jsonErr.Message,
			"type":    http.StatusText(jsonErr.Code),
			"code":    jsonErr.Code,
		},
	})
}
