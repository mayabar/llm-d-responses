package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/go-logr/logr"
	"github.com/llm-d/llm-d-responses/pkg/common"
)

var _ Store = (*ChainSQLiteStore)(nil)

var chainExtraColumns []string = []string{"previous_response_id"}
var chainExtraColumnsTypes map[string]string = map[string]string{
	"previous_response_id": "TEXT NOT NULL DEFAULT ''",
}

// ChainSQLiteStore is the SQLite-backed linked-chain implementation.
// Each turn is stored once;
// Get walks previous_response_id to materialize the full conversation.
type ChainSQLiteStore struct {
	baseSQLiteStore
}

// NewChainSQLiteStore opens (or creates) a SQLite database at dbPath.
func NewChainSQLiteStore(dbPath string, logger logr.Logger) (*ChainSQLiteStore, error) {
	base, err := newBaseSQLiteStore(dbPath, "turns", chainExtraColumns, chainExtraColumnsTypes, logger)
	if err != nil {
		return nil, err
	}
	return &ChainSQLiteStore{baseSQLiteStore: *base}, nil
}

// Save inserts a single turn.
func (cs *ChainSQLiteStore) Save(_ context.Context, req *common.CreateRequest, resp *common.CreateResponse) error {
	if req == nil || resp == nil || resp.ID == "" {
		return errors.New("failed to save response: invalid input")
	}
	input, err := json.Marshal(req.Input)
	if err != nil {
		return err
	}
	output, err := json.Marshal(resp.Output)
	if err != nil {
		return err
	}

	cs.logger.Info("Saving response", "id", resp.ID, "previous_response_id", req.PreviousResponseID)

	err = cs.dbHelper.insert(resp.ID, resp.CreatedAt, req.Model, resp.Status,
		input, output, req.PreviousResponseID)
	return err
}

// Get walks previous_response_id links to the root, returning items oldest-first.
func (cs *ChainSQLiteStore) Get(_ context.Context, id string) ([]json.RawMessage, error) {
	if id == "" {
		cs.logger.Info("Call ChainSQLiteStore.Get with empty id")
		return nil, nil
	}

	history, err := walkChain(id, cs.fetchTurn)
	if errors.Is(err, ErrNotFound) {
		cs.logger.Info("Call ChainSQLiteStore.Get with not-existing id", "id", id)
	}
	return history, err
}

// GetLatestResponse returns the output items and status of the given turn.
func (cs *ChainSQLiteStore) GetLatestResponse(_ context.Context, id string) ([]json.RawMessage, string, error) {
	if id == "" {
		cs.logger.Info("Call ChainSQLiteStore.GetLatestResponse with empty id")
		return nil, "", nil
	}
	turn, err := cs.fetchTurn(id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			cs.logger.Info("Call ChainSQLiteStore.GetLatestResponse with unknown id", "id", id)
		}
		return nil, "", err
	}
	return turn.LatestTurn.Output, turn.Status, nil
}

// Delete removes a single turn by ID.
func (cs *ChainSQLiteStore) Delete(_ context.Context, id string) error {
	return cs.dbHelper.deleteById(id)
}

func (cs *ChainSQLiteStore) fetchTurn(id string) (*chainStoreEntry, error) {
	blobs, err := cs.dbHelper.queryById(id)
	if err != nil {
		return nil, err
	}

	var t chainStoreEntry

	// blobs order matches queryColumns: id, created_at, model, status, input, output, previous_response_id
	t.ID = string(blobs[0])
	createdAt, err := strconv.ParseInt(string(blobs[1]), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("invalid created_at: %w", err)
	}
	t.CreatedAt = createdAt
	t.Model = string(blobs[2])
	t.Status = string(blobs[3])
	if err := json.Unmarshal(blobs[4], &t.LatestTurn.Input); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(blobs[5], &t.LatestTurn.Output); err != nil {
		return nil, err
	}
	t.previousResponseID = string(blobs[6])
	err = nil
	return &t, err
}
