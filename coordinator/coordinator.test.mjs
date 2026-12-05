import assert from 'node:assert/strict'
import test from 'node:test'
import { createCoordinator } from './coordinator.mjs'

const account = 'a'.repeat(64)
const grant = 'b'.repeat(64)
const other = 'c'.repeat(64)
const macToken = 'M'.repeat(42)
const pcToken = 'P'.repeat(42)
const operator = 'O'.repeat(42)

function fixture() {
  let time = 100000
  let state
  let instance
  const make = () => createCoordinator({
    operator,
    now: () => time,
    transact: fn => {
      const result = fn(structuredClone(state))
      if (result.state) state = result.state
      return result.response
    }
  })
  let service = make()
  const call = async (route, token, body, headers = {}) => {
    const request = new Request('https://test.invalid/v1/' + route, {
      method: body === undefined ? 'GET' : 'POST',
      headers: { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json', 'CQ-Reset-Instance': instance || '', ...headers },
      body: body === undefined ? undefined : JSON.stringify(body)
    })
    const response = await service(request)
    const data = response.status === 304 ? null : await response.json()
    if (data?.instance_id && !instance) instance = data.instance_id
    return { status: response.status, etag: response.headers.get('ETag'), data }
  }
  return { call, advance: step => { time += step }, now: () => time, restart: () => { service = make() } }
}

async function addDevice(f, device, token, preferred = false, active = true) {
  const issued = await f.call('enrolment', operator, { device, accounts: [account], preferred })
  assert.equal(issued.status, 200)
  assert.equal((await f.call('enrol', '', { code: issued.data.code, token })).status, 200)
  assert.equal((await f.call('enrol', '', { code: issued.data.code, token })).status, 409)
  if (active) assert.equal((await f.call('activate', token, {})).status, 200)
}

async function setUp() {
  const f = fixture()
  await addDevice(f, 'mac', macToken, true)
  await addDevice(f, 'pc', pcToken)
  assert.equal((await f.call('policy', operator, { revision: 0, enabled: true, auto_enrol: true })).status, 200)
  const resetAt = f.now() + 3600
  const expiresAt = f.now() + 600
  const observed = await f.call('observations', macToken, {
    sequence: 1, accounts: [{ account, observed_at: f.now(), reset_at: resetAt, remaining: 0, grants: [{ grant, expires_at: expiresAt }, { grant: other, expires_at: expiresAt }] }]
  })
  assert.equal(observed.status, 200)
  const leased = await f.call('lease', macToken, {})
  assert.equal(leased.status, 200)
  const plan = await f.call('plan', macToken, {
    term: leased.data.lease.term,
    policy_revision: observed.data.policy.revision,
    observation_generation: observed.data.observation_generation,
    expires_at: f.now() + 300,
    decision: { advice: 'keep_pace' },
    actions: [grant, other].map(id => ({ account, grant: id, at: f.now() + 60, reset_at: resetAt, expires_at: expiresAt, pinned: false }))
  })
  assert.equal(plan.status, 200)
  const reserve = (token, id = grant) => f.call('reserve', token, { revision: plan.data.plan.revision, account, grant: id, request_id: 'cq-reset-v1-' + id })
  const arm = (token, id, remaining = 0) => f.call('arm', token, { claim_id: id, reset_at: resetAt, observed_at: f.now(), remaining })
  return { ...f, reserve, arm, resetAt }
}

test('one reservation and one arm across competing devices and duplicate retries', async () => {
  const f = await setUp()
  const races = await Promise.all([f.reserve(macToken), f.reserve(pcToken)])
  assert.deepEqual(races.map(x => x.status).sort(), [200, 409])
  const winner = races[0].status === 200 ? macToken : pcToken
  const claim = races.find(x => x.status === 200).data.claim
  assert.equal(claim.state, 'reserved')
  const arms = await Promise.all([f.arm(winner, claim.id), f.arm(winner, claim.id)])
  assert.deepEqual(arms.map(x => x.status).sort(), [200, 409])
  assert.equal((await f.reserve(winner, other)).status, 409)
  const completion = { claim_id: claim.id, outcome: 'applied', reset_at: f.resetAt + 3600 }
  assert.equal((await f.call('complete', winner, completion)).status, 200)
  assert.equal((await f.call('complete', winner, completion)).status, 200)
  assert.equal((await f.reserve(winner)).status, 409)
})

test('online follower claims while Mac owns planning and takes over after expiry', async () => {
  const f = await setUp()
  const mac = (await f.call('state', pcToken)).data.lease
  assert.equal(mac.device, 'mac')
  assert.equal((await f.call('lease', pcToken, {})).status, 409)
  const claim = (await f.reserve(pcToken)).data.claim
  assert.equal((await f.arm(pcToken, claim.id)).status, 200)
  f.advance(60)
  f.restart()
  const next = await f.call('lease', pcToken, {})
  assert.equal(next.data.lease.device, 'pc')
  assert.ok(next.data.lease.term > mac.term)
  assert.equal((await f.reserve(pcToken, other)).status, 409)
  assert.equal((await f.call('plan', macToken, { term: mac.term })).status, 409)
  assert.equal((await f.call('complete', pcToken, { claim_id: claim.id, outcome: 'indeterminate' })).status, 200)
  assert.equal((await f.reserve(pcToken, other)).status, 409)
})

test('expired unarmed reservations can be replaced and positive weekly quota cannot arm', async () => {
  const f = await setUp()
  const first = (await f.reserve(macToken)).data.claim
  f.advance(21)
  const second = (await f.reserve(pcToken)).data.claim
  assert.notEqual(first.id, second.id)
  assert.equal((await f.arm(macToken, first.id)).status, 409)
  assert.equal((await f.arm(pcToken, second.id, 1)).status, 409)
  assert.equal((await f.arm(pcToken, second.id)).status, 200)
})

test('new quota epoch and policy changes invalidate stale actions', async () => {
  const f = await setUp()
  let status = await f.call('state', macToken)
  const claim = (await f.reserve(macToken)).data.claim
  const result = await f.call('policy', operator, { revision: status.data.policy.revision, enabled: false })
  assert.equal(result.status, 200)
  assert.equal((await f.arm(macToken, claim.id)).status, 409)
  assert.equal((await f.call('policy', operator, { revision: status.data.policy.revision, enabled: true })).status, 409)

  const otherFixture = await setUp()
  const old = (await otherFixture.reserve(macToken)).data.claim
  otherFixture.advance(1)
  const observations = await otherFixture.call('observations', pcToken, { sequence: 1, accounts: [{ account, observed_at: otherFixture.now(), reset_at: otherFixture.resetAt + 3600, remaining: 100, grants: [] }] })
  assert.equal(observations.status, 200)
  assert.equal((await otherFixture.arm(macToken, old.id)).status, 409)
})

test('ETag, device revocation, and deadline use coordinator clock', async () => {
  const f = await setUp()
  const initial = await f.call('state', pcToken)
  assert.equal((await f.call('state', pcToken, undefined, { 'If-None-Match': initial.etag })).status, 304)
  f.advance(601)
  assert.equal((await f.reserve(pcToken)).status, 409)
  assert.equal((await f.call('revoke', operator, { device: 'pc' })).status, 200)
  assert.equal((await f.call('state', pcToken)).status, 401)
  assert.equal((await f.call('policy', macToken, { revision: 0 })).status, 403)
})

test('retains planner windows and reports shared roster without counting an account twice', async () => {
  const f = await setUp()
  f.advance(1)
  const window = { remaining: 8.5, reset_at: f.resetAt, burn_pct_per_second: 0.001,
    rate_source: 'observed', samples: 2, reserve_pct: 5, eligible_accounts: [account] }
  const observed = await f.call('observations', pcToken, {
    sequence: 1, accounts: [{ account, observed_at: f.now(), reset_at: f.resetAt, remaining: 8.5, multiplier: 20,
      system_account: true, windows: { '7d': window }, grants: [{ grant, granted_at: f.now() - 60, expires_at: f.now() + 600 }] }]
  })
  assert.equal(observed.status, 200)
  assert.deepEqual(observed.data.accounts, [account])
  assert.deepEqual(observed.data.observations[0].windows['7d'], window)
  assert.equal(observed.data.observations[0].system_account, true)
  assert.equal(observed.data.observations[0].grants[0].granted_at, f.now() - 60)
})

test('lease expiry changes ETag without extending plan or claim authority', async () => {
  const f = await setUp()
  const initial = await f.call('state', pcToken)
  f.advance(46)
  const expired = await f.call('state', pcToken, undefined, { 'If-None-Match': initial.etag })
  assert.equal(expired.status, 200)
  assert.notEqual(expired.etag, initial.etag)
  assert.ok(expired.data.lease.expires_at < expired.data.now)
})

test('peer confirms only exact redeemed grant and fresh replacement epoch', async () => {
  const f = await setUp()
  const claim = (await f.reserve(macToken)).data.claim
  assert.equal((await f.arm(macToken, claim.id)).status, 200)
  f.advance(1)
  const outcome = { claim_id: claim.id, outcome: 'applied', reset_at: f.resetAt + 3600, reconciled: true }
  assert.equal((await f.call('complete', pcToken, outcome)).status, 409)
  assert.equal((await f.call('observations', pcToken, { sequence: 1, accounts: [{ account, observed_at: f.now(),
    reset_at: outcome.reset_at, remaining: 99, grants: [], redeemed_grants: [grant] }] })).status, 200)
  assert.equal((await f.call('complete', pcToken, outcome)).status, 200)
  assert.equal((await f.call('complete', pcToken, outcome)).status, 200)
})

test('newest physical observation retains reserve evidence from another fresh device', async () => {
  const f = await setUp()
  const sample = (seq, remaining, reserve) => ({ sequence: seq, accounts: [{
    account, observed_at: f.now(), reset_at: f.resetAt, remaining, system_account: reserve > 0,
    windows: { '7d': { remaining, reset_at: f.resetAt, reserve_pct: reserve } },
    grants: [{ grant, expires_at: f.now() + 500 }]
  }] })
  f.advance(1)
  assert.equal((await f.call('observations', macToken, sample(2, 25, 5))).status, 200)
  f.advance(1)
  const pc = await f.call('observations', pcToken, sample(1, 20, 0))
  assert.equal(pc.status, 200)
  assert.equal(pc.data.observations[0].remaining, 20)
  assert.equal(pc.data.observations[0].windows['7d'].reserve_pct, 5)
  assert.equal(pc.data.observations[0].system_account, true)
  f.advance(299)
  const state = await f.call('state', pcToken)
  assert.equal(state.data.observations[0].windows['7d'].reserve_pct, 0)
})

test('activation requires acknowledgements and binds every call to an instance', async () => {
  const f = fixture()
  await addDevice(f, 'mac', macToken, true, false)
  await addDevice(f, 'pc', pcToken, false, false)
  assert.equal((await f.call('policy', operator, { revision: 0, enabled: true })).status, 409)
  assert.equal((await f.call('activate', macToken, {})).status, 200)
  assert.equal((await f.call('policy', operator, { revision: 0, enabled: true })).status, 409)
  assert.equal((await f.call('activate', pcToken, {})).status, 200)
  const enabled = await f.call('policy', operator, { revision: 0, enabled: true })
  assert.equal(enabled.status, 200)
  assert.ok(enabled.data.devices.every(device => device.active))
  assert.equal((await f.call('activate', macToken, {})).status, 200)
  assert.equal((await f.call('state', macToken, undefined, { 'CQ-Reset-Instance': 'wrong' })).status, 409)
  f.restart()
  assert.equal((await f.call('state', macToken)).data.instance_id, enabled.data.instance_id)
  assert.notEqual((await fixture().call('state', operator)).data.instance_id, enabled.data.instance_id)
})

test('retirement binds a paused instance and permanently fences execution', async () => {
  const f = await setUp()
  const state = (await f.call('state', operator)).data
  const retirement = { instance_id: state.instance_id }
  assert.equal((await f.call('retire', macToken, retirement)).status, 403)
  assert.equal((await f.call('retire', operator, { instance_id: 'different' })).status, 409)
  assert.equal((await f.call('retire', operator, retirement)).status, 409)
  const reservation = (await f.reserve(macToken)).data.claim
  const paused = await f.call('policy', operator, { revision: state.policy.revision, enabled: false })
  assert.equal(paused.status, 200)
  assert.equal((await f.call('retire', operator, retirement)).status, 409)
  f.advance(21)
  const retired = await f.call('retire', operator, retirement)
  assert.equal(retired.status, 200)
  assert.equal(retired.data.retired, true)
  assert.ok(retired.data.policy.revision > paused.data.policy.revision)
  assert.equal((await f.call('retire', operator, retirement)).data.policy.revision, retired.data.policy.revision)
  assert.equal((await f.call('state', pcToken)).data.retired, true)
  assert.equal((await f.call('policy', operator, { revision: retired.data.policy.revision, enabled: true })).status, 409)
  assert.equal((await f.arm(macToken, reservation.id)).status, 409)
  assert.equal((await f.call('activate', pcToken, {})).status, 409)
})

test('announcement from another device prevents arming a reserved grant', async () => {
  const f = await setUp()
  const claim = (await f.reserve(macToken)).data.claim
  f.advance(1)
  assert.equal((await f.call('observations', pcToken, { sequence: 1, accounts: [{
    account, observed_at: f.now(), reset_at: f.resetAt, remaining: 0,
    announced_reset_at: f.now() + 120, grants: [{ grant, expires_at: f.now() + 599 }]
  }] })).status, 200)
  assert.equal((await f.arm(macToken, claim.id)).status, 409)
})

test('a retired coordinator can acknowledge an identical committed receipt only', async () => {
  const f = await setUp()
  const state = (await f.call('state', operator)).data
  const claim = (await f.reserve(macToken)).data.claim
  assert.equal((await f.arm(macToken, claim.id)).status, 200)
  const receipt = { claim_id: claim.id, outcome: 'applied', reset_at: f.resetAt + 3600 }
  const complete = await f.call('complete', macToken, receipt)
  assert.equal(complete.status, 200)
  assert.equal((await f.call('policy', operator, { revision: state.policy.revision, enabled: false })).status, 200)
  assert.equal((await f.call('retire', operator, { instance_id: state.instance_id })).status, 200)
  const before = await f.call('state', macToken)
  const replay = await f.call('complete', macToken, receipt)
  assert.equal(replay.status, 200)
  assert.deepEqual(replay.data.claim, complete.data.claim)
  assert.equal(replay.etag, before.etag)
  assert.equal((await f.call('complete', macToken, { ...receipt, reset_at: receipt.reset_at + 1 })).status, 409)
  assert.equal((await f.call('complete', pcToken, receipt)).status, 403)
})
