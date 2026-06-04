package store

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	"github.com/llm-d/llm-d-responses/pkg/common"
)

// newStore returns each Store implementation under a label so tests can run
// the same scenarios against both.
func eachStore(t *testing.T) []struct {
	name string
	make func() Store
} {
	t.Helper()
	return []struct {
		name string
		make func() Store
	}{
		{"chain", func() Store { return NewChainInMemoryStore(logr.Discard()) }},
		{"snapshot", func() Store { return NewSnapshotInMemoryStore(logr.Discard()) }},
	}
}

func mkReq(prevID string, inputs ...string) *common.CreateRequest {
	in := make([]json.RawMessage, 0, len(inputs))
	for _, s := range inputs {
		in = append(in, json.RawMessage(s))
	}
	return &common.CreateRequest{
		Model:              "m",
		Input:              in,
		PreviousResponseID: prevID,
	}
}

func mkResp(id string, outputs ...string) *common.CreateResponse {
	out := make([]json.RawMessage, 0, len(outputs))
	for _, s := range outputs {
		out = append(out, json.RawMessage(s))
	}
	return &common.CreateResponse{
		ID:        id,
		CreatedAt: 1700000000,
		Status:    "completed",
		Model:     "m",
		Output:    out,
	}
}

func TestStore_Save_RejectsNilOrMissingID(t *testing.T) {
	for _, s := range eachStore(t) {
		t.Run(s.name, func(t *testing.T) {
			st := s.make()
			ctx := context.Background()

			if err := st.Save(ctx, nil, mkResp("r1")); err == nil {
				t.Fatalf("save with nil req should fail")
			}
			if err := st.Save(ctx, mkReq(""), nil); err == nil {
				t.Fatalf("save with nil resp should fail")
			}
			if err := st.Save(ctx, mkReq(""), mkResp("")); err == nil {
				t.Fatalf("save with empty id should fail")
			}
		})
	}
}

func TestStore_GetEmptyID_ReturnsNilNoError(t *testing.T) {
	for _, s := range eachStore(t) {
		t.Run(s.name, func(t *testing.T) {
			st := s.make()
			got, err := st.Get(context.Background(), "")
			if err != nil {
				t.Fatalf("get(\"\") err = %v, want nil", err)
			}
			if got != nil {
				t.Fatalf("get(\"\") = %v, want nil", got)
			}
		})
	}
}

func TestStore_GetMissing_ReturnsErrNotFound(t *testing.T) {
	for _, s := range eachStore(t) {
		t.Run(s.name, func(t *testing.T) {
			st := s.make()
			_, err := st.Get(context.Background(), "missing")
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("err = %v, want ErrNotFound", err)
			}
		})
	}
}

func TestStore_GetLatestResponse_EmptyAndMissing(t *testing.T) {
	for _, s := range eachStore(t) {
		t.Run(s.name, func(t *testing.T) {
			st := s.make()
			got, err := st.GetLatestResponse(context.Background(), "")
			if err != nil || got != nil {
				t.Fatalf("empty id: got=%v err=%v", got, err)
			}
			_, err = st.GetLatestResponse(context.Background(), "missing")
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("missing err = %v, want ErrNotFound", err)
			}
		})
	}
}

func TestStore_DeleteMissing_ReturnsErrNotFound(t *testing.T) {
	for _, s := range eachStore(t) {
		t.Run(s.name, func(t *testing.T) {
			st := s.make()
			if err := st.Delete(context.Background(), "missing"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("err = %v, want ErrNotFound", err)
			}
		})
	}
}

func TestStore_SaveGetSingleTurn(t *testing.T) {
	for _, s := range eachStore(t) {
		t.Run(s.name, func(t *testing.T) {
			st := s.make()
			ctx := context.Background()

			req := mkReq("", `{"role":"user","text":"q1"}`)
			resp := mkResp("r1", `{"role":"assistant","text":"a1"}`)
			if err := st.Save(ctx, req, resp); err != nil {
				t.Fatalf("save: %v", err)
			}

			history, err := st.Get(ctx, "r1")
			if err != nil {
				t.Fatalf("get: %v", err)
			}
			if len(history) != 2 {
				t.Fatalf("history len = %d, want 2 (1 input + 1 output)", len(history))
			}

			latest, err := st.GetLatestResponse(ctx, "r1")
			if err != nil {
				t.Fatalf("get latest: %v", err)
			}
			if len(latest) != 1 || string(latest[0]) != `{"role":"assistant","text":"a1"}` {
				t.Fatalf("latest wrong: %v", latest)
			}
		})
	}
}

func TestStore_SaveGetMultiTurnConversation(t *testing.T) {
	for _, s := range eachStore(t) {
		t.Run(s.name, func(t *testing.T) {
			st := s.make()
			ctx := context.Background()

			// Turn 1: 1 in + 1 out
			if err := st.Save(ctx, mkReq("", `"u1"`), mkResp("r1", `"a1"`)); err != nil {
				t.Fatalf("save r1: %v", err)
			}
			// Turn 2 chains on r1: 1 in + 1 out
			if err := st.Save(ctx, mkReq("r1", `"u2"`), mkResp("r2", `"a2"`)); err != nil {
				t.Fatalf("save r2: %v", err)
			}
			// Turn 3 chains on r2: 1 in + 1 out
			if err := st.Save(ctx, mkReq("r2", `"u3"`), mkResp("r3", `"a3"`)); err != nil {
				t.Fatalf("save r3: %v", err)
			}

			history, err := st.Get(ctx, "r3")
			if err != nil {
				t.Fatalf("get r3: %v", err)
			}
			if len(history) != 6 {
				t.Fatalf("history len = %d, want 6", len(history))
			}

			// Spot-check that all six items appear (order varies between
			// implementations: snapshot is oldest-first; chain walks
			// newest-first). Using a set is enough for the contract here.
			seen := map[string]bool{}
			for _, item := range history {
				seen[string(item)] = true
			}
			for _, want := range []string{`"u1"`, `"a1"`, `"u2"`, `"a2"`, `"u3"`, `"a3"`} {
				if !seen[want] {
					t.Fatalf("history missing %s; got %v", want, history)
				}
			}

			// Latest is just the last assistant output.
			latest, _ := st.GetLatestResponse(ctx, "r3")
			if len(latest) != 1 || string(latest[0]) != `"a3"` {
				t.Fatalf("latest = %v, want [\"a3\"]", latest)
			}
		})
	}
}

func TestStore_DeleteRemoves(t *testing.T) {
	for _, s := range eachStore(t) {
		t.Run(s.name, func(t *testing.T) {
			st := s.make()
			ctx := context.Background()
			if err := st.Save(ctx, mkReq(""), mkResp("r1")); err != nil {
				t.Fatalf("save: %v", err)
			}
			if err := st.Delete(ctx, "r1"); err != nil {
				t.Fatalf("delete: %v", err)
			}
			if _, err := st.Get(ctx, "r1"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("err = %v, want ErrNotFound after delete", err)
			}
		})
	}
}

func TestChainInMemoryStore_BrokenChainReturnsErrBrokenChain(t *testing.T) {
	st := NewChainInMemoryStore(logr.Discard())
	ctx := context.Background()

	// r1 -> r0 (parent), but r0 was never inserted.
	if err := st.Save(ctx, mkReq("r0", `"u1"`), mkResp("r1", `"a1"`)); err != nil {
		t.Fatalf("save: %v", err)
	}

	if _, err := st.Get(ctx, "r1"); !errors.Is(err, ErrBrokenChain) {
		t.Fatalf("err = %v, want ErrBrokenChain", err)
	}
}

func TestChainInMemoryStore_DeleteParentDanglesChild(t *testing.T) {
	st := NewChainInMemoryStore(logr.Discard())
	ctx := context.Background()

	if err := st.Save(ctx, mkReq(""), mkResp("r1")); err != nil {
		t.Fatalf("save r1: %v", err)
	}
	if err := st.Save(ctx, mkReq("r1"), mkResp("r2")); err != nil {
		t.Fatalf("save r2: %v", err)
	}
	if err := st.Delete(ctx, "r1"); err != nil {
		t.Fatalf("delete r1: %v", err)
	}

	if _, err := st.Get(ctx, "r2"); !errors.Is(err, ErrBrokenChain) {
		t.Fatalf("get r2 after delete-parent err = %v, want ErrBrokenChain", err)
	}
}

func TestSnapshotInMemoryStore_PreservesHistoryAfterParentDelete(t *testing.T) {
	// Snapshot mode copies the parent history into each entry, so deleting the
	// parent must not break Get on a child.
	st := NewSnapshotInMemoryStore(logr.Discard())
	ctx := context.Background()

	if err := st.Save(ctx, mkReq("", `"u1"`), mkResp("r1", `"a1"`)); err != nil {
		t.Fatalf("save r1: %v", err)
	}
	if err := st.Save(ctx, mkReq("r1", `"u2"`), mkResp("r2", `"a2"`)); err != nil {
		t.Fatalf("save r2: %v", err)
	}
	if err := st.Delete(ctx, "r1"); err != nil {
		t.Fatalf("delete r1: %v", err)
	}

	history, err := st.Get(ctx, "r2")
	if err != nil {
		t.Fatalf("get r2 after parent delete: %v", err)
	}
	if len(history) != 4 {
		t.Fatalf("history len = %d, want 4 (snapshot preserved)", len(history))
	}
}

func TestSnapshotInMemoryStore_SaveWithUnknownPreviousFails(t *testing.T) {
	st := NewSnapshotInMemoryStore(logr.Discard())
	ctx := context.Background()
	err := st.Save(ctx, mkReq("nope", `"u"`), mkResp("r", `"a"`))
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}
