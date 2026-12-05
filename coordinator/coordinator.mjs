const maxBody = 128 * 1024
const maxObservations = 64
const maxGrants = 64
const maxDevices = 16
const maxClaims = 4096
const observationLifetime = 300
const plannerLifetime = 45
const reservationLifetime = 20
const enrolmentLifetime = 300

const identifier = /^[a-f0-9]{64}$/
const deviceName = /^[a-zA-Z0-9][a-zA-Z0-9_-]{0,47}$/
const validDeviceName = name => typeof name === 'string' && deviceName.test(name) && !Object.hasOwn(Object.prototype, name)
const opaqueIDs = values => Array.isArray(values) && values.length <= maxObservations && values.every(id => typeof id === 'string' && identifier.test(id))
const credential = /^[a-zA-Z0-9_-]{32,128}$/
const providerRequest = /^[a-zA-Z0-9_-]{1,128}$/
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
    devices: {}, enrolments: {}, observations: {}, claims: {}, latest_replacement: {},
    lease: null, plan: null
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

function effectiveETag(state, now) {
  const boundaries = [state.lease?.expires_at, state.plan?.expires_at, state.policy.global_reset_at]
  for (const o of Object.values(state.observations)) {
    boundaries.push(o.observed_at + observationLifetime, o.announced_reset_at, o.reset_at)
    for (const grant of o.grants) boundaries.push(grant.expires_at)
  }
  for (const c of Object.values(state.claims)) {
    if (c.state === 'reserved') boundaries.push(c.expires_at)
    if (c.completed_at) boundaries.push(c.completed_at + 86400)
  }
  return '"' + state.version + '-' + boundaries.filter(at => at > 0 && at <= now).length + '"'
}

function view(state, now, id) {
  return {
    now, device: id, instance_id: state.instance_id, retired: state.retired === true, policy: state.policy, accounts: roster(state),
    lease: state.lease, plan: state.plan,
    observation_generation: state.observation_generation,
    observations: Object.values(state.observations).map(o => activeObservation(state, o, now)),
    claims: Object.values(state.claims).filter(claim => isActive(claim, now) || claim.completed_at > now - 86400),
    devices: Object.values(state.devices).map(({ id, accounts, preferred, last_seen, revoked, active, can_edit_policy }) =>
      ({ id, accounts, preferred, last_seen, revoked, active, can_edit_policy }))
  }
}

function activeObservation(state, observation, now) {
  let system = observation.system_account
  const windows = observation.windows && Object.fromEntries(
    Object.entries(observation.windows).map(([name, window]) => [name, { ...window }]))
  for (const device of Object.values(state.devices)) {
    const sample = device.reserves?.[observation.account]
    if (device.revoked || !sample || sample.observed_at <= now - observationLifetime || sample.reset_at !== observation.reset_at) continue
    if (sample.system_account) system = true
    for (const [name, [resetAt, reserve]] of Object.entries(sample.windows)) {
      const window = windows?.[name]
      if (window?.reset_at === resetAt && reserve > (window.reserve_pct || 0)) window.reserve_pct = reserve
    }
  }
  return { ...observation, system_account: system, windows }
}

function expireReserves(state, now) {
  let changed = false
  for (const device of Object.values(state.devices)) {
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
      .map(([name, w]) => [name, [w.reset_at, w.reserve_pct]]))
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

function observedWindow(value) {
  if (!object(value) || !percentage(value.remaining) || !seconds(value.reset_at) || !value.reset_at) bad('invalid_window')
  const result = { remaining: value.remaining, reset_at: value.reset_at }
  for (const key of ['burn_pct_per_second', 'reserve_pct']) {
    if (key in value) {
      if (!percentage(value[key])) bad('invalid_window')
      result[key] = value[key]
    }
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
    result.windows = Object.fromEntries(Object.entries(record.windows).sort().map(([name, value]) => [name, observedWindow(value)]))
    const weekly = result.windows['7d']
    if (weekly && (weekly.reset_at !== record.reset_at || weekly.remaining !== record.remaining)) bad('contradictory_weekly_window')
  }
  return result
}

const withoutTime = ({ observed_at, ...record }) => JSON.stringify(record)
const physicalReading = ({ reset_at, remaining, grants, redeemed_grants }) =>
  JSON.stringify({ reset_at, remaining, grants, redeemed_grants: redeemed_grants || [] })

function storeObservations(state, device, body, now) {
  if (!Number.isSafeInteger(body.sequence) || body.sequence <= 0 ||
      !Array.isArray(body.accounts) || body.accounts.length > maxObservations) bad('invalid_observation_batch')
  const records = body.accounts.map(record => observation(record, now))
  if (new Set(records.map(r => r.account)).size !== records.length) bad('duplicate_account')
  if (records.some(r => !device.accounts.includes(r.account))) forbidden()
  const encoded = JSON.stringify(records)
  if (body.sequence < device.sequence || body.sequence === device.sequence && encoded !== device.last_batch) conflict('stale_observations')
  if (body.sequence === device.sequence) return false
  let material = false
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
    if (old && record.observed_at < old.observed_at) continue
    if (old && old.observed_at === record.observed_at) {
      if (physicalReading(old) !== physicalReading(record)) conflict('contradictory_observation')
      continue
    }
    if (!old || withoutTime(old) !== withoutTime(record) || old.observed_at <= now - observationLifetime) material = true
    state.observations[record.account] = record
  }
  if (material) state.observation_generation++
  device.sequence = body.sequence
  device.last_batch = encoded
  return true
}

function allowedGrant(state, account, grant) {
  const matches = candidate => candidate.account === account && candidate.grant === grant
  if (state.policy.holds.some(matches)) return false
  return state.policy.auto_enrol || state.policy.allowed_grants.some(matches) || state.policy.pins.some(matches)
}

function announcedReset(state, now) {
  // Honour the earliest current announcement. A stale sample cannot keep a hold.
  const times = [state.policy.global_reset_at, ...Object.values(state.observations)
    .filter(o => o.observed_at > now - observationLifetime).map(o => o.announced_reset_at || 0)]
  return Math.min(...times.filter(at => at > now && at <= now + 7 * 86400))
}

function actionCurrent(state, action, now, checkHold = true) {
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
    plan.expires_at > now && action && (!action.pinned || action.at <= now) && actionCurrent(state, action, now)
}

function storePlan(state, device, body, now) {
  const lease = state.lease
  if (!lease || lease.device !== device.id || lease.term !== body.term || lease.expires_at <= now ||
      state.policy.revision !== body.policy_revision || state.observation_generation !== body.observation_generation) conflict('stale_plan_inputs')
  if (!seconds(body.expires_at) || body.expires_at <= now || body.expires_at > now + observationLifetime ||
      !object(body.decision) || !Array.isArray(body.actions) || body.actions.length > maxObservations * maxGrants) bad('invalid_plan')
  if (!state.policy.enabled && body.actions.length) conflict('execution_paused')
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
  const balances = Object.fromEntries(Object.values(state.observations)
    .filter(o => o.observed_at > now - observationLifetime)
    .map(o => [o.account, o.remaining]))
  state.plan = { revision: ++state.revision, term, policy_revision, observation_generation, expires_at, decision, actions, balances, device: device.id }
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
  // A provider receipt alone does not establish a new observed balance.
  // Remove the old action's authority until a device uploads fresh quota.
  if (outcome === 'applied') {
    claim.result_reset_at = reset_at
    state.latest_replacement[claim.account] = { armed_at: claim.armed_at, previous_epoch: claim.reset_at }
    const observation = state.observations[claim.account]
    if (observation?.reset_at === claim.reset_at) {
      delete state.observations[claim.account]
      state.observation_generation++
    }
  }
  return { claim, changed: true }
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
  if (!validDeviceName(body.device) || !opaqueIDs(body.accounts) || (body.preferred !== undefined && typeof body.preferred !== 'boolean')) bad('invalid_device')
  for (const [key, pending] of Object.entries(state.enrolments)) {
    if (pending.expires_at <= now || pending.device === body.device) delete state.enrolments[key]
  }
  if (Object.keys(state.enrolments).length >= maxDevices || !state.devices[body.device] && Object.keys(state.devices).length >= maxDevices) conflict('device_limit')
  const existing = new Set(roster(state))
  for (const account of body.accounts) existing.add(account)
  if (existing.size > maxObservations) conflict('portfolio_account_limit')
  if (state.devices[body.device] && !state.devices[body.device].revoked) conflict('device_exists')
  state.enrolments[hash] = {
    device: body.device, accounts: [...new Set(body.accounts)], preferred: body.preferred === true, can_edit_policy: body.can_edit_policy === true,
    expires_at: now + enrolmentLifetime
  }
  return { code, expires_at: now + enrolmentLifetime }
}

const actions = new Set(['state', 'enrolment', 'enrol', 'activate', 'revoke', 'retire', 'policy', 'observations', 'lease', 'plan', 'reserve', 'arm', 'complete'])

export function createCoordinator({ operator, now, transact }) {
  return async function coordinate(request) {
    try {
      const path = new URL(request.url).pathname
      if (!path.startsWith('/v1/') || !actions.has(path.slice(4))) reject(404, 'unknown_operation')
      const op = path.slice(4)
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
        if (['enrolment', 'revoke', 'retire'].includes(op) && !isAdmin || op === 'policy' && !isAdmin && !device?.can_edit_policy) forbidden()
        if (['activate', 'observations', 'lease', 'plan', 'reserve', 'arm'].includes(op) && !device) forbidden()
        if (device && !isAdmin && request.headers.get('CQ-Reset-Instance') !== state.instance_id) conflict('coordinator_instance_mismatch')
        if (state.retired && !['state', 'retire', 'revoke', 'complete'].includes(op)) conflict('coordinator_retired')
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
            if (Object.values(state.devices).some(d => equalDigest(d.token_hash, enrolHash))) conflict('device_token_in_use')
            delete state.enrolments[codeHash]
            const accountsBefore = roster(state)
            state.devices[invite.device] = {
              id: invite.device, accounts: invite.accounts, preferred: invite.preferred,
              token_hash: enrolHash, last_seen: timestamp, sequence: 0, revoked: false, active: false, can_edit_policy: invite.can_edit_policy
            }
            if (accountsBefore.length !== roster(state).length) {
              state.observation_generation++
              state.plan = null
            }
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
            const accountsBefore = roster(state)
            target.revoked = true
            const accountsAfter = roster(state)
            if (accountsBefore.length !== accountsAfter.length) {
              for (const account of accountsBefore) if (!accountsAfter.includes(account)) delete state.observations[account]
              state.observation_generation++
              state.plan = null
            }
            if (state.lease?.device === target.id) state.lease.expires_at = timestamp
            changed = true
            break
          }
          case 'policy':
            setPolicy(state, body)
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
          return { response: new Response(null, { status: 304, headers: { ETag: etag, 'Cache-Control': 'no-store' } }) }
        }
        return { state: changed ? state : undefined, response: json(data || view(state, timestamp, device?.id || 'operator'), 200, { ETag: etag }) }
      })
    } catch (error) {
      if (error instanceof Rejection) return json({ error: error.message }, error.status)
      console.error('coordinator operation failed', error?.name || 'Error')
      return json({ error: 'coordinator_unavailable' }, 503)
    }
  }
}
