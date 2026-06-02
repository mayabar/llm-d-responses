package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
)

// SnapshotStore is the cumulative-snapshot in-memory implementation. Each turn
// is stored together with the full interleaved Items array that produced it,
// so Get is O(1) and requires no traversal. The trade-off is O(N²) total
// memory for a conversation of length N. See
// design/stage1-inmemory-snapshot.md.
type SnapshotStore struct {
	mu        sync.RWMutex
	snapshots map[string]*snapshotEntry
}

// snapshotEntry is the per-turn record held by SnapshotStore. items is the
// cumulative interleaved JSON array (oldest-first, all input and output items
// across the whole conversation up to and including this turn). raw is the
// per-turn vLLM response object returned verbatim by GET /v1/responses/{id}.
type snapshotEntry struct {
	id                 string
	createdAt          int64
	model              string
	status             string
	previousResponseID string
	items              []byte
	raw                []byte
}

// NewSnapshotStore returns an empty in-memory snapshot store.
func NewSnapshotStore() *SnapshotStore {
	return &SnapshotStore{snapshots: make(map[string]*snapshotEntry)}
}

// Save inserts the turn together with the cumulative conversation that
// produced it. Two store ops, both O(1): one read of the parent (if any), one
// write of the child. Unlike ChainStore, the parent must already exist when a
// child is saved; otherwise ErrBrokenChain is returned, because the cumulative
// items can only be built from a present parent.
func (s *SnapshotStore) Save(_ context.Context, r *StoredResponse) error {
	if r == nil || r.ID == "" {
		return errors.New("Failed to save response: missing ID")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var priorItems []json.RawMessage
	if r.PreviousResponseID != "" {
		parent, ok := s.snapshots[r.PreviousResponseID]
		if !ok {
			return fmt.Errorf("%w: %s", ErrBrokenChain, r.PreviousResponseID)
		}
		decoded, err := decodeItems(parent.items)
		if err != nil {
			return fmt.Errorf("Failed to decode parent items for %q: %w", r.PreviousResponseID, err)
		}
		priorItems = decoded
	}

	turnInput, err := decodeItems(r.InputItems)
	if err != nil {
		return fmt.Errorf("Failed to decode InputItems for %q: %w", r.ID, err)
	}
	turnOutput, err := decodeItems(r.OutputItems)
	if err != nil {
		return fmt.Errorf("Failed to decode OutputItems for %q: %w", r.ID, err)
	}

	merged := make([]json.RawMessage, 0, len(priorItems)+len(turnInput)+len(turnOutput))
	merged = append(merged, priorItems...)
	merged = append(merged, turnInput...)
	merged = append(merged, turnOutput...)
	cumulative, err := json.Marshal(merged)
	if err != nil {
		return fmt.Errorf("Failed to encode cumulative items for %q: %w", r.ID, err)
	}

	entry := &snapshotEntry{
		id:                 r.ID,
		createdAt:          r.CreatedAt,
		model:              r.Model,
		status:             r.Status,
		previousResponseID: r.PreviousResponseID,
		items:              cumulative,
	}
	if len(r.RawResponse) > 0 {
		entry.raw = append([]byte(nil), r.RawResponse...)
	}
	s.snapshots[r.ID] = entry
	return nil
}

// Get returns the rolled-up conversation ending at id. O(1): a single map
// read. Returns (nil, nil) for empty id, ErrNotFound if id is missing.
func (s *SnapshotStore) Get(_ context.Context, id string) (*Conversation, error) {
	if id == "" {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	entry, ok := s.snapshots[id]
	if !ok {
		return nil, ErrNotFound
	}
	conv := &Conversation{
		ID:                 entry.id,
		CreatedAt:          entry.createdAt,
		Model:              entry.model,
		Status:             entry.status,
		PreviousResponseID: entry.previousResponseID,
		Items:              append(json.RawMessage(nil), entry.items...),
	}
	if len(entry.raw) > 0 {
		conv.RawResponse = append(json.RawMessage(nil), entry.raw...)
	}
	return conv, nil
}

// Delete removes the turn with the given ID. Children are unaffected because
// each snapshot already holds its own cumulative conversation. O(1).
func (s *SnapshotStore) Delete(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.snapshots[id]; !ok {
		return ErrNotFound
	}
	delete(s.snapshots, id)
	return nil
}
