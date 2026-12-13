# Backtest: are the insights right?

Full generated numbers: [BACKTEST_RESULTS.md](BACKTEST_RESULTS.md). Code: `backend/internal/api/backtest.go`.

## How it is tested

**Walk-forward replay.** For each test date D (2018-11-29 → 2018-12-30, after 4 weeks of history):

1. Rebuild the operator's inputs from `area_hourly_insights` rows with `trip_date < D` only.
   `TestRebuiltInputsMatchWeekdayTables` proves the rebuild equals what production reads
   from the weekday tables.
2. Run the production `analyze()` for every area and every hour of D. Live weather is
   replaced by D's seasonal condition.
3. Compare each prediction with what `area_hourly_insights` recorded on D.

`TestBacktestHasNoLookahead` proves a date's own trips never change its predictions.
`TestBacktestPerfectRepeatingWeeks` proves the scorer gives 100% when the future really
repeats the past.

**"Actual" uses the same rule.** For example, an actual surge means the trips that really
happened met the same thresholds: ≥ 5 trips, ≥ 1.2× a normal hour, and ≥ 1.25× the current hour.

**Comparisons**
- *Same slot last week*: the naive baseline.
- *Linear regression*: refitted every day on all earlier days, using formula expected, last
  week, and the last-7-days mean.
- *Noise floor / ceiling*: the error that would remain even if expected trips were exactly
  right, because real counts scatter randomly (Poisson) around their average.

Run it:

```bash
cd backend && ./bin/trip-insights -backtest
```

```bash
cd backend && go test ./internal/api/ -run StoredData -v
```

## Results (31 test days, 56,928 area-hours)

| Insight | Result | Context |
|---|---|---|
| Expected trips per area-hour | MAE **0.92 trips**, WAPE 49%, bias +2% | Avg actual 1.86 trips. Noise floor 0.72 (39%). Last-week baseline 1.10 (59%). |
| … added up per area-day | WAPE **19%** | |
| … added up per city-hour | WAPE **16%** | |
| Surge in next 3 h | **50%** exactly right, **67%** a surge within the 3 h; trips rose in 77% | Base rate 6%, so about 8× better than guessing. Ceiling if expected were exact: 67%. Recall 43%. |
| "Surge +X%" size | Median predicted **+76%**, median actual **+64%** | Per-case gap is large (mean 132 points): with ~4 trips now, one trip is 25 points. |
| Fare action | **64%** same action as the actual trips imply | Ceiling 72%. "Increase" calls had above-normal demand 69% of the time. Increase → actual decrease 23% of increases. |
| Earnings vs city | Above/below agreement **74%**, MAE 0.17 | "Above city" claims held 78% |
| Move drivers | Demand really ≥ 1.2×: **56%**; fare + tip ≥ city: **70%**; both: **46%** | Base rate 44%, so a lift of 1.28×. Target busier than source in 58% of pairs. |
| Weather | Not testable | Only cold months synced |

Holidays are not the cause: excluding Christmas Eve changes every number by under 2 points.

## Is the formula wrong?

No. The error is mostly randomness in very small counts:

- It is **unbiased** (+2%) and **beats the naive last-week baseline** by 16% on MAE.
- It is **0.2 trips above the noise floor**. About 80% of its error would remain even with a
  perfect average.
- Error shrinks as the data gets denser. The same replay on randomly thinned data:

| Share of synced trips | Avg trips per area-hour | Formula WAPE | Noise floor | Surge precision | Fare accuracy |
|---|---|---|---|---|---|
| 25% | 0.49 | 80% | 68% | 48% | 57% |
| 50% | 0.93 | 62% | 52% | 50% | 62% |
| 100% (now) | 1.86 | 49% | 39% | 50% | 64% |

The synced rows are a thin slice of each day: about 3,500 trips a day city-wide, and every
new sync page lands on all 61 dates. Syncing more pages makes these same days denser, which
lowers trip and fare error by roughly 1/√(density).

Two limits come from how the rules are defined, not from the averages:

- **Surge** compares one specific hour with another on one specific day. Even with perfect
  averages, only ~67% of predicted surges meet all thresholds on the day. More data doesn't
  move this ceiling.
- **Move drivers** has the weakest lift (1.28×). It multiplies three noisy single-hour
  indices, and its "volume OK" gate (≥ 2 expected trips) is very low for this sparse data.

## Can a simple regression replace it?

It can be applied, and the backtest already runs one, but on this data it does **not** do better:

| | Formula | Regression |
|---|---|---|
| Area-hour MAE | 0.92 | 0.93 |
| Area-day WAPE | 18.9% | 19.7% |
| City-hour WAPE | 16.1% | 18.4% |
| Surge precision / recall | 50% / 43% | 54% / 36% |

The fitted model is `0.73 × formula + 0.24 × last-7-days mean + 0.01`. It learns to use the
formula and shrink it slightly toward the recent level. Its higher surge precision comes only
from being more cautious, which costs recall.

A regression is worth adding when it has information the weekday-hour average can't use:

- several seasons or weather conditions;
- holidays and events;
- trends across months.

At that point a Poisson regression (count model) with these features is the natural upgrade:

```
log E[trips] = area + weekday×hour + month/weather + holiday + recent level
```

It would replace the fixed multiplications (demand × weather) with fitted effects, and the
same backtest would score it.
