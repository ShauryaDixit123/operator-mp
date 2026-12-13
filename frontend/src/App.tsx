import { useEffect, useState } from 'react'
import {
  api,
  type Area,
  type AreaDetail,
  type AreaInsight,
  type Health,
  type Insight,
  type Jobs,
  type LiveWeather,
  type NowInfo,
  type Overview,
} from './api'

const money = (v: number | null | undefined) => (v == null ? '—' : `$${v.toFixed(2)}`)
const num = (v: number | null | undefined, d = 1) => (v == null ? '—' : v.toLocaleString(undefined, { maximumFractionDigits: d }))
const hourLabel = (h: number | null | undefined) => (h == null ? '—' : `${String(h).padStart(2, '0')}:00`)
const times = (v: number | null | undefined) => (v == null ? '—' : `${v.toFixed(1)}×`)

/** An index like 1.12 shown as "+12%" relative to a baseline. */
function IndexDelta({ idx }: { idx: number | null | undefined }) {
  if (idx == null) return <span className="delta">—</span>
  const d = (idx - 1) * 100
  const cls = Math.abs(d) < 3 ? 'flat' : d > 0 ? 'up' : 'down'
  return (
    <span className={`delta ${cls}`}>
      {d > 0 ? '▲' : d < 0 ? '▼' : '•'} {Math.abs(d).toFixed(0)}%
    </span>
  )
}

function FareBadge({ a }: { a: AreaInsight }) {
  const f = a.fare
  if (f.action === 'increase') return <span className="badge up">▲ Raise {f.pct}%</span>
  if (f.action === 'decrease') return <span className="badge down">▼ Lower {-f.pct}%</span>
  if (f.action === 'hold') return <span className="badge hold">Hold</span>
  return <span className="badge muted-badge">No data</span>
}

export default function App() {
  const [health, setHealth] = useState<Health | null>(null)
  const [areas, setAreas] = useState<Area[]>([])
  const [area, setArea] = useState<number | null>(null)
  const [at, setAt] = useState('') // '' = live now; else YYYY-MM-DDTHH:MM Chicago time
  const [overview, setOverview] = useState<Overview | null>(null)
  const [detail, setDetail] = useState<AreaDetail | null>(null)
  const [jobs, setJobs] = useState<Jobs | null>(null)
  const [error, setError] = useState<string | null>(null)

  useEffect(() => {
    api.health().then(setHealth).catch((e) => setError(`API unreachable: ${e.message}`))
    api.areas().then(setAreas).catch(() => {})
    api.jobs().then(setJobs).catch(() => {})
  }, [])

  useEffect(() => {
    const load = () => {
      const p = area == null ? api.overview(at).then((o) => (setOverview(o), setDetail(null))) : api.area(area, at).then(setDetail)
      p.then(() => setError(null)).catch((e) => setError(e.message))
    }
    load()
    if (at) return
    const id = setInterval(load, 5 * 60 * 1000) // live mode: refresh every 5 minutes
    return () => clearInterval(id)
  }, [area, at])

  const now = detail?.now ?? overview?.now
  const weather = detail?.weather ?? overview?.weather

  return (
    <div className="app">
      <header>
        <div>
          <h1>Chicago Rideshare Operator Insights</h1>
          <p className="muted small">Recommendations from past trips at the same weekday, hour and weather, for each community area.</p>
        </div>
        <div className="header-right">
          <label className="field">
            Area
            <select value={area ?? ''} onChange={(e) => setArea(e.target.value ? Number(e.target.value) : null)}>
              <option value="">All areas: action list</option>
              {areas.map((a) => (
                <option key={a.community_area} value={a.community_area}>
                  {a.community_area} · {a.name}
                </option>
              ))}
            </select>
          </label>
          <label className="field">
            Time
            <input type="datetime-local" value={at} onChange={(e) => setAt(e.target.value)} step={3600} />
            {at && (
              <button className="link" onClick={() => setAt('')}>
                Back to now
              </button>
            )}
          </label>
          <span className={`pill ${health?.status === 'ok' ? 'ok' : 'bad'}`}>
            API {health ? health.status : '…'} · DB {health?.database ?? '…'}
          </span>
        </div>
      </header>

      {error && <p className="error">{error}</p>}
      {now && weather && <ContextBar now={now} weather={weather} planning={!!at} />}

      {area == null && overview && <ActionList overview={overview} onPick={setArea} />}
      {area != null && detail && <AreaView d={detail} onPick={setArea} />}

      {jobs && (
        <details className="jobs">
          <summary>
            Sync job · next run: offset {jobs.next.offset.toLocaleString()}, limit {jobs.next.limit.toLocaleString()}
          </summary>
          <table>
            <thead>
              <tr>
                <th>#</th>
                <th>Status</th>
                <th>Offset</th>
                <th>Limit</th>
                <th>Fetched</th>
                <th>Inserted</th>
                <th>Skipped</th>
                <th>Started</th>
              </tr>
            </thead>
            <tbody>
              {jobs.runs.map((j) => (
                <tr key={j.id} title={j.error ?? ''}>
                  <td>{j.id}</td>
                  <td className={`status ${j.status}`}>{j.status}</td>
                  <td>{j.offset.toLocaleString()}</td>
                  <td>{j.limit.toLocaleString()}</td>
                  <td>{j.rows_fetched}</td>
                  <td>{j.rows_inserted}</td>
                  <td>{j.rows_skipped}</td>
                  <td>{new Date(j.started_at).toLocaleString()}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </details>
      )}
    </div>
  )
}

/* ---------- Time + live weather ---------- */

function ContextBar({ now, weather, planning }: { now: NowInfo; weather: LiveWeather; planning: boolean }) {
  const c = weather.current
  return (
    <section className="panel context">
      <div>
        <div className="eyebrow">{planning ? 'Planning for' : 'Right now in Chicago'}</div>
        <div className="now-title">
          {now.day_name} · {hourLabel(now.hour)}
        </div>
        <span className={`tag ${now.day_type}`}>{now.day_type === 'weekend' ? 'Weekend' : 'Weekday'}</span>
      </div>
      <div className="wx">
        <div className="eyebrow">
          Live weather {weather.source === 'seasonal-fallback' && <span className="warn">(unavailable, using seasonal estimate)</span>}
        </div>
        <div className="wx-now">
          <span className="wx-temp">{c.temp_c.toFixed(0)}°C</span>
          <span>
            {c.description}
            <br />
            <span className="muted small">
              Counts as <b>{c.condition_label}</b> for past-data comparison
            </span>
          </span>
        </div>
      </div>
      {!planning && weather.upcoming && weather.upcoming.length > 0 && (
        <div className="wx-next">
          <div className="eyebrow">Next hours</div>
          <div className="wx-chips">
            {weather.upcoming.slice(0, 3).map((r) => (
              <div key={r.time} className={`wx-chip ${r.condition !== c.condition ? 'change' : ''}`}>
                <b>{hourLabel(r.hour)}</b> {r.temp_c.toFixed(0)}°C · {r.description}
                {r.precip_prob_pct != null && r.precip_prob_pct > 0 && <> · {r.precip_prob_pct}% rain</>}
              </div>
            ))}
          </div>
        </div>
      )}
      {planning && <p className="muted small full">Weather shown is live; past-data comparisons use the selected time.</p>}
    </section>
  )
}

/* ---------- All areas ---------- */

function ActionList({ overview, onPick }: { overview: Overview; onPick: (a: number) => void }) {
  const [onlyActions, setOnlyActions] = useState(true)
  const actionable = (a: AreaInsight) => a.fare.action === 'increase' || a.fare.action === 'decrease' || a.surge != null || a.move.recommend
  const rows = overview.areas.filter((a) => !onlyActions || actionable(a))
  const counts = {
    raise: overview.areas.filter((a) => a.fare.action === 'increase').length,
    lower: overview.areas.filter((a) => a.fare.action === 'decrease').length,
    surge: overview.areas.filter((a) => a.surge).length,
    move: overview.areas.filter((a) => a.move.recommend).length,
  }
  return (
    <section>
      <div className="section-head">
        <h2>What to do now, by area</h2>
        <label className="small muted check">
          <input type="checkbox" checked={onlyActions} onChange={(e) => setOnlyActions(e.target.checked)} /> Only areas with an action
        </label>
      </div>
      <div className="cards">
        <Stat label="Raise fare" value={String(counts.raise)} sub="areas" />
        <Stat label="Lower fare" value={String(counts.lower)} sub="areas" />
        <Stat label="Surge in next 3 h" value={String(counts.surge)} sub="areas" />
        <Stat label="Send drivers to" value={String(counts.move)} sub="areas" />
      </div>
      {rows.length === 0 ? (
        <p className="muted">No actions right now: demand everywhere is close to normal for this time.</p>
      ) : (
        <table className="actions">
          <thead>
            <tr>
              <th>Area</th>
              <th>Expected trips this hour</th>
              <th>Fare</th>
              <th>Upcoming surge</th>
              <th>Opportunity now</th>
              <th>Drivers</th>
            </tr>
          </thead>
          <tbody>
            {rows.map((a) => (
              <tr key={a.area} onClick={() => onPick(a.area)} className="clickable" title={a.insights.map((i) => `${i.title}: ${i.detail}`).join('\n\n')}>
                <td>
                  <b>{a.name}</b> <span className="muted small">#{a.area}</span>
                </td>
                <td>
                  {num(a.now.expected_trips)} <span className="muted small">({times(a.now.demand_index)} normal)</span>
                </td>
                <td>
                  <FareBadge a={a} />
                </td>
                <td>
                  {a.surge ? (
                    <span className="badge up">
                      {hourLabel(a.surge.hour)} · ~{num(a.surge.expected_trips, 0)} trips
                    </span>
                  ) : (
                    <span className="muted">—</span>
                  )}
                </td>
                <td>
                  <Score v={a.opportunity.score} />
                </td>
                <td>{a.move.recommend ? <span className="badge move">Move drivers here</span> : <span className="muted">—</span>}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      <p className="muted small">Click an area for its full insights. Hover a row for the reasons.</p>
    </section>
  )
}

/* ---------- One area ---------- */

function AreaView({ d, onPick }: { d: AreaDetail; onPick: (a: number) => void }) {
  const ai = d.insight
  return (
    <>
      <section>
        <div className="section-head">
          <h2>
            Insights for {ai.name} <span className="muted">#{ai.area}</span>
          </h2>
          <FareBadge a={ai} />
        </div>
        <div className="insights">
          {ai.insights.map((i, k) => (
            <InsightCard key={k} i={i} />
          ))}
        </div>
      </section>

      <section className="two-col">
        <NextHours d={d} />
        <MoveDrivers ai={ai} onPick={onPick} />
      </section>

    </>
  )
}

function InsightCard({ i }: { i: Insight }) {
  const icon = { fare: '$', surge: '↗', move: '⇢', weather: '☁' }[i.kind]
  return (
    <div className={`insight ${i.level}`}>
      <div className="insight-icon">{icon}</div>
      <div>
        <div className="insight-title">{i.title}</div>
        <div className="insight-detail">{i.detail}</div>
      </div>
    </div>
  )
}

function NextHours({ d }: { d: AreaDetail }) {
  const ai = d.insight
  const max = Math.max(1, ...d.today_profile.map((h) => h.expected_trips ?? 0))
  const upcomingHours = new Set(ai.upcoming.filter((u) => u.dow === d.now.dow).map((u) => u.hour))
  return (
    <div className="panel">
      <div className="eyebrow">Typical {d.now.day_name}: expected trips per hour</div>
      <div className="strip" role="img" aria-label={`Expected trips per hour on ${d.now.day_name}`}>
        {d.today_profile.map((h) => (
          <div
            key={h.hour}
            className="strip-col"
            title={`${hourLabel(h.hour)} · ~${num(h.expected_trips, 1)} trips · ${times(h.demand_index)} normal · avg fare ${money(h.avg_fare)} · avg tip ${money(h.avg_tip)}`}
          >
            <div
              className={`strip-bar ${h.hour === d.now.hour ? 'current' : ''} ${upcomingHours.has(h.hour) ? 'next' : ''} ${ai.surge?.hour === h.hour && ai.surge.dow === d.now.dow ? 'surge' : ''}`}
              style={{ height: `${((h.expected_trips ?? 0) / max) * 100}%` }}
            />
            <span className={h.hour === d.now.hour ? 'strip-label current' : 'strip-label'}>{h.hour % 3 === 0 || h.hour === d.now.hour ? h.hour : ''}</span>
          </div>
        ))}
      </div>
      <div className="legend small">
        <span>
          <i className="swatch now" /> Now
        </span>
        <span>
          <i className="swatch next" /> Next 3 h
        </span>
        <span>
          <i className="swatch surge" /> Surge
        </span>
        <span className="muted">Normal hour ≈ {num(d.normal_hour_trips)} trips</span>
      </div>
      <table className="compact">
        <thead>
          <tr>
            <th>Hour</th>
            <th>Expected trips</th>
            <th>vs now</th>
            <th>Avg fare</th>
            <th>Avg tip</th>
          </tr>
        </thead>
        <tbody>
          {[ai.now, ...ai.upcoming].map((s, k) => (
            <tr key={k}>
              <td>
                {hourLabel(s.hour)} {k === 0 && <span className="muted small">now</span>}
                {s.dow !== d.now.dow && <span className="muted small"> {s.day_name.slice(0, 3)}</span>}
              </td>
              <td>
                {num(s.expected_trips)} <span className="muted small">({times(s.demand_index)})</span>
              </td>
              <td>{k === 0 ? '' : s.vs_now_pct == null ? '—' : `${s.vs_now_pct > 0 ? '+' : ''}${s.vs_now_pct.toFixed(0)}%`}</td>
              <td>{money(s.avg_fare)}</td>
              <td>{money(s.avg_tip)}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  )
}

function MoveDrivers({ ai, onPick }: { ai: AreaInsight; onPick: (a: number) => void }) {
  const o = ai.opportunity
  return (
    <div className="panel">
      <div className="eyebrow">Driver positioning this hour (5 km radius)</div>
      <table className="compact breakdown">
        <tbody>
          <tr>
            <td>Fare per trip vs city</td>
            <td>
              <IndexDelta idx={o.fare_index} />
            </td>
          </tr>
          <tr>
            <td>Tip per trip vs city</td>
            <td>
              <IndexDelta idx={o.tip_index} />
            </td>
          </tr>
          <tr>
            <td>Fare + tip vs city</td>
            <td>{times(o.earnings_index)}</td>
          </tr>
          <tr>
            <td>Demand now vs normal hour</td>
            <td>{times(o.demand_index)}</td>
          </tr>
          <tr>
            <td>Weather effect ({ai.weather.label})</td>
            <td>{times(o.weather_index)}</td>
          </tr>
          <tr className="total">
            <td>Opportunity score</td>
            <td>
              <Score v={o.score} />
            </td>
          </tr>
        </tbody>
      </table>
      {ai.move.recommend ? (
        <>
          <p className="move-title">Ask drivers in these areas to move to {ai.name}</p>
          <table className="compact">
            <thead>
              <tr>
                <th>From</th>
                <th>Distance</th>
                <th>Their score now</th>
              </tr>
            </thead>
            <tbody>
              {(ai.move.from ?? []).map((n) => (
                <tr key={n.area} className="clickable" onClick={() => onPick(n.area)}>
                  <td>{n.name}</td>
                  <td>{n.km.toFixed(1)} km</td>
                  <td>
                    <Score v={n.score} />
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </>
      ) : (
        <p className="muted small">
          No move needed. Drivers are pulled in when the score is at least 1.3, fare + tip is at least 5% above the city, and demand
          (with weather) is at least 1.2× normal, from nearby areas scoring lower.
          {(ai.move.reasons ?? []).length > 0 && <> {ai.move.reasons!.join('. ')}.</>}
        </p>
      )}
    </div>
  )
}

function Score({ v }: { v: number | null | undefined }) {
  if (v == null) return <span className="muted">—</span>
  const cls = v >= 1.3 ? 'up' : v < 0.8 ? 'down' : 'flat'
  return <span className={`score ${cls}`}>{v.toFixed(2)}</span>
}

function Stat({ label, value, sub }: { label: string; value: string; sub?: string }) {
  return (
    <div className="card">
      <div className="card-label">{label}</div>
      <div className="card-value">{value}</div>
      {sub && <div className="card-sub muted">{sub}</div>}
    </div>
  )
}
