// Empty base = same origin (Vite proxy in dev). Set VITE_API_URL to call the API directly.
const BASE = import.meta.env.VITE_API_URL ?? ''

async function get<T>(path: string): Promise<T> {
  const res = await fetch(`${BASE}${path}`)
  if (!res.ok) {
    const body = await res.json().catch(() => ({}))
    throw new Error(body.error ?? `${res.status} ${res.statusText}`)
  }
  return res.json()
}

export type Health = { status: string; database: string }
export type Area = { community_area: number; name: string; days: number; trips: number; first_date: string; last_date: string }
export type JobRun = {
  id: number
  name: string
  offset: number
  limit: number
  status: 'running' | 'success' | 'failed'
  rows_fetched: number
  rows_inserted: number
  rows_skipped: number
  error: string | null
  started_at: string
  finished_at: string | null
}
export type Jobs = { name: string; runs: JobRun[]; next: { offset: number; limit: number } }
export type Daily = {
  community_area: number
  date: string
  trip_count: number
  avg_fare: number | null
  fare_high: number | null
  fare_low: number | null
  avg_tip: number | null
  tip_high: number | null
  tip_low: number | null
  peak_hour: number
  peak_hour_trips: number
  low_hour: number
  low_hour_trips: number
  hours_with_data: number
}
export type Hourly = {
  hour: number
  trip_count: number
  avg_fare: number | null
  fare_high: number | null
  fare_low: number | null
  avg_tip: number | null
  tip_high: number | null
  tip_low: number | null
}

export type Reading = {
  time: string
  hour: number
  temp_c: number
  precip_mm: number
  precip_prob_pct?: number | null
  weather_code: number
  description: string
  condition: string
  condition_label: string
}
export type LiveWeather = { source: 'open-meteo' | 'seasonal-fallback'; error?: string; current: Reading; upcoming: Reading[] | null }
export type NowInfo = { local_time: string; date: string; dow: number; day_name: string; day_type: DayType; hour: number }
export type DayType = 'weekday' | 'weekend'
export type Slot = {
  dow: number
  day_name: string
  hour: number
  expected_trips: number | null
  vs_now_pct?: number | null
  demand_index: number | null
  avg_fare: number | null
  avg_tip: number | null
}
export type WeatherImpact = {
  condition: string
  label: string
  has_history: boolean
  days: number
  demand_index: number | null
  fare_index: number | null
  tip_index: number | null
}
export type Insight = { kind: 'fare' | 'surge' | 'move' | 'weather'; level: 'up' | 'down' | 'info'; title: string; detail: string }
export type AreaInsight = {
  area: number
  name: string
  confident: boolean
  days_observed: number
  now: Slot
  fare_index: number | null
  tip_index: number | null
  upcoming: Slot[]
  surge: Slot | null
  weather: WeatherImpact
  upcoming_weather?: WeatherImpact
  fare: { action: 'increase' | 'decrease' | 'hold' | 'insufficient_data'; pct: number; reasons: string[] }
  opportunity: {
    fare_index: number | null
    tip_index: number | null
    earnings_index: number | null
    demand_index: number | null
    weather_index: number
    score: number | null
    volume_ok: boolean
  }
  move: {
    recommend: boolean
    reasons: string[] | null
    from: { area: number; name: string; km: number; demand_index: number | null; score: number | null }[] | null
  }
  insights: Insight[]
}
export type Overview = { now: NowInfo; weather: LiveWeather; areas: AreaInsight[] }
export type WeekdayRow = {
  dow: number
  day_name: string
  day_type: DayType
  days_observed: number
  trips: number
  trips_per_day: number
  avg_fare: number | null
  fare_high: number | null
  fare_low: number | null
  avg_tip: number | null
  tip_high: number | null
  tip_low: number | null
  peak_hour: number
  low_hour: number
}
export type AreaDetail = {
  now: NowInfo
  weather: LiveWeather
  insight: AreaInsight
  today_profile: Slot[]
  normal_hour_trips: number
}

export const api = {
  overview: (at: string) => get<Overview>(`/api/operator${at ? `?at=${encodeURIComponent(at)}` : ''}`),
  area: (area: number, at: string) =>
    get<AreaDetail>(`/api/operator/areas/${area}${at ? `?at=${encodeURIComponent(at)}` : ''}`),
  health: () => get<Health>('/api/health'),
  jobs: () => get<Jobs>('/api/jobs'),
  areas: () => get<Area[]>('/api/areas'),
  daily: (area: number) => get<Daily[]>(`/api/insights/daily?area=${area}`),
  hourly: (area: number, date: string) => get<Hourly[]>(`/api/insights/hourly?area=${area}&date=${date}`),
  weekdays: (area: number) => get<WeekdayRow[]>(`/api/insights/weekdays?area=${area}`),
}
