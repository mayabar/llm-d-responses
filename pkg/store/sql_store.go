// Package store defines the persistence interface for stored Responses turns
// and provides an in-memory linked-chain implementation (Stage 1, Option A).
package store

import (
	"encoding/json"

	"github.com/go-logr/logr"
	_ "modernc.org/sqlite"
)

// baseSQLiteStore holds the shared SQLite connection and logger.
// Embed it in a concrete store struct and call newBaseSQLiteStore to open
// the database and run the schema creation statement.
type baseSQLiteStore struct {
	// db     *sql.DB
	dbHelper *SQLiteHelper
	logger   logr.Logger
}

func newBaseSQLiteStore(dbPath, tableName string, extraColumns []string, extraColumnTypes map[string]string, logger logr.Logger) (*baseSQLiteStore, error) {
	dbHelper := &SQLiteHelper{}
	if err := dbHelper.Init(dbPath, tableName, extraColumns, extraColumnTypes); err != nil {
		return nil, err
	}
	return &baseSQLiteStore{dbHelper: dbHelper, logger: logger}, nil
}

// StoreEntry contains the full history of the request
type baseStoreEntry struct {
	ID         string
	CreatedAt  int64
	Model      string
	Status     string
	LatestTurn Turn
}

func (bse *baseStoreEntry) GetLatestResponse() ([]json.RawMessage, string) {
	return bse.LatestTurn.Output, bse.Status
}
