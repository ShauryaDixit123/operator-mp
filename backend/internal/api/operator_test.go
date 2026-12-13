package api

import (
	"math"
	"sort"
	"strings"
	"testing"
	"time"

	"trip-insights/backend/internal/geo"
	"trip-insights/backend/internal/weather"
)

// ---------- helpers ----------

const (
	hydePark  = 41
	woodlawn  = 42
	kenwood   = 39
	ohare     = 76
	nearNorth = 8
)

func tables(t *testing.T) (*weather.Table, *geo.Areas) {
	t.Helper()
	wt, err := weather.Load()
	if err != nil {
		t.Fatal(err)
	}
	areas, err := geo.Load()
	if err != nil {
		t.Fatal(err)
	}
	return wt, areas
}

func date(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

// profile gives trips per hour for one day: base everywhere, overridden per hour.
func profile(base int64, over map[int]int64) [24]int64 {
	var p [24]int64
	for h := range p {
		p[h] = base
		if v, ok := over[h]; ok {
			p[h] = v
		}
	}
	return p
}

// dayRows turns a 24-hour profile into hourly rows with a fixed fare and tip per trip.
func dayRows(area int, day time.Time, p [24]int64, fare, tip float64) []HourRow {
	var out []HourRow
	for h, n := range p {
		if n == 0 {
			continue
		}
		out = append(out, HourRow{Area: area, Date: day, Hour: h, Trips: n, FareN: n, FareSum: fare * float64(n), TipN: n, TipSum: tip * float64(n)})
	}
	return out
}

func build(wt *weather.Table, rows []HourRow) *opData {
	byDay := map[int][]HourRow{}
	for _, r := range rows {
		byDay[dayNum(r.Date)] = append(byDay[dayNum(r.Date)], r)
	}
	days := make([]int, 0, len(byDay))
	for d := range byDay {
		days = append(days, d)
	}
	sort.Ints(days)
	d := newOpData(wt)
	for _, day := range days {
		d.addDay(dateOf(day), byDay[day])
	}
	return d
}

var fridays = []time.Time{date(2018, 11, 2), date(2018, 11, 9), date(2018, 11, 16), date(2018, 11, 30)}

func friday(hour int) nowInfo {
	return nowInfo{Date: "2018-12-07", Dow: 5, DayName: "Friday", DayType: "weekday", Hour: hour}
}

func cold() *weather.Live { return &weather.Live{Current: weather.Reading{Condition: "cold"}} }

func approx(t *testing.T, name string, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Errorf("%s = %v, want %v (±%v)", name, got, want, tol)
	}
}

// hotHydePark: Hyde Park is busy and well paid around 15:00 on Fridays; Woodlawn is flat and cheaper.
func hotHydePark() []HourRow {
	var rows []HourRow
	for _, f := range fridays {
		rows = append(rows, dayRows(hydePark, f, profile(2, map[int]int64{14: 10, 15: 12, 16: 10}), 20, 2)...)
		rows = append(rows, dayRows(woodlawn, f, profile(3, nil), 10, 0.5)...)
	}
	return rows
}

// ---------- building blocks ----------

func TestShiftWrapsAcrossDaysAndWeek(t *testing.T) {
	cases := []struct{ dow, hour, by, wantDow, wantHour int }{
		{7, 23, 1, 1, 0}, // Sunday 23:00 + 1h = Monday 00:00
		{1, 0, -1, 7, 23},
		{3, 10, 3, 3, 13},
		{5, 22, 3, 6, 1},
	}
	for _, c := range cases {
		w, h := shift(c.dow, c.hour, c.by)
		if w != c.wantDow || h != c.wantHour {
			t.Errorf("shift(%d,%d,%d) = (%d,%d), want (%d,%d)", c.dow, c.hour, c.by, w, h, c.wantDow, c.wantHour)
		}
	}
}

func TestExpectedTripsAndNormalHour(t *testing.T) {
	wt, _ := tables(t)
	mondays := []time.Time{date(2018, 11, 5), date(2018, 11, 12)}
	rows := append(dayRows(nearNorth, mondays[0], profile(1, map[int]int64{17: 30}), 10, 1),
		dayRows(nearNorth, mondays[1], profile(1, map[int]int64{17: 10}), 10, 1)...)
	d := build(wt, rows)

	if got := d.expected(nearNorth, 1, 17); got == nil || *got != 20 {
		t.Fatalf("expected Monday 17:00 = %v, want 20 (40 trips / 2 Mondays)", got)
	}
	if got := d.expected(nearNorth, 2, 17); got != nil {
		t.Errorf("expected on a weekday with no history = %v, want nil", *got)
	}
	// (30 + 10 + 2 x 23) trips / 2 days / 24 hours
	approx(t, "normalHour", d.normalHour(nearNorth), 86.0/2/24, 1e-9)
	if d.days[nearNorth][1] != 2 {
		t.Errorf("days observed Monday = %d, want 2", d.days[nearNorth][1])
	}
}

func TestWindowCoversHourBeforeAndAfterAcrossMidnight(t *testing.T) {
	wt, _ := tables(t)
	sunday, monday := date(2018, 11, 4), date(2018, 11, 5)
	rows := append(dayRows(nearNorth, sunday, profile(0, map[int]int64{23: 5}), 10, 1),
		dayRows(nearNorth, monday, profile(0, map[int]int64{0: 7, 1: 3, 2: 100}), 10, 1)...)
	d := build(wt, rows)
	if got := d.window(nearNorth, 1, 0).trips; got != 15 {
		t.Errorf("window Monday 00:00 = %d trips, want 15 (Sun 23 + Mon 0 + Mon 1)", got)
	}
	if got := d.window(0, 1, 0).trips; got != 15 {
		t.Errorf("city window = %d, want 15", got)
	}
}

func TestFarePct(t *testing.T) {
	cases := []struct {
		combined float64
		want     int
	}{
		{1.0, 0},
		{1.1, 0},   // +2 -> rounds to 0
		{1.125, 5}, // +2.5 -> rounds half away from zero to 5
		{1.5, 10},  // +10
		{2.16, 25}, // +23.2 -> 25
		{3.0, 25},  // capped at +25
		{0.75, -5}, // -5
		{0.5, -10}, // -10
		{0.1, -15}, // -18 -> -20 -> floored at -15
	}
	for _, c := range cases {
		if got := farePct(c.combined); got != c.want {
			t.Errorf("farePct(%v) = %d, want %d", c.combined, got, c.want)
		}
	}
}

func TestFareActionFor(t *testing.T) {
	for pct, want := range map[int]string{25: "increase", 5: "increase", 0: "hold", -5: "decrease", -15: "decrease"} {
		if got := fareActionFor(pct); got != want {
			t.Errorf("fareActionFor(%d) = %s, want %s", pct, got, want)
		}
	}
}

func TestIsSurge(t *testing.T) {
	cases := []struct {
		name                   string
		now, later, laterIndex float64
		want                   bool
	}{
		{"real Hyde Park 18:00: +26% and 2.7x but under 5 trips", 3.78, 4.78, 2.73, false},
		{"clear surge", 4, 6, 1.5, true},
		{"not 25% above now", 5, 6, 2, false},
		{"not 1.2x a normal hour", 2, 5, 1.1, false},
		{"now is 0: compared with 1 trip", 0, 5, 1.2, true},
	}
	for _, c := range cases {
		if got := isSurge(c.now, c.later, c.laterIndex); got != c.want {
			t.Errorf("%s: isSurge(%v,%v,%v) = %v, want %v", c.name, c.now, c.later, c.laterIndex, got, c.want)
		}
	}
}

func TestWeatherImpactComparesTripsPerDayByCondition(t *testing.T) {
	wt, _ := tables(t)
	var rows []HourRow
	for _, d := range []time.Time{date(2018, 1, 8), date(2018, 1, 9)} { // January = cold
		rows = append(rows, dayRows(nearNorth, d, profile(0, map[int]int64{12: 10}), 10, 1)...)
	}
	for _, d := range []time.Time{date(2018, 6, 4), date(2018, 6, 5)} { // June = summer
		rows = append(rows, dayRows(nearNorth, d, profile(0, map[int]int64{12: 30}), 12, 2)...)
	}
	d := build(wt, rows)

	// overall: 80 trips / 4 days = 20 per day
	c := d.weatherImpact(nearNorth, "cold")
	if c.DemandIndex == nil || *c.DemandIndex != 0.5 {
		t.Errorf("cold demand index = %v, want 0.5 (10/day vs 20/day)", c.DemandIndex)
	}
	s := d.weatherImpact(nearNorth, "summer")
	if s.DemandIndex == nil || *s.DemandIndex != 1.5 {
		t.Errorf("summer demand index = %v, want 1.5", s.DemandIndex)
	}
	// avg fare overall = (20x10 + 60x12)/80 = 11.5; summer 12 / 11.5
	if s.FareIndex == nil || *s.FareIndex != round2(12/11.5) {
		t.Errorf("summer fare index = %v, want %v", s.FareIndex, round2(12/11.5))
	}
	if a := d.weatherImpact(nearNorth, "autumn"); a.HasHistory || a.DemandIndex != nil {
		t.Errorf("autumn has no trips, want no history; got %+v", a)
	}
}

func TestOpportunityIsEarningsTimesDemandTimesWeather(t *testing.T) {
	wt, _ := tables(t)
	d := build(wt, hotHydePark())
	o := d.opportunity(hydePark, friday(15), "cold")
	if o.Score == nil || o.EarningsIndex == nil || o.DemandIndex == nil {
		t.Fatalf("opportunity not computed: %+v", o)
	}
	// city window 14-16: Hyde Park 128 trips @ 20+2, Woodlawn 36 trips @ 10+0.5
	cityFare := (128*20.0 + 36*10.0) / 164
	cityTip := (128*2.0 + 36*0.5) / 164
	approx(t, "earnings", *o.EarningsIndex, round2(22/(cityFare+cityTip)), 1e-9)
	normal := (21*2.0 + 32) / 24
	approx(t, "demand", *o.DemandIndex, round2(12/normal), 1e-9)
	approx(t, "weather", o.WeatherIndex, 1, 1e-9)
	approx(t, "score", *o.Score, round2(*o.EarningsIndex**o.DemandIndex*o.WeatherIndex), 1e-9)
	if !o.VolumeOK {
		t.Error("48 past trips in the slot and 12 expected should be enough volume")
	}
}

// ---------- the four insights ----------

func TestAnalyzeRaisesFareAndMovesDriversToHotArea(t *testing.T) {
	wt, areas := tables(t)
	s := &Server{Weather: wt, Areas: areas}
	ai := s.analyze(build(wt, hotHydePark()), hydePark, friday(15), cold())

	if ai.Fare.Action != "increase" || ai.Fare.Pct != 25 {
		t.Errorf("fare = %s %d%%, want increase 25%% (demand ~3.9x normal)", ai.Fare.Action, ai.Fare.Pct)
	}
	if !ai.Move.Recommend {
		t.Fatalf("expected a move recommendation, reasons: %v", ai.Move.Reasons)
	}
	if len(ai.Move.From) == 0 || ai.Move.From[0].Area != woodlawn || ai.Move.From[0].Score == nil {
		t.Fatalf("first source should be scored Woodlawn, got %+v", ai.Move.From)
	}
	for i, n := range ai.Move.From {
		if n.KM > nearbyKM {
			t.Errorf("source %s is %.1f km away, beyond 5 km", n.Name, n.KM)
		}
		if i > 0 && ai.Move.From[i-1].Score == nil && n.Score != nil {
			t.Error("scored sources must come before unscored ones")
		}
	}
	titles := []string{}
	for _, in := range ai.Insights {
		titles = append(titles, in.Title)
	}
	joined := strings.Join(titles, " | ")
	if !strings.Contains(joined, "Increase fare by 25%") || !strings.Contains(joined, "Ask drivers within 5 km to move to Hyde Park") {
		t.Errorf("insight cards = %q", joined)
	}
}

func TestMoveNeverPullsFromABetterArea(t *testing.T) {
	wt, areas := tables(t)
	rows := hotHydePark()
	for _, f := range fridays { // Kenwood is even hotter at the same time
		rows = append(rows, dayRows(kenwood, f, profile(2, map[int]int64{14: 40, 15: 40, 16: 40}), 25, 4)...)
	}
	s := &Server{Weather: wt, Areas: areas}
	d := build(wt, rows)

	hp := s.analyze(d, hydePark, friday(15), cold())
	for _, n := range hp.Move.From {
		if n.Area == kenwood {
			t.Errorf("Hyde Park pulls drivers from Kenwood, which scores higher (%v)", *n.Score)
		}
	}
	kw := s.analyze(d, kenwood, friday(15), cold())
	if !kw.Move.Recommend {
		t.Fatalf("Kenwood should get drivers: %v", kw.Move.Reasons)
	}
	found := false
	for _, n := range kw.Move.From {
		found = found || n.Area == hydePark
	}
	if !found {
		t.Error("Kenwood should list Hyde Park (lower score, within 5 km) as a source")
	}
}

func TestNoMoveWithoutNeighbours(t *testing.T) {
	wt, areas := tables(t)
	var rows []HourRow
	for _, f := range fridays {
		rows = append(rows, dayRows(ohare, f, profile(2, map[int]int64{14: 15, 15: 15, 16: 15}), 50, 5)...)
		rows = append(rows, dayRows(nearNorth, f, profile(10, nil), 12, 1)...)
	}
	s := &Server{Weather: wt, Areas: areas}
	ai := s.analyze(build(wt, rows), ohare, friday(15), cold())
	if ai.Move.Recommend {
		t.Error("O'Hare has no area within 5 km, so no move should be recommended")
	}
	if !strings.Contains(strings.Join(ai.Move.Reasons, " "), "No other community area within 5 km") {
		t.Errorf("reasons = %v", ai.Move.Reasons)
	}
}

func TestLowVolumeHoldsAndThinHistoryRefuses(t *testing.T) {
	wt, areas := tables(t)
	s := &Server{Weather: wt, Areas: areas}

	var thin []HourRow
	for _, f := range fridays {
		thin = append(thin, dayRows(nearNorth, f, profile(1, map[int]int64{15: 2}), 10, 1)...)
	}
	ai := s.analyze(build(wt, thin), nearNorth, friday(15), cold())
	if ai.Fare.Action != "hold" || !strings.HasPrefix(ai.Fare.Reasons[0], "Low volume") {
		t.Errorf("8 past trips in the slot should hold the fare for low volume, got %s %v", ai.Fare.Action, ai.Fare.Reasons)
	}
	if ai.Move.Recommend {
		t.Error("no move on low volume")
	}

	one := dayRows(nearNorth, fridays[0], profile(5, map[int]int64{15: 40}), 10, 1)
	ai = s.analyze(build(wt, one), nearNorth, friday(15), cold())
	if ai.Confident || ai.Fare.Action != "insufficient_data" {
		t.Errorf("one past Friday must not be priced, got confident=%v action=%s", ai.Confident, ai.Fare.Action)
	}
}

func TestSurgeFlagsTheBusiestQualifyingHour(t *testing.T) {
	wt, areas := tables(t)
	var rows []HourRow
	for _, f := range fridays {
		rows = append(rows, dayRows(nearNorth, f, profile(2, map[int]int64{10: 4, 12: 10}), 10, 1)...)
	}
	s := &Server{Weather: wt, Areas: areas}
	d := build(wt, rows)

	ai := s.analyze(d, nearNorth, friday(10), cold())
	if ai.Surge == nil || ai.Surge.Hour != 12 {
		t.Fatalf("surge = %+v, want 12:00", ai.Surge)
	}
	if ai.Surge.VsNowPct == nil || *ai.Surge.VsNowPct != 150 {
		t.Errorf("vs now = %v, want +150%% (10 vs 4)", ai.Surge.VsNowPct)
	}
	if ai := s.analyze(d, nearNorth, friday(12), cold()); ai.Surge != nil {
		t.Errorf("no hour after 12:00 is busier, got surge at %d", ai.Surge.Hour)
	}
}

// ---------- backtest engine ----------

// When every week repeats exactly, every prediction must come true.
func TestBacktestPerfectRepeatingWeeks(t *testing.T) {
	wt, areas := tables(t)
	var rows []HourRow
	start := date(2018, 11, 5) // Monday
	for i := 0; i < 42; i++ {
		day := start.AddDate(0, 0, i)
		rows = append(rows, dayRows(hydePark, day, profile(2, map[int]int64{10: 4, 12: 10, 14: 10, 15: 12, 16: 10}), 20, 2)...)
		rows = append(rows, dayRows(woodlawn, day, profile(3, nil), 10, 0.5)...)
	}
	rep, err := RunBacktest(rows, wt, areas, BacktestOptions{Seed: 1})
	if err != nil {
		t.Fatal(err)
	}
	if rep.TestDays != 14 {
		t.Errorf("test days = %d, want 14 (42 days - 28 training)", rep.TestDays)
	}
	if rep.TripsFormula.MAE != 0 {
		t.Errorf("trips MAE = %v, want 0 on identical weeks", rep.TripsFormula.MAE)
	}
	if rep.SurgeFormula.Flags == 0 || rep.SurgeFormula.Precision != 1 || rep.SurgeFormula.Recall != 1 {
		t.Errorf("surge flags=%d precision=%v recall=%v, want all correct", rep.SurgeFormula.Flags, rep.SurgeFormula.Precision, rep.SurgeFormula.Recall)
	}
	if rep.FareN == 0 || rep.FareAccuracy != 1 {
		t.Errorf("fare accuracy = %v over %d cells, want 1", rep.FareAccuracy, rep.FareN)
	}
	if rep.EarnN == 0 || rep.EarnMAE > 0.005 { // production rounds the index to 2 decimals
		t.Errorf("earnings MAE = %v over %d cells, want only rounding (<= 0.005)", rep.EarnMAE, rep.EarnN)
	}
	if rep.MoveRecs == 0 || rep.MoveDemandHeld != 1 {
		t.Errorf("moves = %d, demand held = %v, want all held", rep.MoveRecs, rep.MoveDemandHeld)
	}
}

// Predictions for a test date may only use earlier dates: changing the test date's
// own trips changes the actuals but must not change a single prediction.
func TestBacktestHasNoLookahead(t *testing.T) {
	wt, areas := tables(t)
	mk := func(lastDayTrips int64) []HourRow {
		var rows []HourRow
		start := date(2018, 11, 5)
		for i := 0; i < 29; i++ {
			n := int64(3 + i%4)
			if i == 28 {
				n = lastDayTrips
			}
			rows = append(rows, dayRows(nearNorth, start.AddDate(0, 0, i), profile(n, nil), 10, 1)...)
		}
		return rows
	}
	a, err := RunBacktest(mk(3), wt, areas, BacktestOptions{Seed: 1, MinDayShare: 0.01})
	if err != nil {
		t.Fatal(err)
	}
	b, err := RunBacktest(mk(300), wt, areas, BacktestOptions{Seed: 1, MinDayShare: 0.01})
	if err != nil {
		t.Fatal(err)
	}
	if a.TestDays != 1 || b.TestDays != 1 {
		t.Fatalf("want exactly one test day, got %d and %d", a.TestDays, b.TestDays)
	}
	if a.TripsFormula.MeanPred != b.TripsFormula.MeanPred || a.TripsRegression.MeanPred != b.TripsRegression.MeanPred {
		t.Errorf("predictions changed with the test day's own data: %v vs %v", a.TripsFormula.MeanPred, b.TripsFormula.MeanPred)
	}
	if a.TripsFormula.MeanActual == b.TripsFormula.MeanActual {
		t.Error("actuals should differ between the two runs")
	}
}

func TestPoissonNoiseFloor(t *testing.T) {
	approx(t, "E|X-1| for Poisson(1)", poissonMAD(1), 2/math.E, 1e-9) // known closed form: 2/e
	approx(t, "zero", poissonMAD(0), 0, 0)
}

func TestFitOLSRecoversKnownLine(t *testing.T) {
	var s []regSample
	for i := 0; i < 50; i++ {
		x := [4]float64{1, float64(i), float64(i % 7), float64((i * 3) % 11)}
		s = append(s, regSample{x: x, y: 0.5 + 2*x[1] - 1*x[2] + 0.25*x[3]})
	}
	beta, ok := fitOLS(s)
	if !ok {
		t.Fatal("fit failed")
	}
	for i, want := range []float64{0.5, 2, -1, 0.25} {
		approx(t, "beta", beta[i], want, 1e-3)
	}
}
