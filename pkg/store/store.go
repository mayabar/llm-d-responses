// Package store defines the persistence interface for stored Responses turns
// and provides an in-memory linked-chain implementation (Stage 1, Option A).
package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"

	"github.com/go-logr/logr"
	"github.com/llm-d/llm-d-responses/pkg/common"
)

// ErrNotFound is returned by a ResponseStore when no row exists for the given ID.
var ErrNotFound = errors.New("response not found")

// ErrBrokenChain is returned by Get when an ancestor referenced by
// PreviousResponseID is missing from the store. The handler should surface
// this as HTTP 404 to the client.
var ErrBrokenChain = errors.New("broken response chain")

// Store persists per-turn rows and serves rolled-up conversations.
type Store interface {
	// Save inserts or replaces a single turn.
	Save(ctx context.Context, req *common.CreateRequest, resp *common.CreateResponse) error
	// Get returns the full conversation for the given response ID
	// including the all history and the latest input and output
	Get(ctx context.Context, id string) ([]json.RawMessage, error)
	// GetLatestResponse returns the latest response turn for the given ID
	GetLatestResponse(ctx context.Context, id string) ([]json.RawMessage, error)
	// Delete removes a single turn by ID
	Delete(ctx context.Context, id string) error
	Print(logger logr.Logger)
}

var _ Store = (*ChainInMemoryStore)(nil)
var _ Store = (*SnapshotInMemoryStore)(nil)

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

// Print logs the contents of the store.
func (cs *ChainInMemoryStore) Print(logger logr.Logger) {
	cs.mu.RLock()
	defer cs.mu.RUnlock()

	logger.Info("ChainInMemoryStore contents", "count", len(cs.turns))
	for id, turn := range cs.turns {
		logger.Info("Turn", "id", id, "previous_response_id", turn.PreviousResponseID, "latest", turn.LatestTurn.AsString())
	}
}

// /////////////////////////////////////////////////////
// SnapshotInMemoryStore is the snapshot in-memory implementation.
// Each turn is stored for all conversations it belongs to;
type SnapshotInMemoryStore struct {
	mu     sync.RWMutex
	turns  map[string]*SnapshotStoreEntry
	logger logr.Logger
}

// NewSnapshotInMemoryStore returns an empty in-memory snapshot store.
func NewSnapshotInMemoryStore(logger logr.Logger) *SnapshotInMemoryStore {
	return &SnapshotInMemoryStore{turns: make(map[string]*SnapshotStoreEntry), logger: logger}
}

// Save inserts or replaces the turn. O(1).
// Returns an error if r is nil or missing required fields (ID).
func (cs *SnapshotInMemoryStore) Save(ctx context.Context, req *common.CreateRequest, resp *common.CreateResponse) error {
	if req == nil || resp == nil || resp.ID == "" {
		cs.logger.Info("Saving response with empty id")
		return errors.New("Failed to save response: invalid input")
	}

	cs.mu.Lock()
	defer cs.mu.Unlock()

	// load previous turn if required to build cumulative conversation
	var priorItems []json.RawMessage
	var err error

	if req.PreviousResponseID != "" {
		priorItems, err = cs.Get(ctx, req.PreviousResponseID)
		if err != nil {
			cs.logger.Error(err, "Failed to get previous response", "id", resp.ID, "previous_response_id", req.PreviousResponseID)
			return err
		}
	}

	cs.logger.Info("Saving response", "id", resp.ID, "previous_response_id", req.PreviousResponseID)

	cs.turns[resp.ID] = &SnapshotStoreEntry{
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
		History: priorItems,
	}

	return nil
}

// Get walks PreviousResponseID links from id to the root and returns the
// rolled-up conversation, with Items concatenating each turn's input then
// output items oldest-first. Cost is K map lookups where K is conversation
// depth.
func (cs *SnapshotInMemoryStore) Get(_ context.Context, id string) ([]json.RawMessage, error) {
	if id == "" {
		cs.logger.Info("Call SnapshotInMemoryStore.Get with empty id")
		return nil, nil
	}
	cs.mu.RLock()
	defer cs.mu.RUnlock()

	turn, ok := cs.turns[id]
	if !ok {
		cs.logger.Info("Call SnapshotInMemoryStore.Get with not-existing id", "id", id)
		return nil, ErrNotFound
	}

	history := slices.Clone(turn.History)
	history = append(history, turn.LatestTurn.Input...)
	history = append(history, turn.LatestTurn.Output...)

	return history, nil
}

// GetLatestResponse returns the response for the given id
func (cs *SnapshotInMemoryStore) GetLatestResponse(_ context.Context, id string) ([]json.RawMessage, error) {
	if id == "" {
		cs.logger.Info("Call SnapshotInMemoryStore.GetLatestResponse with empty id")
		return nil, nil
	}
	cs.mu.RLock()
	defer cs.mu.RUnlock()

	last, ok := cs.turns[id]
	if !ok {
		cs.logger.Info("Call SnapshotInMemoryStore.GetLatestResponse with unknown id", "id", id)
		return nil, ErrNotFound
	}

	return last.GetLatestResponse(), nil
}

// Delete removes the turn with the given ID. Children with PreviousResponseID
// pointing at this row are left dangling (Get on them will return
// ErrBrokenChain). O(1).
func (cs *SnapshotInMemoryStore) Delete(_ context.Context, id string) error {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if _, ok := cs.turns[id]; !ok {
		return ErrNotFound
	}
	delete(cs.turns, id)
	return nil
}

func (cs *SnapshotInMemoryStore) Print(logger logr.Logger) {
	cs.mu.RLock()
	defer cs.mu.RUnlock()

	logger.Info("SnapshotInMemoryStore contents", "count", len(cs.turns))
	for id, turn := range cs.turns {
		logger.Info("Turn", "id", id, "history", turn.History, "latest", turn.LatestTurn.AsString())
	}
}
