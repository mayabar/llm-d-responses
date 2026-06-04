package store

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"github.com/go-logr/logr"
	"github.com/llm-d/llm-d-responses/pkg/common"
)

var _ Store = (*ChainInMemoryStore)(nil)

type ChainStoreEntry struct {
	baseStoreEntry
	PreviousResponseID string
}

func (ce *ChainStoreEntry) GetPreviousResponseID() string {
	return ce.PreviousResponseID
}

// ChainInMemoryStore is the linked-chain in-memory implementation. Each turn is stored
// once; Get walks PreviousResponseID to materialize the rolled-up conversation.
type ChainInMemoryStore struct {
	mu     sync.RWMutex
	turns  map[string]*ChainStoreEntry
	logger logr.Logger
}

// NewChainInMemoryStore returns an empty in-memory linked-chain store.
func NewChainInMemoryStore(logger logr.Logger) *ChainInMemoryStore {
	return &ChainInMemoryStore{turns: make(map[string]*ChainStoreEntry), logger: logger}
}

// Save inserts or replaces the turn. O(1).
// Returns an error if r is nil or missing required fields (ID).
func (cs *ChainInMemoryStore) Save(_ context.Context, req *common.CreateRequest, resp *common.CreateResponse) error {
	if req == nil || resp == nil || resp.ID == "" {
		return errors.New("Failed to save response: invalid input")
	}

	cs.mu.Lock()
	defer cs.mu.Unlock()

	cs.logger.Info("Saving response", "id", resp.ID, "previous_response_id", req.PreviousResponseID)

	cs.turns[resp.ID] = &ChainStoreEntry{
		baseStoreEntry: baseStoreEntry{
			ID:        resp.ID,
			CreatedAt: resp.CreatedAt,
			Model:     req.Model,
			Status:    resp.Status,
			LatestTurn: common.LatestTurn{
				Input:  req.Input,
				Output: resp.Output,
			},
		},
		PreviousResponseID: req.PreviousResponseID,
	}

	return nil
}

// Get walks PreviousResponseID links from id to the root and returns the
// rolled-up conversation, with Items concatenating each turn's input then
// output items oldest-first. Cost is K map lookups where K is conversation
// depth.
func (cs *ChainInMemoryStore) Get(_ context.Context, id string) ([]json.RawMessage, error) {
	if id == "" {
		cs.logger.Info("Call ChainInMemoryStore.Get with empty id")
		return nil, nil
	}

	cs.mu.RLock()
	defer cs.mu.RUnlock()

	_, ok := cs.turns[id]
	if !ok {
		cs.logger.Info("Call ChainInMemoryStore.Get with not-existing id")
		return nil, ErrNotFound
	}

	var history []json.RawMessage = make([]json.RawMessage, 0)
	currRespID := id
	// Walk newest -> oldest, collecting refs.
	for {
		if currRespID == "" {
			// Reached the root of the conversation.
			break
		}
		turn, ok := cs.turns[currRespID]
		if !ok {
			// broken chain: missing ancestor referenced by PreviousResponseID
			return nil, ErrBrokenChain
		}
		history = append(history, turn.LatestTurn.Input...)
		history = append(history, turn.LatestTurn.Output...)
		currRespID = turn.PreviousResponseID
	}

	return history, nil

}

// GetLatestResponse returns the response for the given id
func (cs *ChainInMemoryStore) GetLatestResponse(_ context.Context, id string) ([]json.RawMessage, error) {
	if id == "" {
		cs.logger.Info("Call ChainInMemoryStore.GetLatestResponse with empty id")
		return nil, nil
	}

	cs.mu.RLock()
	defer cs.mu.RUnlock()

	last, ok := cs.turns[id]
	if !ok {
		cs.logger.Info("Call ChainInMemoryStore.GetLatestResponse with unknown id", "id", id)
		return nil, ErrNotFound
	}

	return last.GetLatestResponse(), nil
}

// Delete removes the turn with the given ID. Children with PreviousResponseID
// pointing at this row are left dangling (Get on them will return
// ErrBrokenChain). O(1).
func (cs *ChainInMemoryStore) Delete(_ context.Context, id string) error {
	cs.mu.Lock()
	defer cs.mu.Unlock()

	if _, ok := cs.turns[id]; !ok {
		return ErrNotFound
	}
	delete(cs.turns, id)
	return nil
}
