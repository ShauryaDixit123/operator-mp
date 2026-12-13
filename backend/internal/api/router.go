package api

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"trip-insights/backend/internal/geo"
	"trip-insights/backend/internal/job"
	"trip-insights/backend/internal/weather"
)

type Server struct {
	Pool    *pgxpool.Pool
	Weather *weather.Table
	Live    *weather.LiveClient
	Areas   *geo.Areas
}

func NewRouter(s *Server, corsOrigin string) *gin.Engine {
	r := gin.Default()
	r.Use(cors.New(cors.Config{
		AllowOrigins: []string{corsOrigin},
		AllowMethods: []string{"GET", "OPTIONS"},
		AllowHeaders: []string{"Content-Type"},
		MaxAge:       12 * time.Hour,
	}))

	api := r.Group("/api")
	api.GET("/health", s.health)
	api.GET("/jobs", s.jobs)
	api.GET("/areas", s.areas)
	api.GET("/insights/daily", s.daily)
	api.GET("/insights/hourly", s.hourly)
	api.GET("/insights/weekdays", s.weekdays)
	api.GET("/weather", s.weatherTable)
	api.GET("/weather/live", s.liveWeather)
	api.GET("/operator", s.operatorOverview)
	api.GET("/operator/areas/:area", s.operatorArea)
	return r
}

func (s *Server) health(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
	defer cancel()
	if err := s.Pool.Ping(ctx); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"status": "error", "database": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "database": "connected"})
}

type jobRun struct {
	ID           int64      `json:"id"`
	Name         string     `json:"name"`
	Offset       int64      `json:"offset"`
	Limit        int        `json:"limit"`
	Status       string     `json:"status"`
	RowsFetched  int        `json:"rows_fetched"`
	RowsInserted int        `json:"rows_inserted"`
	RowsSkipped  int        `json:"rows_skipped"`
	Error        *string    `json:"error"`
	StartedAt    time.Time  `json:"started_at"`
	FinishedAt   *time.Time `json:"finished_at"`
}

// GET /api/jobs?name=trips_sync&limit=20 — recent runs plus the window the next run will use.
func (s *Server) jobs(c *gin.Context) {
	name := c.DefaultQuery("name", job.Options{}.Name())
	limit := clampInt(c.DefaultQuery("limit", "20"), 1, 200, 20)
	ctx := c.Request.Context()
	rows, err := s.Pool.Query(ctx, `SELECT id, name, "offset", "limit", status, rows_fetched, rows_inserted,
		rows_skipped, error, started_at, finished_at FROM jobs WHERE name = $1 ORDER BY id DESC LIMIT $2`, name, limit)
	if err != nil {
		serverError(c, err)
		return
	}
	runs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (jobRun, error) {
		var j jobRun
		err := r.Scan(&j.ID, &j.Name, &j.Offset, &j.Limit, &j.Status, &j.RowsFetched, &j.RowsInserted,
			&j.RowsSkipped, &j.Error, &j.StartedAt, &j.FinishedAt)
		return j, err
	})
	if err != nil {
		serverError(c, err)
		return
	}
	next, err := job.NextWindow(ctx, s.Pool, name, 0)
	if err != nil {
		serverError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"name": name, "runs": runs, "next": next})
}

type area struct {
	CommunityArea int    `json:"community_area"`
	Name          string `json:"name"`
	Days          int    `json:"days"`
	Trips         int64  `json:"trips"`
	FirstDate     string `json:"first_date"`
	LastDate      string `json:"last_date"`
}

// GET /api/areas — every community area that has insights so far.
func (s *Server) areas(c *gin.Context) {
	rows, err := s.Pool.Query(c.Request.Context(), `SELECT community_area, COUNT(*), SUM(trip_count),
		to_char(MIN(trip_date), 'YYYY-MM-DD'), to_char(MAX(trip_date), 'YYYY-MM-DD')
		FROM area_daily_insights GROUP BY community_area ORDER BY community_area`)
	if err != nil {
		serverError(c, err)
		return
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (area, error) {
		var a area
		err := r.Scan(&a.CommunityArea, &a.Days, &a.Trips, &a.FirstDate, &a.LastDate)
		a.Name = s.Areas.Name(a.CommunityArea)
		return a, err
	})
	if err != nil {
		serverError(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

type daily struct {
	CommunityArea int      `json:"community_area"`
	Date          string   `json:"date"`
	TripCount     int      `json:"trip_count"`
	AvgFare       *float64 `json:"avg_fare"`
	FareHigh      *float64 `json:"fare_high"`
	FareLow       *float64 `json:"fare_low"`
	AvgTip        *float64 `json:"avg_tip"`
	TipHigh       *float64 `json:"tip_high"`
	TipLow        *float64 `json:"tip_low"`
	PeakHour      int      `json:"peak_hour"`
	PeakHourTrips int      `json:"peak_hour_trips"`
	LowHour       int      `json:"low_hour"`
	LowHourTrips  int      `json:"low_hour_trips"`
	HoursWithData int      `json:"hours_with_data"`
}

// GET /api/insights/daily?area=8&from=2019-01-01&to=2019-12-31
func (s *Server) daily(c *gin.Context) {
	areaID, ok := requireArea(c)
	if !ok {
		return
	}
	from := c.DefaultQuery("from", "1900-01-01")
	to := c.DefaultQuery("to", "2999-12-31")
	if !validDate(from) || !validDate(to) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "from/to must be YYYY-MM-DD"})
		return
	}
	rows, err := s.Pool.Query(c.Request.Context(), `SELECT community_area, to_char(trip_date, 'YYYY-MM-DD'),
		trip_count, avg_fare::float8, fare_high::float8, fare_low::float8, avg_tip::float8, tip_high::float8,
		tip_low::float8, peak_hour, peak_hour_trips, low_hour, low_hour_trips, hours_with_data
		FROM area_daily_insights WHERE community_area = $1 AND trip_date BETWEEN $2::date AND $3::date
		ORDER BY trip_date`, areaID, from, to)
	if err != nil {
		serverError(c, err)
		return
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (daily, error) {
		var d daily
		err := r.Scan(&d.CommunityArea, &d.Date, &d.TripCount, &d.AvgFare, &d.FareHigh, &d.FareLow, &d.AvgTip,
			&d.TipHigh, &d.TipLow, &d.PeakHour, &d.PeakHourTrips, &d.LowHour, &d.LowHourTrips, &d.HoursWithData)
		return d, err
	})
	if err != nil {
		serverError(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

type hourly struct {
	Hour      int      `json:"hour"`
	TripCount int      `json:"trip_count"`
	AvgFare   *float64 `json:"avg_fare"`
	FareHigh  *float64 `json:"fare_high"`
	FareLow   *float64 `json:"fare_low"`
	AvgTip    *float64 `json:"avg_tip"`
	TipHigh   *float64 `json:"tip_high"`
	TipLow    *float64 `json:"tip_low"`
}

// GET /api/insights/hourly?area=8&date=2019-01-01 — always 24 rows (hours without trips are zero).
func (s *Server) hourly(c *gin.Context) {
	areaID, ok := requireArea(c)
	if !ok {
		return
	}
	date := c.Query("date")
	if !validDate(date) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "date must be YYYY-MM-DD"})
		return
	}
	rows, err := s.Pool.Query(c.Request.Context(), `SELECT g.hour, COALESCE(h.trip_count, 0),
		ROUND(h.fare_sum / NULLIF(h.fare_count, 0), 2)::float8, h.fare_max::float8, h.fare_min::float8,
		ROUND(h.tip_sum / NULLIF(h.tip_count, 0), 2)::float8, h.tip_max::float8, h.tip_min::float8
		FROM generate_series(0, 23) AS g(hour)
		LEFT JOIN area_hourly_insights h
		  ON h.community_area = $1 AND h.trip_date = $2::date AND h.hour = g.hour
		ORDER BY g.hour`, areaID, date)
	if err != nil {
		serverError(c, err)
		return
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (hourly, error) {
		var h hourly
		err := r.Scan(&h.Hour, &h.TripCount, &h.AvgFare, &h.FareHigh, &h.FareLow, &h.AvgTip, &h.TipHigh, &h.TipLow)
		return h, err
	})
	if err != nil {
		serverError(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

func requireArea(c *gin.Context) (int, bool) {
	v, err := strconv.Atoi(c.Query("area"))
	if err != nil || v < 1 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "area must be a positive community area number"})
		return 0, false
	}
	return v, true
}

func validDate(s string) bool {
	_, err := time.Parse("2006-01-02", s)
	return err == nil
}

func clampInt(s string, lo, hi, def int) int {
	v, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return max(lo, min(hi, v))
}

func serverError(c *gin.Context, err error) {
	_ = c.Error(err)
	c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
}

// GET /api/weather — the fixed month -> condition table used for past trips.
func (s *Server) weatherTable(c *gin.Context) { c.JSON(http.StatusOK, s.Weather) }
