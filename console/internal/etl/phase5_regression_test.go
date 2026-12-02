package etl

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"mooncell/console/internal/etl/actions"
	"mooncell/console/internal/etl/core"
	"mooncell/console/internal/etl/store"
	"mooncell/console/internal/etl/workflow"
)

func TestPhase5ServiceRegressions(t *testing.T) {
	t.Run("importDefinition rejects blank name and wrong-kind definition map", func(t *testing.T) {
		h := newHarness(t)
		h.user, h.role = "admin", "admin"

		// Create a pipeline definition
		var created store.Definition
		if code := h.call("POST", "/api/etl/definitions", map[string]any{"kind": "pipeline", "name": "target_pl"}, &created); code != 200 {
			t.Fatalf("create failed: %d", code)
		}

		// Blank name in export packet
		blankEx := map[string]any{
			"format":     exportFormat,
			"version":    exportVersion,
			"definition": map[string]any{"kind": "pipeline", "name": "   ", "doc": map[string]any{"kind": "pipeline", "nodes": []any{}, "hops": []any{}}},
		}
		if code := h.call("POST", "/api/etl/definitions/import/preview", map[string]any{"document": blankEx}, nil); code == 200 {
			t.Fatal("expected blank name import preview to fail")
		}

		// Wrong kind mapping: workflow node references "workflow": "wf_src", caller maps to "target_pl" (pipeline!)
		wfDoc, _ := json.Marshal(map[string]any{
			"kind": "workflow",
			"nodes": []any{
				map[string]any{"id": "start", "type": "start", "name": "开始", "config": map[string]any{}},
				map[string]any{"id": "sub", "type": "workflow", "name": "子作业", "config": map[string]any{"workflow": "wf_src"}},
			},
			"hops": []any{map[string]any{"id": "h1", "from": "start", "fromPort": "success", "to": "sub"}},
		})
		wrongEx := map[string]any{
			"format":     exportFormat,
			"version":    exportVersion,
			"definition": map[string]any{"kind": "workflow", "name": "wf_import", "doc": json.RawMessage(wfDoc)},
		}
		if code := h.call("POST", "/api/etl/definitions/import", map[string]any{
			"document":      wrongEx,
			"definitionMap": map[string]string{"wf_src": created.ID},
		}, nil); code == 200 {
			t.Fatal("expected wrong-kind definitionMap to fail")
		}
	})

	t.Run("pipelineHost parallel RunWorkflow calls use isolated child prefixes without depth race", func(t *testing.T) {
		h := newHarness(t)
		h.user, h.role = "admin", "admin"
		var leafWF store.Definition
		if code := h.call("POST", "/api/etl/definitions", map[string]any{"kind": "workflow", "name": "leaf"}, &leafWF); code != 200 {
			t.Fatalf("create leaf failed: %d", code)
		}
		a := &activeRun{
			run:     store.Run{ID: "r_par"},
			hub:     newHub(),
			nodes:   map[string]store.RunNode{},
			metrics: map[string]map[string]core.MetricsSnapshot{},
		}
		host := &pipelineHost{
			s:    h.s,
			a:    a,
			defs: map[string]runRef{leafWF.ID: {Kind: "workflow", Name: leafWF.Name, Revision: 1, Doc: leafWF.Doc}},
		}
		var wg sync.WaitGroup
		for _, nid := range []string{"branchA", "branchB"} {
			nid := nid
			wg.Add(1)
			go func() {
				defer wg.Done()
				ec := &workflow.ExecContext{
					RunID:  "r_par",
					NodeID: nid,
					Vars:   core.NewVars(nil),
					Log:    core.NewLogger(nil, core.LevelError),
					Env:    h.s.env(host),
				}
				if _, err := host.RunWorkflow(context.Background(), ec, leafWF.ID, nil); err != nil {
					t.Errorf("RunWorkflow %s err: %v", nid, err)
				}
			}()
		}
		wg.Wait()
		if _, ok := a.nodes["branchA/start"]; !ok {
			t.Fatal("missing branchA/start node")
		}
		if _, ok := a.nodes["branchB/start"]; !ok {
			t.Fatal("missing branchB/start node")
		}
		if host.depth != 0 {
			t.Fatalf("parent host.depth mutated to %d", host.depth)
		}
		var _ actions.PipelineRunner = host
	})
}
