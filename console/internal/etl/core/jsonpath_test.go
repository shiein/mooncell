package core

import "testing"

func TestJSONPathSupportsDotAndBracketIndexes(t *testing.T) {
	data := map[string]any{"items": []any{map[string]any{"id": "fixture"}}}
	for _, path := range []string{"items[0].id", "$.items.0.id"} {
		if value, ok := LookupJSONPath(data, SplitJSONPath(path)); !ok || value != "fixture" {
			t.Errorf("%s => %v, %t", path, value, ok)
		}
	}
	if _, ok := LookupJSONPath(data, SplitJSONPath("items[1].id")); ok {
		t.Fatal("out-of-range array index resolved")
	}
}
