import { DurableObject } from 'cloudflare:workers'
import { createCoordinator } from './coordinator.mjs'

export class Portfolio extends DurableObject {
  constructor(ctx, env) {
    super(ctx, env)
    const sql = ctx.storage.sql
    sql.exec('CREATE TABLE IF NOT EXISTS authority (part INTEGER PRIMARY KEY, value TEXT NOT NULL)')
    this.coordinate = createCoordinator({
      operator: env.CQ_OPERATOR_TOKEN,
      now: () => Math.floor(Date.now() / 1000),
      transact: update => ctx.storage.transactionSync(() => {
        const rows = sql.exec('SELECT value FROM authority ORDER BY part').toArray()
        const previous = rows.length ? JSON.parse(rows.map(row => row.value).join('')) : undefined
        const result = update(previous)
        if (result.state) {
          const value = JSON.stringify(result.state)
          // Keep individual SQLite rows bounded. The complete image commits in
          // a single transaction, including the provider dispatch claim.
          sql.exec('DELETE FROM authority')
          const partSize = 128 * 1024
          for (let offset = 0, part = 0; offset < value.length; part++) {
            let end = Math.min(value.length, offset + partSize)
            const tail = value.charCodeAt(end - 1)
            if (tail >= 0xd800 && tail <= 0xdbff && end < value.length) end++
            sql.exec('INSERT INTO authority (part, value) VALUES (?, ?)', part, value.slice(offset, end))
            offset = end
          }
        }
        return result.response
      })
    })
  }

  fetch(request) {
    return this.coordinate(request)
  }
}

export default {
  fetch(request, env) {
    if (!env.CQ_OPERATOR_TOKEN) {
      return Response.json({ error: 'coordinator_unconfigured' }, { status: 503, headers: { 'Cache-Control': 'no-store' } })
    }
    return env.PORTFOLIO.getByName('private-reset-portfolio').fetch(request)
  }
}
