package api

// Backtest: replays past dates to measure how often the operator insights were right.
//
// For every test date D it rebuilds the operator's inputs from hourly rows with
// trip_date < D only (exactly what the weekday tables held on the morning of D),
// runs the production analyze() for every area and hour, and scores each
// prediction against what area_hourly_insights recorded on D. Nothing from D or
// later leaks into the prediction.
//
// It also scores two alternatives on the same cells so the formula has something
// to beat: "same slot last week", and a small linear regression refitted each day
// on all earlier days.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"trip-insights/backend/internal/geo"
	"trip-insights/backend/internal/weather"
)

// HourRow is one row of area_hourly_insights.
type HourRow struct {
	Area    int
	Date    time.Time // trip date, midnight UTC
	Hour    int
	Trips   int64
	FareN   int64
	FareSum float64
	TipN    int64
	TipSum  float64
}

func LoadHourlyRows(ctx context.Context, pool *pgxpool.Pool) ([]HourRow, error) {
	rows, err := pool.Query(ctx, `SELECT community_area, trip_date, hour, trip_count, fare_count, fare_sum::float8,
		tip_count, tip_sum::float8 FROM area_hourly_insights ORDER BY trip_date, community_area, hour`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HourRow
	for rows.Next() {
		var r HourRow
		if err := rows.Scan(&r.Area, &r.Date, &r.Hour, &r.Trips, &r.FareN, &r.FareSum, &r.TipN, &r.TipSum); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (r HourRow) stat() stat {
	return stat{trips: r.Trips, fareN: r.FareN, fareSum: r.FareSum, tipN: r.TipN, tipSum: r.TipSum}
}

func isoDow(t time.Time) int {
	if d := int(t.Weekday()); d != 0 {
		return d
	}
	return 7
}

func dayNum(t time.Time) int   { return int(t.UTC().Unix() / 86400) }
func dateOf(day int) time.Time { return time.Unix(int64(day)*86400, 0).UTC() }

// newOpData / addDay build the same in-memory inputs loadOpData reads from the
// weekday tables, but from hourly rows, so history can be cut off at any date.
func newOpData(wt *weather.Table) *opData {
	return &opData{wh: map[int]*[8][24]stat{}, days: map[int]*[8]int{}, month: map[int]*[13]stat{},
		monthDays: map[int]*[13]int{}, wt: wt}
}

func (d *opData) addDay(date time.Time, rows []HourRow) {
	w, m := isoDow(date), int(date.Month())
	seen := map[int]bool{}
	for _, r := range rows {
		x := r.stat()
		if d.wh[r.Area] == nil {
			d.wh[r.Area] = &[8][24]stat{}
			d.days[r.Area] = &[8]int{}
			d.month[r.Area] = &[13]stat{}
			d.monthDays[r.Area] = &[13]int{}
		}
		d.wh[r.Area][w][r.Hour].add(x)
		d.city[w][r.Hour].add(x)
		d.month[r.Area][m].add(x)
		if !seen[r.Area] {
			seen[r.Area] = true
			d.days[r.Area][w]++
			d.monthDays[r.Area][m]++
		}
	}
}

func (d *opData) sortedAreas() []int {
	out := make([]int, 0, len(d.wh))
	for a := range d.wh {
		out = append(out, a)
	}
	sort.Ints(out)
	return out
}

// ---------- options and report ----------

type BacktestOptions struct {
	TrainDays       int     // history before the first test date (default 28 = 4 of each weekday)
	MinDayShare     float64 // skip dates with fewer trips than this share of the median day (partial syncs; default 0.5)
	ExcludeHolidays bool    // leave US holidays out of the test dates
	Seed            uint64  // for the Poisson "ceiling" simulations
}

// ErrStats summarises prediction error over N cells.
type ErrStats struct {
	N                     int
	MAE, RMSE, WAPE, Bias float64 // WAPE = sum|err| / sum actual; Bias = (sum pred - sum actual) / sum actual
	MeanPred, MeanActual  float64
	sumAbs, sumSq, sP, sA float64
}

func (e *ErrStats) add(pred, act float64) {
	d := pred - act
	e.N++
	e.sumAbs += math.Abs(d)
	e.sumSq += d * d
	e.sP += pred
	e.sA += act
}

func (e *ErrStats) finish() {
	if e.N == 0 {
		return
	}
	n := float64(e.N)
	e.MAE, e.RMSE = e.sumAbs/n, math.Sqrt(e.sumSq/n)
	e.MeanPred, e.MeanActual = e.sP/n, e.sA/n
	if e.sA > 0 {
		e.WAPE, e.Bias = e.sumAbs/e.sA, (e.sP-e.sA)/e.sA
	}
}

type SurgeStats struct {
	Flags        int     // surges predicted
	HitExact     int     // actual surge at the predicted hour
	HitAny       int     // actual surge at any of the next 3 hours
	Caught       int     // actual surges (any of next 3 hours) that were predicted
	Precision    float64 // HitExact / Flags
	PrecisionAny float64
	Recall       float64 // Caught / actual surges
	RiseN        int     // flags where "now" had trips, so a % rise is defined
	PredRiseMed  float64 // median predicted % rise vs now
	ActRiseMed   float64 // median actual % rise vs now on those flags
	RiseMAE      float64 // mean |predicted % - actual %|, percentage points
	RoseShare    float64 // share of flags where trips actually went up
	Ceiling      float64 // expected precision if expected trips were exactly right (Poisson noise only)
	preds, acts  []float64
	ceilSum      float64
}

type Report struct {
	From, To        string
	TestDays        int
	Skipped         []string
	ExcludeHolidays bool

	Cells int // area x hour cells scored for trips

	TripsFormula, TripsLastWeek, TripsRegression ErrStats
	NoiseFloorMAE                                float64 // MAE if the formula's expected trips were exactly right
	AreaDayFormula, AreaDayRegression            ErrStats
	CityHourFormula, CityHourRegression          ErrStats
	RegressionCoef                               [4]float64 // last fit: intercept, formula expected, last week, last 7 days same hour
	noiseSum                                     float64

	SurgeCells, ActualSurges int
	SurgeBaseRate            float64
	SurgeFormula, SurgeReg   SurgeStats

	FareN          int
	FareConfusion  [3][3]int // [predicted][actual], order increase, hold, decrease
	FareAccuracy   float64
	FareCeiling    float64
	FarePctMAE     float64
	FareIncreaseN  int
	FareIncreaseOK float64 // share of "increase" where actual demand was above normal
	fareCeilSum    float64
	farePctAbs     float64
	fareIncreaseOK int

	EarnN          int
	EarnMAE        float64
	EarnDirection  float64 // share where predicted and actual agree on above/below city
	EarnClaims     int     // predicted >= 1.05 (above city)
	EarnClaimsHeld float64 // ... and actually >= 1.0 on the day
	earnAbs        float64
	earnDir        int
	earnHeld       int

	MoveRecs           int
	MoveDemandHeld     float64 // actual demand x weather >= 1.2 at the recommended hour
	MoveEarnN          int
	MoveEarnHeld       float64 // actual earnings index >= 1.0 (where the day had >= 5 fares in the window)
	MoveBothHeld       float64 // both, among MoveEarnN
	MoveBaseRate       float64 // share of all volume-OK cells with actual demand x weather >= 1.2
	MovePairs          int
	MoveBeatsSource    float64 // target's actual demand index > source's, per (target, source) pair
	moveDemand         int
	moveEarn, moveBoth int
	baseCells, baseHot int
	pairsWin           int
}

// ---------- engine ----------

type cellKey struct{ area, day, hour int }
type cityKey struct{ day, hour int }

type btIndex struct {
	byDay    map[int][]HourRow
	cell     map[cellKey]stat
	city     map[cityKey]stat
	dayTrips map[int]int64
	first    int
	last     int
}

func indexRows(rows []HourRow) *btIndex {
	b := &btIndex{byDay: map[int][]HourRow{}, cell: map[cellKey]stat{}, city: map[cityKey]stat{}, dayTrips: map[int]int64{},
		first: math.MaxInt, last: math.MinInt}
	for _, r := range rows {
		day := dayNum(r.Date)
		b.byDay[day] = append(b.byDay[day], r)
		b.cell[cellKey{r.Area, day, r.Hour}] = r.stat()
		c := b.city[cityKey{day, r.Hour}]
		c.add(r.stat())
		b.city[cityKey{day, r.Hour}] = c
		b.dayTrips[day] += r.Trips
		b.first, b.last = min(b.first, day), max(b.last, day)
	}
	return b
}

// norm folds an hour outside 0..23 into the previous / next day.
func norm(day, hour int) (int, int) {
	for hour < 0 {
		hour += 24
		day--
	}
	for hour > 23 {
		hour -= 24
		day++
	}
	return day, hour
}

func (b *btIndex) trips(area, day, hour int) float64 {
	day, hour = norm(day, hour)
	return float64(b.cell[cellKey{area, day, hour}].trips)
}

func (b *btIndex) areaWindow(area, day, hour int) stat {
	var s stat
	for dh := -1; dh <= 1; dh++ {
		d, h := norm(day, hour+dh)
		s.add(b.cell[cellKey{area, d, h}])
	}
	return s
}

func (b *btIndex) cityWindow(day, hour int) stat {
	var s stat
	for dh := -1; dh <= 1; dh++ {
		d, h := norm(day, hour+dh)
		s.add(b.city[cityKey{d, h}])
	}
	return s
}

// earnings is (avg fare + avg tip) in the area's window / the city's, on one actual day.
func earnings(a, c stat) (float64, bool) {
	if a.fareN < 5 || a.tipN < 5 || c.fareN == 0 || c.tipN == 0 {
		return 0, false
	}
	den := c.fareSum/float64(c.fareN) + c.tipSum/float64(c.tipN)
	if den == 0 {
		return 0, false
	}
	return (a.fareSum/float64(a.fareN) + a.tipSum/float64(a.tipN)) / den, true
}

func isHoliday(t time.Time) bool {
	m, d, wd := t.Month(), t.Day(), t.Weekday()
	switch {
	case m == time.January && d == 1, m == time.July && d == 4, m == time.December && (d == 24 || d == 25 || d == 31):
		return true
	case m == time.November && wd == time.Thursday && d >= 22 && d <= 28: // Thanksgiving
		return true
	case m == time.November && wd == time.Friday && d >= 23 && d <= 29: // day after
		return true
	case m == time.May && wd == time.Monday && d >= 25: // Memorial Day
		return true
	case m == time.September && wd == time.Monday && d <= 7: // Labor Day
		return true
	}
	return false
}

type regSample struct {
	day int
	x   [4]float64
	y   float64
}

// features known before `day`: 1, formula expected, same slot last week, mean of the last 7 days at this hour.
func (b *btIndex) features(d *opData, area, day, dow, hour int) ([4]float64, bool) {
	exp := d.expected(area, dow, hour)
	if exp == nil || day-7 < b.first {
		return [4]float64{}, false
	}
	var recent float64
	for j := 1; j <= 7; j++ {
		recent += b.trips(area, day-j, hour)
	}
	return [4]float64{1, *exp, b.trips(area, day-7, hour), recent / 7}, true
}

// fitOLS solves (X'X + ridge) beta = X'y with Gaussian elimination.
func fitOLS(samples []regSample) ([4]float64, bool) {
	var a [4][5]float64
	for _, s := range samples {
		for i := 0; i < 4; i++ {
			for j := 0; j < 4; j++ {
				a[i][j] += s.x[i] * s.x[j]
			}
			a[i][4] += s.x[i] * s.y
		}
	}
	for i := 1; i < 4; i++ {
		a[i][i] += 1e-6 * float64(len(samples))
	}
	for c := 0; c < 4; c++ {
		p := c
		for r := c + 1; r < 4; r++ {
			if math.Abs(a[r][c]) > math.Abs(a[p][c]) {
				p = r
			}
		}
		if math.Abs(a[p][c]) < 1e-12 {
			return [4]float64{}, false
		}
		a[c], a[p] = a[p], a[c]
		for r := 0; r < 4; r++ {
			if r == c {
				continue
			}
			f := a[r][c] / a[c][c]
			for k := c; k < 5; k++ {
				a[r][k] -= f * a[c][k]
			}
		}
	}
	var beta [4]float64
	for i := 0; i < 4; i++ {
		beta[i] = a[i][4] / a[i][i]
	}
	return beta, true
}

func predict(beta [4]float64, x [4]float64) float64 {
	v := 0.0
	for i := range beta {
		v += beta[i] * x[i]
	}
	return math.Max(v, 0)
}

// poissonMAD is E|X - l| for X ~ Poisson(l): the error left even when l is exactly right.
func poissonMAD(l float64) float64 {
	if l <= 0 {
		return 0
	}
	p, sum := math.Exp(-l), 0.0
	for k := 0; k <= int(l+10*math.Sqrt(l)+10); k++ {
		sum += math.Abs(float64(k)-l) * p
		p *= l / float64(k+1)
	}
	return sum
}

func poisson(r *rand.Rand, l float64) float64 {
	if l <= 0 {
		return 0
	}
	if l > 60 {
		return math.Max(0, math.Round(l+math.Sqrt(l)*r.NormFloat64()))
	}
	limit, k, p := math.Exp(-l), 0, 1.0
	for {
		p *= r.Float64()
		if p <= limit {
			return float64(k)
		}
		k++
	}
}

const simDraws = 400

func actionIndex(a string) int {
	switch a {
	case "increase":
		return 0
	case "decrease":
		return 2
	}
	return 1
}

// RunBacktest replays every eligible date in rows. Areas give the 5 km neighbours for moves.
func RunBacktest(rows []HourRow, wt *weather.Table, areas *geo.Areas, opt BacktestOptions) (*Report, error) {
	if opt.TrainDays <= 0 {
		opt.TrainDays = 28
	}
	if opt.MinDayShare <= 0 {
		opt.MinDayShare = 0.5
	}
	b := indexRows(rows)
	if len(b.byDay) == 0 {
		return nil, errors.New("no hourly rows to backtest")
	}
	totals := make([]float64, 0, len(b.dayTrips))
	for _, t := range b.dayTrips {
		totals = append(totals, float64(t))
	}
	medianDay := median(totals)

	rep := &Report{ExcludeHolidays: opt.ExcludeHolidays}
	s := &Server{Weather: wt, Areas: areas}
	rng := rand.New(rand.NewPCG(opt.Seed, 0x5eed))
	d := newOpData(wt)
	var samples []regSample
	testStart := b.first + opt.TrainDays

	for day := b.first; day <= b.last; day++ {
		if day > b.first {
			d.addDay(dateOf(day-1), b.byDay[day-1]) // history = every date before `day`
		}
		date := dateOf(day)
		partial := float64(b.dayTrips[day]) < opt.MinDayShare*medianDay
		dow := isoDow(date)
		areaList := d.sortedAreas()

		// Regression inputs for this day (all from earlier days).
		feats := map[[2]int][4]float64{}
		for _, a := range areaList {
			if d.days[a][dow] < minDaysConfident {
				continue
			}
			for h := 0; h < 24; h++ {
				if x, ok := b.features(d, a, day, dow, h); ok {
					feats[[2]int{a, h}] = x
				}
			}
		}

		test := day >= testStart && !partial && !(opt.ExcludeHolidays && isHoliday(date))
		if day >= testStart && !test {
			why := "under half a median day's trips"
			if !partial {
				why = "holiday"
			}
			rep.Skipped = append(rep.Skipped, fmt.Sprintf("%s (%s)", date.Format("2006-01-02"), why))
		}
		if test {
			beta, haveReg := fitOLS(samples)
			if haveReg {
				rep.RegressionCoef = beta
			}
			if rep.From == "" {
				rep.From = date.Format("2006-01-02")
			}
			rep.To = date.Format("2006-01-02")
			rep.TestDays++
			rep.scoreDay(s, d, b, rng, day, dow, areaList, feats, beta, haveReg)
		}
		if !partial {
			for k, x := range feats {
				samples = append(samples, regSample{day: day, x: x, y: b.trips(k[0], day, k[1])})
			}
		}
	}
	rep.finish()
	return rep, nil
}

func (rep *Report) scoreDay(s *Server, d *opData, b *btIndex, rng *rand.Rand, day, dow int, areaList []int,
	feats map[[2]int][4]float64, beta [4]float64, haveReg bool) {
	date := dateOf(day)
	cond := d.wt.ForMonth(date.Month()).Condition
	live := &weather.Live{Current: weather.Reading{Condition: cond}}
	cityPred, cityReg, cityAct := map[int]float64{}, map[int]float64{}, map[int]float64{}

	for _, a := range areaList {
		normal := d.normalHour(a)
		var regPred [24]float64
		var regOK [24]bool
		var dayPred, dayReg, dayAct float64
		for h := 0; h < 24; h++ {
			if x, ok := feats[[2]int{a, h}]; ok && haveReg {
				regPred[h], regOK[h] = predict(beta, x), true
			}
		}

		for h := 0; h < 24; h++ {
			now := nowInfo{Date: date.Format("2006-01-02"), Dow: dow, DayName: weekdayNames[dow], DayType: dayType(dow), Hour: h}
			ai := s.analyze(d, a, now, live)
			if !ai.Confident || ai.Now.ExpectedTrips == nil {
				continue
			}
			act := b.trips(a, day, h)
			pred := *ai.Now.ExpectedTrips

			// 1. Expected trips (everything else is built on it).
			rep.Cells++
			rep.TripsFormula.add(pred, act)
			rep.noiseSum += poissonMAD(pred)
			rep.TripsLastWeek.add(b.trips(a, day-7, h), act)
			dayPred += pred
			dayAct += act
			cityPred[h] += pred
			cityAct[h] += act
			if regOK[h] {
				rep.TripsRegression.add(regPred[h], act)
				dayReg += regPred[h]
				cityReg[h] += regPred[h]
			}

			wx := 1.0
			if ai.Weather.DemandIndex != nil {
				wx = *ai.Weather.DemandIndex
			}

			// 2. Surge in the next 3 hours (same day only, so both methods see the same cells).
			if h <= 20 && normal > 0 {
				rep.SurgeCells++
				actualAt := func(k int) bool {
					t := b.trips(a, day, h+k)
					return isSurge(act, t, t/normal)
				}
				actualAny := actualAt(1) || actualAt(2) || actualAt(3)
				if actualAny {
					rep.ActualSurges++
				}
				if ai.Surge != nil {
					k := ai.Surge.Hour - h
					rep.SurgeFormula.score(actualAt(k), actualAny, pred, *ai.Surge.ExpectedTrips, act, b.trips(a, day, h+k))
					rep.SurgeFormula.ceilSum += surgeProbability(rng, pred, *ai.Surge.ExpectedTrips, normal)
				}
				if actualAny && ai.Surge != nil {
					rep.SurgeFormula.Caught++
				}
				if regOK[h] {
					best := 0
					for k := 1; k <= 3; k++ {
						if regOK[h+k] && isSurge(regPred[h], regPred[h+k], regPred[h+k]/normal) &&
							(best == 0 || regPred[h+k] > regPred[h+best]) {
							best = k
						}
					}
					if best > 0 {
						rep.SurgeReg.score(actualAt(best), actualAny, regPred[h], regPred[h+best], act, b.trips(a, day, h+best))
						rep.SurgeReg.ceilSum += surgeProbability(rng, regPred[h], regPred[h+best], normal)
						if actualAny {
							rep.SurgeReg.Caught++
						}
					}
				}
			}

			// 3. Fare action, where the production rule actually prices.
			if ai.Opportunity.VolumeOK && ai.Now.DemandIndex != nil && normal > 0 {
				actPct := farePct(act / normal * wx)
				rep.FareN++
				rep.FareConfusion[actionIndex(ai.Fare.Action)][actionIndex(fareActionFor(actPct))]++
				rep.farePctAbs += math.Abs(float64(ai.Fare.Pct - actPct))
				hits := 0
				for i := 0; i < simDraws; i++ {
					if fareActionFor(farePct(poisson(rng, pred)/normal*wx)) == ai.Fare.Action {
						hits++
					}
				}
				rep.fareCeilSum += float64(hits) / simDraws
				if ai.Fare.Action == "increase" {
					rep.FareIncreaseN++
					if act > normal {
						rep.fareIncreaseOK++
					}
				}
			}

			// 4. Earnings index (fare + tip vs city, hour +-1).
			actEarn, earnOK := earnings(b.areaWindow(a, day, h), b.cityWindow(day, h))
			if e := ai.Opportunity.EarningsIndex; e != nil && earnOK {
				rep.EarnN++
				rep.earnAbs += math.Abs(*e - actEarn)
				if (*e >= 1) == (actEarn >= 1) {
					rep.earnDir++
				}
				if *e >= moveMinEarnings {
					rep.EarnClaims++
					if actEarn >= 1 {
						rep.earnHeld++
					}
				}
			}

			// 5. Move drivers.
			actDemand := 0.0
			if normal > 0 {
				actDemand = act / normal * wx
			}
			if ai.Opportunity.VolumeOK {
				rep.baseCells++
				if actDemand >= moveMinDemand {
					rep.baseHot++
				}
			}
			if ai.Move.Recommend {
				rep.MoveRecs++
				demandHeld := actDemand >= moveMinDemand
				if demandHeld {
					rep.moveDemand++
				}
				if earnOK {
					rep.MoveEarnN++
					if actEarn >= 1 {
						rep.moveEarn++
						if demandHeld {
							rep.moveBoth++
						}
					}
				}
				for _, n := range ai.Move.From {
					if nn := d.normalHour(n.Area); nn > 0 {
						rep.MovePairs++
						if act/normal > b.trips(n.Area, day, h)/nn {
							rep.pairsWin++
						}
					}
				}
			}
		}
		if dayAct > 0 || dayPred > 0 {
			rep.AreaDayFormula.add(dayPred, dayAct)
			if haveReg {
				rep.AreaDayRegression.add(dayReg, dayAct)
			}
		}
	}
	for h := 0; h < 24; h++ {
		rep.CityHourFormula.add(cityPred[h], cityAct[h])
		if haveReg {
			rep.CityHourRegression.add(cityReg[h], cityAct[h])
		}
	}
}

func (st *SurgeStats) score(hitExact, hitAny bool, predNow, predLater, actNow, actLater float64) {
	st.Flags++
	if hitExact {
		st.HitExact++
	}
	if hitAny {
		st.HitAny++
	}
	if actLater > actNow {
		st.RoseShare++
	}
	if actNow > 0 && predNow > 0 {
		st.RiseN++
		st.preds = append(st.preds, (predLater-predNow)/predNow*100)
		st.acts = append(st.acts, (actLater-actNow)/actNow*100)
	}
}

// surgeProbability: chance the surge rule holds on Poisson draws when the expected values are exactly right.
func surgeProbability(rng *rand.Rand, nowL, laterL, normal float64) float64 {
	hits := 0
	for i := 0; i < simDraws; i++ {
		n, l := poisson(rng, nowL), poisson(rng, laterL)
		if isSurge(n, l, l/normal) {
			hits++
		}
	}
	return float64(hits) / simDraws
}

func (st *SurgeStats) finish(actualSurges int) {
	if st.Flags > 0 {
		f := float64(st.Flags)
		st.Precision, st.PrecisionAny = float64(st.HitExact)/f, float64(st.HitAny)/f
		st.RoseShare /= f
		st.Ceiling = st.ceilSum / f
	}
	if actualSurges > 0 {
		st.Recall = float64(st.Caught) / float64(actualSurges)
	}
	if st.RiseN > 0 {
		st.PredRiseMed, st.ActRiseMed = median(st.preds), median(st.acts)
		var sum float64
		for i := range st.preds {
			sum += math.Abs(st.preds[i] - st.acts[i])
		}
		st.RiseMAE = sum / float64(st.RiseN)
	}
}

func (rep *Report) finish() {
	for _, e := range []*ErrStats{&rep.TripsFormula, &rep.TripsLastWeek, &rep.TripsRegression, &rep.AreaDayFormula,
		&rep.AreaDayRegression, &rep.CityHourFormula, &rep.CityHourRegression} {
		e.finish()
	}
	if rep.Cells > 0 {
		rep.NoiseFloorMAE = rep.noiseSum / float64(rep.Cells)
	}
	if rep.SurgeCells > 0 {
		rep.SurgeBaseRate = float64(rep.ActualSurges) / float64(rep.SurgeCells)
	}
	rep.SurgeFormula.finish(rep.ActualSurges)
	rep.SurgeReg.finish(rep.ActualSurges)
	if rep.FareN > 0 {
		ok := 0
		for i := 0; i < 3; i++ {
			ok += rep.FareConfusion[i][i]
		}
		rep.FareAccuracy = float64(ok) / float64(rep.FareN)
		rep.FareCeiling = rep.fareCeilSum / float64(rep.FareN)
		rep.FarePctMAE = rep.farePctAbs / float64(rep.FareN)
	}
	if rep.FareIncreaseN > 0 {
		rep.FareIncreaseOK = float64(rep.fareIncreaseOK) / float64(rep.FareIncreaseN)
	}
	if rep.EarnN > 0 {
		rep.EarnMAE = rep.earnAbs / float64(rep.EarnN)
		rep.EarnDirection = float64(rep.earnDir) / float64(rep.EarnN)
	}
	if rep.EarnClaims > 0 {
		rep.EarnClaimsHeld = float64(rep.earnHeld) / float64(rep.EarnClaims)
	}
	if rep.MoveRecs > 0 {
		rep.MoveDemandHeld = float64(rep.moveDemand) / float64(rep.MoveRecs)
	}
	if rep.MoveEarnN > 0 {
		rep.MoveEarnHeld = float64(rep.moveEarn) / float64(rep.MoveEarnN)
		rep.MoveBothHeld = float64(rep.moveBoth) / float64(rep.MoveEarnN)
	}
	if rep.baseCells > 0 {
		rep.MoveBaseRate = float64(rep.baseHot) / float64(rep.baseCells)
	}
	if rep.MovePairs > 0 {
		rep.MoveBeatsSource = float64(rep.pairsWin) / float64(rep.MovePairs)
	}
}

func median(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	c := append([]float64(nil), v...)
	sort.Float64s(c)
	if len(c)%2 == 1 {
		return c[len(c)/2]
	}
	return (c[len(c)/2-1] + c[len(c)/2]) / 2
}

// ---------- markdown ----------

func pctStr(v float64) string { return fmt.Sprintf("%.1f%%", v*100) }

func errRow(name string, e ErrStats) string {
	return fmt.Sprintf("| %s | %d | %.2f | %.2f | %s | %+.1f%% |\n", name, e.N, e.MAE, e.RMSE, pctStr(e.WAPE), e.Bias*100)
}

func surgeRow(name string, st SurgeStats) string {
	return fmt.Sprintf("| %s | %d | %s | %s | %s | %s | %s |\n", name, st.Flags, pctStr(st.Precision), pctStr(st.PrecisionAny),
		pctStr(st.Recall), pctStr(st.RoseShare), pctStr(st.Ceiling))
}

func (rep *Report) Markdown() string {
	var w strings.Builder
	p := func(f string, a ...any) { fmt.Fprintf(&w, f, a...) }
	p("# Backtest of operator insights\n\n")
	p("Test dates **%s → %s** (%d days). Each date is predicted only from data before it, then compared with what was recorded that day.\n", rep.From, rep.To, rep.TestDays)
	if len(rep.Skipped) > 0 {
		p("Skipped: %s.\n", strings.Join(rep.Skipped, ", "))
	}
	p("\n## 1. Expected trips per area-hour\n\n%d area-hour cells.\n\n", rep.Cells)
	p("| Method | Cells | MAE (trips) | RMSE | WAPE | Bias |\n|---|---|---|---|---|---|\n")
	p("%s", errRow("Formula (weekday-hour average)", rep.TripsFormula))
	p("%s", errRow("Same slot last week", rep.TripsLastWeek))
	p("%s", errRow("Linear regression", rep.TripsRegression))
	p("| Noise floor (formula exactly right, Poisson) | | %.2f | | %s | |\n\n", rep.NoiseFloorMAE,
		pctStr(rep.NoiseFloorMAE*float64(rep.Cells)/math.Max(rep.TripsFormula.sA, 1)))
	p("Average actual trips per area-hour: %.2f.\n\n", rep.TripsFormula.MeanActual)
	p("Same predictions added up to larger units:\n\n| Level | Method | N | MAE | RMSE | WAPE | Bias |\n|---|---|---|---|---|---|---|\n")
	p("| Area-day | Formula %s", strings.TrimPrefix(errRow("", rep.AreaDayFormula), "|  "))
	p("| Area-day | Regression %s", strings.TrimPrefix(errRow("", rep.AreaDayRegression), "|  "))
	p("| City-hour | Formula %s", strings.TrimPrefix(errRow("", rep.CityHourFormula), "|  "))
	p("| City-hour | Regression %s", strings.TrimPrefix(errRow("", rep.CityHourRegression), "|  "))
	c := rep.RegressionCoef
	p("\nRegression (last fit): trips = %.3f + %.3f × formula expected + %.3f × same slot last week + %.3f × last-7-days mean at this hour\n",
		c[0], c[1], c[2], c[3])

	p("\n## 2. Surge in the next 3 hours\n\n%d cells (hours 00–20), %d actual surges (base rate %s).\n\n", rep.SurgeCells, rep.ActualSurges, pctStr(rep.SurgeBaseRate))
	p("| Method | Surges flagged | Precision (exact hour) | Precision (any of next 3h) | Recall | Trips actually rose | Ceiling if expected were exact |\n|---|---|---|---|---|---|---|\n")
	p("%s", surgeRow("Formula", rep.SurgeFormula))
	p("%s", surgeRow("Regression", rep.SurgeReg))
	f := rep.SurgeFormula
	p("\nPredicted rise vs actual (formula, %d flags where the current hour had trips): median predicted **%+.0f%%**, median actual **%+.0f%%**, mean absolute gap **%.0f points**.\n",
		f.RiseN, f.PredRiseMed, f.ActRiseMed, f.RiseMAE)

	p("\n## 3. Fare action\n\n%d cells where the rule prices (enough volume). Actual action = same rule applied to the trips that really happened.\n\n", rep.FareN)
	p("| Predicted \\ Actual | increase | hold | decrease |\n|---|---|---|---|\n")
	names := []string{"increase", "hold", "decrease"}
	for i, n := range names {
		p("| %s | %d | %d | %d |\n", n, rep.FareConfusion[i][0], rep.FareConfusion[i][1], rep.FareConfusion[i][2])
	}
	p("\nAction accuracy **%s** (ceiling if expected trips were exact: %s). Mean gap in fare %%: %.1f points. ", pctStr(rep.FareAccuracy), pctStr(rep.FareCeiling), rep.FarePctMAE)
	p("When it said increase (%d), demand was really above normal %s of the time.\n", rep.FareIncreaseN, pctStr(rep.FareIncreaseOK))

	p("\n## 4. Fare + tip vs city (earnings index)\n\n%d cells with ≥ 5 fares in the 3-hour window on the day.\n\n", rep.EarnN)
	p("| Mean absolute error | Above/below city agreement | \"Above city\" claims (≥ 1.05) | ... held (actual ≥ 1.0) |\n|---|---|---|---|\n")
	p("| %.2f | %s | %d | %s |\n", rep.EarnMAE, pctStr(rep.EarnDirection), rep.EarnClaims, pctStr(rep.EarnClaimsHeld))

	p("\n## 5. Move drivers\n\n%d recommendations.\n\n", rep.MoveRecs)
	p("| Check | Result |\n|---|---|\n")
	p("| Demand really ≥ 1.2× normal at that hour | %s (base rate over all volume-OK cells: %s) |\n", pctStr(rep.MoveDemandHeld), pctStr(rep.MoveBaseRate))
	p("| Fare + tip really ≥ city (%d with enough fares) | %s |\n", rep.MoveEarnN, pctStr(rep.MoveEarnHeld))
	p("| Both held | %s |\n", pctStr(rep.MoveBothHeld))
	p("| Target busier than the source area (%d pairs) | %s |\n", rep.MovePairs, pctStr(rep.MoveBeatsSource))

	p("\n## 6. Weather\n\nNot testable yet: every synced month maps to \"cold\", so the weather index is 1.0 everywhere.\n")
	return w.String()
}
