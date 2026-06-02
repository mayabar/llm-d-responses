// Package store defines the persistence interface for stored Responses turns
// and provides an in-memory linked-chain implementation (Stage 1, Option A).
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
)

// ErrNotFound is returned by a ResponseStore when no row exists for the given ID.
var ErrNotFound = errors.New("response not found")

// ErrBrokenChain is returned by Get when an ancestor referenced by
// PreviousResponseID is missing from the store. The handler should surface
// this as HTTP 404 to the client.
var ErrBrokenChain = errors.New("broken response chain")

// StoredResponse is a single turn in a conversation. The conversation itself
// is reconstructed by following PreviousResponseID across rows.
//
// InputItems holds only the new input the client sent for this turn; it does
// NOT include reconstructed history. OutputItems holds the model output for
// this turn. RawResponse is the full vLLM response JSON.
type StoredResponse struct {
	ID                 string
	CreatedAt          int64
	Model              string
	Status             string
	PreviousResponseID string
	InputItems         []byte
	OutputItems        []byte
	RawResponse        []byte
}

// Conversation is the rolled-up state of a conversation at a given response
// ID, returned as a single JSON-serializable object. Items is the JSON array
// of every input+output item across the chain, oldest-first -- exactly what
// the proxy resends to vLLM as the `input` field for a continuation turn, and
// exactly what snapshot mode will persist directly per response.
type Conversation struct {
	ID                 string          `json:"id"`
	CreatedAt          int64           `json:"created_at"`
	Model              string          `json:"model"`
	Status             string          `json:"status"`
	PreviousResponseID string          `json:"previous_response_id,omitempty"`
	Items              json.RawMessage `json:"items"`
	RawResponse        json.RawMessage `json:"raw_response,omitempty"`
}

// ResponseStore persists per-turn rows and serves rolled-up conversations.
type ResponseStore interface {
	// Save inserts or replaces a single turn.
	Save(ctx context.Context, r *StoredResponse) error
	// Get returns the entire conversation ending at id as one Conversation
	// object. If id is empty returns (nil, nil). If id is missing returns
	// ErrNotFound; if an ancestor is missing returns ErrBrokenChain.
	Get(ctx context.Context, id string) (*Conversation, error)
	// Delete removes a single turn by ID.
	Delete(ctx context.Context, id string) error
}

// ChainStore is the linked-chain in-memory implementation. Each turn is stored
// once; Get walks PreviousResponseID to materialize the rolled-up conversation.
type ChainStore struct {
	mu    sync.RWMutex
	turns map[string]*StoredResponse
}

// NewChainStore returns an empty in-memory linked-chain store.
func NewChainStore() *ChainStore {
	return &ChainStore{turns: make(map[string]*StoredResponse)}
}

// Save inserts or replaces the turn. O(1).
// Returns an error if r is nil or missing required fields (ID).
func (s *ChainStore) Save(_ context.Context, r *StoredResponse) error {
	if r == nil || r.ID == "" {
		return errors.New("Failed to save response: missing ID")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Defensive copy so callers can't mutate stored state out from under us.
	cp := *r
	s.turns[r.ID] = &cp
	return nil
}

// Get walks PreviousResponseID links from id to the root and returns the
// rolled-up conversation, with Items concatenating each turn's input then
// output items oldest-first. Cost is K map lookups where K is conversation
// depth.
func (s *ChainStore) Get(_ context.Context, id string) (*Conversation, error) {
	if id == "" {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	last, ok := s.turns[id]
	if !ok {
		return nil, ErrNotFound
	}

	// Walk newest -> oldest, collecting refs.
	var ordered []*StoredResponse
	seen := make(map[string]struct{})
	cur := last
	for {
		if _, dup := seen[cur.ID]; dup {
			return nil, fmt.Errorf("Failed to load chain: cycle detected at %q", cur.ID)
		}
		seen[cur.ID] = struct{}{}
		ordered = append(ordered, cur)
		if cur.PreviousResponseID == "" {
			break
		}
		parent, ok := s.turns[cur.PreviousResponseID]
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrBrokenChain, cur.PreviousResponseID)
		}
		cur = parent
	}
	// Reverse to oldest-first.
	for i, j := 0, len(ordered)-1; i < j; i, j = i+1, j-1 {
		ordered[i], ordered[j] = ordered[j], ordered[i]
	}

	items, err := mergeItems(ordered)
	if err != nil {
		return nil, err
	}

	conv := &Conversation{
		ID:                 last.ID,
		CreatedAt:          last.CreatedAt,
		Model:              last.Model,
		Status:             last.Status,
		PreviousResponseID: last.PreviousResponseID,
		Items:              items,
	}
	if len(last.RawResponse) > 0 {
		conv.RawResponse = append(json.RawMessage(nil), last.RawResponse...)
	}
	return conv, nil
}

// Delete removes the turn with the given ID. Children with PreviousResponseID
// pointing at this row are left dangling (Get on them will return
// ErrBrokenChain). O(1).
func (s *ChainStore) Delete(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.turns[id]; !ok {
		return ErrNotFound
	}
	delete(s.turns, id)
	return nil
}

// mergeItems concatenates each turn's InputItems then OutputItems into one
// JSON array, oldest-first. Empty/nil blobs are treated as empty arrays.
func mergeItems(chain []*StoredResponse) (json.RawMessage, error) {
	out := make([]json.RawMessage, 0, len(chain)*2)
	for _, r := range chain {
		items, err := decodeItems(r.InputItems)
		if err != nil {
			return nil, fmt.Errorf("Failed to decode stored InputItems for %q: %w", r.ID, err)
		}
		out = append(out, items...)
		items, err = decodeItems(r.OutputItems)
		if err != nil {
			return nil, fmt.Errorf("Failed to decode stored OutputItems for %q: %w", r.ID, err)
		}
		out = append(out, items...)
	}
	return json.Marshal(out)
}

func decodeItems(b []byte) ([]json.RawMessage, error) {
	if len(b) == 0 {
		return nil, nil
	}
	var arr []json.RawMessage
	if err := json.Unmarshal(b, &arr); err != nil {
		return nil, err
	}
	return arr, nil
}
