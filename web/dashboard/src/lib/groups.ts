// Pure view logic for the History panel.
import type { GroupName, GroupNames, HistoryGroup, HistoryPoint, RequestHistory, Split } from './types';
import { fmtInt } from './format';
import { guarded, isObj, num, str } from './runtime';
import { endText, list, maybe, secondsText, spread, type Raw } from './requests';

export const GROUP_NAMES: readonly GroupName[] = ['task', 'client', 'rank', 'host', 'model'];

/** What each group is called on the page. The names in the API stay as they are. */
export const HEADINGS: Record<GroupName, string> = { task: 'Task', client: 'Client', rank: 'Rank', host: 'Endpoint', model: 'Model' };

/** Parts of the time in the order in which they pass. The colours are in app.css. */
export const PARTS: readonly (readonly [key: keyof Split, label: string])[] = [
  ['line', 'waiting here'],
  ['queue', 'waiting at the endpoint'],
  ['read', 'reading'],
  ['write', 'writing'],
  ['pause', 'paused'],
  ['unknown', 'not known'],
];

export interface Range {
  label: string;
  hours: number;
  stepHours: number;
}

/** About 60 points each, or one an hour. */
export const RANGES: readonly Range[] = [
  { label: '24 hours', hours: 24, stepHours: 1 },
  { label: '7 days', hours: 7 * 24, stepHours: 3 },
  { label: '30 days', hours: 30 * 24, stepHours: 12 },
];

const HOUR_MS = 3_600_000;

/** The question to the API. It stays the same for an hour, so that the gateway can answer it again cheaply. */
export function historyURL(range: Range, by: readonly GroupName[], where: GroupNames, nowMs: number): string {
  const from = Math.floor(nowMs / HOUR_MS) * HOUR_MS - range.hours * HOUR_MS;
  const params = new URLSearchParams({ from: new Date(from).toISOString().replace('.000', ''), step: `${range.stepHours}h`, by: by.join(',') });
  for (const name of GROUP_NAMES) {
    const value = where[name];
    if (value !== undefined) params.set(name, value);
  }
  return `/internal/stats/history?${params}`;
}

/** The endpoint behind a peer, or nothing while the answer does not say which it was. */
const behindOf = (v: unknown): string | undefined => (typeof v === 'string' && v !== '' ? v : undefined);

const names = (r: Raw): GroupNames => Object.fromEntries(GROUP_NAMES.filter((n) => typeof r[n] === 'string').map((n) => [n, str(r[n])]));
const counts = (v: unknown): Record<string, number> => Object.fromEntries(Object.entries(isObj(v) ? v : {}).map(([k, n]) => [k, num(n)]));
const split = (v: unknown): Split | undefined =>
  isObj(v) ? { line: num(v.line), queue: num(v.queue), read: num(v.read), write: num(v.write), pause: num(v.pause), unknown: num(v.unknown) } : undefined;

export const parseHistory = guarded((raw: unknown): RequestHistory | null => {
  if (!isObj(raw) || !Array.isArray(raw.groups) || !Array.isArray(raw.by)) return null;
  return {
    from: str(raw.from),
    to: str(raw.to),
    since: str(raw.since),
    step_s: num(raw.step_s) || 3600,
    by: GROUP_NAMES.filter((n) => (raw.by as unknown[]).includes(n)),
    groups: list(raw.groups).map((g) => ({
      names: names(g),
      behind: behindOf(g.behind),
      count: num(g.count),
      ends: counts(g.ends),
      refused: counts(g.refused),
      retried: num(g.retried),
      went_ahead: num(g.went_ahead),
      paused: num(g.paused),
      read_may_wait: num(g.read_may_wait),
      turn_s: spread(g.turn_s),
      split: split(g.split),
      uncached_tokens: maybe(g.uncached_tokens),
      output_tokens: maybe(g.output_tokens),
      read_tps: maybe(g.read_tps),
      write_tps: maybe(g.write_tps),
      points: list(g.points).map((p) => ({
        t: str(p.t), count: num(p.count), turns: num(p.turns), lost: num(p.lost), median: num(p.median), p90: num(p.p90), split: split(p.split),
      })),
    })),
    more_groups: num(raw.more_groups),
    changes: list(raw.changes).map((c) => ({
      names: names(c), behind: behindOf(c.behind), kind: str(c.kind), since: str(c.since), text: str(c.text), now_samples: num(c.now_samples), before_samples: num(c.before_samples),
    })),
    on_disk: raw.on_disk === true,
    problem: str(raw.problem),
  };
});

/** What makes a group its own. Two endpoints behind one peer are two groups, so the endpoint counts too. */
export const groupId = (n: GroupNames, behind?: string): string => JSON.stringify([...GROUP_NAMES.map((name) => n[name] ?? null), behind ?? null]);

/** One part of a group's name, for people. */
export function namePart(name: GroupName, value: string): string {
  // Requests that named no task are told apart by the model they did name.
  if (value === '') return name === 'task' ? 'by model name' : name === 'host' ? 'no endpoint' : `no ${name}`;
  return name === 'rank' ? `rank ${value}` : value;
}

export function groupText(n: GroupNames): string {
  return GROUP_NAMES.flatMap((name) => (n[name] === undefined ? [] : [namePart(name, n[name])])).join(' · ') || 'all requests';
}

export const splitTotal = (s: Split): number => PARTS.reduce((sum, [key]) => sum + s[key], 0);

/** Where the time went in words, for those who cannot tell the colours apart. */
export function splitText(s: Split | undefined): string {
  if (!s) return '';
  return PARTS.filter(([key]) => s[key] >= 0.05)
    .map(([key, label]) => `${label} ${secondsText(s[key])}`)
    .join(', ');
}

/** What did not go as it should, or is special about a group. */
export function troubleText(g: HistoryGroup): string[] {
  const refused = Object.entries(g.refused).sort((a, b) => b[1] - a[1]);
  const part = (n: number, words: string) => (n > 0 ? [`${fmtInt(n)} ${words}`] : []);
  return [
    ...part(g.ends.error ?? 0, 'failed'),
    ...part(g.ends.refused ?? 0, 'refused'),
    ...(refused.length ? [`(${refused.map(([code, n]) => `${code} ${fmtInt(n)}`).join(', ')})`] : []),
    ...part(g.ends.client_gone ?? 0, 'left by the client'),
    ...part(g.ends.token_limit ?? 0, `ended at the ${endText('token_limit')}`),
    ...part(g.retried, 'tried again'),
    ...part(g.went_ahead, 'went ahead'),
    ...part(g.paused, 'paused'),
  ];
}

/** One place per step of the whole range; those in which nothing happened stay empty. */
export function slotsOf(h: Pick<RequestHistory, 'from' | 'to' | 'step_s'>, points: HistoryPoint[]): { t: number; point?: HistoryPoint }[] {
  const from = Date.parse(h.from);
  const step = h.step_s * 1000;
  const n = Math.floor((Date.parse(h.to) - from) / step) + 1;
  if (!(n > 0 && n <= 1000)) return []; // also for times that are none
  const at = new Map(points.map((p) => [Math.round((Date.parse(p.t) - from) / step), p]));
  return Array.from({ length: n }, (_, i) => ({ t: from + i * step, point: at.get(i) }));
}

/** A round number that is at least v, for the top of an axis. */
export function niceMax(v: number): number {
  if (!(v > 0)) return 1;
  const unit = 10 ** Math.floor(Math.log10(v));
  return [1, 2, 5, 10].map((n) => n * unit).find((n) => n >= v * 0.999) ?? v;
}

/** An SVG path in a box of width n and height 1, with a gap where value has none. */
export function linePath(values: (number | undefined)[], max: number): string {
  let pen = 'M';
  let path = '';
  values.forEach((v, i) => {
    if (v === undefined) {
      pen = 'M';
      return;
    }
    const y = (1 - Math.min(1, v / max)).toFixed(4);
    // A point alone is drawn as a dash, as a line of no length is not seen.
    const alone = pen === 'M' && values[i + 1] === undefined;
    path += alone ? `M${i + 0.2},${y}L${i + 0.8},${y}` : `${pen}${i + 0.5},${y}`;
    pen = 'L';
  });
  return path;
}
