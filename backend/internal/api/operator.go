package api

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"time"
	_ "time/tzdata" // America/Chicago even where the OS has no tz database

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"

	"trip-insights/backend/internal/weather"
)

// Operator insights are computed from the stored weekday rollups
// (area_weekday_hourly_insights / area_weekday_insights) plus a month-level view
// of area_hourly_insights for weather, then combined with live Chicago weather.
//
// Rules (all based on past data for this area):
//   demand index  = expected trips this hour on this weekday / area's average trips per hour
//   weather index = area trips/day under today's condition / area trips/day overall
//   fare change % = clamp(round5((demand index x weather index - 1) x 20), -15, +25)
//   surge         = one of the next 3 hours expects >= 25% more trips than now and >= 1.2x a normal hour
//   opportunity   = earnings index x demand index x weather index, for the current hour, where
//                   earnings index = area (avg fare + avg tip) / city (avg fare + avg tip), same weekday, hour +-1
//   move drivers  = opportunity >= 1.3 with earnings index >= 1.05 and demand x weather >= 1.2
//                   -> ask drivers in areas within 5 km whose own opportunity is lower to move in
// Low-volume slots are not acted on: a slot needs >= 10 past trips and >= 2
// expected trips this hour (a surge >= 5) before any fare change or move is suggested.

const (
	nearbyKM         = 5.0
	minDaysConfident = 2
	minTripsForPrice = 30
	minSlotTrips     = 10
	minExpectedAct   = 2.0
	minSurgeTrips    = 5.0
	surgeVsNow       = 1.25
	surgeVsNormal    = 1.2
	moveMinEarnings  = 1.05
	moveMinDemand    = 1.2
	moveMinScore     = 1.3
	fareSensitivity  = 20.0
	maxIncreasePct   = 25
	maxDecreasePct   = -15
)

var weekdayNames = [8]string{"", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday", "Sunday"}

func dayType(isoDow int) string {
	if isoDow >= 6 {
		return "weekend"
	}
	return "weekday"
}

type stat struct {
	trips, fareN, tipN int64
	fareSum, tipSum    float64
}

func (s *stat) add(o stat) {
	s.trips += o.trips
	s.fareN += o.fareN
	s.tipN += o.tipN
	s.fareSum += o.fareSum
	s.tipSum += o.tipSum
}
func (s stat) avgFare() *float64 { return ratio(s.fareSum, float64(s.fareN), 1) }
func (s stat) avgTip() *float64  { return ratio(s.tipSum, float64(s.tipN), 1) }

type opData struct {
	wh        map[int]*[8][24]stat // area -> ISO weekday -> hour
	days      map[int]*[8]int      // area -> weekday -> days observed
	month     map[int]*[13]stat    // area -> month
	monthDays map[int]*[13]int     // area -> month -> days with trips
	city      [8][24]stat
	wt        *weather.Table
}

func (s *Server) loadOpData(ctx context.Context) (*opData, error) {
	d := &opData{wh: map[int]*[8][24]stat{}, days: map[int]*[8]int{}, month: map[int]*[13]stat{}, monthDays: map[int]*[13]int{}, wt: s.Weather}
	rows, err := s.Pool.Query(ctx, `SELECT community_area, dow, hour, trip_count, fare_count, fare_sum::float8, tip_count, tip_sum::float8
		FROM area_weekday_hourly_insights`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var a, w, h int
		var x stat
		if err := rows.Scan(&a, &w, &h, &x.trips, &x.fareN, &x.fareSum, &x.tipN, &x.tipSum); err != nil {
			rows.Close()
			return nil, err
		}
		if d.wh[a] == nil {
			d.wh[a] = &[8][24]stat{}
		}
		d.wh[a][w][h] = x
		d.city[w][h].add(x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = s.Pool.Query(ctx, `SELECT community_area, dow, days_observed FROM area_weekday_insights`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var a, w, n int
		if err := rows.Scan(&a, &w, &n); err != nil {
			rows.Close()
			return nil, err
		}
		if d.days[a] == nil {
			d.days[a] = &[8]int{}
		}
		d.days[a][w] = n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = s.Pool.Query(ctx, `SELECT h.community_area, EXTRACT(MONTH FROM h.trip_date)::int, SUM(h.trip_count),
		SUM(h.fare_count), SUM(h.fare_sum)::float8, SUM(h.tip_count), SUM(h.tip_sum)::float8
		FROM area_hourly_insights h GROUP BY 1, 2`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var a, m int
		var x stat
		if err := rows.Scan(&a, &m, &x.trips, &x.fareN, &x.fareSum, &x.tipN, &x.tipSum); err != nil {
			rows.Close()
			return nil, err
		}
		if d.month[a] == nil {
			d.month[a] = &[13]stat{}
		}
		d.month[a][m] = x
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = s.Pool.Query(ctx, `SELECT community_area, EXTRACT(MONTH FROM trip_date)::int, COUNT(*)
		FROM area_daily_insights GROUP BY 1, 2`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var a, m, n int
		if err := rows.Scan(&a, &m, &n); err != nil {
			rows.Close()
			return nil, err
		}
		if d.monthDays[a] == nil {
			d.monthDays[a] = &[13]int{}
		}
		d.monthDays[a][m] = n
	}
	rows.Close()
	return d, rows.Err()
}

// expected trips per day for an area at a weekday + hour.
func (d *opData) expected(area, dow, hour int) *float64 {
	days := d.days[area]
	wh := d.wh[area]
	if days == nil || wh == nil || days[dow] == 0 {
		return nil
	}
	v := round2(float64(wh[dow][hour].trips) / float64(days[dow]))
	return &v
}

// normalHour is the area's average trips in an hour across all weekdays and hours.
func (d *opData) normalHour(area int) float64 {
	days, wh := d.days[area], d.wh[area]
	if days == nil || wh == nil {
		return 0
	}
	var trips int64
	var n int
	for w := 1; w <= 7; w++ {
		n += days[w]
		for h := 0; h < 24; h++ {
			trips += wh[w][h].trips
		}
	}
	if n == 0 {
		return 0
	}
	return float64(trips) / float64(n) / 24
}

// window sums an area's (or the city's, area 0) stats for hour-1..hour+1 on a weekday.
func (d *opData) window(area, dow, hour int) stat {
	var s stat
	for dh := -1; dh <= 1; dh++ {
		w, h := shift(dow, hour, dh)
		if area == 0 {
			s.add(d.city[w][h])
		} else if wh := d.wh[area]; wh != nil {
			s.add(wh[w][h])
		}
	}
	return s
}

// condition returns an area's stats and day count over the months mapped to cond.
func (d *opData) condition(area int, cond string) (stat, int) {
	var s stat
	var n int
	for m := 1; m <= 12; m++ {
		if cond != "" && d.wt.ForMonth(time.Month(m)).Condition != cond {
			continue
		}
		if ms := d.month[area]; ms != nil {
			s.add(ms[m])
		}
		if md := d.monthDays[area]; md != nil {
			n += md[m]
		}
	}
	return s, n
}

func shift(dow, hour, by int) (int, int) {
	h := hour + by
	for h < 0 {
		h += 24
		dow--
	}
	for h > 23 {
		h -= 24
		dow++
	}
	if dow < 1 {
		dow += 7
	}
	if dow > 7 {
		dow -= 7
	}
	return dow, h
}

// ---------- output types ----------

type nowInfo struct {
	LocalTime string `json:"local_time"`
	Date      string `json:"date"`
	Dow       int    `json:"dow"`
	DayName   string `json:"day_name"`
	DayType   string `json:"day_type"`
	Hour      int    `json:"hour"`
}

type slot struct {
	Dow           int      `json:"dow"`
	DayName       string   `json:"day_name"`
	Hour          int      `json:"hour"`
	ExpectedTrips *float64 `json:"expected_trips"`
	VsNowPct      *float64 `json:"vs_now_pct,omitempty"`
	DemandIndex   *float64 `json:"demand_index"`
	AvgFare       *float64 `json:"avg_fare"`
	AvgTip        *float64 `json:"avg_tip"`
}

type weatherImpact struct {
	Condition   string   `json:"condition"`
	Label       string   `json:"label"`
	HasHistory  bool     `json:"has_history"`
	Days        int      `json:"days"`
	DemandIndex *float64 `json:"demand_index"` // trips/day under condition vs overall
	FareIndex   *float64 `json:"fare_index"`
	TipIndex    *float64 `json:"tip_index"`
}

type fareAction struct {
	Action  string   `json:"action"` // increase | decrease | hold | insufficient_data
	Pct     int      `json:"pct"`
	Reasons []string `json:"reasons"`
}

type nearbyArea struct {
	Area        int      `json:"area"`
	Name        string   `json:"name"`
	KM          float64  `json:"km"`
	DemandIndex *float64 `json:"demand_index"`
	Score       *float64 `json:"score"` // its opportunity score now (nil = too little data)
}

type moveDrivers struct {
	Recommend bool         `json:"recommend"`
	Reasons   []string     `json:"reasons"`
	From      []nearbyArea `json:"from"` // areas within 5 km with a lower score, weakest first
}

type insight struct {
	Kind   string `json:"kind"`  // fare | surge | move | weather
	Level  string `json:"level"` // up | down | info
	Title  string `json:"title"`
	Detail string `json:"detail"`
}

type areaInsight struct {
	Area         int            `json:"area"`
	Name         string         `json:"name"`
	Confident    bool           `json:"confident"`
	DaysObserved int            `json:"days_observed"` // past days of this weekday
	Now          slot           `json:"now"`
	Opportunity  opportunity    `json:"opportunity"`
	FareIndex    *float64       `json:"fare_index"` // vs city, this weekday +-1h
	TipIndex     *float64       `json:"tip_index"`
	Upcoming     []slot         `json:"upcoming"`
	Surge        *slot          `json:"surge"`
	Weather      weatherImpact  `json:"weather"`
	UpcomingWx   *weatherImpact `json:"upcoming_weather,omitempty"`
	Fare         fareAction     `json:"fare"`
	Move         moveDrivers    `json:"move"`
	Insights     []insight      `json:"insights"`
}

func chicagoNow() time.Time {
	t := time.Now()
	if loc, err := time.LoadLocation("America/Chicago"); err == nil {
		t = t.In(loc)
	}
	return t
}

// requestTime is now in Chicago, or ?at=YYYY-MM-DDTHH:MM (Chicago time) to plan ahead.
func requestTime(c *gin.Context) (time.Time, bool) {
	at := c.Query("at")
	if at == "" {
		return chicagoNow(), true
	}
	loc, err := time.LoadLocation("America/Chicago")
	if err != nil {
		loc = time.UTC
	}
	t, err := time.ParseInLocation("2006-01-02T15:04", at, loc)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "at must be YYYY-MM-DDTHH:MM (Chicago time)"})
		return time.Time{}, false
	}
	return t, true
}

func nowOf(t time.Time) nowInfo {
	dow := int(t.Weekday())
	if dow == 0 {
		dow = 7
	}
	return nowInfo{LocalTime: t.Format(time.RFC3339), Date: t.Format("2006-01-02"), Dow: dow,
		DayName: weekdayNames[dow], DayType: dayType(dow), Hour: t.Hour()}
}

func (d *opData) slotAt(area, dow, hour int, normal float64) slot {
	s := slot{Dow: dow, DayName: weekdayNames[dow], Hour: hour, ExpectedTrips: d.expected(area, dow, hour)}
	if s.ExpectedTrips != nil && normal > 0 {
		s.DemandIndex = ratio(*s.ExpectedTrips, normal, 1)
	}
	if wh := d.wh[area]; wh != nil {
		s.AvgFare, s.AvgTip = wh[dow][hour].avgFare(), wh[dow][hour].avgTip()
	}
	return s
}

func (d *opData) weatherImpact(area int, cond string) weatherImpact {
	all, allDays := d.condition(area, "")
	c, cDays := d.condition(area, cond)
	wi := weatherImpact{Condition: cond, Label: d.wt.Conditions[cond].Label, Days: cDays, HasHistory: cDays > 0 && c.trips > 0}
	if wi.HasHistory && allDays > 0 && all.trips > 0 {
		wi.DemandIndex = ratio(float64(c.trips)/float64(cDays), float64(all.trips)/float64(allDays), 1)
		if f, af := c.avgFare(), all.avgFare(); f != nil && af != nil {
			wi.FareIndex = ratio(*f, *af, 1)
		}
		if t, at := c.avgTip(), all.avgTip(); t != nil && at != nil {
			wi.TipIndex = ratio(*t, *at, 1)
		}
	}
	return wi
}

// opportunity is how attractive an area is for a driver in the current hour, from
// past trips on this weekday (hour +-1 for fares/tips) and how today's weather moves demand there.
type opportunity struct {
	FareIndex     *float64 `json:"fare_index"`     // area avg fare / city avg fare
	TipIndex      *float64 `json:"tip_index"`      // area avg tip / city avg tip
	EarningsIndex *float64 `json:"earnings_index"` // area (fare + tip) / city (fare + tip)
	DemandIndex   *float64 `json:"demand_index"`   // expected trips now / area's normal hour
	WeatherIndex  float64  `json:"weather_index"`  // demand under live condition vs overall (1 if unknown)
	Score         *float64 `json:"score"`          // earnings x demand x weather
	VolumeOK      bool     `json:"volume_ok"`
}

func (d *opData) opportunity(area int, now nowInfo, cond string) opportunity {
	var o opportunity
	o.WeatherIndex = 1
	if wi := d.weatherImpact(area, cond); wi.DemandIndex != nil {
		o.WeatherIndex = *wi.DemandIndex
	}
	normal := d.normalHour(area)
	exp := d.expected(area, now.Dow, now.Hour)
	if exp != nil && normal > 0 {
		o.DemandIndex = ratio(*exp, normal, 1)
	}
	var slotTrips int64
	if wh := d.wh[area]; wh != nil {
		slotTrips = wh[now.Dow][now.Hour].trips
	}
	days := 0
	if dd := d.days[area]; dd != nil {
		days = dd[now.Dow]
	}
	o.VolumeOK = days >= minDaysConfident && slotTrips >= minSlotTrips && deref(exp) >= minExpectedAct

	aw, cw := d.window(area, now.Dow, now.Hour), d.window(0, now.Dow, now.Hour)
	if aw.fareN < minTripsForPrice || aw.tipN < minTripsForPrice {
		return o
	}
	af, cf, at, ct := aw.avgFare(), cw.avgFare(), aw.avgTip(), cw.avgTip()
	if af == nil || cf == nil || at == nil || ct == nil || *cf+*ct == 0 {
		return o
	}
	o.FareIndex = ratio(*af, *cf, 1)
	if *ct > 0 {
		o.TipIndex = ratio(*at, *ct, 1)
	}
	o.EarningsIndex = ratio(*af+*at, *cf+*ct, 1)
	if o.DemandIndex != nil {
		v := round2(*o.EarningsIndex * *o.DemandIndex * o.WeatherIndex)
		o.Score = &v
	}
	return o
}

// isSurge: a later hour is a surge when it expects at least minSurgeTrips, is
// surgeVsNormal x the area's normal hour and surgeVsNow x the current hour (now floored at 1 trip).
func isSurge(nowTrips, laterTrips, laterDemandIndex float64) bool {
	return laterTrips >= minSurgeTrips && laterDemandIndex >= surgeVsNormal &&
		laterTrips >= surgeVsNow*math.Max(nowTrips, 1)
}

// farePct turns combined demand (demand index x weather index) into a fare change:
// (combined - 1) x 20, rounded to the nearest 5, clamped to [-15, +25].
func farePct(combined float64) int {
	pct := int(math.Round((combined-1)*fareSensitivity/5) * 5)
	return max(maxDecreasePct, min(maxIncreasePct, pct))
}

func fareActionFor(pct int) string {
	switch {
	case pct >= 5:
		return "increase"
	case pct <= -5:
		return "decrease"
	default:
		return "hold"
	}
}

func (s *Server) analyze(d *opData, area int, now nowInfo, live *weather.Live) areaInsight {
	normal := d.normalHour(area)
	ai := areaInsight{Area: area, Name: s.Areas.Name(area)}
	if days := d.days[area]; days != nil {
		ai.DaysObserved = days[now.Dow]
	}
	ai.Confident = ai.DaysObserved >= minDaysConfident && normal > 0
	ai.Now = d.slotAt(area, now.Dow, now.Hour, normal)
	var slotTrips int64
	if wh := d.wh[area]; wh != nil {
		slotTrips = wh[now.Dow][now.Hour].trips
	}
	volumeOK := ai.Confident && slotTrips >= minSlotTrips && deref(ai.Now.ExpectedTrips) >= minExpectedAct

	// Earnings and opportunity right now (fare + tip vs city, demand, live weather).
	ai.Opportunity = d.opportunity(area, now, live.Current.Condition)
	ai.FareIndex, ai.TipIndex = ai.Opportunity.FareIndex, ai.Opportunity.TipIndex

	// Upcoming hours and surge.
	for i := 1; i <= 3; i++ {
		w, h := shift(now.Dow, now.Hour, i)
		sl := d.slotAt(area, w, h, normal)
		if sl.ExpectedTrips != nil && ai.Now.ExpectedTrips != nil && *ai.Now.ExpectedTrips > 0 {
			sl.VsNowPct = ratio(*sl.ExpectedTrips-*ai.Now.ExpectedTrips, *ai.Now.ExpectedTrips, 100)
		}
		ai.Upcoming = append(ai.Upcoming, sl)
		if ai.Confident && sl.ExpectedTrips != nil && sl.DemandIndex != nil &&
			isSurge(deref(ai.Now.ExpectedTrips), *sl.ExpectedTrips, *sl.DemandIndex) &&
			(ai.Surge == nil || *sl.ExpectedTrips > *ai.Surge.ExpectedTrips) {
			c := sl
			ai.Surge = &c
		}
	}

	// Weather: now and, if it changes, the upcoming condition.
	ai.Weather = d.weatherImpact(area, live.Current.Condition)
	for _, r := range live.Upcoming {
		if r.Condition != live.Current.Condition {
			w := d.weatherImpact(area, r.Condition)
			ai.UpcomingWx = &w
			break
		}
	}

	// Fare action.
	ai.Fare = fareAction{Action: "insufficient_data"}
	if !ai.Confident || ai.Now.DemandIndex == nil {
		ai.Fare.Reasons = []string{fmt.Sprintf("Only %d past %ss of data for this area", ai.DaysObserved, now.DayName)}
	} else if !volumeOK {
		ai.Fare.Action = "hold"
		ai.Fare.Reasons = []string{fmt.Sprintf("Low volume: ~%s trips expected this hour on %ss (%d past trips in this slot), too few to reprice",
			fmtNum(deref(ai.Now.ExpectedTrips)), now.DayName, slotTrips)}
	} else {
		combined := *ai.Now.DemandIndex
		ai.Fare.Reasons = append(ai.Fare.Reasons, fmt.Sprintf("%s %s: ~%s trips expected this hour, %.1f× this area's normal hour (%d past %ss)",
			now.DayName, hourLabel(now.Hour), fmtNum(*ai.Now.ExpectedTrips), *ai.Now.DemandIndex, ai.DaysObserved, now.DayName))
		if ai.Weather.DemandIndex != nil {
			combined *= *ai.Weather.DemandIndex
			ai.Fare.Reasons = append(ai.Fare.Reasons, fmt.Sprintf("%s weather: demand here is usually %s normal",
				ai.Weather.Label, pctWords(*ai.Weather.DemandIndex)))
		} else {
			ai.Fare.Reasons = append(ai.Fare.Reasons, fmt.Sprintf("No past %s trips here yet, weather not factored in", lower(ai.Weather.Label)))
		}
		ai.Fare.Pct = farePct(combined)
		ai.Fare.Action = fareActionFor(ai.Fare.Pct)
		if ai.Surge != nil && ai.Fare.Action != "increase" {
			ai.Fare.Reasons = append(ai.Fare.Reasons, fmt.Sprintf("Demand rises at %s; revisit the fare then", hourLabel(ai.Surge.Hour)))
		}
	}

	// Move drivers: only on what is happening this hour.
	o := ai.Opportunity
	ai.Move.Recommend = ai.Confident && o.VolumeOK && o.Score != nil &&
		*o.Score >= moveMinScore && *o.EarningsIndex >= moveMinEarnings && *o.DemandIndex*o.WeatherIndex >= moveMinDemand
	if ai.Move.Recommend {
		ai.Move.Reasons = append(ai.Move.Reasons,
			fmt.Sprintf("Fare + tip per trip is %s the city at this time (fare %s, tip %s)",
				pctWords(*o.EarningsIndex), signedPct(o.FareIndex), signedPct(o.TipIndex)),
			fmt.Sprintf("Demand right now is %.1f× this area's normal hour", *o.DemandIndex))
		if o.WeatherIndex != 1 {
			ai.Move.Reasons = append(ai.Move.Reasons, fmt.Sprintf("%s weather usually puts demand here %s normal", ai.Weather.Label, pctWords(o.WeatherIndex)))
		}
		ai.Move.Reasons = append(ai.Move.Reasons, fmt.Sprintf("Opportunity score %.2f (earnings × demand × weather; 1.0 = ordinary)", *o.Score))
		nearby := s.Areas.Within(area, nearbyKM)
		for _, n := range nearby {
			no := d.opportunity(n.ID, now, live.Current.Condition)
			// Only pull from areas where a driver is worse off right now.
			if no.Score != nil && *no.Score >= *o.Score {
				continue
			}
			ai.Move.From = append(ai.Move.From, nearbyArea{Area: n.ID, Name: n.Name, KM: n.KM, DemandIndex: no.DemandIndex, Score: no.Score})
		}
		// Weakest opportunity first (they gain the most by moving); unscored areas last.
		sort.SliceStable(ai.Move.From, func(i, j int) bool {
			a, b := ai.Move.From[i].Score, ai.Move.From[j].Score
			if a == nil || b == nil {
				return a != nil && b == nil
			}
			return *a < *b
		})
		switch {
		case len(nearby) == 0:
			ai.Move.Recommend = false
			ai.Move.Reasons = append(ai.Move.Reasons, "No other community area within 5 km to draw drivers from")
		case len(ai.Move.From) == 0:
			ai.Move.Recommend = false
			ai.Move.Reasons = append(ai.Move.Reasons, "Every area within 5 km is as good right now, so no move is needed")
		}
	}

	ai.Insights = s.narrate(ai)
	return ai
}

func (s *Server) narrate(ai areaInsight) []insight {
	var out []insight
	switch ai.Fare.Action {
	case "increase":
		out = append(out, insight{"fare", "up", fmt.Sprintf("Increase fare by %d%%", ai.Fare.Pct), joinReasons(ai.Fare.Reasons)})
	case "decrease":
		out = append(out, insight{"fare", "down", fmt.Sprintf("Decrease fare by %d%%", -ai.Fare.Pct), joinReasons(ai.Fare.Reasons)})
	case "hold":
		out = append(out, insight{"fare", "info", "Keep fare as is", joinReasons(ai.Fare.Reasons)})
	default:
		out = append(out, insight{"fare", "info", "Not enough history to price", joinReasons(ai.Fare.Reasons)})
	}
	if ai.Surge != nil {
		detail := fmt.Sprintf("Past %ss at %s average ~%s trips (%.1f× a normal hour", ai.Surge.DayName, hourLabel(ai.Surge.Hour),
			fmtNum(*ai.Surge.ExpectedTrips), *ai.Surge.DemandIndex)
		if ai.Surge.VsNowPct != nil {
			detail += fmt.Sprintf(", +%.0f%% vs now", *ai.Surge.VsNowPct)
		}
		out = append(out, insight{"surge", "up", "Surge expected at " + hourLabel(ai.Surge.Hour), detail + ")"})
	}
	if ai.Move.Recommend {
		names := ""
		for i, n := range ai.Move.From {
			if i == 4 {
				names += fmt.Sprintf(" +%d more", len(ai.Move.From)-4)
				break
			}
			if i > 0 {
				names += ", "
			}
			names += fmt.Sprintf("%s (%.1f km)", n.Name, n.KM)
		}
		if names == "" {
			names = "none"
		}
		out = append(out, insight{"move", "up", fmt.Sprintf("Ask drivers within 5 km to move to %s", ai.Name),
			joinReasons(ai.Move.Reasons) + ". Move from: " + names})
	}
	if wx := ai.UpcomingWx; wx != nil {
		if wx.HasHistory && wx.DemandIndex != nil {
			level := "info"
			if *wx.DemandIndex >= 1.05 {
				level = "up"
			} else if *wx.DemandIndex <= 0.95 {
				level = "down"
			}
			out = append(out, insight{"weather", level, "Weather changing to " + lower(wx.Label),
				fmt.Sprintf("Here, demand in %s weather is usually %s normal; adjust fares as it arrives", lower(wx.Label), pctWords(*wx.DemandIndex))})
		} else {
			out = append(out, insight{"weather", "info", "Weather changing to " + lower(wx.Label),
				"No past trips here in this weather yet, so its effect is unknown"})
		}
	}
	return out
}

// ---------- handlers ----------

// GET /api/weather/live
func (s *Server) liveWeather(c *gin.Context) {
	c.JSON(http.StatusOK, s.Live.Get(c.Request.Context(), chicagoNow()))
}

// GET /api/operator — insights for every area right now, most actionable first.
func (s *Server) operatorOverview(c *gin.Context) {
	ctx := c.Request.Context()
	d, err := s.loadOpData(ctx)
	if err != nil {
		serverError(c, err)
		return
	}
	t, ok := requestTime(c)
	if !ok {
		return
	}
	now := nowOf(t)
	live := s.Live.Get(ctx, chicagoNow())
	areas := make([]areaInsight, 0, len(d.wh))
	for a := range d.wh {
		areas = append(areas, s.analyze(d, a, now, live))
	}
	// Areas with something to do first (raise fare, surge, move drivers), then by expected volume.
	rank := func(x areaInsight) int {
		if x.Fare.Action == "increase" || x.Surge != nil || x.Move.Recommend {
			return 1
		}
		return 0
	}
	sort.Slice(areas, func(i, j int) bool {
		ri, rj := rank(areas[i]), rank(areas[j])
		if ri != rj {
			return ri > rj
		}
		return deref(areas[i].Now.ExpectedTrips) > deref(areas[j].Now.ExpectedTrips)
	})
	c.JSON(http.StatusOK, gin.H{"now": now, "weather": live, "areas": areas})
}

type weekdayRow struct {
	Dow          int      `json:"dow"`
	DayName      string   `json:"day_name"`
	DayType      string   `json:"day_type"`
	DaysObserved int      `json:"days_observed"`
	Trips        int64    `json:"trips"`
	TripsPerDay  float64  `json:"trips_per_day"`
	AvgFare      *float64 `json:"avg_fare"`
	FareHigh     *float64 `json:"fare_high"`
	FareLow      *float64 `json:"fare_low"`
	AvgTip       *float64 `json:"avg_tip"`
	TipHigh      *float64 `json:"tip_high"`
	TipLow       *float64 `json:"tip_low"`
	PeakHour     int      `json:"peak_hour"`
	LowHour      int      `json:"low_hour"`
}

// GET /api/insights/weekdays?area=8 — the area's stored day-wise rows (one per weekday).
func (s *Server) weekdays(c *gin.Context) {
	area, ok := requireArea(c)
	if !ok {
		return
	}
	rows, err := s.Pool.Query(c.Request.Context(), `SELECT dow, day_type, days_observed, trip_count, trips_per_day::float8,
		avg_fare::float8, fare_high::float8, fare_low::float8, avg_tip::float8, tip_high::float8, tip_low::float8,
		peak_hour, low_hour FROM area_weekday_insights WHERE community_area = $1 ORDER BY dow`, area)
	if err != nil {
		serverError(c, err)
		return
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (weekdayRow, error) {
		var w weekdayRow
		err := r.Scan(&w.Dow, &w.DayType, &w.DaysObserved, &w.Trips, &w.TripsPerDay, &w.AvgFare, &w.FareHigh,
			&w.FareLow, &w.AvgTip, &w.TipHigh, &w.TipLow, &w.PeakHour, &w.LowHour)
		w.DayName = weekdayNames[w.Dow]
		return w, err
	})
	if err != nil {
		serverError(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

// GET /api/operator/areas/:area — one area: insights and today's hourly profile.
func (s *Server) operatorArea(c *gin.Context) {
	area, err := strconv.Atoi(c.Param("area"))
	if err != nil || area < 1 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "area must be a positive community area number"})
		return
	}
	ctx := c.Request.Context()
	d, err := s.loadOpData(ctx)
	if err != nil {
		serverError(c, err)
		return
	}
	t, ok := requestTime(c)
	if !ok {
		return
	}
	now := nowOf(t)
	live := s.Live.Get(ctx, chicagoNow())
	ai := s.analyze(d, area, now, live)

	normal := d.normalHour(area)
	profile := make([]slot, 24)
	for h := 0; h < 24; h++ {
		profile[h] = d.slotAt(area, now.Dow, h, normal)
	}

	c.JSON(http.StatusOK, gin.H{
		"now": now, "weather": live, "insight": ai, "today_profile": profile,
		"normal_hour_trips": round2(normal),
	})
}

// ---------- helpers ----------

func hourLabel(h int) string { return fmt.Sprintf("%02d:00", h) }

func fmtNum(v float64) string {
	if v >= 10 {
		return strconv.FormatFloat(math.Round(v), 'f', 0, 64)
	}
	return strconv.FormatFloat(v, 'f', 1, 64)
}

// pctWords turns an index like 1.12 into "12% above" / "8% below" / "about the same as".
func pctWords(idx float64) string {
	p := (idx - 1) * 100
	switch {
	case math.Abs(p) < 3:
		return "about the same as"
	case p > 0:
		return fmt.Sprintf("%.0f%% above", p)
	default:
		return fmt.Sprintf("%.0f%% below", -p)
	}
}

func joinReasons(rs []string) string {
	out := ""
	for i, r := range rs {
		if i > 0 {
			out += ". "
		}
		out += r
	}
	return out
}

func lower(s string) string {
	b := []byte(s)
	if len(b) > 0 && b[0] >= 'A' && b[0] <= 'Z' {
		b[0] += 'a' - 'A'
	}
	return string(b)
}

func deref(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

func ratio(num, den, scale float64) *float64 {
	if den == 0 {
		return nil
	}
	v := round2(num / den * scale)
	return &v
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

func signedPct(idx *float64) string {
	if idx == nil {
		return "n/a"
	}
	return fmt.Sprintf("%+.0f%%", (*idx-1)*100)
}
