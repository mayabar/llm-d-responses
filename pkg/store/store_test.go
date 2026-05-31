package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/llm-d/llm-d-responses/pkg/store"
)

func mustSave(t *testing.T, s store.ResponseStore, r *store.StoredResponse) {
	t.Helper()
	if err := s.Save(context.Background(), r); err != nil {
		t.Fatalf("Save: %v", err)
	}
}

func TestMemoryStoreSaveGetDelete(t *testing.T) {
	ctx := context.Background()
	s := store.NewMemoryStore()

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
	if conv.ID != "resp_1" || conv.Model != "m" {
		t.Fatalf("unexpected conversation: %+v", conv)
	}
	var items []map[string]any
	if err := json.Unmarshal(conv.Items, &items); err != nil {
		t.Fatalf("Items not JSON array: %v: %s", err, conv.Items)
	}
	if len(items) != 2 {
		t.Fatalf("want 2 merged items (input+output), got %d", len(items))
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

func TestMemoryStoreSaveRejectsEmptyID(t *testing.T) {
	s := store.NewMemoryStore()
	if err := s.Save(context.Background(), &store.StoredResponse{}); err == nil {
		t.Fatalf("expected error for empty ID")
	}
}

func TestMemoryStoreGetEmptyID(t *testing.T) {
	s := store.NewMemoryStore()
	conv, err := s.Get(context.Background(), "")
	if err != nil {
		t.Fatalf("Get(\"\"): %v", err)
	}
	if conv != nil {
		t.Fatalf("want nil for empty id, got %+v", conv)
	}
}

func TestMemoryStoreGetWalksChainOldestFirst(t *testing.T) {
	ctx := context.Background()
	s := store.NewMemoryStore()
	mustSave(t, s, &store.StoredResponse{ID: "r1",
		InputItems: []byte(`[{"i":1}]`), OutputItems: []byte(`[{"o":1}]`)})
	mustSave(t, s, &store.StoredResponse{ID: "r2", PreviousResponseID: "r1",
		InputItems: []byte(`[{"i":2}]`), OutputItems: []byte(`[{"o":2}]`)})
	mustSave(t, s, &store.StoredResponse{ID: "r3", PreviousResponseID: "r2",
		InputItems: []byte(`[{"i":3}]`), OutputItems: []byte(`[{"o":3}]`),
		RawResponse: []byte(`{"id":"r3"}`)})

	conv, err := s.Get(ctx, "r3")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if conv.ID != "r3" {
		t.Fatalf("want last id r3, got %q", conv.ID)
	}
	var items []map[string]any
	if err := json.Unmarshal(conv.Items, &items); err != nil {
		t.Fatalf("Items not array: %v: %s", err, conv.Items)
	}
	if len(items) != 6 {
		t.Fatalf("want 6 items (3 turns * in+out), got %d: %s", len(items), conv.Items)
	}
	// Oldest-first, alternating in/out.
	wantOrder := []string{"i", "o", "i", "o", "i", "o"}
	wantValue := []float64{1, 1, 2, 2, 3, 3}
	for i, key := range wantOrder {
		v, ok := items[i][key]
		if !ok || v != wantValue[i] {
			t.Fatalf("item %d: want %s=%v, got %+v", i, key, wantValue[i], items[i])
		}
	}
}

func TestMemoryStoreGetBrokenChain(t *testing.T) {
	s := store.NewMemoryStore()
	mustSave(t, s, &store.StoredResponse{ID: "r2", PreviousResponseID: "missing"})
	_, err := s.Get(context.Background(), "r2")
	if !errors.Is(err, store.ErrBrokenChain) {
		t.Fatalf("want ErrBrokenChain, got %v", err)
	}
}
