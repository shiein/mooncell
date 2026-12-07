package steps_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mooncell/console/internal/etl/core"
	"mooncell/console/internal/etl/pipeline"
)

func TestCSVOutputPreservesPreviousFileWhenConversionFails(t *testing.T) {
	dir := t.TempDir()
	e := withFileRoot(core.MapEnv{}, dir)
	old := "id\nprevious-successful-delivery\n"
	input := "id\n" + strings.Repeat("7\n", 8192) + "\"unterminated\n"
	for name, body := range map[string]string{"in.csv": input, "out.csv": old} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	def := &pipeline.Definition{Nodes: []pipeline.Node{
		node("in", "csv_input", map[string]any{"path": "in.csv", "hasHeader": true, "fields": []map[string]string{{"name": "id", "kind": "integer"}}}),
		node("out", "csv_output", map[string]any{"path": "out.csv", "header": true}),
	}, Hops: []pipeline.Hop{hop("in", "main", "out")}}
	res := run(t, e, def, nil)
	data, err := os.ReadFile(filepath.Join(dir, "out.csv"))
	if err != nil || res.Err == nil {
		t.Fatalf("read=%v run=%v", err, res.Err)
	}
	if string(data) != old {
		t.Fatalf("failed run replaced the previous result, output is %d bytes", len(data))
	}
	leftovers, err := filepath.Glob(filepath.Join(dir, ".mc-etl-csv-*"))
	if err != nil || len(leftovers) != 0 {
		t.Fatalf("staged output not cleaned: %v, %v", leftovers, err)
	}
}
