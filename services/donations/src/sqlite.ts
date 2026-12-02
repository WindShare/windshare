export interface SqlStoragePort {
  exec(query: string, ...bindings: unknown[]): Iterable<Record<string, unknown>>
}

export type Transaction = <T>(closure: () => T) => T

export function firstRow(cursor: Iterable<Record<string, unknown>>): Record<string, unknown> | null {
  for (const row of cursor) {
    return row
  }
  return null
}
