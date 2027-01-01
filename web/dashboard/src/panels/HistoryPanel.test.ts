import { flushSync, mount, unmount } from 'svelte';
import { describe, it, expect, afterEach, beforeEach, vi } from 'vitest';
import { groups, question } from '../lib/stores/groups.svelte';
import { RANGES } from '../lib/groups';
import HistoryPanel from './HistoryPanel.svelte';

let component: ReturnType<typeof mount> | undefined;
beforeEach(() => {
  question.range = RANGES[0];
  question.by = ['task', 'host'];
  question.where = {};
});
afterEach(() => {
  if (component) unmount(component);
  component = undefined;
  document.body.innerHTML = '';
});

const hour = 3_600_000;
const from = new Date(Math.floor(Date.now() / hour) * hour - 24 * hour);
const split = { line: 0, queue: 1, read: 2, write: 3, pause: 0, unknown: 0 };
const spread = { mean: 6, median: 5, p90: 9, samples: 4 };
const group = (host: string, count: number) => ({
  task: 'voice', host, count, ends: { answer: count - 1, refused: 1 }, refused: { busy: 1 }, retried: 0, went_ahead: 0, paused: 0, read_may_wait: 0, turn_s: spread, split,
  points: [{ t: from.toISOString(), count, turns: count - 1, lost: 1, median: 5, p90: 9, split }],
});
const body = (more = {}) => ({
  from: from.toISOString(), to: new Date().toISOString(), since: from.toISOString(), step_s: 3600, by: ['task', 'host'], on_disk: true, more_groups: 0,
  groups: [group('<b>a</b>', 9), group('b', 3)],
  changes: [{ task: 'voice', host: 'b', kind: 'slower', since: from.toISOString(), text: 'p90 2.1 s, before 0.9 s, mostly reading', now_samples: 30, before_samples: 300 }],
  ...more,
});

async function show(answer: unknown, status = 200) {
  global.fetch = vi.fn(async () => new Response(JSON.stringify(answer), { status }));
  component = mount(HistoryPanel, { target: document.body });
  flushSync();
  const before = groups.lastUpdated;
  await new Promise((done) => setTimeout(done, 5)); // the store outlives a test, so wait for a later answer
  groups.refresh();
  await vi.waitFor(() => {
    expect(groups.status).toBe(status === 200 ? 'ok' : 'error');
    if (status === 200) expect(groups.lastUpdated).not.toEqual(before);
  });
  flushSync();
}

const text = (id: string) => document.querySelector(`[data-testid="${id}"]`)?.textContent?.replace(/\s+/g, ' ') ?? '';
const button = (label: string) => [...document.querySelectorAll('button')].find((b) => b.textContent?.trim() === label || b.ariaLabel === label) as HTMLButtonElement;
const asked = () => new URL(String((global.fetch as ReturnType<typeof vi.fn>).mock.calls.at(-1)?.[0]), 'http://x').searchParams;
const charts = () => [...document.querySelectorAll('[data-testid="history-chart"] h4')].map((h) => h.textContent);

describe('HistoryPanel', () => {
  it('shows an error when nothing can be had', async () => {
    await show({}, 503);
    expect(document.querySelector('.banner.error')).toBeTruthy();
  });

  it('names changes, groups and where the time went', async () => {
    await show(body());
    expect(text('history-changes')).toContain('voice · b: p90 2.1 s, before 0.9 s, mostly reading, since');
    expect(text('history-groups')).toContain('waiting at the host 1.0s, reading 2.0s, writing 3.0s');
    expect(text('history-groups')).toContain('1 refused (busy 1)');
    expect(text('history-groups')).not.toContain('lost at a restart');
    expect(document.querySelector('td b')).toBeNull();
    expect(charts()).toEqual(['voice · <b>a</b>']);
  });

  it('charts several groups on one scale, and never none', async () => {
    await show(body());
    button('Chart of voice · b').click();
    flushSync();
    expect(charts()).toEqual(['voice · <b>a</b>', 'voice · b']);
    button('Chart of voice · <b>a</b>').click();
    flushSync();
    expect(charts()).toEqual(['voice · b']);
    button('Chart of voice · b').click();
    flushSync();
    expect(charts()).toHaveLength(1);
  });

  it('reads a point in time with the keys', async () => {
    await show(body());
    const slider = document.querySelector('[role="slider"]') as HTMLElement;
    expect(slider.getAttribute('aria-valuetext')).toContain('no requests');
    slider.dispatchEvent(new KeyboardEvent('keydown', { key: 'Home', bubbles: true }));
    flushSync();
    expect(slider.getAttribute('aria-valuetext')).toContain('9 requests, 1 failed or refused. Median 5.0s, 90% below 9.0s. Mean: waiting at the host 1.0s');
  });

  it('asks again for another time, other groups and only one of them', async () => {
    await show(body());
    button('7 days').click();
    expect(asked().get('step')).toBe('3h');
    button('rank').click();
    expect(asked().get('by')).toBe('task,rank,host');
    for (const name of ['rank', 'task', 'host']) button(name).click();
    expect(asked().get('by')).toBe('host');
    button('b').click();
    expect(asked().get('host')).toBe('b');
    flushSync();
    button('only b ✕').click();
    expect(asked().has('host')).toBe(false);
  });

  it('says when nothing is kept', async () => {
    await show(body({ on_disk: false, problem: 'the disk is full', groups: [], changes: [] }));
    expect(text('history-problem')).toContain('the disk is full');
    expect(document.body.textContent).toContain('No request has ended in this time');
  });
});
