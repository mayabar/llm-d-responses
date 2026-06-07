package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/go-logr/logr"
	"github.com/llm-d/llm-d-responses/pkg/common"
	_ "modernc.org/sqlite"
)

var _ Store = (*SnapshotSQLiteStore)(nil)

const snapshotSchema = `
CREATE TABLE IF NOT EXISTS turns (
	id         TEXT PRIMARY KEY,
	created_at INTEGER NOT NULL,
	model      TEXT NOT NULL,
	status     TEXT NOT NULL,
	input      BLOB NOT NULL,
	output     BLOB NOT NULL,
	history    BLOB NOT NULL
);`

// SnapshotSQLiteStore is the SQLite-backed snapshot implementation.
// Each turn stores its full cumulative conversation history so Get is a
// single row lookup.
type SnapshotSQLiteStore struct {
	db     *sql.DB
	logger logr.Logger
}

// NewSnapshotSQLiteStore opens (or creates) a SQLite database at dbPath.
func NewSnapshotSQLiteStore(dbPath string, logger logr.Logger) (*SnapshotSQLiteStore, error) {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(snapshotSchema); err != nil {
		return nil, err
	}
	return &SnapshotSQLiteStore{db: db, logger: logger}, nil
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

	_, err = ss.db.Exec(
		`INSERT OR REPLACE INTO turns (id, created_at, model, status, input, output, history)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		resp.ID, resp.CreatedAt, req.Model, resp.Status, input, output, history,
	)
	return err
}

// Get returns the full conversation: stored history followed by this turn's
// input and output. O(1) — single row lookup.
func (ss *SnapshotSQLiteStore) Get(_ context.Context, id string) ([]json.RawMessage, error) {
	if id == "" {
		ss.logger.Info("Call SnapshotSQLiteStore.Get with empty id")
		return nil, nil
	}
	row := ss.db.QueryRow(`SELECT input, output, history FROM turns WHERE id = ?`, id)
	var inputBlob, outputBlob, historyBlob []byte
	if err := row.Scan(&inputBlob, &outputBlob, &historyBlob); errors.Is(err, sql.ErrNoRows) {
		ss.logger.Info("Call SnapshotSQLiteStore.Get with not-existing id", "id", id)
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}

	var hist, input, output []json.RawMessage
	if err := json.Unmarshal(historyBlob, &hist); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(inputBlob, &input); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(outputBlob, &output); err != nil {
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
	if id == "" {
		ss.logger.Info("Call SnapshotSQLiteStore.GetLatestResponse with empty id")
		return nil, "", nil
	}
	row := ss.db.QueryRow(`SELECT output, status FROM turns WHERE id = ?`, id)
	var outputBlob []byte
	var status string
	if err := row.Scan(&outputBlob, &status); errors.Is(err, sql.ErrNoRows) {
		ss.logger.Info("Call SnapshotSQLiteStore.GetLatestResponse with unknown id", "id", id)
		return nil, "", ErrNotFound
	} else if err != nil {
		return nil, "", err
	}
	var output []json.RawMessage
	if err := json.Unmarshal(outputBlob, &output); err != nil {
		return nil, "", err
	}
	return output, status, nil
}

// Delete removes the turn with the given ID.
// Children are unaffected: they snapshotted this turn's history at save time.
func (ss *SnapshotSQLiteStore) Delete(_ context.Context, id string) error {
	res, err := ss.db.Exec(`DELETE FROM turns WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}
