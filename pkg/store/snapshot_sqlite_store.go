package store

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/go-logr/logr"
	"github.com/llm-d/llm-d-responses/pkg/common"
)

var _ Store = (*SnapshotSQLiteStore)(nil)

var snapshotExtraColumns []string = []string{"history"}
var snapshotExtraColumnsTypes map[string]string = map[string]string{
	"history": "BLOB NOT NULL",
}

// SnapshotSQLiteStore is the SQLite-backed snapshot implementation.
// Each turn stores its full cumulative conversation history so Get is a
// single row lookup.
type SnapshotSQLiteStore struct {
	baseSQLiteStore
}

// NewSnapshotSQLiteStore opens (or creates) a SQLite database at dbPath.
func NewSnapshotSQLiteStore(dbPath string, logger logr.Logger) (*SnapshotSQLiteStore, error) {
	base, err := newBaseSQLiteStore(dbPath, "turns", snapshotExtraColumns, snapshotExtraColumnsTypes, logger)
	if err != nil {
		return nil, err
	}
	return &SnapshotSQLiteStore{baseSQLiteStore: *base}, nil
}

// Save inserts or replaces a turn. If PreviousResponseID is set, its history
// is fetched first and stored as the new turn's cumulative history.
func (ss *SnapshotSQLiteStore) Save(ctx context.Context, req *common.CreateRequest, resp *common.CreateResponse) error {
	if req == nil || resp == nil || resp.ID == "" {
		return errors.New("failed to save response: invalid input")
	}

	var priorItems []json.RawMessage
	if req.PreviousResponseID != "" {
		var err error
		priorItems, err = ss.Get(ctx, req.PreviousResponseID)
		if err != nil {
			ss.logger.Error(err, "Failed to get previous response", "id", resp.ID, "previous_response_id", req.PreviousResponseID)
			return err
		}
	}

	ss.logger.Info("Saving response", "id", resp.ID, "previous_response_id", req.PreviousResponseID)

	input, err := json.Marshal(req.Input)
	if err != nil {
		return err
	}
	output, err := json.Marshal(resp.Output)
	if err != nil {
		return err
	}
	history, err := json.Marshal(priorItems)
	if err != nil {
		return err
	}

	err = ss.dbHelper.insert(resp.ID, resp.CreatedAt, req.Model, resp.Status, input, output, history)
	return err
}

// Get returns the full conversation: stored history followed by this turn's
// input and output. O(1) — single row lookup.
func (ss *SnapshotSQLiteStore) Get(_ context.Context, id string) ([]json.RawMessage, error) {
	if id == "" {
		ss.logger.Info("Call SnapshotSQLiteStore.Get with empty id")
		return nil, nil
	}

	// blobs order: id(0), created_at(1), model(2), status(3), input(4), output(5), history(6)
	blobs, err := ss.dbHelper.queryById(id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			ss.logger.Info("Call SnapshotSQLiteStore.Get with not-existing id", "id", id)
		}
		return nil, err
	}

	var hist, input, output []json.RawMessage
	if err := json.Unmarshal(blobs[4], &input); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(blobs[5], &output); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(blobs[6], &hist); err != nil {
		return nil, err
	}
	result := make([]json.RawMessage, 0, len(hist)+len(input)+len(output))
	result = append(result, hist...)
	result = append(result, input...)
	result = append(result, output...)
	return result, nil
}

// GetLatestResponse returns the output items and status of the given turn.
func (ss *SnapshotSQLiteStore) GetLatestResponse(_ context.Context, id string) ([]json.RawMessage, string, error) {
	// blobs order: id(0), created_at(1), model(2), status(3), input(4), output(5), history(6)
	blobs, err := ss.dbHelper.queryById(id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			ss.logger.Info("Call SnapshotSQLiteStore.GetLatestResponse with unknown id", "id", id)
		}
		return nil, "", err
	}

	var output []json.RawMessage
	if err := json.Unmarshal(blobs[5], &output); err != nil {
		return nil, "", err
	}
	return output, string(blobs[3]), nil
}

// Delete removes the turn with the given ID.
// Children are unaffected: they snapshotted this turn's history at save time.
func (ss *SnapshotSQLiteStore) Delete(_ context.Context, id string) error {
	return ss.dbHelper.deleteById(id)
}
