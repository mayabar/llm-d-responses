package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

var baseColumns []string = []string{"id", "created_at", "model", "status", "input", "output"}
var baseColumnsTypes map[string]string = map[string]string{
	"id":         "TEXT PRIMARY KEY",
	"created_at": "INTEGER NOT NULL",
	"model":      "TEXT NOT NULL",
	"status":     "TEXT NOT NULL",
	"input":      "BLOB NOT NULL",
	"output":     "BLOB NOT NULL",
}

type SQLiteHelper struct {
	db         *sql.DB
	tableName  string
	deleteStmt string
	insertStmt string
	queryStmt  string
	columnsNum int
}

func (s *SQLiteHelper) Init(dbPath, tableName string, extraColumns []string, extraColumnTypes map[string]string) error {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return err
	}

	s.tableName = tableName
	s.db = db
	s.columnsNum = len(baseColumns) + len(extraColumns)

	createStmt, err := s.buildCreateStatement(extraColumns, extraColumnTypes)
	if err != nil {
		return err
	}

	if _, err := db.Exec(createStmt); err != nil {
		return err
	}

	s.deleteStmt = fmt.Sprintf(`DELETE FROM %s WHERE id = ?`, s.tableName)
	s.insertStmt = s.buildInsertStatement(extraColumns)
	s.queryStmt = s.buildQueryStatement(extraColumns)

	return nil
}

func (s *SQLiteHelper) deleteById(id string) error {
	res, err := s.db.Exec(s.deleteStmt, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *SQLiteHelper) insert(values ...interface{}) error {
	_, err := s.db.Exec(s.insertStmt, values...)
	return err
}

func (s *SQLiteHelper) queryById(id string) ([][]byte, error) {
	row := s.db.QueryRow(s.queryStmt, id)

	blobs := make([][]byte, s.columnsNum)
	dest := make([]any, s.columnsNum)
	for i := range blobs {
		dest[i] = &blobs[i]
	}

	if err := row.Scan(dest...); errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	return blobs, nil
}

func (cs *SQLiteHelper) buildCreateStatement(extraColumns []string, extraColumnTypes map[string]string) (string, error) {
	defs := make([]string, 0, cs.columnsNum)

	for _, col := range baseColumns {
		t, ok := baseColumnsTypes[col]
		if !ok {
			return "", fmt.Errorf("column %q missing from baseColumnTypes", col)
		}
		defs = append(defs, col+" "+t)
	}
	for _, col := range extraColumns {
		t, ok := extraColumnTypes[col]
		if !ok {
			return "", fmt.Errorf("column %q missing from extraColumnTypes", col)
		}
		defs = append(defs, col+" "+t)
	}
	stmt := fmt.Sprintf(
		"CREATE TABLE IF NOT EXISTS %s (%s);",
		cs.tableName,
		strings.Join(defs, ","),
	)
	fmt.Printf("Create statement:\n%s\n", stmt)
	return stmt, nil
}

func (cs *SQLiteHelper) buildInsertStatement(extraColumns []string) string {
	// create a list of all columns in the table
	columns := make([]string, 0, cs.columnsNum)
	columns = append(columns, baseColumns...)
	columns = append(columns, extraColumns...)

	// create a string for values placeholders
	placeholders := strings.TrimSuffix(strings.Repeat("?, ", cs.columnsNum), ", ")

	stmt := fmt.Sprintf(
		"INSERT OR REPLACE INTO %s (%s) VALUES (%s)",
		cs.tableName,
		strings.Join(columns, ", "),
		placeholders,
	)
	fmt.Printf("Insert statement:\n%s\n", stmt)
	return stmt
}

func (cs *SQLiteHelper) buildQueryStatement(extraColumns []string) string {
	// create a list of all columns in the table
	columns := make([]string, 0, cs.columnsNum)
	columns = append(columns, baseColumns...)
	columns = append(columns, extraColumns...)

	stmt := fmt.Sprintf("SELECT %s FROM %s WHERE id = ?", strings.Join(columns, ", "), cs.tableName)
	fmt.Printf("Query statement:\n%s\n", stmt)
	return stmt
}
