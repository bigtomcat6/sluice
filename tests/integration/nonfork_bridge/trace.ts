/** Ordered, secret-free observations for the run summary. */
export type TraceEvent = Readonly<{
  seq: number
  at: number
  phase: string
  [key: string]: unknown
}>

export class Trace {
  readonly events: TraceEvent[] = []

  record(phase: string, data: Readonly<Record<string, unknown>> = {}): TraceEvent {
    const event = { seq: this.events.length, at: Date.now(), phase, ...data }
    this.events.push(event)
    return event
  }

  filter(phase: string): TraceEvent[] {
    return this.events.filter((event) => event.phase === phase)
  }
}
