package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"trip-insights/backend/internal/api"
	"trip-insights/backend/internal/config"
	"trip-insights/backend/internal/db"
	"trip-insights/backend/internal/geo"
	"trip-insights/backend/internal/job"
	"trip-insights/backend/internal/socrata"
	"trip-insights/backend/internal/weather"
)

func main() {
	runJob := flag.Bool("job", false, "run the trips sync job instead of the HTTP server")
	limit := flag.Int("limit", 0, "rows per page for the job (default: previous run's limit, else 1000; max 50000)")
	runs := flag.Int("runs", 1, "number of consecutive pages the job fetches")
	year := flag.Int("year", 0, "only sync trips that started in this year (each year tracks its own offset)")
	backtest := flag.Bool("backtest", false, "replay past dates and print how often the operator insights were right (markdown)")
	noHolidays := flag.Bool("no-holidays", false, "with -backtest: leave US holidays out of the test dates")
	flag.Parse()

	cfg := config.Load()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := db.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("database: %v", err)
	}
	defer pool.Close()
	if err := db.Migrate(ctx, pool); err != nil {
		log.Fatalf("migrate: %v", err)
	}
	if err := job.BackfillWeekday(ctx, pool); err != nil {
		log.Fatalf("backfill weekday insights: %v", err)
	}

	if *backtest {
		if err := runBacktest(ctx, pool, *noHolidays); err != nil {
			log.Fatalf("backtest: %v", err)
		}
		return
	}

	if *runJob {
		runner := &job.Runner{Pool: pool, Client: socrata.NewClient(cfg.SocrataURL, cfg.SocrataAppToken)}
		if err := runner.Run(ctx, job.Options{Limit: *limit, Runs: *runs, Year: *year}); err != nil {
			log.Fatalf("job: %v", err)
		}
		return
	}

	wt, err := weather.Load()
	if err != nil {
		log.Fatalf("weather: %v", err)
	}
	areas, err := geo.Load()
	if err != nil {
		log.Fatalf("community areas: %v", err)
	}
	server := &api.Server{Pool: pool, Weather: wt, Live: weather.NewLiveClient(cfg.WeatherURL, wt), Areas: areas}
	srv := &http.Server{Addr: ":" + cfg.Port, Handler: api.NewRouter(server, cfg.CORSOrigin)}
	go func() {
		log.Printf("API listening on :%s", cfg.Port)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("server: %v", err)
		}
	}()
	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}

func runBacktest(ctx context.Context, pool *pgxpool.Pool, noHolidays bool) error {
	wt, err := weather.Load()
	if err != nil {
		return err
	}
	areas, err := geo.Load()
	if err != nil {
		return err
	}
	rows, err := api.LoadHourlyRows(ctx, pool)
	if err != nil {
		return err
	}
	rep, err := api.RunBacktest(rows, wt, areas, api.BacktestOptions{ExcludeHolidays: noHolidays, Seed: 1})
	if err != nil {
		return err
	}
	fmt.Print(rep.Markdown())
	return nil
}
