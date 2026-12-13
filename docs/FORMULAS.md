# Formulas

Every number the system produces, from one trip up to a dashboard recommendation.

Notation:
- **a** is a community area, **d** a date, **w** the ISO weekday (1 = Mon … 7 = Sun),
  **h** an hour (0–23) and **m** a month.
- `Σ` means "sum over". `round2` rounds to 2 decimals, and every ratio below is rounded
  this way.
- "City" means all areas added together.

Worked numbers use **Hyde Park (area 41), Friday 15:00**, taken from the live API.

Section 9 compares these formulas with a regression on past data.
To set the system up, see [SETUP.md](SETUP.md).

---

## 1. Per trip → hourly totals (`area_hourly_insights`)

Each trip with pickup area `a` and start time `d, h` adds to row `(a, d, h)`:

```
trip_count  += 1
fare_count  += 1        (only if fare is present)
fare_sum    += fare
fare_min     = min(fare_min, fare)
fare_max     = max(fare_max, fare)
tip_count, tip_sum, tip_min, tip_max   — same as fare
```

and in the same way to row `(a, w, h)` of `area_weekday_hourly_insights`, where `w = ISODOW(d)`.

So the weekday table always equals the hourly table summed over all dates of that weekday:

```
weekday_hourly(a, w, h).X = Σ  hourly(a, d, h).X      for d with ISODOW(d) = w     (X = counts, sums)
weekday_hourly(a, w, h).min = MIN over those d,   .max = MAX over those d
```

---

## 2. Daily insights (`area_daily_insights`) — from the hourly table

For one area and date, over its hours h = 0…23:

| Field | Formula |
|---|---|
| trip_count | `Σh trip_count(a,d,h)` |
| avg_fare | `round2( Σh fare_sum / Σh fare_count )` (null if no fares) |
| avg_tip | `round2( Σh tip_sum / Σh tip_count )` |
| fare_high / fare_low | `MAX fare_max` / `MIN fare_min` |
| tip_high / tip_low | `MAX tip_max` / `MIN tip_min` |
| peak_hour | `argmax_h trip_count(a,d,h)`, ties → earliest hour |
| low_hour | `argmin_h trip_count(a,d,h)`, where a missing hour counts as 0; ties → earliest hour |
| hours_with_data | number of hours that have a row |

Averages are weighted by trips: `Σ sum / Σ count`, **not** the mean of the hourly averages.

---

## 3. Weekday insights (`area_weekday_insights`) — 7 rows per area

```
days_observed(a, w) = number of distinct dates d with ISODOW(d) = w that have trips in area a
```

| Field | Formula |
|---|---|
| trip_count | `Σh weekday_hourly(a,w,h).trip_count` |
| trips_per_day | `round2( trip_count / days_observed )` |
| avg_fare | `round2( Σh fare_sum / Σh fare_count )` |
| avg_tip | `round2( Σh tip_sum / Σh tip_count )` |
| highs / lows | `MAX fare_max`, `MIN fare_min` (same for tip) |
| peak_hour / low_hour | argmax / argmin over h of `weekday_hourly(a,w,h).trip_count` (missing hours = 0, ties → earliest) |
| day_type | `weekend` if w ≥ 6, else `weekday` |

Example (area 8, Mondays): 4,054 trips ÷ 9 Mondays = **450.44 trips per day**.

---

## 4. Building blocks for the operator (`internal/api/operator.go`)

### 4.1 Expected trips — "how busy is this hour usually?"

```
expected(a, w, h) = round2( weekday_hourly(a,w,h).trip_count / days_observed(a,w) )
```
Hyde Park, Friday 15:00: 34 ÷ 9 = **3.78 trips**

### 4.2 Normal hour — the area's average hour

```
normal(a) = Σw Σh weekday_hourly(a,w,h).trip_count  /  Σw days_observed(a,w)  /  24
```
Hyde Park: **1.75 trips per hour**

### 4.3 Demand index — "how much busier than usual?"

```
demand(a, w, h) = round2( expected(a,w,h) / normal(a) )
```
Hyde Park: 3.78 ÷ 1.75 = **2.16**

### 4.4 Three-hour window (for stable fare/tip averages)

```
window(a, w, h) = Σ over k ∈ {h−1, h, h+1} of weekday_hourly(a, w, k)
                  (wraps across midnight into the previous / next weekday)
cityWindow(w, h) = same, summed over all areas
avgFare(window) = fare_sum / fare_count        avgTip(window) = tip_sum / tip_count
```

### 4.5 Fare, tip and earnings indices — "do trips here pay more than the city?"

```
fareIndex     = round2( avgFare(window(a))  / avgFare(cityWindow) )
tipIndex      = round2( avgTip(window(a))   / avgTip(cityWindow) )
earningsIndex = round2( (avgFare + avgTip)(window(a)) / (avgFare + avgTip)(cityWindow) )
```
Hyde Park: fare **1.33**, tip **1.78**, earnings **1.35**

### 4.6 Weather index — "how does this weather change demand here?"

Live condition from the current temperature (°C) and weather code:

```
cold     if snow code or temp ≤ 5
monsoon  else if rain/shower/thunder code
summer   else if temp ≥ 20
autumn   otherwise
```

Each calendar month is mapped to one condition by `chicago_seasons.json`
(Jan–Mar, Nov–Dec cold · Apr–Jun summer · Jul–Sep monsoon · Oct autumn). Then:

```
tripsPerDay(a, C) = Σ trips in months of condition C  /  Σ days with trips in those months
tripsPerDay(a)    = Σ trips in all months             /  Σ days with trips in all months

weatherIndex(a, C) = round2( tripsPerDay(a, C) / tripsPerDay(a) )
                     = 1.0 if the area has no trips under C yet
```

Weather fare and tip indices use the same idea with `avgFare` and `avgTip` instead of trips per day.
Hyde Park: no "autumn" history yet → **1.0**

### 4.7 Opportunity score — "how good is it for a driver to be here now?"

```
score(a, w, h, C) = round2( earningsIndex × demand(a,w,h) × weatherIndex(a,C) )
```
1.0 = an ordinary area at an ordinary hour. Hyde Park: 1.35 × 2.16 × 1.0 = **2.92**

---

## 5. Data-sufficiency checks

| Name | Condition |
|---|---|
| confident | `days_observed(a, w) ≥ 2` and `normal(a) > 0` |
| volumeOK | confident **and** `weekday_hourly(a,w,h).trip_count ≥ 10` **and** `expected(a,w,h) ≥ 2` |
| priceable | `window(a).fare_count ≥ 30` **and** `window(a).tip_count ≥ 30` (otherwise no earnings index or score) |

Hyde Park: 9 Fridays, 34 slot trips, 3.78 expected → all pass.

---

## 6. Recommendations

### 6.1 Fare change

```
combined = demand(a,w,h) × weatherIndex(a, C_now)
pct      = clamp( round((combined − 1) × 20 / 5) × 5 ,  −15 , +25 )

action   = insufficient_data   if not confident
         = hold                if not volumeOK
         = increase            if pct ≥ +5
         = decrease            if pct ≤ −5
         = hold                otherwise
```
Hyde Park: (2.16 − 1) × 20 = 23.2 → nearest 5 = 25 → **increase 25%**

### 6.2 Upcoming surge

For each of the next three hours k = h+1, h+2, h+3:

```
surge(k)  ⇔  confident
           and expected(a, k) ≥ 5
           and demand(a, k)   ≥ 1.2
           and expected(a, k) ≥ 1.25 × max(expected(a, h), 1)

vsNow%(k) = round2( (expected(k) − expected(h)) / expected(h) × 100 )
```
If several hours qualify, the one with the most expected trips is shown.
Hyde Park 18:00: 4.78 expected (+26%, 2.73×) but < 5 trips → **no surge**.

### 6.3 Move drivers within 5 km

Distance between area centres (haversine, R = 6371 km):

```
km = 2R · asin( √( sin²(Δlat/2) + cos(lat1)·cos(lat2)·sin²(Δlon/2) ) )
```

```
recommend(a)  ⇔  confident and volumeOK
              and score(a)            ≥ 1.3
              and earningsIndex(a)    ≥ 1.05
              and demand(a) × weather ≥ 1.2

from(a) = { n : km(a, n) ≤ 5, n ≠ a, score(n) < score(a) or score(n) unknown }
          sorted by score ascending, unknown last

if no area within 5 km, or from(a) is empty → no recommendation
```
Hyde Park: 2.92 ≥ 1.3, 1.35 ≥ 1.05, 2.16 ≥ 1.2 → **move from Woodlawn (score 0.95), then unscored neighbours**.

### 6.4 Weather change

If the next hours' forecast condition `C'` differs from now:

```
weatherIndex(a, C') ≥ 1.05  → demand up
weatherIndex(a, C') ≤ 0.95  → demand down
otherwise                   → about the same
no history under C'         → effect unknown
```

### 6.5 Ranking the action list

```
rank(a) = 1 if fare action = increase or a surge exists or recommend(a), else 0
order   = rank descending, then expected(a, w, h) descending
```

---

## 7. Display helpers

```
signed % of an index = (index − 1) × 100        e.g. 1.33 → "+33%"
words:  |(index − 1) × 100| < 3 → "about the same as", otherwise "N% above / below"
```

## 8. All thresholds

| Constant | Value | Used in |
|---|---|---|
| minDaysConfident | 2 days | confident |
| minSlotTrips | 10 trips | volumeOK |
| minExpectedAct | 2 trips | volumeOK |
| minTripsForPrice | 30 fares and 30 tips | priceable |
| fareSensitivity | 20 | fare % |
| maxIncreasePct / maxDecreasePct | +25 / −15 % | fare % |
| minSurgeTrips | 5 trips | surge |
| surgeVsNormal | 1.2× | surge |
| surgeVsNow | 1.25× | surge |
| moveMinScore | 1.3 | move |
| moveMinEarnings | 1.05 | move |
| moveMinDemand | 1.2 | move |
| nearbyKM | 5 km | move |
| weather up / down | ≥ 1.05 / ≤ 0.95 | weather change |

---

## 9. Are the formulas right? Formula vs regression on past data

Full report: [BACKTEST.md](BACKTEST.md) (findings) and [BACKTEST_RESULTS.md](BACKTEST_RESULTS.md) (raw output).
Code: `backend/internal/api/backtest.go`.

### 9.1 How the test works (walk-forward replay)

For every test date **D** (2018-11-29 → 2018-12-30, 31 days, 56,928 area-hours):

```
1. inputs(D)     = weekday-hour tables rebuilt from dates < D only      (no lookahead)
2. prediction(D) = analyze(inputs(D))                                    (same production code)
3. actual(D)     = the same rule applied to the trips recorded on D
4. error         = compare prediction(D) with actual(D)
```

Dates with under half a median day's trips are skipped (2018-12-25, 2018-12-31).

### 9.2 Error measures

For predictions `pᵢ` and actual values `yᵢ` over `n` cells:

```
MAE   = Σ |pᵢ − yᵢ| ÷ n                       average miss, in trips
RMSE  = √( Σ (pᵢ − yᵢ)² ÷ n )                  punishes big misses more
WAPE  = Σ |pᵢ − yᵢ| ÷ Σ yᵢ                     miss as a % of all trips
Bias  = (Σ pᵢ − Σ yᵢ) ÷ Σ yᵢ                   + = over-predicts, − = under-predicts

Noise floor = Σ E|Xᵢ − pᵢ| ÷ n,  Xᵢ ~ Poisson(pᵢ)
```

The noise floor is the error you would still get if the formula were *exactly* right,
because trips arrive randomly. No method can reliably beat it.

```
Precision = flagged and really happened ÷ flagged         "when it says surge, is it right?"
Recall    = flagged and really happened ÷ really happened  "how many real surges did it catch?"
Base rate = really happened ÷ all cells                    what random guessing would score
Lift      = precision ÷ base rate
```

### 9.3 The regression it was compared with

An ordinary least-squares (OLS) model, refitted every test day on the 28 days before it:

```
trips(a, d, h) = β₀ + β₁ · formula_expected(a, w, h)
                    + β₂ · trips(a, d − 7, h)                (same slot last week)
                    + β₃ · mean(trips(a, d − 7 … d − 1, h))   (last-7-days mean at this hour)

β = (XᵀX + λI)⁻¹ Xᵀy,   λ = 1e-6 × n   (tiny ridge, only for numerical stability)
```

Last fit on this data:

```
trips = 0.011 + 0.730 × formula − 0.013 × last week + 0.237 × last-7-days mean
```

The model gives the formula ~73% of the weight: it mostly copies it, nudged toward recent levels.

### 9.4 Results

| Insight | Formula | Regression | Other reference |
|---|---|---|---|
| Expected trips per area-hour (MAE) | **0.92** trips (WAPE 49.2%, bias +2.2%) | 0.93 (50.1%, −1.7%) | Last week 1.10 (59.1%); noise floor 0.72 (38.6%) |
| Trips per area-day (WAPE) | **18.9%** | 19.7% | |
| Trips per city-hour (WAPE) | **16.1%** | 18.4% | |
| Surge: precision exact hour / any of next 3 h | 50.3% / 66.5% | 53.7% / 69.5% | Base rate 6.2%; ceiling 67.0% |
| Surge: recall | **42.9%** | 36.1% | |
| Surge: trips actually rose | 77.2% | 78.9% | |
| Surge size ("up by X%") | median predicted +76% vs actual +64% | — | mean gap 132 points |
| Fare action accuracy | 63.7% | — | ceiling 72.2% |
| "Increase" followed by above-normal demand | 68.9% | — | |
| Earnings index above/below city agreement | 74.2% (MAE 0.17) | — | "above city" claims held 78.2% |
| Move drivers: demand really ≥ 1.2× | 55.8% | — | base rate 43.7% (lift 1.28×) |
| Move drivers: fare + tip really ≥ city | 70.4% | — | |
| Weather index | not testable | — | all synced months are "cold" |

"Ceiling" = the score the rule would get if expected trips were exact, using simulated Poisson days.
Leaving holidays out (`-no-holidays`) changes every figure by under 2 points.

**Error vs data density** (replaying with a random share of the synced trips):

| Share of trips | 25% | 50% | 100% |
|---|---|---|---|
| Formula WAPE | 80% | 62% | 49% |
| Noise floor | 68% | 52% | 39% |
| Surge precision | 48% | 50% | 50% |
| Fare accuracy | 57% | 62% | 64% |

### 9.5 Verdict

- **The formula is not wrong.** It is nearly unbiased (+2%), beats "same slot last week",
  and sits ~10 WAPE points above the noise floor at every density. Most of its error is randomness
  from thin data (~1.86 trips per area-hour), which shrinks as more trips sync into the same days.
- **Regression can be applied but does not help yet.** It ties on area-hours, loses when
  added up, and its better surge precision comes only from flagging fewer surges (lower recall).
- **Switch to regression when** the data has things the weekday-hour average cannot capture:
  several seasons or real weather, holidays and month-to-month trends. Use a Poisson regression
  (trip counts), and score it with the same backtest before changing production.
- **Weakest rule: move drivers** (lift 1.28×). Its volume check (≥ 2 expected trips) is low for data this thin.
