package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/llm-d/llm-d-responses/pkg/store"
)

func TestSnapshotStoreSaveGetDelete(t *testing.T) {
	ctx := context.Background()
	s := store.NewSnapshotStore()

	mustSave(t, s, &store.StoredResponse{
		ID:          "resp_1",
		CreatedAt:   100,
		Model:       "m",
		Status:      "completed",
		InputItems:  []byte(`[{"role":"user"}]`),
		OutputItems: []byte(`[{"role":"assistant"}]`),
		RawResponse: []byte(`{"id":"resp_1"}`),
	})

	conv, err := s.Get(ctx, "resp_1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if conv.ID != "resp_1" || conv.Model != "m" || conv.Status != "completed" || conv.CreatedAt != 100 {
		t.Fatalf("unexpected conversation metadata: %+v", conv)
	}
	var items []map[string]any
	if err := json.Unmarshal(conv.Items, &items); err != nil {
		t.Fatalf("Items not JSON array: %v: %s", err, conv.Items)
	}
	if len(items) != 2 {
		t.Fatalf("want 2 cumulative items (input+output), got %d: %s", len(items), conv.Items)
	}
	if string(conv.RawResponse) != `{"id":"resp_1"}` {
		t.Fatalf("RawResponse round-trip failed: %s", conv.RawResponse)
	}

	if err := s.Delete(ctx, "resp_1"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := s.Get(ctx, "resp_1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
	if err := s.Delete(ctx, "missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound deleting missing, got %v", err)
	}
}

func TestSnapshotStoreSaveRejectsEmptyID(t *testing.T) {
	s := store.NewSnapshotStore()
	if err := s.Save(context.Background(), &store.StoredResponse{}); err == nil {
		t.Fatalf("expected error for empty ID")
	}
}

func TestSnapshotStoreGetEmptyID(t *testing.T) {
	s := store.NewSnapshotStore()
	conv, err := s.Get(context.Background(), "")
	if err != nil {
		t.Fatalf("Get(\"\"): %v", err)
	}
	if conv != nil {
		t.Fatalf("want nil for empty id, got %+v", conv)
	}
}

func TestSnapshotStoreGetMissingID(t *testing.T) {
	s := store.NewSnapshotStore()
	_, err := s.Get(context.Background(), "absent")
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

// Cumulative semantics: each saved snapshot must already contain the full
// interleaved input/output history of every prior turn, oldest-first, plus
// this turn's own input then output. Get is therefore O(1) -- it never walks.
func TestSnapshotStoreCumulativeItemsOldestFirst(t *testing.T) {
	ctx := context.Background()
	s := store.NewSnapshotStore()

	mustSave(t, s, &store.StoredResponse{ID: "r1",
		InputItems: []byte(`[{"i":1}]`), OutputItems: []byte(`[{"o":1}]`)})
	mustSave(t, s, &store.StoredResponse{ID: "r2", PreviousResponseID: "r1",
		InputItems: []byte(`[{"i":2}]`), OutputItems: []byte(`[{"o":2}]`)})
	mustSave(t, s, &store.StoredResponse{ID: "r3", PreviousResponseID: "r2",
		InputItems:  []byte(`[{"i":3}]`),
		OutputItems: []byte(`[{"o":3}]`),
		RawResponse: []byte(`{"id":"r3"}`),
	})

	// Each turn's snapshot holds its own complete cumulative conversation.
	cases := []struct {
		id        string
		wantOrder []string
		wantValue []float64
	}{
		{"r1", []string{"i", "o"}, []float64{1, 1}},
		{"r2", []string{"i", "o", "i", "o"}, []float64{1, 1, 2, 2}},
		{"r3", []string{"i", "o", "i", "o", "i", "o"}, []float64{1, 1, 2, 2, 3, 3}},
	}
	for _, tc := range cases {
		conv, err := s.Get(ctx, tc.id)
		if err != nil {
			t.Fatalf("Get(%s): %v", tc.id, err)
		}
		var items []map[string]any
		if err := json.Unmarshal(conv.Items, &items); err != nil {
			t.Fatalf("%s: Items not array: %v: %s", tc.id, err, conv.Items)
		}
		if len(items) != len(tc.wantOrder) {
			t.Fatalf("%s: want %d items, got %d: %s", tc.id, len(tc.wantOrder), len(items), conv.Items)
		}
		for i, key := range tc.wantOrder {
			v, ok := items[i][key]
			if !ok || v != tc.wantValue[i] {
				t.Fatalf("%s item %d: want %s=%v, got %+v", tc.id, i, key, tc.wantValue[i], items[i])
			}
		}
	}

	// RawResponse must remain per-turn, not cumulative -- GET /v1/responses/{id}
	// returns this turn's vLLM response only.
	conv, err := s.Get(ctx, "r3")
	if err != nil {
		t.Fatalf("Get(r3): %v", err)
	}
	if string(conv.RawResponse) != `{"id":"r3"}` {
		t.Fatalf("r3 RawResponse: want per-turn, got %s", conv.RawResponse)
	}
	conv, err = s.Get(ctx, "r1")
	if err != nil {
		t.Fatalf("Get(r1): %v", err)
	}
	if len(conv.RawResponse) != 0 {
		t.Fatalf("r1 had no RawResponse on save; want empty, got %s", conv.RawResponse)
	}
}

// Snapshot mode rejects a child whose parent is not present, because it
// cannot build the cumulative blob without it. This diverges from ChainStore,
// which stores the row and surfaces the broken link only at Get time.
func TestSnapshotStoreSaveBrokenChain(t *testing.T) {
	s := store.NewSnapshotStore()
	err := s.Save(context.Background(), &store.StoredResponse{
		ID:                 "r2",
		PreviousResponseID: "missing",
		InputItems:         []byte(`[{"i":2}]`),
		OutputItems:        []byte(`[{"o":2}]`),
	})
	if !errors.Is(err, store.ErrBrokenChain) {
		t.Fatalf("want ErrBrokenChain, got %v", err)
	}
	if _, err := s.Get(context.Background(), "r2"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("rejected save must not be persisted; want ErrNotFound, got %v", err)
	}
}

// Deleting a parent must leave its descendants fully usable -- this is the
// snapshot-mode advantage over chain mode. The child's snapshot already
// contains the parent's contribution, so it remains self-sufficient.
func TestSnapshotStoreDeleteParentLeavesChildIntact(t *testing.T) {
	ctx := context.Background()
	s := store.NewSnapshotStore()

	mustSave(t, s, &store.StoredResponse{ID: "r1",
		InputItems: []byte(`[{"i":1}]`), OutputItems: []byte(`[{"o":1}]`)})
	mustSave(t, s, &store.StoredResponse{ID: "r2", PreviousResponseID: "r1",
		InputItems: []byte(`[{"i":2}]`), OutputItems: []byte(`[{"o":2}]`)})

	if err := s.Delete(ctx, "r1"); err != nil {
		t.Fatalf("Delete(r1): %v", err)
	}

	conv, err := s.Get(ctx, "r2")
	if err != nil {
		t.Fatalf("Get(r2) after parent delete: %v", err)
	}
	var items []map[string]any
	if err := json.Unmarshal(conv.Items, &items); err != nil {
		t.Fatalf("Items not array: %v: %s", err, conv.Items)
	}
	if len(items) != 4 {
		t.Fatalf("want 4 cumulative items in r2 after r1 delete, got %d: %s", len(items), conv.Items)
	}

	// And r2 can still serve as a parent for further continuations.
	if err := s.Save(ctx, &store.StoredResponse{ID: "r3", PreviousResponseID: "r2",
		InputItems: []byte(`[{"i":3}]`), OutputItems: []byte(`[{"o":3}]`)}); err != nil {
		t.Fatalf("Save(r3) on top of orphaned r2: %v", err)
	}
	conv, err = s.Get(ctx, "r3")
	if err != nil {
		t.Fatalf("Get(r3): %v", err)
	}
	if err := json.Unmarshal(conv.Items, &items); err != nil {
		t.Fatalf("r3 Items not array: %v: %s", err, conv.Items)
	}
	if len(items) != 6 {
		t.Fatalf("want 6 cumulative items in r3, got %d: %s", len(items), conv.Items)
	}
}

// The Items slice returned by Get must be a defensive copy: the store must
// not be mutated when callers append to or overwrite the returned bytes.
func TestSnapshotStoreGetReturnsDefensiveCopy(t *testing.T) {
	ctx := context.Background()
	s := store.NewSnapshotStore()
	mustSave(t, s, &store.StoredResponse{ID: "r1",
		InputItems:  []byte(`[{"i":1}]`),
		OutputItems: []byte(`[{"o":1}]`),
		RawResponse: []byte(`{"id":"r1"}`),
	})

	conv1, err := s.Get(ctx, "r1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	// Clobber every byte the caller can see.
	for i := range conv1.Items {
		conv1.Items[i] = 'X'
	}
	for i := range conv1.RawResponse {
		conv1.RawResponse[i] = 'X'
	}

	conv2, err := s.Get(ctx, "r1")
	if err != nil {
		t.Fatalf("Get (second): %v", err)
	}
	var items []map[string]any
	if err := json.Unmarshal(conv2.Items, &items); err != nil {
		t.Fatalf("store Items corrupted by caller mutation: %v: %s", err, conv2.Items)
	}
	if string(conv2.RawResponse) != `{"id":"r1"}` {
		t.Fatalf("store RawResponse corrupted by caller mutation: %s", conv2.RawResponse)
	}
}
