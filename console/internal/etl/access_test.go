package etl

import (
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"mooncell/console/internal/etl/conn"
	"mooncell/console/internal/etl/store"
)

func TestConnectionGrantScopesDesignAndExecution(t *testing.T) {
	h := newHarness(t)
	for _, id := range []string{"fixture_allowed", "fixture_other"} {
		_, err := h.s.st.CreateConnectionWithID(store.Connection{Config: conn.Config{
			ID: id, Name: id, DBType: "sqlite", Database: filepath.Join(t.TempDir(), "fixture.db"),
		}}, nil, "admin")
		if err != nil {
			t.Fatal(err)
		}
	}
	doc := json.RawMessage(`{"kind":"pipeline","nodes":[{"id":"src","type":"table_input","config":{"connection":"fixture_allowed","sql":"SELECT 1 AS fixture"}}]}`)
	def, err := h.s.st.CreateDefinition(store.Definition{Kind: "pipeline", Name: "fixture", Doc: doc}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.s.st.Grant("editor", def.ID, store.ModeEdit, "admin"); err != nil {
		t.Fatal(err)
	}
	if code := h.call("PUT", "/api/etl/connections/fixture_allowed/grants", map[string]any{"grants": map[string]string{"editor": "read"}}, nil); code != http.StatusOK {
		t.Fatalf("grant update returned %d", code)
	}
	h.user, h.role = "editor", "user"
	var visible struct{ Connections []store.Connection }
	if code := h.call("GET", "/api/etl/connections", nil, &visible); code != 200 || len(visible.Connections) != 1 || visible.Connections[0].ID != "fixture_allowed" {
		t.Fatalf("unexpected visible connections: %d %+v", code, visible)
	}
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{"GET", "/api/etl/connections/fixture_other/tables", nil},
		{"PUT", "/api/etl/connections/fixture_allowed/grants", map[string]any{"grants": map[string]string{}}},
		{"POST", "/api/etl/pipelines/preview", map[string]any{"nodeId": "src", "doc": json.RawMessage(`{"nodes":[{"id":"src","type":"table_input","config":{"connection":"fixture_other","sql":"SELECT 1"}}]}`)}},
		{"PUT", "/api/etl/definitions/" + def.ID, map[string]any{"revision": def.Revision, "doc": json.RawMessage(`{"kind":"pipeline","nodes":[{"id":"out","type":"table_output","config":{"connection":"fixture_allowed","table":"fixture"}}]}`)}},
	} {
		if code := h.call(tc.method, tc.path, tc.body, nil); code != http.StatusForbidden {
			t.Fatalf("%s %s returned %d", tc.method, tc.path, code)
		}
	}
	if code := h.call("POST", "/api/etl/definitions/"+def.ID+"/run", map[string]any{}, nil); code != http.StatusOK {
		t.Fatalf("granted fixed read returned %d", code)
	}
	// Changing the connection grant must take effect on the next request.
	if err := h.s.st.SetConnectionGrants("fixture_allowed", map[string]string{}); err != nil {
		t.Fatal(err)
	}
	if code := h.call("POST", "/api/etl/definitions/"+def.ID+"/run", map[string]any{}, nil); code != http.StatusForbidden {
		t.Fatalf("revoked connection still permitted a new run: %d", code)
	}
}

func TestScheduleRecordsMissingReferenceAndAdvances(t *testing.T) {
	h := newHarness(t)
	doc := json.RawMessage(`{"kind":"workflow","nodes":[{"id":"ref","type":"pipeline","config":{"pipeline":"fixture-missing"}}]}`)
	def, err := h.s.st.CreateDefinition(store.Definition{Kind: "workflow", Name: "missing fixture", Doc: doc}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	due := time.Now().Add(time.Minute).UnixMilli()
	sc, err := h.s.st.SaveSchedule(store.Schedule{TargetID: def.ID, Name: "fixture", Cron: "* * * * *",
		Enabled: true, Overlap: "parallel", NextFireAt: due}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	fire := store.ScheduleFire{Schedule: sc, FiredAt: due, Next: due + time.Minute.Milliseconds()}
	if err := h.s.fireSchedule(t.Context(), fire); err != nil {
		t.Fatal(err)
	}
	if err := h.s.fireSchedule(t.Context(), fire); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("same occurrence should not create a second run: %v", err)
	}
	after, err := h.s.st.GetSchedule(sc.ID)
	if err != nil || after.NextFireAt != fire.Next {
		t.Fatalf("occurrence did not advance: %v, %+v", err, after)
	}
	runs, err := h.s.st.ListRuns(store.RunFilter{DefinitionID: def.ID})
	if err != nil || len(runs) != 1 || runs[0].Status != store.RunFailed || runs[0].Error == "" || runs[0].FinishedAt == 0 {
		t.Fatalf("missing reference should produce one failed run: %v, %+v", err, runs)
	}
}
