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

var _ Store = (*ChainSQLiteStore)(nil)

const chainSchema = `
CREATE TABLE IF NOT EXISTS turns (
	id                   TEXT PRIMARY KEY,
	created_at           INTEGER NOT NULL,
	model                TEXT NOT NULL,
	status               TEXT NOT NULL,
	previous_response_id TEXT NOT NULL DEFAULT '',
	input                BLOB NOT NULL,
	output               BLOB NOT NULL
);`

// ChainSQLiteStore is the SQLite-backed linked-chain implementation.
// Each turn is stored once; Get walks previous_response_id to materialize
// the full conversation.
type ChainSQLiteStore struct {
	db     *sql.DB
	logger logr.Logger
}

// NewChainSQLiteStore opens (or creates) a SQLite database at dbPath.
func NewChainSQLiteStore(dbPath string, logger logr.Logger) (*ChainSQLiteStore, error) {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(chainSchema); err != nil {
		return nil, err
	}
	return &ChainSQLiteStore{db: db, logger: logger}, nil
}

// Save inserts or replaces a single turn.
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

	_, err = cs.db.Exec(
		`INSERT OR REPLACE INTO turns (id, created_at, model, status, previous_response_id, input, output)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		resp.ID, resp.CreatedAt, req.Model, resp.Status, req.PreviousResponseID, input, output,
	)
	return err
}

// Get walks previous_response_id links to the root, returning items oldest-first.
func (cs *ChainSQLiteStore) Get(_ context.Context, id string) ([]json.RawMessage, error) {
	if id == "" {
		cs.logger.Info("Call ChainSQLiteStore.Get with empty id")
		return nil, nil
	}

	if _, err := cs.fetchTurn(id); err != nil {
		if errors.Is(err, ErrNotFound) {
			cs.logger.Info("Call ChainSQLiteStore.Get with not-existing id", "id", id)
		}
		return nil, err
	}

	// Walk newest → oldest, then reverse.
	type pair struct{ input, output []json.RawMessage }
	var pairs []pair
	curr := id
	for curr != "" {
		t, err := cs.fetchTurn(curr)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return nil, ErrBrokenChain
			}
			return nil, err
		}
		pairs = append(pairs, pair{t.input, t.output})
		curr = t.prevID
	}

	history := make([]json.RawMessage, 0, len(pairs)*2)
	for i := len(pairs) - 1; i >= 0; i-- {
		history = append(history, pairs[i].input...)
		history = append(history, pairs[i].output...)
	}
	return history, nil
}

// GetLatestResponse returns the output items and status of the given turn.
func (cs *ChainSQLiteStore) GetLatestResponse(_ context.Context, id string) ([]json.RawMessage, string, error) {
	if id == "" {
		cs.logger.Info("Call ChainSQLiteStore.GetLatestResponse with empty id")
		return nil, "", nil
	}
	t, err := cs.fetchTurn(id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			cs.logger.Info("Call ChainSQLiteStore.GetLatestResponse with unknown id", "id", id)
		}
		return nil, "", err
	}
	return t.output, t.status, nil
}

// Delete removes a single turn by ID.
func (cs *ChainSQLiteStore) Delete(_ context.Context, id string) error {
	res, err := cs.db.Exec(`DELETE FROM turns WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

type turnRow struct {
	prevID string
	status string
	input  []json.RawMessage
	output []json.RawMessage
}

func (cs *ChainSQLiteStore) fetchTurn(id string) (*turnRow, error) {
	row := cs.db.QueryRow(
		`SELECT previous_response_id, status, input, output FROM turns WHERE id = ?`, id,
	)
	var t turnRow
	var inputBlob, outputBlob []byte
	if err := row.Scan(&t.prevID, &t.status, &inputBlob, &outputBlob); errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(inputBlob, &t.input); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(outputBlob, &t.output); err != nil {
		return nil, err
	}
	return &t, nil
}
