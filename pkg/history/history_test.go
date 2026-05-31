package history_test

import (
	"encoding/json"
	"testing"

	"github.com/llm-d/llm-d-responses/pkg/history"
)

func TestBuildInputItemsConcatenates(t *testing.T) {
	prior := json.RawMessage(`[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"}]`)
	got, err := history.BuildInputItems(prior, json.RawMessage(`"how are you?"`))
	if err != nil {
		t.Fatalf("BuildInputItems: %v", err)
	}
	var arr []map[string]any
	if err := json.Unmarshal(got, &arr); err != nil {
		t.Fatalf("not a JSON array: %v: %s", err, got)
	}
	if len(arr) != 3 {
		t.Fatalf("want 3 items (in, out, new), got %d: %s", len(arr), got)
	}
	if arr[2]["role"] != "user" || arr[2]["content"] != "how are you?" {
		t.Fatalf("new turn not normalized to user message: %+v", arr[2])
	}
}

func TestBuildInputItemsNilPrior(t *testing.T) {
	got, err := history.BuildInputItems(nil, json.RawMessage(`"first turn"`))
	if err != nil {
		t.Fatalf("BuildInputItems: %v", err)
	}
	var arr []map[string]any
	if err := json.Unmarshal(got, &arr); err != nil {
		t.Fatalf("not a JSON array: %v: %s", err, got)
	}
	if len(arr) != 1 {
		t.Fatalf("want 1 item, got %d: %s", len(arr), got)
	}
}

func TestNormalizeInputArrayPassthrough(t *testing.T) {
	items, err := history.NormalizeInput(json.RawMessage(`[{"x":1},{"y":2}]`))
	if err != nil {
		t.Fatalf("NormalizeInput: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("want 2, got %d", len(items))
	}
}

func TestNormalizeInputNil(t *testing.T) {
	items, err := history.NormalizeInput(nil)
	if err != nil {
		t.Fatalf("NormalizeInput nil: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("want empty, got %d", len(items))
	}
}
