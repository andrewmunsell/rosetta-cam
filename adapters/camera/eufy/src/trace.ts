import { noopLogger, type Logger } from '@mega-yfue/eufy-sdk'
import type { Writable } from 'node:stream'

const sdkStages = ['lookup-channels', 'session-connected', 'media-command',
  'first-video-command', 'first-video-unit', 'first-keyframe'] as const

type Stage = typeof sdkStages[number] | 'wake' | 'warm' | 'cold' | 'inventory-ready' | 'connect-start' |
  'station-ready' | 'live-request' | 'first-packet' | 'battery-budget' | 'stopped' | 'ended' | 'failed'
export type Trace = (stage: Stage) => void

// Epochs are local to one pull. The only ID is Go's ephemeral session
// number. Discard every vendor-supplied value, including SDK durations.
export function startTrace(session: string, output: Writable = process.stdout): Trace {
  const start = performance.now()
  const seen = new Set<Stage>()
  return stage => {
    if (seen.has(stage)) return
    seen.add(stage)
    if (!output.writable || output.writableLength > 16_384) return
    const elapsed = Math.round(performance.now() - start)
    output.write(`RC1 ${session} ${stage} ${elapsed}\n`)
  }
}

// A prepared client receives its trace only when it is handed to a pull.
// No SDK messages, fields, serials, paths or errors pass through.
export class LiveLog {
  mark?: Trace
  readonly logger: Logger = {
    ...noopLogger,
    debug: (message, detail) => {
      if (!this.mark || message !== '[live] start trace' ||
          !detail || typeof detail !== 'object' || !('phase' in detail)) return
      const stage = sdkStages.find(s => s === detail.phase)
      if (stage) this.mark(stage)
    },
  }
}
