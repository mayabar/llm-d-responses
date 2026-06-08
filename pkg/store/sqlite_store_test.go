package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func eachSQLiteStore(t *testing.T) []struct {
	name string
	make func() Store
} {
	t.Helper()
	return []struct {
		name string
		make func() Store
	}{
		{"chain", func() Store {
			st, err := NewChainSQLiteStore(filepath.Join(t.TempDir(), "chain.db"), logger)
			if err != nil {
				t.Fatalf("NewChainSQLiteStore: %v", err)
			}
			return st
		}},
		{"snapshot", func() Store {
			st, err := NewSnapshotSQLiteStore(filepath.Join(t.TempDir(), "snapshot.db"), logger)
			if err != nil {
				t.Fatalf("NewSnapshotSQLiteStore: %v", err)
			}
			return st
		}},
	}
}

func TestSQLiteStore_Save_RejectsNilOrMissingID(t *testing.T) {
	for _, s := range eachSQLiteStore(t) {
		t.Run(s.name, func(t *testing.T) {
			st := s.make()
			ctx := context.Background()

			if err := st.Save(ctx, nil, mkResp("r1")); err == nil {
				t.Errorf("save with nil req should fail")
			}
			if err := st.Save(ctx, mkReq(""), nil); err == nil {
				t.Errorf("save with nil resp should fail")
			}
			if err := st.Save(ctx, mkReq(""), mkResp("")); err == nil {
				t.Errorf("save with empty id should fail")
			}
		})
	}
}

func TestSQLiteStore_GetEmptyID_ReturnsNilNoError(t *testing.T) {
	for _, s := range eachSQLiteStore(t) {
		t.Run(s.name, func(t *testing.T) {
			st := s.make()
			got, err := st.Get(context.Background(), "")
			if err != nil {
				t.Errorf("get(\"\") err = %v, want nil", err)
			}
			if got != nil {
				t.Errorf("get(\"\") = %v, want nil", got)
			}
		})
	}
}

func TestSQLiteStore_GetMissing_ReturnsErrNotFound(t *testing.T) {
	for _, s := range eachSQLiteStore(t) {
		t.Run(s.name, func(t *testing.T) {
			st := s.make()
			_, err := st.Get(context.Background(), "missing")
			if !errors.Is(err, ErrNotFound) {
				t.Errorf("err = %v, want ErrNotFound", err)
			}
		})
	}
}

func TestSQLiteStore_GetLatestResponse_MissingReturnsErrNotFound(t *testing.T) {
	for _, s := range eachSQLiteStore(t) {
		t.Run(s.name, func(t *testing.T) {
			st := s.make()
			_, _, err := st.GetLatestResponse(context.Background(), "missing")
			if !errors.Is(err, ErrNotFound) {
				t.Errorf("err = %v, want ErrNotFound", err)
			}
		})
	}
}

func TestChainSQLiteStore_GetLatestResponse_EmptyIDReturnsNil(t *testing.T) {
	st, err := NewChainSQLiteStore(filepath.Join(t.TempDir(), "chain.db"), logger)
	if err != nil {
		t.Fatalf("NewChainSQLiteStore: %v", err)
	}
	got, _, err := st.GetLatestResponse(context.Background(), "")
	if err != nil || got != nil {
		t.Errorf("got=%v err=%v, want nil, nil", got, err)
	}
}

func TestSQLiteStore_DeleteMissing_ReturnsErrNotFound(t *testing.T) {
	for _, s := range eachSQLiteStore(t) {
		t.Run(s.name, func(t *testing.T) {
			st := s.make()
			if err := st.Delete(context.Background(), "missing"); !errors.Is(err, ErrNotFound) {
				t.Errorf("err = %v, want ErrNotFound", err)
			}
		})
	}
}

func TestSQLiteStore_SaveGetSingleTurn(t *testing.T) {
	for _, s := range eachSQLiteStore(t) {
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
				t.Errorf("get: %v", err)
			}
			if len(history) != 2 {
				t.Errorf("history len = %d, want 2 (1 input + 1 output)", len(history))
			}

			latest, _, err := st.GetLatestResponse(ctx, "r1")
			if err != nil {
				t.Errorf("get latest: %v", err)
			}
			if len(latest) != 1 || string(latest[0]) != `{"role":"assistant","text":"a1"}` {
				t.Errorf("latest wrong: %v", latest)
			}
		})
	}
}

func TestSQLiteStore_SaveGetMultiTurnConversation(t *testing.T) {
	for _, s := range eachSQLiteStore(t) {
		t.Run(s.name, func(t *testing.T) {
			st := s.make()
			ctx := context.Background()

			if err := st.Save(ctx, mkReq("", `"u1"`), mkResp("r1", `"a1"`)); err != nil {
				t.Fatalf("save r1: %v", err)
			}
			if err := st.Save(ctx, mkReq("r1", `"u2"`), mkResp("r2", `"a2"`)); err != nil {
				t.Fatalf("save r2: %v", err)
			}
			if err := st.Save(ctx, mkReq("r2", `"u3"`), mkResp("r3", `"a3"`)); err != nil {
				t.Fatalf("save r3: %v", err)
			}

			history, err := st.Get(ctx, "r3")
			if err != nil {
				t.Fatalf("get r3: %v", err)
			}
			if len(history) != 6 {
				t.Errorf("history len = %d, want 6", len(history))
			}

			seen := map[string]bool{}
			for _, item := range history {
				seen[string(item)] = true
			}
			for _, want := range []string{`"u1"`, `"a1"`, `"u2"`, `"a2"`, `"u3"`, `"a3"`} {
				if !seen[want] {
					t.Errorf("history missing %s; got %v", want, history)
				}
			}

			latest, _, err := st.GetLatestResponse(ctx, "r3")
			if err != nil {
				t.Errorf("GetLatestResponse r3: %v", err)
			}
			if len(latest) != 1 || string(latest[0]) != `"a3"` {
				t.Errorf("latest = %v, want [\"a3\"]", latest)
			}
		})
	}
}

func TestSQLiteStore_DeleteRemoves(t *testing.T) {
	for _, s := range eachSQLiteStore(t) {
		t.Run(s.name, func(t *testing.T) {
			st := s.make()
			ctx := context.Background()
			if err := st.Save(ctx, mkReq(""), mkResp("r1")); err != nil {
				t.Fatalf("save: %v", err)
			}
			if err := st.Delete(ctx, "r1"); err != nil {
				t.Errorf("delete: %v", err)
			}
			if _, err := st.Get(ctx, "r1"); !errors.Is(err, ErrNotFound) {
				t.Errorf("err = %v, want ErrNotFound after delete", err)
			}
		})
	}
}

func TestChainSQLiteStore_BrokenChainReturnsErrBrokenChain(t *testing.T) {
	st, err := NewChainSQLiteStore(filepath.Join(t.TempDir(), "chain.db"), logger)
	if err != nil {
		t.Fatalf("NewChainSQLiteStore: %v", err)
	}
	ctx := context.Background()

	// r1 -> r0 (parent), but r0 was never inserted.
	if err := st.Save(ctx, mkReq("r0", `"u1"`), mkResp("r1", `"a1"`)); err != nil {
		t.Fatalf("save: %v", err)
	}

	if _, err := st.Get(ctx, "r1"); !errors.Is(err, ErrBrokenChain) {
		t.Errorf("err = %v, want ErrBrokenChain", err)
	}
}

func TestChainSQLiteStore_DeleteParentDanglesChild(t *testing.T) {
	st, err := NewChainSQLiteStore(filepath.Join(t.TempDir(), "chain.db"), logger)
	if err != nil {
		t.Fatalf("NewChainSQLiteStore: %v", err)
	}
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
		t.Errorf("get r2 after delete-parent err = %v, want ErrBrokenChain", err)
	}
}

func TestSnapshotSQLiteStore_PreservesHistoryAfterParentDelete(t *testing.T) {
	st, err := NewSnapshotSQLiteStore(filepath.Join(t.TempDir(), "snapshot.db"), logger)
	if err != nil {
		t.Fatalf("NewSnapshotSQLiteStore: %v", err)
	}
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
		t.Errorf("history len = %d, want 4 (snapshot preserved)", len(history))
	}
}

func TestSnapshotSQLiteStore_SaveWithUnknownPreviousFails(t *testing.T) {
	st, err := NewSnapshotSQLiteStore(filepath.Join(t.TempDir(), "snapshot.db"), logger)
	if err != nil {
		t.Fatalf("NewSnapshotSQLiteStore: %v", err)
	}
	ctx := context.Background()
	err = st.Save(ctx, mkReq("nope", `"u"`), mkResp("r", `"a"`))
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}
