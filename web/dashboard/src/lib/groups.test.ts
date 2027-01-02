import { describe, it, expect } from 'vitest';
import { groupId, groupText, historyURL, linePath, niceMax, parseHistory, RANGES, slotsOf, splitText, troubleText } from './groups';
import type { HistoryGroup } from './types';

describe('groups', () => {
  it('asks the same for an hour, in full hours', () => {
    const at = Date.parse('2030-01-10T10:59:00Z');
    const url = historyURL(RANGES[1], ['task', 'host'], { host: '', client: 'a&b' }, at);
    expect(url).toBe('/internal/stats/history?from=2030-01-03T10%3A00%3A00Z&step=3h&by=task%2Chost&client=a%26b&host=');
    expect(historyURL(RANGES[1], ['task', 'host'], { host: '', client: 'a&b' }, at - 50 * 60_000)).toBe(url);
  });

  it('asks for no more points than the API lists', () => {
    for (const r of RANGES) expect(r.hours / r.stepHours).toBeLessThan(200);
  });

  it('refuses what is no answer and fills in what is missing', () => {
    expect(parseHistory(null)).toBeNull();
    expect(parseHistory({ groups: [] })).toBeNull();
    const h = parseHistory({ by: ['host', 'colour'], groups: [{ host: 'a', count: 2, points: [{ t: 'x' }, null] }, 7], changes: null });
    expect(h?.by).toEqual(['host']);
    expect(h?.groups).toHaveLength(1);
    expect(h?.groups[0].turn_s).toBeUndefined();
    expect(h?.groups[0].names).toEqual({ host: 'a' });
    expect(h?.changes).toEqual([]);
  });

  it('keeps the endpoint behind a peer, and tells two of them apart', () => {
    const h = parseHistory({ by: ['host'], groups: [{ host: 'north', behind: 'box-a', count: 1 }, { host: 'north', count: 2 }] });
    expect(h?.groups.map((g) => g.behind)).toEqual(['box-a', undefined]);
    expect(groupId({ host: 'north' }, 'box-a')).not.toBe(groupId({ host: 'north' }, 'box-b'));
    expect(groupId({ host: 'north' }, 'box-a')).toBe(groupId({ host: 'north' }, 'box-a'));
    expect(groupId({ host: 'north' })).not.toBe(groupId({ host: 'north' }, ''));
  });

  it('puts points into their steps and leaves the others empty', () => {
    const p = { t: '2030-01-01T06:00:00Z', count: 1, turns: 1, lost: 0, median: 1, p90: 1 };
    const slots = slotsOf({ from: '2030-01-01T00:00:00Z', to: '2030-01-01T10:30:00Z', step_s: 3 * 3600 }, [p]);
    expect(slots.map((s) => !!s.point)).toEqual([false, false, true, false]);
    expect(slotsOf({ from: 'x', to: 'y', step_s: 3600 }, [p])).toEqual([]);
    expect(slotsOf({ from: '1970-01-01T00:00:00Z', to: '2030-01-01T00:00:00Z', step_s: 3600 }, [])).toEqual([]);
  });

  it('draws no line over a gap, and a lone point all the same', () => {
    expect(linePath([1, 2, undefined, 0, undefined], 2)).toBe('M0.5,0.5000L1.5,0.0000M3.2,1.0000L3.8,1.0000');
  });

  it('rounds the top of an axis up', () => {
    expect([0, 0.03, 1, 1.2, 4, 7, 11].map(niceMax)).toEqual([1, 0.05, 1, 2, 5, 10, 20]);
  });

  it('says what is not known, and what went wrong', () => {
    expect(groupText({ task: '', rank: '8', host: '' })).toBe('by model name · rank 8 · no endpoint');
    expect(groupText({})).toBe('all requests');
    expect(splitText({ line: 0.01, queue: 2, read: 1, write: 0, pause: 0, unknown: 3 })).toBe('waiting at the endpoint 2.0s, reading 1.0s, not known 3.0s');
    const g = { ends: { answer: 9, refused: 3 }, refused: { busy: 1, queue_full: 2 }, retried: 0, went_ahead: 1, paused: 0 } as unknown as HistoryGroup;
    expect(troubleText(g)).toEqual(['3 refused', '(queue_full 2, busy 1)', '1 went ahead']);
  });
});
