const maxBody = 128 * 1024
const maxObservations = 64
const maxGrants = 64
const maxDevices = 16
const maxClaims = 4096
const maxAPICreditOrganisations = 64
const maxAPICreditRequests = 4096
const maxAPICreditMicros = 100_000_000_000_000
const maxAPICreditExpiry = 253_402_300_799
const apiCreditObservationLifetime = 60
const apiCreditRequestLifetime = 60
const apiCreditReceiptLifetime = 600
// Cover the five-minute upstream request plus receipt transit and dispatch.
const apiCreditMinimumGrantLifetime = 5 * 60 + 5
const observationLifetime = 300
const plannerLifetime = 45
const reservationLifetime = 20
const enrolmentLifetime = 300
const maxHintDuration = 9_223_372_036 // Largest whole-second Go duration.

const identifier = /^[a-f0-9]{64}$/
const deviceName = /^[a-zA-Z0-9][a-zA-Z0-9_-]{0,47}$/
const validDeviceName = name => typeof name === 'string' && deviceName.test(name) && !Object.hasOwn(Object.prototype, name)
const opaqueIDs = values => Array.isArray(values) && values.length <= maxObservations && values.every(id => typeof id === 'string' && identifier.test(id))
const credential = /^[a-zA-Z0-9_-]{32,128}$/
const providerRequest = /^[a-zA-Z0-9_-]{1,128}$/
const apiCreditRequest = /^[a-f0-9]{32}$/
const encoder = new TextEncoder()
const randomID = () => crypto.randomUUID().replaceAll('-', '')
const seconds = n => Number.isSafeInteger(n) && n >= 0
const percentage = n => Number.isFinite(n) && n >= 0 && n <= 100
const object = x => !!x && typeof x === 'object' && !Array.isArray(x)
const grantKey = (account, grant) => account + ':' + grant

class Rejection extends Error {
  constructor(status, code) {
    super(code)
    this.status = status
  }
}

const reject = (status, code) => { throw new Rejection(status, code) }
const bad = code => reject(400, code)
const conflict = code => reject(409, code)
const forbidden = () => reject(403, 'forbidden')

function emptyState() {
  return {
    instance_id: randomID(), retired: false, version: 0, revision: 0, observation_generation: 0, term: 0,
    policy: { revision: 0, enabled: false, auto_enrol: false, allowed_grants: [], holds: [], pins: [], global_reset_at: 0 },
    devices: {}, enrolments: {}, observations: {}, observation_sources: {}, claims: {}, latest_replacement: {},
    lease: null, plan: null, hint: null
  }
}

async function digest(value) {
  const bytes = await crypto.subtle.digest('SHA-256', encoder.encode(value))
  return Array.from(new Uint8Array(bytes), n => n.toString(16).padStart(2, '0')).join('')
}

function equalDigest(a, b) {
  if (!a || !b || a.length !== b.length) return false
  let diff = 0
  for (let i = 0; i < a.length; i++) diff |= a.charCodeAt(i) ^ b.charCodeAt(i)
  return diff === 0
}

async function readBody(request) {
  const reader = request.body?.getReader()
  if (!reader) bad('body_required')
  const decoder = new TextDecoder('utf-8', { fatal: true })
  let size = 0, raw = ''
  try {
    for (;;) {
      const { value, done } = await reader.read()
      if (done) break
      size += value.byteLength
      if (size > maxBody) {
        await reader.cancel()
        reject(413, 'body_too_large')
      }
      raw += decoder.decode(value, { stream: true })
    }
    const body = JSON.parse(raw + decoder.decode())
    if (!object(body)) bad('invalid_body')
    return body
  } catch (error) {
    if (error instanceof Rejection) throw error
    bad('invalid_json')
  } finally {
    reader.releaseLock()
  }
}

function json(value, status = 200, headers = {}) {
  return Response.json(value, { status, headers: { 'Cache-Control': 'no-store', ...headers } })
}

const isActive = (claim, now) => claim.state === 'armed' || claim.state === 'indeterminate' ||
  (claim.state === 'reserved' && claim.expires_at > now)

function roster(state) {
  return [...new Set(Object.values(state.devices).filter(d => !d.revoked).flatMap(d => d.accounts))].sort()
}

function sameAccounts(first, second) {
  return first.length === second.length && first.every(account => second.includes(account))
}

function rosterMismatch(state, accounts = roster(state)) {
  return Object.values(state.devices).some(device => !device.revoked &&
    (device.roster_mismatch || !sameAccounts(device.accounts, accounts)))
}

function checkEnrolmentRoster(state, accounts) {
  const enrolled = roster(state)
  if (enrolled.length && (!sameAccounts(accounts, enrolled) ||
      Object.values(state.devices).some(device => !device.revoked && !sameAccounts(device.accounts, enrolled)))) {
    conflict('account_roster_mismatch')
  }
}

function applyRosterChange(state, previous) {
  const current = roster(state)
  if (current.length === previous.length && current.every((account, index) => account === previous[index])) return
  for (const account of Object.keys(state.observations)) {
    if (!current.includes(account)) {
      delete state.observations[account]
      if (state.observation_sources) delete state.observation_sources[account]
    }
  }
  state.observation_generation++
  state.hint = null
  state.plan = null
}

function clearRosterReports(state) {
  for (const device of Object.values(state.devices)) delete device.roster_report
}

function reconcileRoster(state, accounts, now) {
  const previous = roster(state)
  if (sameAccounts(accounts, previous)) return
  const devices = Object.values(state.devices).filter(device => !device.revoked)
  if (devices.some(device => !sameAccounts(device.accounts, previous) ||
      !device.roster_report || device.roster_report.received_at <= now - observationLifetime ||
      !sameAccounts(device.roster_report.accounts, accounts))) return
  if (Object.values(state.claims).some(claim =>
    (claim.state === 'armed' || claim.state === 'indeterminate') && !accounts.includes(claim.account))) return

  replaceRoster(state, previous, accounts, false)
}

function expandRoster(state, body, now) {
  if (body.instance_id !== state.instance_id) conflict('coordinator_instance_mismatch')
  if (state.policy.enabled) conflict('pause_before_expansion')
  if (Object.values(state.claims).some(claim => isActive(claim, now))) conflict('claim_in_progress')
  const previous = roster(state)
  const accounts = body.accounts
  if (!previous.length || !opaqueIDs(accounts) || accounts.length <= previous.length ||
      new Set(accounts).size !== accounts.length || previous.some(id => !accounts.includes(id))) bad('invalid_roster_expansion')
  // The operator authorises sharing the additional identities. Each device
  // must still verify the expanded inventory before planning can resume.
  replaceRoster(state, previous, accounts.slice().sort(), true)
  state.policy.revision++
  state.enrolments = {}
}

function replaceRoster(state, previous, accounts, requireConfirmation) {
  for (const device of Object.values(state.devices)) {
    if (device.revoked) continue
    device.accounts = accounts
    device.roster_mismatch = requireConfirmation
    // Workload scope and reserve evidence were measured against the old portfolio.
    delete device.burn
    delete device.reserves
    delete device.scopes
  }
  clearRosterReports(state)
  applyRosterChange(state, previous)
  state.observations = {}
  state.observation_sources = {}
  state.lease = null
}

function effectiveETag(state, now) {
  const boundaries = [state.lease?.expires_at, state.plan?.expires_at, state.policy.global_reset_at, state.hint && hintCeiling(state.hint.until)]
  for (const o of Object.values(state.observations)) {
    boundaries.push(o.observed_at + observationLifetime, o.announced_reset_at, o.reset_at)
    for (const window of Object.values(o.windows || {})) boundaries.push(window.forecast_until)
    for (const grant of o.grants) boundaries.push(grant.expires_at)
  }
  for (const device of Object.values(state.devices)) {
    if (device.revoked) continue
    for (const sample of Object.values(device.burn || {})) {
      for (const window of Object.values(sample)) boundaries.push(window.observed_at + observationLifetime, window.forecast_until)
    }
  }
  for (const c of Object.values(state.claims)) {
    if (c.state === 'reserved') boundaries.push(c.expires_at)
    if (c.completed_at) boundaries.push(c.completed_at + 86400)
  }
  return '"' + state.version + '-' + boundaries.filter(at => at > 0 && at <= now).length + (rosterMismatch(state) ? '-roster' : '') + '"'
}

function view(state, now, id) {
  const accounts = roster(state)
  const roster_mismatch = rosterMismatch(state, accounts)
  return {
    now, device: id, instance_id: state.instance_id, retired: state.retired === true, policy: state.policy, accounts,
    lease: state.lease, plan: roster_mismatch ? null : state.plan, hint: state.hint || null, roster_mismatch,
    observation_generation: state.observation_generation,
    observations: accounts.map(account => state.observations[account]).filter(Boolean).map(o => activeObservation(state, o, now)),
    claims: Object.values(state.claims).filter(claim => isActive(claim, now) || claim.completed_at > now - 86400),
    devices: Object.values(state.devices).map(({ id, accounts, preferred, last_seen, revoked, active, can_edit_policy, roster_mismatch }) =>
      ({ id, accounts, preferred, last_seen, revoked, active, can_edit_policy, roster_mismatch }))
  }
}

function activeObservation(state, observation, now) {
  const physicalSource = state.devices[state.observation_sources?.[observation.account]]
  const live = physicalSource && !physicalSource.revoked && observation.observed_at > now - observationLifetime
  let system = live ? observation.system_account : false
  const windows = observation.windows && Object.fromEntries(
    Object.entries(observation.windows).map(([name, window]) => [name, live ?
      { ...window } : { remaining: window.remaining, reset_at: window.reset_at }]))
  for (const device of Object.values(state.devices)) {
    const sample = device.reserves?.[observation.account]
    if (device.revoked || !sample || sample.observed_at <= now - observationLifetime || sample.reset_at !== observation.reset_at) continue
    if (sample.system_account) system = true
    for (const [name, [resetAt, reserve, released]] of Object.entries(sample.windows)) {
      const window = windows?.[name]
      if (window?.reset_at !== resetAt) continue
      const protectedHere = window.reserve_pct > 0 && !window.reserve_released
      if (reserve > (window.reserve_pct || 0)) window.reserve_pct = reserve
      if (protectedHere || !released) {
        if ('reserve_released' in window) window.reserve_released = false
      } else window.reserve_released = true
    }
  }
  for (const [name, window] of Object.entries(windows || {})) {
    delete window.workload_active
    const alternatives = Object.values(state.devices).filter(device => !device.revoked)
      .map(device => device.burn?.[observation.account]?.[name])
      .filter(sample => sample?.reset_at === window.reset_at && sample.observed_at > now - observationLifetime)
      .sort((a, b) => b.observed_at - a.observed_at)
    // A newer estimate must not erase a fresh directly observed rate.
    // Keep recent demand independent of the rate used to attribute routes.
    const sample = alternatives.find(evidence => evidence.rate_source === 'observed') ?? alternatives[0]
    if (sample) {
      for (const key of burnFields) {
        if (key in sample) window[key] = sample[key]
        else delete window[key]
      }
    }
    const recent = alternatives.find(evidence => 'recent_pct_per_second' in evidence)
    if (recent) window.recent_pct_per_second = recent.recent_pct_per_second
    else delete window.recent_pct_per_second
    const scopes = Object.values(state.devices).filter(device => !device.revoked)
      .map(device => device.scopes?.[observation.account]?.[name])
      .filter(scope => scope?.reset_at === window.reset_at && scope.observed_at > now - observationLifetime)
    if (scopes.length > 1) {
      // An idle peer can see the same physical burn. An active peer with
      // mixed routes cannot safely inherit another device's portability.
      const routes = scopes.filter(sample => sample.eligible_accounts?.length)
        .map(sample => new Set([...sample.eligible_accounts, observation.account]))
      if (!routes.length) delete window.eligible_accounts
      else if (scopes.some(sample => sample.unscoped_work)) window.eligible_accounts = [observation.account]
      else window.eligible_accounts = [...routes[0]].filter(account => routes.every(set => set.has(account))).sort()
    }
    if (scopes.length > 1 || !(window.forecast_until > now)) {
      delete window.forecast_until
      delete window.forecast_rate_pct_per_second
    }
  }
  return { ...observation, system_account: system, windows }
}

const burnFields = ['burn_pct_per_second', 'recent_pct_per_second', 'rate_source', 'samples', 'eligible_accounts',
  'ordinary_pct_per_second', 'forecast_rate_pct_per_second', 'forecast_until']
const measured = window => window.rate_source === 'observed' || window.rate_source === 'ewma' && window.samples >= 2 ||
  'recent_pct_per_second' in window

function rememberBurn(device, record) {
  device.burn ||= {}
  const byWindow = device.burn[record.account] ||= {}
  let changed = false
  for (const [name, window] of Object.entries(record.windows || {})) {
    const old = byWindow[name]
    if (old && old.observed_at > record.observed_at) continue
    if (!measured(window)) {
      if (old && old.reset_at !== window.reset_at) {
        delete byWindow[name]
        changed = true
      }
      continue
    }
    const evidence = Object.fromEntries(burnFields.filter(key => key in window).map(key => [key, window[key]]))
    const sample = { ...evidence, reset_at: window.reset_at, observed_at: record.observed_at }
    if (!old || withoutTime(old) !== withoutTime(sample) || record.observed_at - old.observed_at >= observationLifetime) changed = true
    byWindow[name] = sample
  }
  return changed
}

function rememberScopes(device, record) {
  device.scopes ||= {}
  const byWindow = device.scopes[record.account] ||= {}
  const windows = { '7d': { reset_at: record.reset_at }, ...record.windows }
  let changed = false
  for (const [name, window] of Object.entries(windows)) {
    const old = byWindow[name]
    if (old && old.observed_at > record.observed_at) continue
    const sample = { observed_at: record.observed_at, reset_at: window.reset_at, eligible_accounts: window.eligible_accounts }
    // Older clients cannot distinguish positive measured use from local work.
    const positive = measured(window) && (window.recent_pct_per_second > 0 || window.burn_pct_per_second > 0)
    if (!window.eligible_accounts?.length && (window.workload_active ?? positive)) sample.unscoped_work = true
    if (!old || withoutTime(old) !== withoutTime(sample)) changed = true
    byWindow[name] = sample
  }
  return changed
}

function expireReserves(state, now) {
  let changed = false
  for (const device of Object.values(state.devices)) {
    for (const byAccount of [device.burn, device.scopes]) {
      for (const byWindow of Object.values(byAccount || {})) {
        for (const [window, sample] of Object.entries(byWindow)) {
          if (sample.observed_at <= now - observationLifetime) {
            delete byWindow[window]
            changed = true
          }
        }
      }
    }
    for (const [account, sample] of Object.entries(device.reserves || {})) {
      if (sample.observed_at <= now - observationLifetime) {
        delete device.reserves[account]
        changed = true
      }
    }
  }
  if (changed) state.observation_generation++
  return changed
}

function reserveSample(record) {
  return {
    observed_at: record.observed_at, reset_at: record.reset_at, system_account: record.system_account || false,
    windows: Object.fromEntries(Object.entries(record.windows || {}).filter(([, w]) => w.reserve_pct > 0)
      .map(([name, w]) => [name, [w.reset_at, w.reserve_pct, w.reserve_released || false]]))
  }
}

function requireRef(value) {
  if (!object(value) || typeof value.account !== 'string' || typeof value.grant !== 'string' || !identifier.test(value.account) || !identifier.test(value.grant)) bad('invalid_grant')
  return { account: value.account, grant: value.grant }
}

function refs(values, pinned = false) {
  if (!Array.isArray(values) || values.length > maxObservations * maxGrants) bad('invalid_grant_list')
  const keys = new Set()
  return values.map(value => {
    const ref = requireRef(value)
    const key = grantKey(ref.account, ref.grant)
    if (keys.has(key)) bad('duplicate_grant')
    keys.add(key)
    if (pinned) {
      if (!seconds(value.at) || value.at === 0) bad('invalid_pin')
      ref.at = value.at
    }
    return ref
  })
}

function observedWindow(value, at) {
  if (!object(value) || !percentage(value.remaining) || !seconds(value.reset_at) || !value.reset_at) bad('invalid_window')
  const result = { remaining: value.remaining, reset_at: value.reset_at }
  for (const key of ['burn_pct_per_second', 'reserve_pct', 'recent_pct_per_second', 'ordinary_pct_per_second', 'forecast_rate_pct_per_second']) {
    if (key in value) {
      if (!percentage(value[key])) bad('invalid_window')
      result[key] = value[key]
    }
  }
  if ('reserve_released' in value) {
    if (typeof value.reserve_released !== 'boolean' || value.reserve_released && !(value.reserve_pct > 0)) bad('invalid_window')
    result.reserve_released = value.reserve_released
  }
  if ('forecast_until' in value || 'forecast_rate_pct_per_second' in value) {
    if (!('forecast_rate_pct_per_second' in value) || !seconds(value.forecast_until) ||
        value.forecast_until <= at || value.forecast_until > at + 300) bad('invalid_window_forecast')
    result.forecast_until = value.forecast_until
  }
  if ('rate_source' in value) {
    if (!['', 'observed', 'ewma', 'cycle_average'].includes(value.rate_source)) bad('invalid_window')
    result.rate_source = value.rate_source
  }
  if ('samples' in value) {
    if (!seconds(value.samples)) bad('invalid_window')
    result.samples = value.samples
  }
  if ('eligible_accounts' in value) {
    if (!opaqueIDs(value.eligible_accounts)) bad('invalid_window')
    result.eligible_accounts = [...new Set(value.eligible_accounts)].sort()
  }
  if ('workload_active' in value) {
    if (typeof value.workload_active !== 'boolean') bad('invalid_window')
    result.workload_active = value.workload_active
  }
  return result
}

function observation(record, now) {
  if (!object(record) || !identifier.test(record.account) || !seconds(record.observed_at) ||
      record.observed_at > now + 5 || record.observed_at <= now - observationLifetime ||
      !seconds(record.reset_at) || record.reset_at <= record.observed_at ||
      !percentage(record.remaining) || !Array.isArray(record.grants) || record.grants.length > maxGrants) bad('invalid_observation')
  const grants = new Set()
  const cleaned = record.grants.map(value => {
    if (!object(value)) bad('invalid_grant')
    const { grant, expires_at, granted_at = 0 } = value
    if (typeof grant !== 'string' || !identifier.test(grant) || !seconds(expires_at) || !seconds(granted_at) ||
        (expires_at !== 0 && granted_at > expires_at) || grants.has(grant)) bad('invalid_grant')
    grants.add(grant)
    return { grant, expires_at, granted_at }
  }).sort((a, b) => a.grant.localeCompare(b.grant))
  const result = {
    account: record.account, observed_at: record.observed_at, reset_at: record.reset_at,
    remaining: record.remaining, grants: cleaned
  }
  // Forecast-only inputs. Keep typed scalars and canonical identities.
  if (record.multiplier !== undefined) {
    if (!Number.isSafeInteger(record.multiplier) || record.multiplier <= 0 || record.multiplier > 1000) bad('invalid_multiplier')
    result.multiplier = record.multiplier
  }
  if ('system_account' in record) {
    if (typeof record.system_account !== 'boolean') bad('invalid_observation')
    result.system_account = record.system_account
  }
  if ('announced_reset_at' in record) {
    if (!seconds(record.announced_reset_at)) bad('invalid_announcement')
    result.announced_reset_at = record.announced_reset_at
  }
  if ('redeemed_grants' in record) {
    if (!opaqueIDs(record.redeemed_grants) || record.redeemed_grants.some(id => grants.has(id))) bad('invalid_observation')
    result.redeemed_grants = [...new Set(record.redeemed_grants)].sort()
  }
  if ('windows' in record) {
    if (!object(record.windows) || Object.keys(record.windows).some(key => key !== '7d' && key !== '5h')) bad('invalid_window')
    result.windows = Object.fromEntries(Object.entries(record.windows).sort().map(([name, value]) => [name, observedWindow(value, record.observed_at)]))
    const weekly = result.windows['7d']
    if (weekly && (weekly.reset_at !== record.reset_at || weekly.remaining !== record.remaining)) bad('contradictory_weekly_window')
  }
  return result
}

const withoutTime = ({ observed_at, ...record }) => JSON.stringify(record)

function storeObservations(state, device, body, now) {
  if (!Number.isSafeInteger(body.sequence) || body.sequence <= 0 ||
      !Array.isArray(body.accounts) || body.accounts.length > maxObservations) bad('invalid_observation_batch')
  const records = body.accounts.map(record => observation(record, now))
  const status = body.roster_status
  const reported = body.roster_accounts
  if (status !== undefined && status !== 'matched' && status !== 'mismatch' || status === 'mismatch' && records.length) bad('invalid_roster_status')
  if (reported !== undefined && (status !== 'mismatch' || !opaqueIDs(reported) || !reported.length ||
      new Set(reported).size !== reported.length)) bad('invalid_roster_report')
  const reportedAccounts = reported?.slice().sort()
  if (new Set(records.map(r => r.account)).size !== records.length) bad('duplicate_account')
  if (records.some(r => !device.accounts.includes(r.account))) forbidden()
  const encoded = JSON.stringify(reportedAccounts ? [status, records, reportedAccounts] : status ? [status, records] : records)
  if (body.sequence < device.sequence || body.sequence === device.sequence && encoded !== device.last_batch) conflict('stale_observations')
  if (body.sequence === device.sequence) return false
  if (reportedAccounts?.some(account => !device.accounts.includes(account))) forbidden()
  let material = false
  if (status) {
    const mismatch = status === 'mismatch' && (!reportedAccounts || !sameAccounts(device.accounts, reportedAccounts))
    if (!!device.roster_mismatch !== mismatch) {
      device.roster_mismatch = mismatch
      state.plan = null
      material = true
    }
    if (mismatch && reportedAccounts) device.roster_report = { accounts: reportedAccounts, received_at: now }
    else delete device.roster_report
  }
  device.reserves ||= {}
  for (const record of records) {
    const oldReserve = device.reserves[record.account]
    if (!oldReserve || record.observed_at >= oldReserve.observed_at) {
      const sample = reserveSample(record)
      if (sample.system_account || Object.keys(sample.windows).length) {
        if (!oldReserve || withoutTime(oldReserve) !== withoutTime(sample)) material = true
        device.reserves[record.account] = sample
      } else if (oldReserve) {
        delete device.reserves[record.account]
        material = true
      }
    }
    const replacement = state.latest_replacement[record.account]
    if (replacement && (record.observed_at < replacement.armed_at || record.reset_at === replacement.previous_epoch)) continue
    const old = state.observations[record.account]
    // Accept older evidence for the same physical window without replacing a
    // newer balance. Preserve the first snapshot when clocks tie. Eligible windows are matched by epoch when compared.
    if (!old || record.observed_at > old.observed_at || record.reset_at === old.reset_at) {
      material = rememberScopes(device, record) || material
      material = rememberBurn(device, record) || material
    }
    if (old && record.observed_at <= old.observed_at) continue
    if (!old || withoutTime(old) !== withoutTime(record) || old.observed_at <= now - observationLifetime) material = true
    state.observations[record.account] = record
    state.observation_sources ||= {}
    state.observation_sources[record.account] = device.id
  }
  if (material) state.observation_generation++
  device.sequence = body.sequence
  device.last_batch = encoded
  if (device.roster_report && reportedAccounts) reconcileRoster(state, reportedAccounts, now)
  return true
}

function allowedGrant(state, account, grant) {
  const matches = candidate => candidate.account === account && candidate.grant === grant
  if (state.policy.holds.some(matches)) return false
  return state.policy.auto_enrol || state.policy.allowed_grants.some(matches) || state.policy.pins.some(matches)
}

function announcedReset(state, now) {
  // Honour the earliest current announcement. A stale sample cannot keep a hold.
  const times = [state.policy.global_reset_at, ...roster(state).map(account => state.observations[account])
    .filter(o => o && o.observed_at > now - observationLifetime).map(o => o.announced_reset_at || 0)]
  return Math.min(...times.filter(at => at > now && at <= now + 7 * 86400))
}

function actionCurrent(state, action, now, checkHold = true) {
  if (!roster(state).includes(action.account)) return false
  const current = state.observations[action.account]
  if (!current || current.observed_at <= now - observationLifetime ||
      current.reset_at !== action.reset_at || current.reset_at <= now) return false
  const grant = current.grants.find(g => g.grant === action.grant)
  if (!grant || grant.granted_at > now || grant.expires_at !== action.expires_at || grant.expires_at !== 0 && grant.expires_at <= now) return false
  const announced = announcedReset(state, now)
  if (checkHold && Number.isFinite(announced) && (grant.expires_at === 0 || grant.expires_at > announced)) return false
  return allowedGrant(state, action.account, action.grant)
}

function eligibleAction(state, plan, action, now) {
  return state.policy.enabled && plan && plan.policy_revision === state.policy.revision &&
    plan.expires_at > now && plan.observation_generation === state.observation_generation && action && (!action.pinned || action.at <= now) && actionCurrent(state, action, now)
}

function planContinuation(body, accounts) {
  const { next_pace, continue_pace, reserve_next_account } = body
  if (continue_pace !== undefined && typeof continue_pace !== 'boolean' ||
      reserve_next_account !== undefined && !accounts.includes(reserve_next_account)) bad('invalid_plan_continuation')
  if (next_pace !== undefined) {
    if (!object(next_pace) || Object.keys(next_pace).length !== 3 ||
        !Number.isInteger(next_pace.percent) || !percentage(next_pace.percent)) bad('invalid_plan_continuation')
    const from = parseHintTime(next_pace.from)
    const until = parseHintTime(next_pace.until)
    if (!from || !until || until.second < from.second ||
        until.second === from.second && until.nanos <= from.nanos) bad('invalid_plan_continuation')
  }
  return { next_pace, continue_pace, reserve_next_account }
}

function storePlan(state, device, body, now) {
  const lease = state.lease
  if (!lease || lease.device !== device.id || lease.term !== body.term || lease.expires_at <= now ||
      state.policy.revision !== body.policy_revision || state.observation_generation !== body.observation_generation) conflict('stale_plan_inputs')
  if (!seconds(body.expires_at) || body.expires_at <= now || body.expires_at > now + observationLifetime ||
      !object(body.decision) || !Array.isArray(body.actions) || body.actions.length > maxObservations * maxGrants) bad('invalid_plan')
  if (!state.policy.enabled && body.actions.length) conflict('execution_paused')
  const accounts = roster(state)
  const continuation = planContinuation(body, accounts)
  const observations = accounts.map(account => state.observations[account]).filter(Boolean)
  if (body.actions.length && (observations.length !== accounts.length ||
      observations.some(o => o.observed_at <= now - observationLifetime || o.reset_at <= now))) conflict('stale_plan_inputs')
  for (const observation of observations) {
    const { windows } = activeObservation(state, observation, now)
    if (Object.values(windows || {}).some(window => window.forecast_until > now && window.forecast_until < body.expires_at)) {
      conflict('plan_outlives_workload')
    }
  }
  const hintUntil = state.hint && parseHintTime(state.hint.until)
  const activeHint = hintUntil && hintUntil.second + Number(hintUntil.nanos > 0) > now
  if (activeHint) {
    const projected = parseHintTime(body.decision.hint_until)
    if (!projected || projected.second !== hintUntil.second || projected.nanos !== hintUntil.nanos) conflict('plan_missing_hint')
    if (body.expires_at > hintUntil.second) conflict('plan_outlives_hint')
  } else if (body.decision.hint_until) conflict('stale_plan_hint')
  const actions = refs(body.actions).map((ref, i) => {
    const { at, reset_at, expires_at, pinned } = body.actions[i]
    if (!seconds(at) || at === 0 || !seconds(reset_at) || !seconds(expires_at) || typeof pinned !== 'boolean' ||
        (expires_at !== 0 && at >= expires_at)) bad('invalid_action')
    const target = { ...ref, at, reset_at, expires_at, pinned }
    const pin = state.policy.pins.find(candidate => candidate.account === ref.account && candidate.grant === ref.grant)
    if (pinned !== !!pin || (pin && pin.at > at) || !actionCurrent(state, target, now, false)) conflict('action_unavailable')
    return target
  })
  const { term, policy_revision, observation_generation, expires_at, decision } = body
  const balances = Object.fromEntries(observations.filter(o => o.observed_at > now - observationLifetime)
    .map(o => [o.account, o.remaining]))
  state.plan = { revision: ++state.revision, term, policy_revision, observation_generation, expires_at, decision, actions, balances, device: device.id, ...continuation }
}

function claimFor(state, grant, now) {
  return Object.values(state.claims).find(c => c.account === grant.account && isActive(c, now))
}

function reserve(state, device, body, now) {
  const ref = requireRef(body)
  if (!providerRequest.test(body.request_id) || !seconds(body.revision)) bad('invalid_reservation')
  if (!device.active || !device.accounts.includes(ref.account)) forbidden()
  const plan = state.plan
  const action = plan?.actions.find(a => a.account === ref.account && a.grant === ref.grant)
  if (body.revision !== plan?.revision || !eligibleAction(state, plan, action, now)) conflict('action_unavailable')
  const active = claimFor(state, ref, now)
  if (active) {
    if (active.device === device.id && active.state === 'reserved' && active.grant === ref.grant && active.request_id === body.request_id) {
      return { claim: active, changed: false }
    }
    conflict('claim_in_progress')
  }
  if (Object.values(state.claims).some(c => c.account === ref.account && c.grant === ref.grant && c.outcome === 'applied')) conflict('grant_completed')
  if (Object.values(state.claims).some(c => c.request_id === body.request_id && (c.account !== ref.account || c.grant !== ref.grant))) conflict('request_id_in_use')
  for (const [id, claim] of Object.entries(state.claims)) {
    if (claim.state === 'reserved' && claim.expires_at <= now) delete state.claims[id]
  }
  if (Object.keys(state.claims).length >= maxClaims) reject(503, 'claim_store_full')
  const claim = {
    id: randomID(), ...ref, request_id: body.request_id, device: device.id,
    revision: body.revision, policy_revision: plan.policy_revision, reset_at: action.reset_at,
    state: 'reserved', expires_at: Math.min(now + reservationLifetime, plan.expires_at, action.expires_at || Infinity)
  }
  state.claims[claim.id] = claim
  return { claim, changed: true }
}

function arm(state, device, body, now) {
  if (!device.active) forbidden()
  const claim = state.claims[body.claim_id]
  if (!claim || claim.device !== device.id || claim.state !== 'reserved' || claim.expires_at <= now) conflict('claim_not_armable')
  const plan = state.plan
  const action = plan?.actions.find(a => a.account === claim.account && a.grant === claim.grant)
  if (claim.revision !== plan?.revision || claim.policy_revision !== state.policy.revision ||
      !eligibleAction(state, plan, action, now)) conflict('action_unavailable')
  const current = state.observations[claim.account]
  if (!seconds(body.observed_at) || body.observed_at > now + 5 || body.observed_at <= now - 30 ||
      body.observed_at < current.observed_at || body.reset_at !== claim.reset_at || !percentage(body.remaining) ||
      (action.pinned ? body.remaining >= 100 : body.remaining !== 0)) conflict('weekly_preflight_failed')
  claim.state = 'armed'
  claim.armed_at = now
  state.observation_generation++
  return { claim, changed: true }
}

function complete(state, actor, body, now) {
  const claim = state.claims[body.claim_id]
  if (!claim || !['armed', 'indeterminate', 'completed'].includes(claim.state)) conflict('claim_not_dispatched')
  if (state.retired && claim.state !== 'completed') conflict('coordinator_retired')
  if (actor !== null && claim.device !== actor.id) {
    if (body.reconciled !== true || body.outcome !== 'applied' || !actor.accounts.includes(claim.account)) forbidden()
    if (claim.state === 'completed' && claim.outcome === 'applied' && claim.result_reset_at === body.reset_at) return { claim, changed: false }
    const observed = state.observations[claim.account]
    if (!observed || observed.observed_at <= now - 30 || observed.observed_at < claim.armed_at ||
        observed.reset_at === claim.reset_at || observed.reset_at !== body.reset_at ||
        !observed.redeemed_grants?.includes(claim.grant)) conflict('reconciliation_unproven')
  }
  const { outcome, reset_at = 0 } = body
  if (!['applied', 'not_applied', 'indeterminate'].includes(outcome) || !seconds(reset_at) ||
      (outcome === 'applied' && (reset_at <= (claim.armed_at || 0) || reset_at === claim.reset_at)) ||
      (outcome !== 'applied' && reset_at !== 0)) bad('invalid_outcome')
  if (claim.outcome === outcome && (claim.result_reset_at || 0) === reset_at) return { claim, changed: false }
  if (claim.state === 'completed') conflict('claim_concluded')
  claim.outcome = outcome
  if (outcome === 'indeterminate') {
    claim.state = 'indeterminate'
    return { claim, changed: true }
  }
  claim.completed_at = now
  claim.state = 'completed'
  state.observation_generation++
  // A provider receipt alone does not establish a new observed balance.
  // Remove the old action's authority until a device uploads fresh quota.
  if (outcome === 'applied') {
    claim.result_reset_at = reset_at
    state.latest_replacement[claim.account] = { armed_at: claim.armed_at, previous_epoch: claim.reset_at }
    const observation = state.observations[claim.account]
    if (observation?.reset_at === claim.reset_at) {
      delete state.observations[claim.account]
      if (state.observation_sources) delete state.observation_sources[claim.account]
    }
  }
  return { claim, changed: true }
}

// Require UTC Go/RFC3339Nano timestamps and keep their original fractional
// precision in storage. Date.parse alone would normalise invalid calendar dates.
function parseHintTime(value) {
  const match = typeof value === 'string' && /^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})(?:\.(\d{1,9}))?Z$/.exec(value)
  if (!match) return null
  const millis = Date.parse(match[1] + 'Z')
  if (!Number.isFinite(millis) || new Date(millis).toISOString().slice(0, 19) !== match[1]) return null
  return { second: millis / 1000, nanos: Number((match[2] || '').padEnd(9, '0')) }
}

function hintCeiling(value) {
  const at = parseHintTime(value)
  return at && at.second + Number(at.nanos > 0)
}

const rate = value => Number.isFinite(value) && value >= 0
const approximately = (a, b) => Math.abs(a - b) <= Math.max(1e-10, Math.abs(b)) * 1e-9
const total = values => values.reduce((sum, value) => sum + value, 0)

function hintRates(values, accounts, required) {
  if (!object(values)) {
    if (!required && values === undefined) return {}
    bad('invalid_hint_rates')
  }
  const keys = Object.keys(values)
  if ((required && keys.length !== accounts.length) || keys.some(key => !accounts.includes(key) || !rate(values[key]))) bad('invalid_hint_rates')
  return values
}

function setHint(state, device, body, now) {
  if (!device.active && state.policy.enabled) forbidden()
  if (body.policy_revision !== state.policy.revision) conflict('stale_policy')
  const hint = body.hint
  if (hint !== null) {
    const fields = ['start', 'until', 'multiplier', 'reference_rate', 'ordinary_rate', 'ordinary_known',
      'account_rates', 'ordinary_account_rates', 'workloads']
    if (!object(hint) || Object.keys(hint).some(key => !fields.includes(key))) bad('invalid_hint')
    const start = parseHintTime(hint.start)
    const end = parseHintTime(hint.until)
    if (!start || !end || start.second <= now - observationLifetime ||
        start.second > now || end.second + Number(end.nanos > 0) <= now ||
        end.second < start.second || end.second === start.second && end.nanos <= start.nanos ||
        end.second - start.second > maxHintDuration ||
        !rate(hint.multiplier) || hint.multiplier === 0 || !rate(hint.reference_rate) ||
        !rate(hint.multiplier * hint.reference_rate) ||
        (hint.ordinary_known !== undefined && typeof hint.ordinary_known !== 'boolean') ||
        !rate(hint.ordinary_rate ?? 0)) bad('invalid_hint')
    const accounts = roster(state)
    const observed = hintRates(hint.account_rates, accounts, true)
    const ordinary = hintRates(hint.ordinary_account_rates, accounts, !!hint.ordinary_known)
    if (!accounts.length || !approximately(total(Object.values(observed)), hint.reference_rate) ||
        !approximately(total(Object.values(ordinary)), hint.ordinary_rate ?? 0) ||
        (!hint.ordinary_known && (Object.keys(ordinary).length || (hint.ordinary_rate ?? 0) !== 0))) bad('invalid_hint_rates')
    const workloads = hint.workloads === undefined ? [] : hint.workloads
    const origins = new Map()
    if (!Array.isArray(workloads) || workloads.length > maxObservations * maxGrants) bad('invalid_hint_workloads')
    for (const work of workloads) {
      if (!object(work) || Object.keys(work).some(key => !['account', 'eligible_accounts', 'burn_units_per_s'].includes(key)) ||
          !rate(work.burn_units_per_s) || !opaqueIDs(work.eligible_accounts) || !work.eligible_accounts.length ||
          new Set(work.eligible_accounts).size !== work.eligible_accounts.length ||
          work.eligible_accounts.some(key => !accounts.includes(key)) ||
          (work.account !== undefined && !work.eligible_accounts.includes(work.account))) bad('invalid_hint_workloads')
      origins.set(work.account, (origins.get(work.account) || 0) + work.burn_units_per_s)
    }
    if (workloads.length && (!approximately(total([...origins.values()]), hint.reference_rate) ||
        [...origins].some(([account, sum]) => account !== undefined && sum > observed[account] && !approximately(sum, observed[account])))) bad('invalid_hint_workloads')
  }
  if (hint === null && !state.hint) return false
  state.hint = hint
  state.policy.revision++
  state.plan = null
  return true
}

function setPolicy(state, body) {
  if (body.revision !== state.policy.revision) conflict('stale_policy')
  const next = { ...state.policy }
  for (const key of ['enabled', 'auto_enrol']) {
    if (!(key in body)) continue
    if (typeof body[key] !== 'boolean') bad('invalid_policy')
    next[key] = body[key]
  }
  for (const key of ['allowed_grants', 'holds', 'pins']) {
    if (key in body) next[key] = refs(body[key], key === 'pins')
  }
  if ('global_reset_at' in body) {
    if (!seconds(body.global_reset_at)) bad('invalid_announcement')
    next.global_reset_at = body.global_reset_at
  }
  if (next.enabled && !state.policy.enabled) {
    const devices = Object.values(state.devices).filter(device => !device.revoked)
    if (!devices.length || devices.some(device => !device.active)) conflict('device_activation_pending')
  }
  next.revision++
  state.policy = next
}

function enrolment(state, body, now, code, hash) {
  if (!validDeviceName(body.device) || !opaqueIDs(body.accounts) || !body.accounts.length ||
      (body.preferred !== undefined && typeof body.preferred !== 'boolean')) bad('invalid_device')
  for (const [key, pending] of Object.entries(state.enrolments)) {
    if (pending.expires_at <= now || pending.device === body.device) delete state.enrolments[key]
  }
  if (Object.keys(state.enrolments).length >= maxDevices || !state.devices[body.device] && Object.keys(state.devices).length >= maxDevices) conflict('device_limit')
  const accounts = [...new Set(body.accounts)]
  checkEnrolmentRoster(state, accounts)
  if (state.devices[body.device] && !state.devices[body.device].revoked) conflict('device_exists')
  state.enrolments[hash] = {
    device: body.device, accounts, preferred: body.preferred === true, can_edit_policy: body.can_edit_policy === true,
    expires_at: now + enrolmentLifetime
  }
  return { code, expires_at: now + enrolmentLifetime }
}

function validAPICreditRequest(organisation, request, cost) {
  return typeof organisation === 'string' && organisation.length === 64 && identifier.test(organisation) &&
    typeof request === 'string' && request.length === 32 && apiCreditRequest.test(request) &&
    seconds(cost) && cost <= maxAPICreditMicros
}

const apiCreditIssuedAt = request => Number.parseInt(request.slice(0, 12), 16)

function reserveAPICredit(state, device, body, now) {
  const { organisation, request_id, cost_micros, available_micros, observed_at, expires_at } = body
  if (Object.keys(body).length !== 6 || !validAPICreditRequest(organisation, request_id, cost_micros) || cost_micros === 0 ||
      !seconds(available_micros) || available_micros > maxAPICreditMicros ||
      !seconds(observed_at) || !seconds(expires_at) || expires_at === 0 || expires_at > maxAPICreditExpiry) bad('invalid_api_credit_reservation')
  if (observed_at > now || observed_at <= now - apiCreditObservationLifetime || expires_at <= now) conflict('api_credit_observation_stale')
  if (expires_at <= now + apiCreditMinimumGrantLifetime) conflict('api_credit_grant_expires_soon')
  const issuedAt = apiCreditIssuedAt(request_id)
  if (issuedAt > now || issuedAt < now - apiCreditRequestLifetime) conflict('api_credit_request_stale')

  const ledger = state.api_credit ||= { organisations: {}, requests: {}, request_count: 0 }
  // Expired IDs cannot pass the issue-time check above, even with a fresh
  // balance observation. Removing their receipts leaves all debits in place.
  for (const id of Object.keys(ledger.requests)) {
    if (apiCreditIssuedAt(id) >= now - apiCreditReceiptLifetime) continue
    delete ledger.requests[id]
    ledger.request_count--
  }
  // Never acknowledge a replay. A caller may have dispatched before losing
  // the previous reply, and the stored debit has to cover that attempt.
  if (Object.hasOwn(ledger.requests, request_id)) conflict('api_credit_request_reused')
  if (ledger.request_count >= maxAPICreditRequests) conflict('api_credit_ledger_full')

  const previous = ledger.organisations[organisation]
  if (!previous && Object.keys(ledger.organisations).length >= maxAPICreditOrganisations) conflict('api_credit_ledger_full')
  if (previous && observed_at < previous.observed_at) conflict('api_credit_observation_stale')
  if (previous && expires_at !== previous.expires_at &&
      (now < previous.expires_at || observed_at < previous.expires_at)) conflict('api_credit_expiry_conflict')

  // The dashboard may not yet include our requests. Keep all prior debits
  // across new snapshots and expiry rollover, even if that double-counts them.
  // Within one grant expiry, a lower observation binds later requests even
  // if this request is denied. A newer reading can come from a stale replica.
  const pot = {
    observed_at, expires_at,
    available_micros: previous?.expires_at === expires_at ? Math.min(available_micros, previous.available_micros) : available_micros,
    reserved_micros: previous?.reserved_micros || 0
  }
  ledger.organisations[organisation] = pot
  const headers = { 'CQ-Reset-Instance': state.instance_id }
  if (cost_micros > pot.available_micros - pot.reserved_micros) {
    return { state, response: json({ error: 'api_credit_insufficient' }, 409, headers) }
  }
  pot.reserved_micros += cost_micros
  ledger.requests[request_id] = { organisation, device: device.token_hash, cost_micros }
  ledger.request_count++
  return { state, response: json({ reserved: true, request_id, organisation, cost_micros }, 200, headers) }
}

function settleAPICredit(state, device, body, now) {
  const { organisation, request_id, cost_micros } = body
  if (Object.keys(body).length !== 3 || !validAPICreditRequest(organisation, request_id, cost_micros)) bad('invalid_api_credit_settlement')
  const ledger = state.api_credit
  const request = ledger?.requests[request_id]
  const pot = ledger?.organisations[organisation]
  if (request?.organisation !== organisation || !pot || apiCreditIssuedAt(request_id) < now - apiCreditReceiptLifetime) conflict('api_credit_request_unknown')
  if (!equalDigest(request.device, device.token_hash)) forbidden()

  const alreadySettled = request.settled_micros !== undefined
  if (cost_micros > request.cost_micros || alreadySettled && cost_micros !== request.settled_micros) conflict('api_credit_settlement_conflict')
  if (!alreadySettled) {
    pot.reserved_micros -= request.cost_micros - cost_micros
    request.settled_micros = cost_micros
  }
  return {
    state: alreadySettled ? undefined : state,
    response: json({ settled: true, request_id, organisation, cost_micros }, 200, { 'CQ-Reset-Instance': state.instance_id })
  }
}

const actions = new Set(['state', 'enrolment', 'enrol', 'activate', 'revoke', 'expand', 'retire', 'policy', 'hint', 'observations', 'lease', 'plan', 'reserve', 'arm', 'complete', 'api-credit-reserve', 'api-credit-settle'])

export function createCoordinator({ operator, now, transact }) {
  return async function coordinate(request) {
    try {
      const path = new URL(request.url).pathname
      if (!path.startsWith('/v1/') || !actions.has(path.slice(4))) reject(404, 'unknown_operation')
      const op = path.slice(4)
      const creditAction = op === 'api-credit-reserve' || op === 'api-credit-settle'
      if (request.method !== (op === 'state' ? 'GET' : 'POST')) reject(405, 'method_not_allowed')
      const token = request.headers.get('Authorization')?.match(/^Bearer ([a-zA-Z0-9_-]{32,128})$/)?.[1]
      if (op !== 'enrol' && !token) reject(401, 'authentication_required')
      const isAdmin = !!token && credential.test(operator || '') && equalDigest(await digest(token), await digest(operator))
      const tokenHash = token ? await digest(token) : ''
      const body = op === 'state' ? {} : await readBody(request)
      if (op === 'enrol' && (!credential.test(body.token || '') || !credential.test(body.code || ''))) bad('invalid_enrolment')
      const code = op === 'enrolment' ? randomID() + randomID() : body.code
      const codeHash = code ? await digest(code) : ''
      const enrolHash = op === 'enrol' ? await digest(body.token) : ''
      return transact(initial => {
        const state = initial || emptyState()
        const timestamp = now()
        const device = Object.values(state.devices).find(d => !d.revoked && equalDigest(d.token_hash, tokenHash))
        if (op !== 'enrol' && !device && !isAdmin) reject(401, 'authentication_required')
        if (['enrolment', 'revoke', 'expand', 'retire'].includes(op) && !isAdmin || op === 'policy' && !isAdmin && !device?.can_edit_policy) forbidden()
        if ((creditAction || ['activate', 'observations', 'lease', 'plan', 'reserve', 'arm', 'hint'].includes(op)) && !device) forbidden()
        if (device && (!isAdmin || creditAction || op === 'observations') && request.headers.get('CQ-Reset-Instance') !== state.instance_id) conflict('coordinator_instance_mismatch')
        if (state.retired && !['state', 'retire', 'revoke', 'complete'].includes(op)) conflict('coordinator_retired')
        // Only the instance-bound device enrolment is shared with reset planning.
        if (op === 'api-credit-reserve') return reserveAPICredit(state, device, body, timestamp)
        if (op === 'api-credit-settle') return settleAPICredit(state, device, body, timestamp)
        if ((['activate', 'lease', 'plan', 'reserve', 'arm'].includes(op) || op === 'policy' && body.enabled === true ||
            op === 'hint' && body.hint !== null) && rosterMismatch(state)) conflict('account_roster_mismatch')
        let data = null, changed = expireReserves(state, timestamp) || !initial
        switch (op) {
          case 'state': break
          case 'enrolment':
            data = enrolment(state, body, timestamp, code, codeHash)
            changed = true
            break
          case 'enrol': {
            const invite = state.enrolments[codeHash]
            if (!invite || invite.expires_at <= timestamp) conflict('enrolment_unavailable')
            checkEnrolmentRoster(state, invite.accounts)
            if (Object.values(state.devices).some(d => equalDigest(d.token_hash, enrolHash))) conflict('device_token_in_use')
            delete state.enrolments[codeHash]
            const accountsBefore = roster(state)
            state.devices[invite.device] = {
              id: invite.device, accounts: invite.accounts, preferred: invite.preferred,
              token_hash: enrolHash, last_seen: timestamp, sequence: 0, revoked: false, active: false, can_edit_policy: invite.can_edit_policy
            }
            clearRosterReports(state)
            applyRosterChange(state, accountsBefore)
            data = { device: invite.device, instance_id: state.instance_id }
            changed = true
            break
          }
          case 'activate':
            if (!device.active) {
              if (state.policy.enabled) conflict('pause_before_activation')
              device.active = true
              changed = true
            }
            break
          case 'revoke': {
            const target = validDeviceName(body.device) && state.devices[body.device]
            if (!target) reject(404, 'device_not_found')
            if (target.revoked) break
            const accountsBefore = roster(state)
            const generation = state.observation_generation
            target.revoked = true
            clearRosterReports(state)
            applyRosterChange(state, accountsBefore)
            if (generation === state.observation_generation) state.observation_generation++
            if (state.lease?.device === target.id) state.lease.expires_at = timestamp
            changed = true
            break
          }
          case 'policy':
            setPolicy(state, body)
            changed = true
            break
          case 'hint':
            changed = setHint(state, device, body, timestamp) || changed
            break
          case 'expand':
            expandRoster(state, body, timestamp)
            changed = true
            break
          case 'retire':
            if (body.instance_id !== state.instance_id) conflict('coordinator_instance_mismatch')
            if (!state.retired) {
              if (state.policy.enabled) conflict('pause_before_retirement')
              if (Object.values(state.claims).some(claim => isActive(claim, timestamp))) conflict('claim_in_progress')
              state.retired = true
              state.policy.revision++
              state.plan = null
              state.lease = null
              state.enrolments = {}
              changed = true
            }
            break
          case 'observations':
            changed = storeObservations(state, device, body, timestamp) || changed
            break
          case 'lease': {
            let lease = state.lease
            if (lease && lease.expires_at > timestamp && lease.device !== device.id) conflict('planner_busy')
            if (!lease || lease.expires_at <= timestamp) lease = { device: device.id, term: ++state.term, expires_at: 0 }
            lease.expires_at = timestamp + plannerLifetime
            state.lease = lease
            changed = true
            break
          }
          case 'plan':
            storePlan(state, device, body, timestamp)
            changed = true
            break
          case 'reserve':
          case 'arm':
          case 'complete': {
            const result = op === 'reserve' ? reserve(state, device, body, timestamp) :
              op === 'arm' ? arm(state, device, body, timestamp) :
              complete(state, isAdmin ? null : device, body, timestamp)
            changed = result.changed || changed
            data = { claim: result.claim }
            break
          }
        }
        if (changed) {
          state.version++
          if (device) device.last_seen = timestamp
        }
        const etag = effectiveETag(state, timestamp)
        if (op === 'state' && request.headers.get('If-None-Match') === etag) {
          return { response: new Response(null, { status: 304, headers: { ETag: etag, 'Cache-Control': 'no-store', 'CQ-Reset-Instance': state.instance_id } }) }
        }
        return { state: changed ? state : undefined, response: json(data || view(state, timestamp, device?.id || 'operator'), 200, { ETag: etag, 'CQ-Reset-Instance': state.instance_id }) }
      })
    } catch (error) {
      if (error instanceof Rejection) return json({ error: error.message }, error.status)
      console.error('coordinator operation failed', error?.name || 'Error')
      return json({ error: 'coordinator_unavailable' }, 503)
    }
  }
}
