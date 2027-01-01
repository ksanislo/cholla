import { flushSync, mount, unmount } from 'svelte';
import { describe, it, expect, afterEach, vi } from 'vitest';
import { requests } from '../lib/stores/requests.svelte';
import { endpoints } from '../lib/stores/endpoints.svelte';
import { queue } from '../lib/stores/queue.svelte';
import RequestsPanel from './RequestsPanel.svelte';

let component: ReturnType<typeof mount> | undefined;
afterEach(() => {
  if (component) unmount(component);
  document.body.innerHTML = '';
});

async function show(answer: () => Response) {
  global.fetch = vi.fn(async () => answer());
  component = mount(RequestsPanel, { target: document.body });
  flushSync();
  requests.refresh();
}

const text = (id: string) => document.querySelector(`[data-testid="${id}"]`)?.textContent?.replace(/\s+/g, ' ') ?? '';
const spread = (mean: number) => ({ mean, median: mean, p90: mean, samples: 9 });

describe('RequestsPanel', () => {
  it('shows an error instead of an empty list when the first answer fails', async () => {
    await show(() => new Response('', { status: 503 }));
    await vi.waitFor(() => expect(requests.status).toBe('error'));
    flushSync();
    expect(document.querySelector('.banner.error')).toBeTruthy();
    expect(document.body.textContent).not.toContain('No request has ended');
  });

  it('lists live requests, and models with the shortest turn first', async () => {
    const now = new Date().toISOString();
    const longAgo = new Date(Date.now() - 3_600_000).toISOString(); // for a browser whose clock is wrong
    const client = 'c'.repeat(200);
    const body = {
      since: now, kept: 20, limit: 20000,
      live: [
        { id: '1', started: longAgo, state: 'paused', model: '<b>big</b>', host: 'box', client, attempts: 2, total_s: 3, prompt_tokens: 1200, cached_tokens: 800, output_tokens: 7 },
        { id: '1', started: now, state: 'waiting', attempts: 0, total_s: 1, waits_for: { host: 'box', model: '<i>small</i>', until: new Date(Date.now() + 9.5 * 60_000).toISOString() } },
      ],
      models: [
        { model: 'wordy', host: 'box', count: 9, ends: { answer: 9 }, turn_s: spread(40), output_tokens: spread(3000), write_tps: 100, classes: [] },
        { model: 'silent', host: 'box', count: 1, ends: { error: 1 }, classes: [] },
        { model: 'brief', host: 'box', count: 12, ends: { answer: 8, client_gone: 2, unknown: 2 }, turn_s: spread(12), output_tokens: spread(500), write_tps: 50, classes: [], estimate: { seconds: 11, samples: 8 } },
      ],
      tasks: [{ task: 'coding', count: 4, ends: { answer: 4 }, turn_s: spread(12), classes: [] }],
      recent: [{ id: '0', started: now, ended: now, end: 'token_limit', model: 'brief', host: 'box', attempts: 1, total_s: 12 }],
    };
    await show(() => new Response(JSON.stringify(body), { status: 200, headers: { 'Content-Type': 'application/json' } }));
    await vi.waitFor(() => expect(requests.hasData).toBe(true));
    flushSync();

    expect(text('requests-live')).toContain('2 requests');
    expect(text('requests-live')).toContain('<b>big</b>');
    expect(text('requests-live')).toContain('attempt 2');
    expect(text('requests-live')).toContain('for recent chats with <i>small</i> on box, over in 9m');
    expect(text('requests-live')).toContain('1,200 (800 cached)');
    const order = [...document.querySelectorAll('[data-testid="requests-models"] tbody tr')].map((r) => r.querySelector('strong')?.textContent);
    expect(order).toEqual(['brief', 'wordy', 'silent']);
    expect(text('requests-models')).toContain('2 lost, 2 of unknown end');
    // The padding that keeps headings in line with their cells is on the inside.
    for (const th of document.querySelectorAll('th')) expect(th.querySelector('.sort-btn')?.textContent).toBeTruthy();
    expect(text('requests-live')).toContain('3.0s');
    expect(document.querySelector('.request-party[title^="ccc"]')?.getAttribute('title')).toBe(client);
    // What is not known is last, whatever the order.
    const names = () => [...document.querySelectorAll('[data-testid="requests-models"] tbody tr')].map((r) => r.querySelector('strong')?.textContent);
    const click = (label: string) => {
      const heads = [...document.querySelectorAll<HTMLButtonElement>('[data-testid="requests-models"] th button')];
      heads.find((h) => h.textContent?.startsWith(label))?.click();
      flushSync();
    };
    for (const [label, desc] of [['Write/s', ['wordy', 'brief', 'silent']], ['Tokens per turn', ['wordy', 'brief', 'silent']], ['Estimate', ['brief', 'wordy', 'silent']]] as const) {
      click(label);
      expect(names(), label).toEqual(desc);
      click(label);
      expect(names().at(-1), label).toBe('silent');
    }
    expect(text('requests-tasks')).toContain('coding');
    expect(text('requests-recent')).toContain('token limit');
    expect(text('requests-recent')).toContain('— / — / —');
  });

  it('says how many requests never started, and whose', async () => {
    const since = new Date(Date.now() - 9_000_000).toISOString();
    const queueOf = (extra: object) => ({ enabled: true, clients: [], endpoints: [], ...extra });
    let answer = queueOf({ since, refused: 1200, given_up: 1, clients: [{ name: '<b>agents</b>', refused: 1200, given_up: 1 }, { name: 'voice', refused: 0, given_up: 0 }] });
    global.fetch = vi.fn(async (url: RequestInfo | URL) =>
      new Response(JSON.stringify(String(url).includes('queue') ? answer : { since, kept: 0, limit: 9, live: [], models: [], tasks: [], recent: [] }), { status: 200, headers: { 'Content-Type': 'application/json' } }));
    component = mount(RequestsPanel, { target: document.body });
    requests.refresh();
    queue.refresh();
    await vi.waitFor(() => expect(text('requests-refusals')).toContain('1,200 refused, 1 given up while waiting · <b>agents</b>: 1,200 refused, 1 given up while waiting'));
    expect(text('requests-refusals')).toMatch(/Since 2h.* ago/);
    expect(text('requests-refusals')).not.toContain('voice');

    answer = queueOf({}); // an older version does not count
    queue.refresh();
    await vi.waitFor(() => expect(text('requests-refusals')).toBe(''));
  });

  it('names the only host behind a linked gateway, not the gateway', async () => {
    const now = new Date().toISOString();
    const body = {
      since: now, kept: 1, limit: 9, tasks: [],
      live: [{ id: '1', started: now, state: 'writing', model: 'm', host: 'north', attempts: 1, total_s: 1 }],
      models: [{ model: 'm', host: 'north', count: 1, ends: { answer: 1 }, classes: [] }],
      recent: [{ id: '0', started: now, ended: now, end: 'answer', model: 'm', host: 'gone', attempts: 1, total_s: 1 }],
      endpoints: [{ name: 'north', id: 'p', peer: true, status: 'healthy', hosts: [{ id: 'x', name: 'gpu-1', type: 'saguaro', status: 'healthy' }] }],
    };
    await show(() => new Response(JSON.stringify(body), { status: 200, headers: { 'Content-Type': 'application/json' } }));
    endpoints.refresh();
    await vi.waitFor(() => expect([requests.data?.live[0]?.host, endpoints.data?.endpoints?.length]).toEqual(['north', 1]));
    flushSync();
    for (const id of ['requests-live', 'requests-models']) expect(text(id)).toContain('gpu-1via peer north');
    expect(text('requests-recent')).toContain('gone');
  });
});
