package weather

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// Live weather for Chicago from Open-Meteo (free, no API key), mapped onto the
// same conditions used for historical trips so the two can be compared.

const (
	chicagoLat = 41.8781
	chicagoLon = -87.6298
	cacheTTL   = 10 * time.Minute
)

type Reading struct {
	Time           string  `json:"time"`
	Hour           int     `json:"hour"`
	TempC          float64 `json:"temp_c"`
	PrecipMM       float64 `json:"precip_mm"`
	PrecipProbPct  *int    `json:"precip_prob_pct,omitempty"`
	WeatherCode    int     `json:"weather_code"`
	Description    string  `json:"description"`
	Condition      string  `json:"condition"`
	ConditionLabel string  `json:"condition_label"`
}

type Live struct {
	Source   string    `json:"source"` // "open-meteo" or "seasonal-fallback"
	Error    string    `json:"error,omitempty"`
	Current  Reading   `json:"current"`
	Upcoming []Reading `json:"upcoming"` // next hours
	Fetched  time.Time `json:"fetched_at"`
}

type LiveClient struct {
	BaseURL string
	HTTP    *http.Client
	table   *Table

	mu     sync.Mutex
	cached *Live
}

func NewLiveClient(baseURL string, t *Table) *LiveClient {
	return &LiveClient{BaseURL: baseURL, HTTP: &http.Client{Timeout: 8 * time.Second}, table: t}
}

// Get returns cached live weather (refreshed every 10 minutes). If Open-Meteo is
// unreachable it falls back to the month's assumed condition so callers always get an answer.
func (c *LiveClient) Get(ctx context.Context, now time.Time) *Live {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cached != nil && time.Since(c.cached.Fetched) < cacheTTL {
		return c.cached
	}
	live, err := c.fetch(ctx)
	if err != nil {
		if c.cached != nil { // keep serving the last good reading
			return c.cached
		}
		m := c.table.ForMonth(now.Month())
		r := Reading{Time: now.Format("2006-01-02T15:04"), Hour: now.Hour(), TempC: m.AvgTempC, Description: "Typical for the month",
			Condition: m.Condition, ConditionLabel: c.table.Conditions[m.Condition].Label}
		return &Live{Source: "seasonal-fallback", Error: err.Error(), Current: r, Fetched: time.Now()}
	}
	c.cached = live
	return live
}

func (c *LiveClient) fetch(ctx context.Context) (*Live, error) {
	q := url.Values{}
	q.Set("latitude", fmt.Sprint(chicagoLat))
	q.Set("longitude", fmt.Sprint(chicagoLon))
	q.Set("current", "temperature_2m,precipitation,weather_code")
	q.Set("hourly", "temperature_2m,precipitation_probability,precipitation,weather_code")
	q.Set("forecast_hours", "4")
	q.Set("timezone", "America/Chicago")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("open-meteo: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("open-meteo returned %d", resp.StatusCode)
	}
	var body struct {
		Current struct {
			Time          string  `json:"time"`
			Temperature2m float64 `json:"temperature_2m"`
			Precipitation float64 `json:"precipitation"`
			WeatherCode   int     `json:"weather_code"`
		} `json:"current"`
		Hourly struct {
			Time          []string  `json:"time"`
			Temperature2m []float64 `json:"temperature_2m"`
			PrecipProb    []*int    `json:"precipitation_probability"`
			Precipitation []float64 `json:"precipitation"`
			WeatherCode   []int     `json:"weather_code"`
		} `json:"hourly"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("decode open-meteo: %w", err)
	}
	cur := c.reading(body.Current.Time, body.Current.Temperature2m, body.Current.Precipitation, nil, body.Current.WeatherCode)
	live := &Live{Source: "open-meteo", Current: cur, Fetched: time.Now()}
	h := body.Hourly
	for i := range h.Time {
		if i >= len(h.Temperature2m) || i >= len(h.Precipitation) || i >= len(h.WeatherCode) {
			break
		}
		var prob *int
		if i < len(h.PrecipProb) {
			prob = h.PrecipProb[i]
		}
		r := c.reading(h.Time[i], h.Temperature2m[i], h.Precipitation[i], prob, h.WeatherCode[i])
		if r.Time[:13] <= cur.Time[:13] { // skip the current hour
			continue
		}
		live.Upcoming = append(live.Upcoming, r)
	}
	return live, nil
}

func (c *LiveClient) reading(ts string, temp, precip float64, prob *int, code int) Reading {
	hour := 0
	if t, err := time.Parse("2006-01-02T15:04", ts); err == nil {
		hour = t.Hour()
	}
	cond := Classify(temp, code)
	return Reading{Time: ts, Hour: hour, TempC: temp, PrecipMM: precip, PrecipProbPct: prob, WeatherCode: code,
		Description: describe(code), Condition: cond, ConditionLabel: c.table.Conditions[cond].Label}
}

// Classify maps live weather onto the historical conditions:
// snow or near-freezing -> cold; rain/storms -> monsoon; else by temperature.
func Classify(tempC float64, code int) string {
	switch {
	case isSnow(code) || tempC <= 5:
		return "cold"
	case isRain(code):
		return "monsoon"
	case tempC >= 20:
		return "summer"
	default:
		return "autumn"
	}
}

func isSnow(code int) bool { return (code >= 71 && code <= 77) || code == 85 || code == 86 }
func isRain(code int) bool {
	return (code >= 51 && code <= 67) || (code >= 80 && code <= 82) || code >= 95
}

// describe returns a short text for a WMO weather code.
func describe(code int) string {
	switch {
	case code == 0:
		return "Clear sky"
	case code <= 2:
		return "Partly cloudy"
	case code == 3:
		return "Overcast"
	case code == 45 || code == 48:
		return "Fog"
	case code >= 51 && code <= 57:
		return "Drizzle"
	case code >= 61 && code <= 67:
		return "Rain"
	case code >= 71 && code <= 77:
		return "Snow"
	case code >= 80 && code <= 82:
		return "Rain showers"
	case code == 85 || code == 86:
		return "Snow showers"
	case code >= 95:
		return "Thunderstorm"
	default:
		return "Unknown"
	}
}
