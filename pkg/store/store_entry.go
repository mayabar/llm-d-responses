package store

import (
	"encoding/json"
	"slices"

	"github.com/llm-d/llm-d-responses/pkg/common"
)

// StoreEntry contains the full history of the request
type baseStoreEntry struct {
	ID         string
	CreatedAt  int64
	Model      string
	Status     string
	LatestTurn common.LatestTurn
}

func (se *baseStoreEntry) GetLatestResponse() []json.RawMessage {
	return se.LatestTurn.Output
}

type ChainStoreEntry struct {
	baseStoreEntry
	PreviousResponseID string
}

func (ce *ChainStoreEntry) GetPreviousResponseID() string {
	return ce.PreviousResponseID
}

type SnapshotStoreEntry struct {
	baseStoreEntry
	History []json.RawMessage
}

func (se *SnapshotStoreEntry) GetHistory() []json.RawMessage {
	return slices.Clone(se.History)
}
