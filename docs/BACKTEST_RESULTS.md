# Backtest of operator insights

Test dates **2018-11-29 → 2018-12-30** (31 days). Each date is predicted only from data before it, then compared with what was recorded that day.
Skipped: 2018-12-25 (under half a median day's trips), 2018-12-31 (under half a median day's trips).

## 1. Expected trips per area-hour

56928 area-hour cells.

| Method | Cells | MAE (trips) | RMSE | WAPE | Bias |
|---|---|---|---|---|---|
| Formula (weekday-hour average) | 56928 | 0.92 | 1.99 | 49.2% | +2.2% |
| Same slot last week | 56928 | 1.10 | 2.56 | 59.1% | +0.6% |
| Linear regression | 56928 | 0.93 | 2.06 | 50.1% | -1.7% |
| Noise floor (formula exactly right, Poisson) | | 0.72 | | 38.6% | |

Average actual trips per area-hour: 1.86.

Same predictions added up to larger units:

| Level | Method | N | MAE | RMSE | WAPE | Bias |
|---|---|---|---|---|---|---|
| Area-day | Formula | 2372 | 8.46 | 23.43 | 18.9% | +2.2% |
| Area-day | Regression | 2372 | 8.78 | 25.10 | 19.7% | -1.7% |
| City-hour | Formula | 744 | 22.98 | 33.50 | 16.1% | +2.2% |
| City-hour | Regression | 744 | 26.16 | 36.30 | 18.4% | -1.7% |

Regression (last fit): trips = 0.011 + 0.730 × formula expected + -0.013 × same slot last week + 0.237 × last-7-days mean at this hour

## 2. Surge in the next 3 hours

49812 cells (hours 00–20), 3097 actual surges (base rate 6.2%).

| Method | Surges flagged | Precision (exact hour) | Precision (any of next 3h) | Recall | Trips actually rose | Ceiling if expected were exact |
|---|---|---|---|---|---|---|
| Formula | 1998 | 50.3% | 66.5% | 42.9% | 77.2% | 67.0% |
| Regression | 1608 | 53.7% | 69.5% | 36.1% | 78.9% | 65.4% |

Predicted rise vs actual (formula, 1903 flags where the current hour had trips): median predicted **+76%**, median actual **+64%**, mean absolute gap **132 points**.

## 3. Fare action

8683 cells where the rule prices (enough volume). Actual action = same rule applied to the trips that really happened.

| Predicted \ Actual | increase | hold | decrease |
|---|---|---|---|
| increase | 3510 | 619 | 1238 |
| hold | 392 | 262 | 451 |
| decrease | 212 | 244 | 1755 |

Action accuracy **63.7%** (ceiling if expected trips were exact: 72.2%). Mean gap in fare %: 8.7 points. When it said increase (5367), demand was really above normal 68.9% of the time.

## 4. Fare + tip vs city (earnings index)

8237 cells with ≥ 5 fares in the 3-hour window on the day.

| Mean absolute error | Above/below city agreement | "Above city" claims (≥ 1.05) | ... held (actual ≥ 1.0) |
|---|---|---|---|
| 0.17 | 74.2% | 1966 | 78.2% |

## 5. Move drivers

916 recommendations.

| Check | Result |
|---|---|
| Demand really ≥ 1.2× normal at that hour | 55.8% (base rate over all volume-OK cells: 43.7%) |
| Fare + tip really ≥ city (764 with enough fares) | 70.4% |
| Both held | 45.5% |
| Target busier than the source area (5622 pairs) | 58.0% |

## 6. Weather

Not testable yet: every synced month maps to "cold", so the weather index is 1.0 everywhere.
