import assert from 'node:assert/strict'
import test from 'node:test'
import { createCoordinator } from './coordinator.mjs'

const account = 'a'.repeat(64)
const grant = 'b'.repeat(64)
const other = 'c'.repeat(64)
const macToken = 'M'.repeat(42)
const pcToken = 'P'.repeat(42)
const operator = 'O'.repeat(42)

function fixture(initial) {
  let time = 100000
  let state = structuredClone(initial)
  let instance = state?.instance_id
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
    return { status: response.status, etag: response.headers.get('ETag'), instance: response.headers.get('CQ-Reset-Instance'), data }
  }
  return { call, advance: step => { time += step }, now: () => time, restart: () => { service = make() }, saved: () => structuredClone(state) }
}

async function addDevice(f, device, token, preferred = false, active = true) {
  const issued = await f.call('enrolment', operator, { device, accounts: [account], preferred })
  assert.equal(issued.status, 200)
  assert.equal((await f.call('enrol', '', { code: issued.data.code, token })).status, 200)
  assert.equal((await f.call('enrol', '', { code: issued.data.code, token })).status, 409)
  if (active) assert.equal((await f.call('activate', token, {})).status, 200)
}

const apiOrganisation = 'd'.repeat(64)
const apiRequest = (n, issuedAt = 100000) => issuedAt.toString(16).padStart(12, '0') + n.toString(16).padStart(20, '0')

function reserveAPICredit(f, token, id, patch = {}, headers = {}) {
  return f.call('api-credit-reserve', token, {
    organisation: apiOrganisation,
    request_id: apiRequest(id, f.now()),
    cost_micros: 60,
    available_micros: 100,
    observed_at: f.now(),
    expires_at: 101000,
    ...patch
  }, headers)
}

function settleAPICredit(f, token, id, patch = {}) {
  return f.call('api-credit-settle', token, {
    organisation: apiOrganisation, request_id: apiRequest(id), cost_micros: 20, ...patch
  })
}

test('API credit reservations atomically share one organisation across shadow devices and project keys', async () => {
  const f = fixture()
  await addDevice(f, 'mac', macToken, true, false)
  await addDevice(f, 'pc', pcToken, false, false)
  const before = await f.call('state', macToken)
  assert.equal(before.data.policy.enabled, false)

  // Each device uses its own request ID and may use a different project key.
  // Neither a different device nor a different key changes the organisation.
  const replies = await Promise.all([reserveAPICredit(f, macToken, 1), reserveAPICredit(f, pcToken, 2)])
  assert.deepEqual(replies.map(r => r.status).sort(), [200, 409])
  const index = replies.findIndex(r => r.status === 200)
  assert.deepEqual(replies[index].data, { reserved: true, request_id: apiRequest(index + 1), organisation: apiOrganisation, cost_micros: 60 })
  assert.equal(replies[index].instance, before.instance)
  assert.equal(replies[1 - index].data.error, 'api_credit_insufficient')
  assert.equal((await reserveAPICredit(f, pcToken, 3, { cost_micros: 40 })).status, 200)
  assert.equal((await reserveAPICredit(f, pcToken, 4, { cost_micros: 1 })).data.error, 'api_credit_insufficient')
  assert.equal((await reserveAPICredit(f, pcToken, 5, { organisation: 'e'.repeat(64) })).status, 200)
  assert.equal((await f.call('state', macToken)).etag, before.etag)
})

test('API credit reservations reject unauthenticated, revoked, detached, and retired callers', async () => {
  const f = fixture()
  await addDevice(f, 'mac', macToken)
  await addDevice(f, 'pc', pcToken, false, false)
  assert.equal((await reserveAPICredit(f, '', 1)).status, 401)
  assert.equal((await reserveAPICredit(f, operator, 1)).status, 403)
  assert.equal((await f.call('revoke', operator, { device: 'pc' })).status, 200)
  assert.equal((await reserveAPICredit(f, pcToken, 1)).status, 401)
  assert.equal((await reserveAPICredit(f, macToken, 1, {}, { 'CQ-Reset-Instance': '' })).data.error, 'coordinator_instance_mismatch')
  assert.equal((await reserveAPICredit(f, macToken, 1, {}, { 'CQ-Reset-Instance': 'dead-instance' })).data.error, 'coordinator_instance_mismatch')
  assert.equal((await f.call('retire', operator, { instance_id: (await f.call('state', macToken)).instance })).status, 200)
  assert.equal((await reserveAPICredit(f, macToken, 1)).data.error, 'coordinator_retired')
})

test('API credit reservations reject malformed fields, stale quotes, and zero availability', async () => {
  const f = fixture()
  await addDevice(f, 'mac', macToken)
  for (const patch of [
    { organisation: 'd'.repeat(64) + '\n' }, { organisation: 'D'.repeat(64) }, { request_id: apiRequest(1) + '\n' },
    { request_id: '' }, { cost_micros: 0 }, { cost_micros: 0.5 }, { cost_micros: Number.MAX_SAFE_INTEGER },
    { available_micros: -1 }, { available_micros: '100' }, { available_micros: Number.MAX_SAFE_INTEGER },
    { observed_at: null }, { expires_at: 0 }, { expires_at: 100000.5 }, { key: 'must-not-be-persisted' }
  ]) {
    const reply = await reserveAPICredit(f, macToken, 1, patch)
    assert.equal(reply.status, 400, JSON.stringify(patch))
    assert.equal(reply.data.error, 'invalid_api_credit_reservation')
  }
  for (const patch of [{ observed_at: f.now() - 60 }, { observed_at: f.now() + 1 }, { expires_at: f.now() }]) {
    assert.equal((await reserveAPICredit(f, macToken, 1, patch)).data.error, 'api_credit_observation_stale')
  }
  for (const issuedAt of [f.now() - 61, f.now() + 1]) {
    assert.equal((await reserveAPICredit(f, macToken, 1, { request_id: apiRequest(1, issuedAt) })).data.error, 'api_credit_request_stale')
  }
  assert.equal((await reserveAPICredit(f, macToken, 1, { request_id: apiRequest(1, f.now() - 60), organisation: 'e'.repeat(64) })).status, 200)
  assert.equal((await reserveAPICredit(f, macToken, 1, { available_micros: 0 })).data.error, 'api_credit_insufficient')
  assert.equal((await reserveAPICredit(f, macToken, 1, { available_micros: 100 })).data.error, 'api_credit_insufficient')
  assert.equal((await reserveAPICredit(f, macToken, 1, { observed_at: f.now() - 1 })).data.error, 'api_credit_observation_stale')
})

test('API credit admission requires the grant to cover dispatch using coordinator time', async () => {
  const f = fixture()
  await addDevice(f, 'mac', macToken)
  // The host is behind the coordinator but its observation is still fresh.
  const observed_at = f.now() - 30
  for (const remaining of [280, 300, 305]) {
    const reply = await reserveAPICredit(f, macToken, 1, { observed_at, expires_at: f.now() + remaining })
    assert.equal(reply.status, 409)
    assert.equal(reply.data.error, 'api_credit_grant_expires_soon')
  }
  assert.equal(f.saved().api_credit, undefined)
  assert.equal((await reserveAPICredit(f, macToken, 1, { observed_at, expires_at: f.now() + 306 })).status, 200)
})

test('API credit reservations survive ambiguous replies, stale observations and expiry rollover', async () => {
  const f = fixture()
  await addDevice(f, 'mac', macToken)
  await addDevice(f, 'pc', pcToken)
  assert.equal((await reserveAPICredit(f, macToken, 1)).status, 200)
  f.restart()
  assert.equal((await reserveAPICredit(f, macToken, 1)).data.error, 'api_credit_request_reused')
  assert.equal((await reserveAPICredit(f, pcToken, 1)).data.error, 'api_credit_request_reused')

  f.advance(40)
  assert.equal((await reserveAPICredit(f, pcToken, 2, { observed_at: f.now() - 41 })).data.error, 'api_credit_observation_stale')
  assert.equal((await reserveAPICredit(f, pcToken, 2, { expires_at: 200000 })).data.error, 'api_credit_expiry_conflict')
  assert.equal((await reserveAPICredit(f, pcToken, 2, { expires_at: 100500 })).data.error, 'api_credit_expiry_conflict')
  assert.equal((await reserveAPICredit(f, pcToken, 2, { available_micros: 90 })).data.error, 'api_credit_insufficient')
  assert.equal((await reserveAPICredit(f, pcToken, 2, { observed_at: f.now() - 1, available_micros: 1000 })).data.error, 'api_credit_observation_stale')
  f.advance(1)
  assert.equal((await reserveAPICredit(f, macToken, 2, { available_micros: 1000 })).data.error, 'api_credit_insufficient')

  f.advance(960)
  assert.equal((await reserveAPICredit(f, pcToken, 2, { observed_at: 100999, expires_at: 200000 })).data.error, 'api_credit_expiry_conflict')
  assert.equal((await reserveAPICredit(f, pcToken, 2, { expires_at: 200000 })).data.error, 'api_credit_insufficient')
  assert.equal((await reserveAPICredit(f, pcToken, 3, { cost_micros: 40, expires_at: 200000 })).status, 200)
  assert.equal((await reserveAPICredit(f, pcToken, 1, { request_id: apiRequest(1), expires_at: 200000 })).data.error, 'api_credit_request_stale')
})

test('API credit keeps debits when it prunes old request IDs and rejects a replay with fresh observation metadata', async () => {
  const initial = fixture()
  await addDevice(initial, 'mac', macToken, true, false)
  const available = { available_micros: (4096 + 1) * 60 }
  assert.equal((await reserveAPICredit(initial, macToken, 1, available)).status, 200)
  const saved = initial.saved()
  const ledger = saved.api_credit
  for (let n = 2; n <= 4096; n++) ledger.requests[apiRequest(n)] = { ...ledger.requests[apiRequest(1)] }
  ledger.request_count = 4096
  ledger.organisations[apiOrganisation].reserved_micros = 4096 * 60
  const f = fixture(saved)
  f.advance(600)
  assert.equal((await reserveAPICredit(f, macToken, 1, available)).data.error, 'api_credit_ledger_full')
  f.advance(1)
  assert.equal((await settleAPICredit(f, macToken, 1)).data.error, 'api_credit_request_unknown')
  assert.equal((await reserveAPICredit(f, macToken, 1, { ...available, cost_micros: 61 })).data.error, 'api_credit_insufficient')
  assert.equal(Object.keys(f.saved().api_credit.requests).length, 0)
  f.restart()
  assert.equal((await reserveAPICredit(f, macToken, 1, { ...available, request_id: apiRequest(1) })).data.error, 'api_credit_request_stale')
  assert.equal((await reserveAPICredit(f, macToken, 2, available)).status, 200)
  assert.equal((await reserveAPICredit(f, macToken, 3, { ...available, cost_micros: 1 })).data.error, 'api_credit_insufficient')
})

test('API credit settlement lowers the original debit exactly once across devices and expiry rollover', async () => {
  const f = fixture()
  await addDevice(f, 'mac', macToken, true, false)
  await addDevice(f, 'pc', pcToken, false, false)
  assert.equal((await reserveAPICredit(f, macToken, 1, { expires_at: 100360 })).status, 200)
  assert.equal((await settleAPICredit(f, pcToken, 1)).status, 403)

  f.advance(361)
  const expiry = { expires_at: 102000 }
  f.restart()
  assert.equal((await reserveAPICredit(f, pcToken, 2, expiry)).data.error, 'api_credit_insufficient')
  const reply = await settleAPICredit(f, macToken, 1)
  assert.equal(reply.status, 200)
  assert.deepEqual(reply.data, { settled: true, request_id: apiRequest(1), organisation: apiOrganisation, cost_micros: 20 })
  assert.equal(reply.instance, (await f.call('state', macToken)).instance)
  assert.equal((await reserveAPICredit(f, pcToken, 2, { ...expiry, cost_micros: 80 })).status, 200)
  f.restart()
  assert.deepEqual((await settleAPICredit(f, macToken, 1)).data, reply.data)
  assert.equal((await settleAPICredit(f, macToken, 1, { cost_micros: 19 })).data.error, 'api_credit_settlement_conflict')
  assert.equal((await reserveAPICredit(f, pcToken, 3, { ...expiry, cost_micros: 1 })).data.error, 'api_credit_insufficient')
})

test('API credit settlement rejects malformed inputs, wrong organisations, and replacement credentials', async () => {
  const f = fixture()
  await addDevice(f, 'mac', macToken)
  assert.equal((await reserveAPICredit(f, macToken, 1)).status, 200)
  for (const patch of [
    { organisation: 'D'.repeat(64) }, { request_id: apiRequest(1) + '\n' },
    { cost_micros: -1 }, { cost_micros: 20.5 }, { cost_micros: '20' },
    { cost_micros: Number.MAX_SAFE_INTEGER }, { available_micros: 100 }
  ]) {
    const reply = await settleAPICredit(f, macToken, 1, patch)
    assert.equal(reply.status, 400, JSON.stringify(patch))
    assert.equal(reply.data.error, 'invalid_api_credit_settlement')
  }
  assert.equal((await settleAPICredit(f, macToken, 2)).data.error, 'api_credit_request_unknown')
  assert.equal((await settleAPICredit(f, macToken, 1, { organisation: 'e'.repeat(64) })).data.error, 'api_credit_request_unknown')
  assert.equal((await settleAPICredit(f, macToken, 1, { cost_micros: 61 })).data.error, 'api_credit_settlement_conflict')
  assert.equal((await f.call('revoke', operator, { device: 'mac' })).status, 200)
  assert.equal((await settleAPICredit(f, macToken, 1)).status, 401)
  const replacement = 'R'.repeat(42)
  await addDevice(f, 'mac', replacement)
  assert.equal((await settleAPICredit(f, replacement, 1)).status, 403)
  assert.equal((await reserveAPICredit(f, replacement, 2, { cost_micros: 41 })).data.error, 'api_credit_insufficient')
})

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

test('enrolment requires the same physical accounts, including for invitations issued before the first enrolment', async () => {
  const f = fixture()
  const macInvite = await f.call('enrolment', operator, { device: 'mac', accounts: [account, other] })
  const pcInvite = await f.call('enrolment', operator, { device: 'pc', accounts: [account] })
  assert.equal(macInvite.status, 200)
  assert.equal(pcInvite.status, 200)
  assert.equal((await f.call('enrol', '', { code: macInvite.data.code, token: macToken })).status, 200)
  for (const response of [
    await f.call('enrol', '', { code: pcInvite.data.code, token: pcToken }),
    await f.call('enrolment', operator, { device: 'pc', accounts: [account, grant] })
  ]) {
    assert.equal(response.status, 409)
    assert.equal(response.data.error, 'account_roster_mismatch')
  }
  const replacement = await f.call('enrolment', operator, { device: 'pc', accounts: [other, account] })
  assert.equal(replacement.status, 200)
  assert.equal((await f.call('enrol', '', { code: replacement.data.code, token: pcToken })).status, 200)
  assert.deepEqual((await f.call('state', pcToken)).data.accounts, [account, other])
})

test('reported account drift suspends shared plans across devices and preserves an armed request', async () => {
  for (const armed of [false, true]) {
    const f = await setUp()
    const claim = (await f.reserve(macToken)).data.claim
    if (armed) assert.equal((await f.arm(macToken, claim.id)).status, 200)
    const drift = { sequence: 1, accounts: [], roster_status: 'mismatch' }
    const blocked = await f.call('observations', pcToken, drift)
    assert.equal(blocked.status, 200)
    assert.equal(blocked.data.roster_mismatch, true)
    assert.equal(blocked.data.plan, null)
    f.restart()
    assert.equal((await f.call('state', macToken)).data.roster_mismatch, true)
    assert.equal((await f.call('lease', macToken, {})).data.error, 'account_roster_mismatch')
    assert.equal((await f.reserve(macToken, other)).data.error, 'account_roster_mismatch')
    if (armed) {
      assert.equal((await f.call('complete', macToken, { claim_id: claim.id, outcome: 'applied', reset_at: f.resetAt + 3600 })).status, 200)
    } else {
      assert.equal((await f.arm(macToken, claim.id)).data.error, 'account_roster_mismatch')
    }
    assert.equal((await f.call('observations', pcToken, { ...drift, roster_status: 'matched' })).status, 409)
    const restored = await f.call('observations', pcToken, { ...drift, sequence: 2, roster_status: 'matched' })
    assert.equal(restored.status, 200)
    assert.equal(restored.data.roster_mismatch, false)
    assert.equal(restored.data.plan, null)
    assert.equal((await f.call('lease', macToken, {})).status, 200)
  }
})

test('fresh matching reduced rosters restore a disabled shadow preview', async () => {
  const f = fixture()
  const fourth = 'd'.repeat(64), fifth = 'e'.repeat(64)
  const enrolled = [account, grant, other, fourth, fifth]
  const reduced = enrolled.slice(0, 4)
  for (const [device, token] of [['mac', macToken], ['pc', pcToken]]) {
    const invite = await f.call('enrolment', operator, { device, accounts: enrolled })
    assert.equal((await f.call('enrol', '', { code: invite.data.code, token })).status, 200)
  }
  const before = await f.call('lease', macToken, {})
  const attest = (token, sequence, roster_accounts = reduced, headers) => f.call('observations', token,
    { sequence, accounts: [], roster_status: 'mismatch', roster_accounts }, headers)
  assert.equal((await attest(macToken, 1, reduced, { 'CQ-Reset-Instance': 'wrong' })).data.error, 'coordinator_instance_mismatch')
  assert.equal((await attest(macToken, 1)).data.roster_mismatch, true)
  assert.equal((await f.call('lease', pcToken, {})).data.error, 'account_roster_mismatch')
  assert.equal((await attest(pcToken, 1, [grant, other, fourth, fifth])).data.roster_mismatch, true)
  f.advance(301)
  assert.equal((await attest(pcToken, 2, [...reduced].reverse())).data.roster_mismatch, true)
  assert.equal((await attest(macToken, 1)).data.roster_mismatch, true, 'retry must not renew expired evidence')
  f.restart()
  const agreed = await attest(macToken, 2)
  assert.equal(agreed.data.roster_mismatch, false)
  assert.deepEqual(agreed.data.accounts, reduced)
  assert.deepEqual(agreed.data.policy, before.data.policy)
  assert.equal(agreed.data.lease, null)
  assert.equal(agreed.data.plan, null)
  assert.equal(agreed.data.devices.every(device => !device.active), true)
  assert.equal((await attest(macToken, 2)).data.roster_mismatch, false, 'successful report is retryable')
  const observations = await f.call('observations', pcToken, { sequence: 3, accounts: reduced.map(account => ({
    account, observed_at: f.now(), reset_at: f.now() + 600, remaining: 90, grants: []
  })) })
  const lease = await f.call('lease', macToken, {})
  assert.ok(lease.data.lease.term > before.data.lease.term)
  const publish = actions => f.call('plan', macToken, {
    term: lease.data.lease.term, policy_revision: 0, observation_generation: observations.data.observation_generation,
    expires_at: f.now() + 60, decision: { advice: 'keep_pace' }, actions
  })
  assert.equal((await publish([{ account, grant }])).data.error, 'execution_paused')
  const preview = await publish([])
  assert.equal(preview.status, 200)
  assert.deepEqual(Object.keys(preview.data.plan.balances), reduced)
})

test('reduced roster preserves old claim ownership and fences removal until a dispatched claim settles', async () => {
  const source = await setUp()
  const initial = source.saved()
  initial.devices.mac.accounts.push(other)
  initial.devices.pc.accounts.push(other)
  const f = fixture(initial)
  const claim = (await f.call('reserve', macToken, {
    revision: initial.plan.revision, account, grant, request_id: 'removed-account-request'
  })).data.claim
  assert.ok(claim)
  assert.equal((await f.call('arm', macToken, { claim_id: claim.id, reset_at: source.resetAt, observed_at: f.now(), remaining: 0 })).status, 200)
  const attest = (token, sequence, roster_accounts) => f.call('observations', token,
    { sequence, accounts: [], roster_status: 'mismatch', roster_accounts })
  assert.equal((await attest(macToken, 2, [other])).data.roster_mismatch, true)
  assert.equal((await attest(pcToken, 1, [other])).data.roster_mismatch, true)
  assert.equal((await f.call('lease', pcToken, {})).data.error, 'account_roster_mismatch')
  const complete = { claim_id: claim.id, outcome: 'not_applied' }
  assert.equal((await f.call('complete', pcToken, complete)).status, 403)
  assert.equal((await f.call('complete', macToken, complete)).status, 200)
  const agreed = await attest(macToken, 3, [other])
  assert.equal(agreed.data.roster_mismatch, false)
  assert.equal(agreed.data.policy.enabled, true)
  assert.deepEqual(agreed.data.accounts, [other])
  assert.deepEqual(agreed.data.observations, [])
  assert.equal(agreed.data.claims[0].state, 'completed')
  assert.equal(agreed.data.claims[0].device, 'mac')
  assert.equal(agreed.data.plan, null)
  assert.equal((await f.call('arm', macToken, { claim_id: claim.id })).data.error, 'claim_not_armable')
})

test('a retained armed claim keeps its fence after a reduced roster takes effect', async () => {
  const source = await setUp()
  const initial = source.saved()
  const kept = 'd'.repeat(64)
  initial.devices.mac.accounts.push(other, kept)
  initial.devices.pc.accounts.push(other, kept)
  const f = fixture(initial)
  const claim = (await f.call('reserve', macToken, {
    revision: initial.plan.revision, account, grant, request_id: 'retained-account-request'
  })).data.claim
  assert.equal((await f.call('arm', macToken, { claim_id: claim.id, reset_at: source.resetAt, observed_at: f.now(), remaining: 0 })).status, 200)
  const attest = (token, sequence) => f.call('observations', token,
    { sequence, accounts: [], roster_status: 'mismatch', roster_accounts: [account, kept] })
  assert.equal((await attest(macToken, 2)).data.roster_mismatch, true)
  const agreed = await attest(pcToken, 1)
  assert.equal(agreed.data.roster_mismatch, false)
  assert.equal(agreed.data.claims[0].state, 'armed')
  assert.equal(agreed.data.claims[0].device, 'mac')
  f.advance(1)
  const sample = account => ({ account, observed_at: f.now(), reset_at: source.resetAt, remaining: 0,
    grants: account === kept ? [] : [{ grant: other, expires_at: 100600 }] })
  const publish = view => f.call('plan', pcToken, {
    term: view.lease.term, policy_revision: view.policy.revision, observation_generation: view.observation_generation,
    expires_at: f.now() + 60, decision: {}, actions: [{ account, grant: other, at: f.now() + 5, reset_at: source.resetAt, expires_at: 100600, pinned: false }]
  })
  await f.call('observations', pcToken, { sequence: 2, accounts: [sample(account)] })
  const lease = await f.call('lease', pcToken, {})
  assert.equal((await publish(lease.data)).data.error, 'stale_plan_inputs')
  const observed = await f.call('observations', pcToken, { sequence: 3, accounts: [sample(kept)] })
  const plan = await publish(observed.data)
  assert.equal(plan.status, 200)
  const reserve = await f.call('reserve', pcToken, {
    revision: plan.data.plan.revision, account, grant: other, request_id: 'second-attempt'
  })
  assert.equal(reserve.data.error, 'claim_in_progress')
  const receipt = { claim_id: claim.id, reconciled: true, outcome: 'applied', reset_at: source.resetAt + 3600 }
  assert.equal((await f.call('complete', pcToken, receipt)).data.error, 'reconciliation_unproven')
  f.advance(1)
  await f.call('observations', pcToken, { sequence: 4, accounts: [{ ...sample(account), reset_at: receipt.reset_at, redeemed_grants: [grant] }] })
  const completed = await f.call('complete', pcToken, receipt)
  assert.equal(completed.status, 200)
  assert.equal(completed.data.claim.device, 'mac')
})

test('only fresh peer reports count after fallback and membership changes', async () => {
  const f = fixture()
  const accounts = [account, other]
  async function enrol(device, token) {
    const invite = await f.call('enrolment', operator, { device, accounts })
    assert.equal((await f.call('enrol', '', { code: invite.data.code, token })).status, 200)
  }
  const thirdToken = 'T'.repeat(42)
  await enrol('mac', macToken)
  await enrol('pc', pcToken)
  await enrol('third', thirdToken)
  const attest = (token, sequence, roster_accounts = [account]) => f.call('observations', token,
    { sequence, accounts: [], roster_status: 'mismatch', roster_accounts })
  assert.equal((await attest(macToken, 1, [])).data.error, 'invalid_roster_report')
  assert.equal((await attest(macToken, 1, [account, account])).data.error, 'invalid_roster_report')
  assert.equal((await attest(macToken, 1, [account, grant])).status, 403)
  assert.equal((await attest(macToken, 1)).data.roster_mismatch, true)
  assert.equal((await f.call('observations', macToken, { sequence: 2, accounts: [], roster_status: 'mismatch' })).data.roster_mismatch, true)
  assert.equal((await attest(pcToken, 1)).data.roster_mismatch, true)
  assert.equal((await attest(thirdToken, 1)).data.roster_mismatch, true, 'manual mismatch withdrew the earlier reduced report')
  assert.equal((await f.call('revoke', operator, { device: 'third' })).data.roster_mismatch, true)
  assert.equal((await attest(thirdToken, 2)).status, 401)
  assert.equal((await attest(macToken, 3)).data.roster_mismatch, true, 'membership change invalidated the earlier peer report')
  assert.equal((await attest(pcToken, 2)).data.roster_mismatch, false)
})

test('legacy mixed-roster state hides its old plan and still permits recovery', async () => {
  const valid = await setUp()
  const before = await valid.call('state', macToken)
  const legacy = valid.saved()
  legacy.devices.pc.accounts.push(other)
  const f = fixture(legacy)
  const blocked = await f.call('state', macToken, undefined, { 'If-None-Match': before.etag })
  assert.equal(blocked.status, 200)
  assert.equal(blocked.data.roster_mismatch, true)
  assert.equal(blocked.data.plan, null)
  assert.equal((await f.call('lease', macToken, {})).data.error, 'account_roster_mismatch')
  assert.equal((await f.call('policy', operator, { revision: legacy.policy.revision, enabled: false })).status, 200)
  assert.equal((await f.call('revoke', operator, { device: 'pc' })).data.roster_mismatch, false)
})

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

test('planner continuation is shared separately from public advice and rejects invalid metadata', async () => {
  const f = await setUp()
  const state = (await f.call('state', macToken)).data
  const next_pace = {
    from: new Date((f.now() + 40) * 1000).toISOString(),
    until: new Date((f.now() + 180) * 1000).toISOString(), percent: 75
  }
  const publication = {
    term: state.lease.term, policy_revision: state.policy.revision,
    observation_generation: state.observation_generation, expires_at: f.now() + 60,
    decision: { advice: 'keep_pace' }, actions: [], next_pace, continue_pace: true,
    reserve_next_account: account
  }
  for (const invalid of [
    { next_pace: { ...next_pace, percent: 101 } },
    { next_pace: { ...next_pace, until: next_pace.from } },
    { next_pace: { ...next_pace, note: 'extra' } },
    { continue_pace: 'true' },
    { reserve_next_account: other }
  ]) {
    const rejected = await f.call('plan', macToken, { ...publication, ...invalid })
    assert.equal(rejected.status, 400)
  }
  assert.equal((await f.call('plan', macToken, publication)).status, 200)
  f.restart()
  const { plan } = (await f.call('state', pcToken)).data
  assert.deepEqual(plan.next_pace, next_pace)
  assert.equal(plan.continue_pace, true)
  assert.equal(plan.reserve_next_account, account)
  assert.deepEqual(plan.decision, publication.decision)
})

test('a publication cannot outlive the workload evidence it uses', async () => {
  const f = await setUp()
  f.advance(1)
  const forecastUntil = f.now() + 10
  const { data: state } = await f.call('observations', macToken, { sequence: 2, accounts: [{
    account, observed_at: f.now(), reset_at: f.resetAt, remaining: 9, grants: [], windows: { '7d': {
      reset_at: f.resetAt, remaining: 9, burn_pct_per_second: 0.001, rate_source: 'observed',
      forecast_rate_pct_per_second: 0.002, forecast_until: forecastUntil
    } }
  }] })
  const publication = { term: state.lease.term, policy_revision: state.policy.revision,
    observation_generation: state.observation_generation, expires_at: forecastUntil + 1, decision: {}, actions: [] }
  assert.equal((await f.call('plan', macToken, publication)).status, 409)
  assert.equal((await f.call('plan', macToken, { ...publication, expires_at: forecastUntil })).status, 200)
  f.advance(10)
  const current = await f.call('state', macToken)
  assert.equal(current.data.observations[0].windows['7d'].forecast_until, undefined)
  assert.equal((await f.call('plan', macToken, publication)).status, 200)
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

function workloadHint(f) {
  const start = new Date(f.now() * 1000).toISOString()
  const until = new Date((f.now() + 120) * 1000).toISOString().replace('000Z', '125123456Z')
  return { start, until, multiplier: 2, reference_rate: 0.1,
    account_rates: { [account]: 0.1 }, ordinary_known: true, ordinary_rate: 0.05,
    ordinary_account_rates: { [account]: 0.05 },
    workloads: [{ account, eligible_accounts: [account], burn_units_per_s: 0.1 }] }
}

test('shared workload hint fences prior plans and preserves exact times across lease and process takeover', async () => {
  const f = await setUp()
  const before = await f.call('state', pcToken)
  const reservation = await f.reserve(macToken)
  const hint = workloadHint(f)
  const changed = await f.call('hint', pcToken, { policy_revision: before.data.policy.revision, hint })
  assert.equal(changed.status, 200)
  assert.equal(changed.data.policy.revision, before.data.policy.revision + 1)
  assert.equal(changed.data.plan, null)
  assert.deepEqual(changed.data.hint, hint)
  assert.equal((await f.arm(macToken, reservation.data.claim.id)).status, 409)
  assert.equal((await f.call('hint', pcToken, { policy_revision: before.data.policy.revision, hint: null })).status, 409)
  f.advance(46)
  assert.equal((await f.call('lease', pcToken, {})).status, 200)
  f.restart()
  const current = await f.call('state', pcToken)
  assert.deepEqual(current.data.hint, hint)
  assert.equal(current.data.lease.device, 'pc')
  const publication = { term: current.data.lease.term, policy_revision: current.data.policy.revision,
    observation_generation: current.data.observation_generation, expires_at: f.now() + 80,
    decision: { advice: 'keep_pace', hint_until: hint.until }, actions: [] }
  assert.equal((await f.call('plan', pcToken, publication)).status, 409)
  publication.expires_at = f.now() + 60
  assert.equal((await f.call('plan', pcToken, { ...publication, decision: { advice: 'keep_pace' } })).status, 409)
  assert.equal((await f.call('plan', pcToken, publication)).status, 200)
  f.advance(74)
  const beforeExpiry = await f.call('state', macToken)
  f.advance(1)
  assert.equal((await f.call('state', macToken, undefined, { 'If-None-Match': beforeExpiry.etag })).status, 200)
  const clear = await f.call('hint', macToken, { policy_revision: current.data.policy.revision, hint: null })
  assert.equal(clear.status, 200)
  assert.equal(clear.data.hint, null)
  assert.equal(clear.data.plan, null)
})

test('shared workload hint accepts paused preview and rejects non-finite, private and contradictory evidence', async () => {
  const f = fixture()
  await addDevice(f, 'mac', macToken, true, false)
  const hint = workloadHint(f)
  for (const invalid of [
    { ...hint, start: '2026-11-31T12:00:00Z' },
    { ...hint, multiplier: 0 },
    { ...hint, multiplier: 1e308, reference_rate: 100, account_rates: { [account]: 100 }, workloads: [] },
    { ...hint, account_rates: { 'private@email.test': 0.1 } },
    { ...hint, ordinary_account_rates: { [account]: 0.15 } },
    { ...hint, workloads: [{ ...hint.workloads[0], eligible_accounts: [other] }] },
    { ...hint, unknown_field: 'private text' }
  ]) {
    assert.equal((await f.call('hint', macToken, { policy_revision: 0, hint: invalid })).status, 400)
  }
  assert.equal((await f.call('hint', operator, { policy_revision: 0, hint })).status, 403)
  const changed = await f.call('hint', macToken, { policy_revision: 0, hint })
  assert.equal(changed.status, 200)
  assert.equal(changed.data.policy.enabled, false)
  assert.deepEqual(changed.data.hint, hint)
})

test('a fresh physical balance can borrow one recent measured rate across devices without extending the evidence lifetime', async () => {
  const f = await setUp()
  f.advance(1)
  const sample = (token, sequence, reset_at, remaining, fields) => f.call('observations', token, {
    sequence, accounts: [{ account, observed_at: f.now(), reset_at, remaining, grants: [],
      windows: { '7d': { remaining, reset_at, ...fields } } }]
  })
  const historical = { rate_source: 'observed', burn_pct_per_second: 0.02, samples: 4,
    ordinary_pct_per_second: 0, forecast_rate_pct_per_second: 0.03, forecast_until: f.now() + 40,
    eligible_accounts: [account] }
  const baseline = await sample(macToken, 2, f.resetAt, 12, historical)
  assert.equal(baseline.status, 200)
  assert.equal(baseline.data.observations[0].windows['7d'].ordinary_pct_per_second, 0)
  f.advance(1)
  const newest = await sample(pcToken, 1, f.resetAt, 10, { rate_source: 'cycle_average', burn_pct_per_second: 1 })
  assert.equal(newest.status, 200)
  assert.equal(newest.data.observations.length, 1)
  const { forecast_rate_pct_per_second, forecast_until, ...measured } = historical
  assert.deepEqual(newest.data.observations[0].windows['7d'], { remaining: 10, reset_at: f.resetAt, ...measured })
  assert.equal((await sample(pcToken, 2, f.resetAt, 10, { forecast_rate_pct_per_second: 0.3 })).status, 400)
  f.advance(39)
  const afterForecast = await f.call('state', pcToken)
  assert.equal(afterForecast.data.observations[0].windows['7d'].forecast_rate_pct_per_second, undefined)
  f.advance(262)
  const afterHistory = await sample(pcToken, 2, f.resetAt, 9, { rate_source: 'cycle_average', burn_pct_per_second: 1 })
  assert.equal(afterHistory.data.observations[0].windows['7d'].burn_pct_per_second, 1)
  f.advance(1)
  assert.equal((await sample(pcToken, 3, f.resetAt + 100, 100, {})).data.observations[0].windows['7d'].ordinary_pct_per_second, undefined)
})

test('coordinator instance response header is present on dressed reads, mutations, and 304s', async () => {
  const f = await setUp()
  const snapshot = await f.call('state', pcToken)
  assert.equal(snapshot.instance, snapshot.data.instance_id)
  const notModified = await f.call('state', pcToken, undefined, { 'If-None-Match': snapshot.etag })
  assert.equal(notModified.status, 304)
  assert.equal(notModified.instance, snapshot.data.instance_id)
  const changed = await f.call('hint', pcToken, { policy_revision: snapshot.data.policy.revision, hint: workloadHint(f) })
  assert.equal(changed.instance, snapshot.data.instance_id)
})

test('a device releasing a reserve cannot clear the other device’s protected reserve', async () => {
  const f = await setUp()
  const sample = (token, sequence, reserve_released) => f.call('observations', token, {
    sequence, accounts: [{ account, observed_at: f.now(), reset_at: f.resetAt, remaining: 4, grants: [],
      windows: { '7d': { remaining: 4, reset_at: f.resetAt, reserve_pct: 5, reserve_released } } }]
  })
  f.advance(1)
  assert.equal((await sample(macToken, 2, false)).status, 200)
  f.advance(1)
  const protectedPlan = await sample(pcToken, 1, true)
  assert.equal(protectedPlan.status, 200)
  assert.equal(protectedPlan.data.observations[0].windows['7d'].reserve_released, false)
  f.advance(1)
  const releasedPlan = await sample(macToken, 3, true)
  assert.equal(releasedPlan.status, 200)
  assert.equal(releasedPlan.data.observations[0].windows['7d'].reserve_released, true)
})

test('new material observation invalidates reserve and arm without changing the physical epoch', async () => {
  const f = await setUp()
  const claim = (await f.reserve(macToken)).data.claim
  f.advance(1)
  const update = await f.call('observations', pcToken, { sequence: 1, accounts: [{
    account, observed_at: f.now(), reset_at: f.resetAt, remaining: 0,
    windows: { '7d': { remaining: 0, reset_at: f.resetAt, rate_source: 'observed', burn_pct_per_second: 0.001 } },
    grants: [grant, other].map(grant => ({ grant, expires_at: 100600 }))
  }] })
  assert.equal(update.status, 200)
  assert.equal((await f.arm(macToken, claim.id)).status, 409)
  assert.equal((await f.reserve(pcToken, other)).status, 409)
})

test('same-epoch fresh independent preflight can arm without publishing an observation', async () => {
  const f = await setUp()
  f.advance(1)
  const update = await f.call('observations', pcToken, { sequence: 1, accounts: [{
    account, observed_at: f.now(), reset_at: f.resetAt, remaining: 1,
    grants: [grant, other].map(grant => ({ grant, expires_at: 100600 }))
  }] })
  assert.equal(update.status, 200)
  const plan = await f.call('plan', macToken, {
    term: update.data.lease.term, policy_revision: update.data.policy.revision,
    observation_generation: update.data.observation_generation, expires_at: f.now() + 60, decision: {},
    actions: [{ account, grant, at: f.now() + 5, reset_at: f.resetAt, expires_at: 100600, pinned: false }]
  })
  const reserved = await f.call('reserve', pcToken, { revision: plan.data.plan.revision, account, grant, request_id: 'request' })
  assert.equal(reserved.status, 200)
  f.advance(1)
  assert.equal((await f.arm(pcToken, reserved.data.claim.id)).status, 200)
})

test('overlapping device observations restrict route attribution and suppress device-local forecasts', async () => {
  const f = fixture()
  const inviteMac = await f.call('enrolment', operator, { device: 'mac', accounts: [account, other] })
  const invitePC = await f.call('enrolment', operator, { device: 'pc', accounts: [account, other] })
  assert.equal((await f.call('enrol', '', { code: inviteMac.data.code, token: macToken })).status, 200)
  assert.equal((await f.call('enrol', '', { code: invitePC.data.code, token: pcToken })).status, 200)
  const reset_at = f.now() + 3600
  const sample = (token, sequence, scope, measurement = {}) => f.call('observations', token, {
    sequence, accounts: [{ account, observed_at: f.now(), reset_at, remaining: 30, grants: [],
      windows: { '7d': { remaining: 30, reset_at, eligible_accounts: scope, ...measurement } } }]
  })
  const measurement = { rate_source: 'observed', burn_pct_per_second: 0.002,
    ordinary_pct_per_second: 0.001, forecast_rate_pct_per_second: 0.004, forecast_until: f.now() + 120 }
  const single = await sample(macToken, 1, [account, other], measurement)
  const singleWindow = single.data.observations[0].windows['7d']
  assert.deepEqual(singleWindow.eligible_accounts, [account, other])
  assert.equal(singleWindow.forecast_rate_pct_per_second, 0.004)
  f.advance(1)
  const idle = await sample(pcToken, 1)
  const idleWindow = idle.data.observations[0].windows['7d']
  assert.deepEqual(idleWindow.eligible_accounts, [account, other])
  assert.equal(idleWindow.forecast_rate_pct_per_second, undefined)
  assert.equal(idleWindow.burn_pct_per_second, 0.002)
  f.advance(1)
  const overlap = await sample(pcToken, 2, [account])
  const overlapWindow = overlap.data.observations[0].windows['7d']
  assert.deepEqual(overlapWindow.eligible_accounts, [account])
  assert.equal(overlapWindow.forecast_rate_pct_per_second, undefined)
  assert.equal(overlapWindow.ordinary_pct_per_second, 0.001)
  assert.equal(overlapWindow.burn_pct_per_second, 0.002)
  f.advance(1)
  const measured = await sample(macToken, 2, undefined, measurement)
  assert.deepEqual(measured.data.observations[0].windows['7d'].eligible_accounts, [account])
  f.advance(1)
  const unknown = await sample(pcToken, 3, [], measurement)
  assert.equal(unknown.data.observations[0].windows['7d'].eligible_accounts, undefined)
  f.advance(1)
  const ambiguous = await sample(macToken, 3, [account, other], measurement)
  assert.deepEqual(ambiguous.data.observations[0].windows['7d'].eligible_accounts, [account])
  f.advance(1)
  const sharedBurn = { rate_source: 'ewma', samples: 8, recent_pct_per_second: 0.002 }
  const idleWithBurn = await sample(pcToken, 4, undefined, { ...sharedBurn, workload_active: false })
  const portable = idleWithBurn.data.observations[0].windows['7d']
  assert.deepEqual(portable.eligible_accounts, [account, other])
  assert.equal(portable.rate_source, 'observed')
  assert.equal(portable.burn_pct_per_second, measurement.burn_pct_per_second)
  assert.equal(portable.recent_pct_per_second, sharedBurn.recent_pct_per_second)
  f.advance(1)
  const mixed = await sample(pcToken, 5, undefined, { ...sharedBurn, workload_active: true })
  assert.deepEqual(mixed.data.observations[0].windows['7d'].eligible_accounts, [account])
  assert.equal((await sample(pcToken, 6, undefined, { workload_active: 'false' })).status, 400)
})

test('arming and definitive rejection invalidate the planner input generation exactly once', async () => {
  const f = await setUp()
  const before = await f.call('state', macToken)
  const claim = (await f.reserve(macToken)).data.claim
  assert.equal((await f.arm(macToken, claim.id)).status, 200)
  const afterArm = await f.call('state', pcToken)
  assert.equal(afterArm.data.observation_generation, before.data.observation_generation + 1)
  assert.equal((await f.call('plan', macToken, {
    term: before.data.lease.term, policy_revision: before.data.policy.revision,
    observation_generation: before.data.observation_generation, expires_at: f.now() + 10, decision: {}, actions: []
  })).status, 409)
  const receipt = { claim_id: claim.id, outcome: 'not_applied' }
  assert.equal((await f.call('complete', macToken, receipt)).status, 200)
  const afterComplete = await f.call('state', pcToken)
  assert.equal(afterComplete.data.observation_generation, afterArm.data.observation_generation + 1)
  assert.equal((await f.call('complete', macToken, receipt)).status, 200)
  assert.equal((await f.call('state', pcToken)).data.observation_generation, afterComplete.data.observation_generation)
})

test('removing a physical account invalidates its hint and removes departed quota from the plan input', async () => {
  const f = await setUp()
  const current = await f.call('state', pcToken)
  assert.equal((await f.call('hint', pcToken, { policy_revision: current.data.policy.revision, hint: workloadHint(f) })).status, 200)
  assert.equal((await f.call('revoke', operator, { device: 'mac' })).status, 200)
  const revoked = await f.call('revoke', operator, { device: 'pc' })
  assert.equal(revoked.status, 200)
  assert.equal(revoked.data.hint, null)
  assert.equal(revoked.data.plan, null)
  assert.deepEqual(revoked.data.accounts, [])
  assert.deepEqual(revoked.data.observations, [])
})

test('revoked physical writer cannot leak forecast metadata and older same-epoch evidence cannot rewind quota', async () => {
  const f = await setUp()
  const sample = (token, sequence, at, balance, fields) => f.call('observations', token, {
    sequence, accounts: [{ account, observed_at: at, reset_at: f.resetAt, remaining: balance, grants: [],
      windows: { '7d': { remaining: balance, reset_at: f.resetAt, ...fields } } }]
  })
  f.advance(2)
  const mac = await sample(macToken, 2, f.now(), 4, {
    rate_source: 'observed', burn_pct_per_second: 0.5, reserve_pct: 5, forecast_rate_pct_per_second: 0.1,
    forecast_until: f.now() + 100
  })
  assert.equal(mac.status, 200)
  const pc = await sample(pcToken, 1, f.now() - 1, 10, {
    rate_source: 'observed', burn_pct_per_second: 0.01, eligible_accounts: [account]
  })
  assert.equal(pc.status, 200)
  assert.equal(pc.data.observations[0].remaining, 4)
  assert.equal(pc.data.observations[0].windows['7d'].forecast_rate_pct_per_second, undefined)
  const revoked = await f.call('revoke', operator, { device: 'mac' })
  const retained = revoked.data.observations[0].windows['7d']
  assert.equal(retained.remaining, 4)
  assert.equal(retained.reserve_pct, undefined)
  assert.equal(retained.burn_pct_per_second, 0.01)
  assert.equal(retained.forecast_rate_pct_per_second, undefined)
})

test('same-second providers preserve one deterministic balance and independent measured current burn', async () => {
  const f = await setUp()
  f.advance(1)
  const sample = (token, sequence, balance, fields) => f.call('observations', token, {
    sequence, accounts: [{ account, observed_at: f.now(), reset_at: f.resetAt, remaining: balance, grants: [],
      windows: { '7d': { remaining: balance, reset_at: f.resetAt, ...fields } } }]
  })
  const mac = await sample(macToken, 2, 20, { rate_source: 'ewma', samples: 8, burn_pct_per_second: 0.1 })
  assert.equal(mac.status, 200)
  const pc = await sample(pcToken, 1, 19, {
    rate_source: 'ewma', samples: 8, burn_pct_per_second: 0.1, recent_pct_per_second: 0.25, eligible_accounts: [account]
  })
  assert.equal(pc.status, 200)
  assert.equal(pc.data.observations[0].remaining, 20)
  assert.equal(pc.data.observations[0].windows['7d'].burn_pct_per_second, 0.1)
  assert.equal(pc.data.observations[0].windows['7d'].recent_pct_per_second, 0.25)
})

test('operator expands a paused roster without retiring devices or enabling execution', async () => {
  const f = fixture()
  await addDevice(f, 'mac', macToken, true, false)
  await addDevice(f, 'pc', pcToken, false, false)
  const before = await f.call('lease', macToken, {})
  const request = { instance_id: before.instance, accounts: [other, account] }
  assert.equal((await f.call('expand', macToken, request)).status, 403)
  assert.equal((await f.call('expand', operator, { ...request, instance_id: 'other' })).status, 409)
  for (const accounts of [[], [other], [account], [account, account], [account, 'invalid']]) {
    assert.equal((await f.call('expand', operator, { ...request, accounts })).status, 400)
  }
  assert.equal((await f.call('state', macToken)).etag, before.etag)
  const expanded = await f.call('expand', operator, request)
  assert.equal(expanded.status, 200)
  assert.deepEqual(expanded.data.accounts, [account, other])
  assert.equal(expanded.data.policy.enabled, false)
  assert.equal(expanded.data.lease, null)
  assert.equal(expanded.data.plan, null)
  assert.ok(expanded.data.devices.every(d => d.roster_mismatch && !d.active))
  f.restart()
  const match = { sequence: 1, accounts: [], roster_status: 'matched' }
  assert.equal((await f.call('observations', macToken, match)).data.roster_mismatch, true)
  assert.equal((await f.call('lease', macToken, {})).data.error, 'account_roster_mismatch')
  assert.equal((await f.call('observations', pcToken, match)).data.roster_mismatch, false)
  assert.equal((await f.call('lease', macToken, {})).status, 200)
})

test('expansion preserves claim ownership and rejects active execution', async () => {
  const f = fixture()
  await addDevice(f, 'mac', macToken)
  const request = { instance_id: f.saved().instance_id, accounts: [account, other] }
  await f.call('policy', operator, { revision: 0, enabled: true })
  assert.equal((await f.call('expand', operator, request)).data.error, 'pause_before_expansion')
  const prior = f.saved()
  prior.policy.enabled = false
  prior.claims.example = { account, state: 'armed' }
  const paused = fixture(prior)
  assert.equal((await paused.call('expand', operator, request)).data.error, 'claim_in_progress')
  assert.deepEqual(paused.saved(), prior)
})
