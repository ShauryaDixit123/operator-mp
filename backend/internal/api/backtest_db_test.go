package api

// Tests against the synced Postgres data. Skipped with -short or when the database is unreachable.

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"trip-insights/backend/internal/config"
)

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if testing.Short() {
		t.Skip("database test skipped with -short")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, config.Load().DatabaseURL)
	if err == nil {
		err = pool.Ping(ctx)
	}
	if err != nil {
		t.Skipf("database not reachable: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// The backtest rebuilds the operator inputs from hourly rows; they must equal what
// production reads from the weekday tables, or the backtest would test something else.
func TestRebuiltInputsMatchWeekdayTables(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	wt, areas := tables(t)
	s := &Server{Pool: pool, Weather: wt, Areas: areas}
	fromTables, err := s.loadOpData(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := LoadHourlyRows(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	rebuilt := build(wt, rows)

	if len(rebuilt.wh) != len(fromTables.wh) {
		t.Fatalf("areas: rebuilt %d, tables %d", len(rebuilt.wh), len(fromTables.wh))
	}
	for a, wh := range fromTables.wh {
		for w := 1; w <= 7; w++ {
			if rebuilt.days[a][w] != fromTables.days[a][w] {
				t.Errorf("area %d dow %d days: rebuilt %d, table %d", a, w, rebuilt.days[a][w], fromTables.days[a][w])
			}
			for h := 0; h < 24; h++ {
				x, y := rebuilt.wh[a][w][h], wh[w][h]
				if x.trips != y.trips || x.fareN != y.fareN || math.Abs(x.fareSum-y.fareSum) > 1e-6 || math.Abs(x.tipSum-y.tipSum) > 1e-6 {
					t.Fatalf("area %d dow %d hour %d: rebuilt %+v, table %+v", a, w, h, x, y)
				}
			}
		}
		for m := 1; m <= 12; m++ {
			if rebuilt.month[a][m].trips != fromTables.month[a][m].trips || rebuilt.monthDays[a][m] != fromTables.monthDays[a][m] {
				t.Errorf("area %d month %d differs", a, m)
			}
		}
	}
}

// Replays the stored history and logs the full report (go test -run StoredData -v).
func TestBacktestOnStoredData(t *testing.T) {
	pool := testPool(t)
	wt, areas := tables(t)
	rows, err := LoadHourlyRows(context.Background(), pool)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := RunBacktest(rows, wt, areas, BacktestOptions{Seed: 1})
	if err != nil {
		t.Skipf("not enough history: %v", err)
	}
	if rep.TestDays == 0 || rep.Cells == 0 {
		t.Skip("not enough history for a test period yet")
	}
	t.Log("\n" + rep.Markdown())

	f := rep.TripsFormula
	if f.MAE < rep.NoiseFloorMAE {
		t.Errorf("formula MAE %.3f is below the Poisson noise floor %.3f: the scorer is wrong", f.MAE, rep.NoiseFloorMAE)
	}
	if f.MAE >= rep.TripsLastWeek.MAE {
		t.Errorf("formula MAE %.3f does not beat the naive same-slot-last-week %.3f", f.MAE, rep.TripsLastWeek.MAE)
	}
	if math.Abs(f.Bias) > 0.10 {
		t.Errorf("formula is biased by %+.1f%% (more than 10%%)", f.Bias*100)
	}
	if rep.SurgeFormula.Flags > 0 && rep.SurgeFormula.Precision <= rep.SurgeBaseRate {
		t.Errorf("surge precision %.2f is no better than guessing (base rate %.2f)", rep.SurgeFormula.Precision, rep.SurgeBaseRate)
	}
	if rep.MoveRecs > 0 && rep.MoveDemandHeld <= rep.MoveBaseRate {
		t.Errorf("move recommendations are no better than picking any busy-enough area (%.2f vs %.2f)", rep.MoveDemandHeld, rep.MoveBaseRate)
	}
}
