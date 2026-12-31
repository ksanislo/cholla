// Pure view logic for the Models page. Names and labels come from hosts, so they are only
// ever rendered as text.
import { contextText, installedText, speedText } from './fleet';
import type { ModelHost, ModelSummary } from './types';

/** "35B" as a number to sort by, 0 if unknown. A mixture such as "8x7B" is the product. */
export function paramCount(params: string | undefined): number {
  const m = String(params ?? '').match(/^(?:(\d+)x|e)?([\d.]+)\s*([kmbt])?/i);
  if (!m) return 0;
  const unit = { k: 1e3, m: 1e6, b: 1e9, t: 1e12 }[(m[3] ?? 'b').toLowerCase()] ?? 1;
  return Number(m[1] ?? 1) * parseFloat(m[2]) * unit || 0;
}

type HostNumber = 'context' | 'slots' | 'read_tps' | 'write_tps';

/** The known values of the hosts, as one or as "least–most". */
export function hostRange(hosts: ModelHost[] | undefined, key: HostNumber, show: (n: number) => string): string {
  const known = (hosts ?? []).map((h) => Number(h[key]) || 0).filter((n) => n > 0);
  if (!known.length) return '';
  const [least, most] = [show(Math.min(...known)), show(Math.max(...known))];
  return least === most ? least : `${least}–${most}`;
}

export const contextRange = (m: ModelSummary): string => hostRange(m.hosts, 'context', contextText);
export const slotRange = (m: ModelSummary): string => hostRange(m.hosts, 'slots', String);

/** "1500 / 42" tokens per second read and written, or "" if no host says. */
export function speedRange(m: ModelSummary): string {
  const read = hostRange(m.hosts, 'read_tps', speedText);
  const write = hostRange(m.hosts, 'write_tps', speedText);
  return read || write ? `${read || '—'} / ${write || '—'}` : '';
}

export function largest(hosts: ModelHost[] | undefined, key: HostNumber): number {
  return Math.max(0, ...(hosts ?? []).map((h) => Number(h[key]) || 0));
}

/** What an endpoint's pill says after its name. */
export function hostState(h: ModelHost | undefined): string {
  if (!h) return '';
  const parts = [h.load_failed || (h.error && h.state === 'installed') ? 'load failed' : h.state, h.paused && h.state !== 'loading' && h.state !== 'offline' ? (h.paused === 'held' ? 'on hold' : h.paused) : ''];
  return parts.filter(Boolean).join(', ');
}

/** What is known about the model on one host, for a tooltip. */
export function hostText(h: ModelHost | undefined): string {
  return h ? installedText({ ...h, model: '' }) : '';
}
