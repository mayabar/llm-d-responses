// Package store defines the persistence interface for stored Responses turns
// and provides an in-memory linked-chain implementation (Stage 1, Option A).
package store

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/llm-d/llm-d-responses/pkg/common"
)

// ErrNotFound is returned by a ResponseStore when no row exists for the given ID.
var ErrNotFound = errors.New("response not found")

// ErrBrokenChain is returned by Get when an ancestor referenced by
// PreviousResponseID is missing from the store
var ErrBrokenChain = errors.New("broken response chain")

// Store persists per-turn rows and serves rolled-up conversations.
type Store interface {
	// Save inserts or replaces a single turn.
	Save(ctx context.Context, req *common.CreateRequest, resp *common.CreateResponse) error
	// Get returns the full conversation for the given response ID
	// including the all history and the latest input and output
	Get(ctx context.Context, id string) ([]json.RawMessage, error)
	// GetLatestResponse returns the output items and status of the latest turn for the given ID.
	GetLatestResponse(ctx context.Context, id string) ([]json.RawMessage, string, error)
	// Delete removes a single turn by ID
	Delete(ctx context.Context, id string) error
}

type LatestTurn struct {
	Input  []json.RawMessage
	Output []json.RawMessage
}

// StoreEntry contains the full history of the request
type baseStoreEntry struct {
	ID         string
	CreatedAt  int64
	Model      string
	Status     string
	LatestTurn LatestTurn
}

func (bse *baseStoreEntry) GetLatestResponse() ([]json.RawMessage, string) {
	return bse.LatestTurn.Output, bse.Status
}
