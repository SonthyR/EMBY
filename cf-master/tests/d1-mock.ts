import { DatabaseSync } from 'node:sqlite'
import type { D1Database, D1PreparedStatement, D1Result } from '../src/types.ts'

// Zero-dependency in-memory Cloudflare D1 mock powered by Node 22+ native node:sqlite.
export function createMockD1(): D1Database {
  const sqlite = new DatabaseSync(':memory:')

  function makeStatement(query: string, params: unknown[] = []): D1PreparedStatement {
    return {
      bind(...values: unknown[]) {
        return makeStatement(query, values)
      },
      async first<T = Record<string, unknown>>(colName?: string): Promise<T | null> {
        const stmt = sqlite.prepare(query)
        const row = stmt.get(...(params as never[])) as Record<string, unknown> | undefined
        if (!row) return null
        if (colName) return (row[colName] ?? null) as T
        return row as T
      },
      async all<T = Record<string, unknown>>(): Promise<D1Result<T>> {
        const stmt = sqlite.prepare(query)
        const rows = stmt.all(...(params as never[])) as T[]
        return { results: rows, success: true, meta: {} }
      },
      async run(): Promise<D1Result> {
        const stmt = sqlite.prepare(query)
        const res = stmt.run(...(params as never[]))
        return {
          results: [],
          success: true,
          meta: {
            changes: Number(res.changes || 0),
            last_row_id: Number(res.lastInsertRowid || 0),
          },
        }
      },
    }
  }

  return {
    prepare(query: string) {
      return makeStatement(query)
    },
    async batch<T = Record<string, unknown>>(statements: D1PreparedStatement[]): Promise<D1Result<T>[]> {
      const results: D1Result<T>[] = []
      for (const s of statements) {
        results.push((await s.run()) as D1Result<T>)
      }
      return results
    },
    async exec(query: string) {
      sqlite.exec(query)
      return { count: 1, duration: 0 }
    },
  }
}
