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
	"github.com/llm-d/llm-d-responses/pkg/store"
	"github.com/llm-d/llm-d-responses/pkg/vllm"
)

// Proxy bundles the dependencies needed to handle a Responses API request.
type Proxy struct {
	store  store.Store
	vllm   *vllm.Client
	logger logr.Logger
}

// New returns a Proxy wired to the given store and vllm client.
func New(s store.Store, v *vllm.Client, logger logr.Logger) *Proxy {
	return &Proxy{
		store:  s,
		vllm:   v,
		logger: logger,
	}
}

// HandleCreate executes a POST /v1/responses request. It writes the response
// body and headers to w. Errors returned here are 5xx-class; client-visible
// 4xx errors are written directly to w by this method.
func (p *Proxy) HandleCreate(ctx context.Context, w http.ResponseWriter, req *common.CreateRequest) error {
	if req.Model == "" {
		writeJSONError(w, common.NewJsonError(http.StatusBadRequest, "missing required field: model"))
		return nil
	}

	// 1. Pull prior conversation items (empty for a new conversation)
	var priorItems []json.RawMessage
	var err error

	if req.PreviousResponseID != "" {
		priorItems, err = p.store.Get(ctx, req.PreviousResponseID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrBrokenChain) {
				writeJSONError(w, common.NewJsonError(http.StatusNotFound,
					fmt.Sprintf("previous_response_id not found: %s", req.PreviousResponseID)))
				return nil
			}
			return err
		}
	}

	// 2. Forward to vllm. The client combines history, builds the body, and fills
	// `resp` from the vllm response so we can persist the turn after a successful round-trip.
	openaiResp, jsonErr, err := p.vllm.HandleResponses(ctx, req, priorItems, w)
	if err != nil {
		if jsonErr != nil {
			writeJSONError(w, jsonErr)
			return nil
		}
		// Response was received but couldn't be delivered to the client;
		// nothing actionable here beyond logging.
		p.logger.Error(err, "Failed to forward vllm response to client")
		return nil
	}

	// 3. Persist the turn. Skip if vllm didn't yield a usable id (error path
	// that didn't surface as an error).
	if openaiResp == nil || openaiResp.ID == "" {
		return nil
	}
	if err := p.store.Save(ctx, req, openaiResp); err != nil {
		p.logger.Error(err, "Failed to save response", "id", openaiResp.ID)
	}
	return nil
}

// HandleGet writes the stored RawResponse for id, or a 404. The store returns
// the full conversation; this handler writes back the raw vllm JSON of the
// requested turn (the last entry) to preserve OpenAI Responses semantics.
func (p *Proxy) HandleGet(ctx context.Context, w http.ResponseWriter, id string) error {
	output, status, err := p.store.GetLatestResponse(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrBrokenChain) {
			writeJSONError(w, common.NewJsonError(http.StatusNotFound, fmt.Sprintf("response %q not found", id)))
			return nil
		}
		return err
	}

	resp := common.GetResponse{
		ID:     id,
		Object: "response",
		Status: status,
		Output: output,
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	return json.NewEncoder(w).Encode(resp)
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

	resp := common.DeleteResponse{
		ID:      id,
		Object:  "response.deleted",
		Deleted: true,
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	return json.NewEncoder(w).Encode(resp)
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
