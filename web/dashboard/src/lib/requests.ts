// Pure view logic for the Requests panel. A number that the API leaves out is not known,
// which is shown as a dash and never as 0.
import type { EndedRequest, LiveRequest, QueueStats, RequestMeasures, RequestStats, RequestSummary, Spread } from './types';
import { fmtDuration, fmtInt } from './format';
import { guarded, isObj, num, str } from './runtime';

export type Raw = Record<string, unknown>;

export const list = (v: unknown): Raw[] => (Array.isArray(v) ? v.filter(isObj) : []);
export const maybe = (v: unknown): number | undefined => (typeof v === 'number' && Number.isFinite(v) ? v : undefined);
export const spread = (v: unknown): Spread | undefined =>
  isObj(v) ? { mean: num(v.mean), median: num(v.median), p90: num(v.p90), samples: num(v.samples) } : undefined;

const common = (r: Raw) => ({
  id: str(r.id),
  started: str(r.started),
  model: str(r.model),
  host: str(r.host),
  behind: str(r.behind),
  client: str(r.client),
  task: str(r.task),
  attempts: num(r.attempts),
  total_s: num(r.total_s),
  wait_s: maybe(r.wait_s),
  write_tps: maybe(r.write_tps),
  prompt_tokens: maybe(r.prompt_tokens),
  cached_tokens: maybe(r.cached_tokens),
  output_tokens: maybe(r.output_tokens),
});

const live = (r: Raw): LiveRequest => ({
  ...common(r),
  state: str(r.state),
  waits_for: isObj(r.waits_for) ? { host: str(r.waits_for.host), model: str(r.waits_for.model), until: str(r.waits_for.until) } : undefined,
});

const ended = (r: Raw): EndedRequest => ({
  ...common(r),
  ended: str(r.ended),
  end: str(r.end),
  read_s: maybe(r.read_s),
  write_s: maybe(r.write_s),
  paused_s: maybe(r.paused_s),
  thinking_tokens: maybe(r.thinking_tokens),
  read_may_wait: r.read_may_wait === true,
  write_may_pause: r.write_may_pause === true,
});

const measures = (r: Raw): RequestMeasures => ({
  count: num(r.count),
  ends: Object.fromEntries(Object.entries(isObj(r.ends) ? r.ends : {}).map(([end, n]) => [end, num(n)])),
  turn_s: spread(r.turn_s),
  wait_s: spread(r.wait_s),
  output_tokens: spread(r.output_tokens),
  uncached_tokens: spread(r.uncached_tokens),
  read_tps: maybe(r.read_tps),
  write_tps: maybe(r.write_tps),
});

const summary = (r: Raw): RequestSummary => ({
  ...measures(r),
  model: str(r.model),
  host: str(r.host),
  behind: str(r.behind),
  task: str(r.task),
  classes: list(r.classes).map((c) => ({ ...measures(c), class: str(c.class) })),
  turns_per_chat: spread(r.turns_per_chat),
  chat_s: spread(r.chat_s),
  estimate: isObj(r.estimate) ? { seconds: maybe(r.estimate.seconds), samples: num(r.estimate.samples) } : undefined,
});

export const parseRequests = guarded((raw: unknown): RequestStats | null => {
  if (!isObj(raw) || !Array.isArray(raw.live) || !Array.isArray(raw.models)) return null;
  return {
    since: str(raw.since),
    kept: num(raw.kept),
    limit: num(raw.limit),
    live: list(raw.live).map(live),
    models: list(raw.models).map(summary),
    tasks: list(raw.tasks).map(summary),
    recent: list(raw.recent).map(ended),
  };
});

export const DASH = '—';

/**
 * The host cell in one line, for its tooltip: the machine that answered, and the link it was
 * behind. A link never stands in the place of a host, so a link whose machine is not known yet
 * is only the note; an own host is the machine itself.
 */
export const hostText = (link: string, behind: string, linked = false): string =>
  behind ? `${behind} via peer ${link}` : linked && link ? `via peer ${link}` : link;

/** How the host column sorts: by the machine shown, and the link only between two of the same name. */
export const hostSortKey = (link: string, behind: string): string => (behind ? `${behind}\u0000${link}` : link);

/** Seconds, with a decimal while it matters. */
export function secondsText(s: number | undefined): string {
  if (s === undefined) return DASH;
  if (s < 60) return `${s < 10 ? s.toFixed(1) : Math.round(s)}s`;
  if (s < 3600) return `${Math.floor(s / 60)}m ${Math.floor(s % 60)}s`;
  return fmtDuration(s * 1000);
}

export const countText = (n: number | undefined): string => (n === undefined ? DASH : fmtInt(Math.round(n)));

export const speedText = (n: number | undefined): string => (n === undefined ? DASH : n < 10 ? n.toFixed(1) : fmtInt(Math.round(n)));

/** The prompt, with the part that the host had already read. */
export function promptText(r: { prompt_tokens?: number; cached_tokens?: number }): string {
  if (r.prompt_tokens === undefined) return DASH;
  return fmtInt(r.prompt_tokens) + (r.cached_tokens === undefined ? '' : ` (${fmtInt(r.cached_tokens)} cached)`);
}

/**
 * Where the time went. Reading that the host did not measure may include waiting there, and
 * writing may include pauses.
 */
export function timesText(r: Pick<EndedRequest, 'wait_s' | 'read_s' | 'write_s' | 'read_may_wait' | 'write_may_pause'>): string {
  const upTo = (limit: boolean, s?: number) => (limit && s !== undefined ? '≤ ' : '') + secondsText(s);
  return [secondsText(r.wait_s), upTo(r.read_may_wait, r.read_s), upTo(r.write_may_pause, r.write_s)].join(' / ');
}

/** What the marks in timesText mean, or undefined if there are none. */
export function timesTitle(r: Pick<EndedRequest, 'read_may_wait' | 'write_may_pause'>): string | undefined {
  const notes = [
    r.read_may_wait ? 'At most this long for reading: the endpoint does not say how long the request waited there' : '',
    r.write_may_pause ? 'At most this long for writing: the endpoint does not say how long the answer was paused' : '',
  ].filter(Boolean);
  return notes.length ? notes.join('. ') : undefined;
}

const END_NAMES: Record<string, string> = {
  answer: 'answer',
  tool_call: 'tool call',
  token_limit: 'token limit',
  error: 'error',
  refused: 'refused',
  client_gone: 'client gone',
  unknown: 'of unknown end',
};

export const endText = (end: string): string => END_NAMES[end] ?? end;

/** How the requests of a group ended, the most frequent first. */
export function endsText(ends: Record<string, number>): string {
  return Object.entries(ends)
    .sort((a, b) => b[1] - a[1] || a[0].localeCompare(b[0]))
    .map(([end, n]) => `${fmtInt(n)} ${endText(end)}`)
    .join(', ');
}

/** Those that no time or speed is worked out from: failed or given up, and of unknown end. */
export function leftOutText(ends: Record<string, number>): string {
  const lost = (ends.error ?? 0) + (ends.client_gone ?? 0);
  return [lost && `${fmtInt(lost)} lost`, ends.unknown && `${fmtInt(ends.unknown)} of unknown end`].filter(Boolean).join(', ');
}

/** A line per class of prompts, for a tooltip. */
export function classesText(classes: RequestSummary['classes']): string {
  return classes
    .map((c) => `${c.class === 'unknown' ? 'unknown part' : c.class} to read: ${fmtInt(c.count)}, turn ${secondsText(c.turn_s?.mean)}, read ${speedText(c.read_tps)}/s, write ${speedText(c.write_tps)}/s`)
    .join('\n');
}

/** "3 refused, 1 given up while waiting", or "" for none. */
export function notStartedText(n: { refused: number; given_up: number }): string {
  return [n.refused > 0 && `${fmtInt(n.refused)} refused`, n.given_up > 0 && `${fmtInt(n.given_up)} given up while waiting`].filter(Boolean).join(', ');
}

/** The same for each client that has any. */
export const notStartedByClient = (queue: QueueStats): string[] =>
  queue.clients.filter((c) => c.name && notStartedText(c)).map((c) => `${c.name}: ${notStartedText(c)}`);
