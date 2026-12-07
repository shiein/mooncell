package schedule

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	_ "modernc.org/sqlite"
	"mooncell/console/internal/etl/store"
)

func TestScheduleRetriesAfterFailedRunInsert(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if err := store.Migrate(db); err != nil {
		t.Fatal(err)
	}
	st := store.New(db)
	def, err := st.CreateDefinition(store.Definition{Kind: "workflow", Name: "fixture", Doc: json.RawMessage("{}")}, "local")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Minute)
	sc, err := st.SaveSchedule(store.Schedule{TargetID: def.ID, Name: "once", Cron: "0 * * * *", Timezone: "UTC", Enabled: true, Overlap: "parallel", Misfire: "run_once", NextFireAt: now.UnixMilli()}, "local")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TRIGGER audit_create_error BEFORE INSERT ON etl_runs BEGIN SELECT RAISE(ABORT,'fixture unable to store run'); END"); err != nil {
		t.Fatal(err)
	}
	attempts := 0
	sched := New(st, func(ctx context.Context, fire store.ScheduleFire) error {
		attempts++
		_, err := st.CreateScheduledRun(store.Run{DefinitionID: def.ID, DefinitionName: def.Name, Kind: "workflow", Revision: def.Revision, ScheduleID: fire.Schedule.ID, Snapshot: def.Doc}, fire)
		return err
	})
	sched.scan(t.Context(), now)
	afterFailure, err := st.GetSchedule(sc.ID)
	if err != nil || afterFailure.NextFireAt != sc.NextFireAt || afterFailure.LastFireAt != 0 {
		t.Fatalf("schedule moved after run insert failed: %+v, %v", afterFailure, err)
	}
	if _, err := db.Exec("DROP TRIGGER audit_create_error"); err != nil {
		t.Fatal(err)
	}
	sched.scan(t.Context(), now.Add(time.Second))
	if attempts != 1 {
		t.Fatalf("retried during backoff: attempts=%d", attempts)
	}
	sched.scan(t.Context(), now.Add(sched.tick))
	sched.scan(t.Context(), now.Add(2*sched.tick))
	after, err := st.GetSchedule(sc.ID)
	if err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRow("SELECT COUNT(id) FROM etl_runs").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if attempts != 2 || count != 1 || after.NextFireAt <= sc.NextFireAt || after.LastFireAt == 0 {
		t.Fatalf("attempts=%d runs=%d schedule=%+v", attempts, count, after)
	}
}
