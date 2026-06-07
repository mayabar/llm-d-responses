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

var _ Store = (*SnapshotInMemoryStore)(nil)

type snapshotStoreEntry struct {
	baseStoreEntry
	history []json.RawMessage
}

// SnapshotInMemoryStore is the snapshot in-memory implementation.
// Each turn is stored for all conversations it belongs to;
type SnapshotInMemoryStore struct {
	mu sync.RWMutex
	// response id -> cumulative conversation history including this turn
	turns  map[string]*snapshotStoreEntry
	logger logr.Logger
}

// NewSnapshotInMemoryStore returns an empty in-memory snapshot store.
func NewSnapshotInMemoryStore(logger logr.Logger) *SnapshotInMemoryStore {
	return &SnapshotInMemoryStore{turns: make(map[string]*snapshotStoreEntry), logger: logger}
}

// Save inserts or replaces the turn. O(1).
// Returns an error if r is nil or missing required fields (ID).
func (cs *SnapshotInMemoryStore) Save(ctx context.Context, req *common.CreateRequest, resp *common.CreateResponse) error {
	if req == nil || resp == nil || resp.ID == "" {
		return errors.New("Failed to save response: invalid input")
	}

	// load previous turn if required to build cumulative conversation
	var priorItems []json.RawMessage
	var err error

	// if PreviousResponseID is not empty, load the parent turn to get its cumulative conversation history
	if req.PreviousResponseID != "" {
		priorItems, err = cs.Get(ctx, req.PreviousResponseID)
		if err != nil {
			cs.logger.Error(err, "Failed to get previous response", "id", resp.ID, "previous_response_id", req.PreviousResponseID)
			return err
		}
	}

	cs.logger.Info("Saving response", "id", resp.ID, "previous_response_id", req.PreviousResponseID)

	cs.mu.Lock()
	defer cs.mu.Unlock()

	cs.turns[resp.ID] = &snapshotStoreEntry{
		baseStoreEntry: baseStoreEntry{
			ID:        resp.ID,
			CreatedAt: resp.CreatedAt,
			Model:     req.Model,
			Status:    resp.Status,
			LatestTurn: LatestTurn{
				Input:  req.Input,
				Output: resp.Output,
			},
		},
		history: priorItems,
	}

	return nil
}

// Get walks PreviousResponseID links to the root, returning the rolled-up conversation oldest-first.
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

	// create full history including current turn by concatenating parent history
	// with current input and output
	history := slices.Clone(turn.history)
	history = append(history, turn.LatestTurn.Input...)
	history = append(history, turn.LatestTurn.Output...)

	return history, nil
}

// GetLatestResponse returns the output items and status of the given turn.
func (cs *SnapshotInMemoryStore) GetLatestResponse(_ context.Context, id string) ([]json.RawMessage, string, error) {
	if id == "" {
		cs.logger.Info("Call SnapshotInMemoryStore.GetLatestResponse with empty id")
		return nil, "", nil
	}

	cs.mu.RLock()
	defer cs.mu.RUnlock()

	last, ok := cs.turns[id]
	if !ok {
		cs.logger.Info("Call SnapshotInMemoryStore.GetLatestResponse with unknown id", "id", id)
		return nil, "", ErrNotFound
	}

	output, status := last.GetLatestResponse()
	return output, status, nil
}

// Delete removes the turn with the given ID. O(1).
// Children are unaffected: they snapshotted this turn's history at save time.
func (cs *SnapshotInMemoryStore) Delete(_ context.Context, id string) error {
	cs.mu.Lock()
	defer cs.mu.Unlock()

	if _, ok := cs.turns[id]; !ok {
		return ErrNotFound
	}
	delete(cs.turns, id)
	return nil
}
