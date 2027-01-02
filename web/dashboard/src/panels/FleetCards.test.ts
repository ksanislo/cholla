import { flushSync, mount, unmount } from 'svelte';
import { afterEach, describe, expect, it, vi } from 'vitest';
import FleetCards from './FleetCards.svelte';
import Header from '../layout/Header.svelte';
import { endpoints } from '../lib/stores/endpoints.svelte';
import { queue } from '../lib/stores/queue.svelte';
import { settings } from '../lib/stores/settings.svelte';

const mounted: ReturnType<typeof mount>[] = [];
afterEach(() => {
  mounted.splice(0).forEach((c) => unmount(c));
  document.body.innerHTML = '';
});

const EVIL = '<img src=x onerror=alert(1)>';
const base = { id: 'a', name: 'host-a', type: 'saguaro', status: 'healthy', success_rate: 'N/A', url: 'http://host-a' };

async function show(endpointBody: unknown, queueBody: unknown, settingsBody: unknown) {
  global.fetch = vi.fn(async (url: RequestInfo | URL) => {
    const u = String(url);
    const body = u.includes('queue') ? queueBody : u.includes('settings') ? settingsBody : endpointBody;
    return { status: 200, ok: true, headers: { get: () => null }, json: async () => body };
  }) as never;
  mounted.push(mount(Header, { target: document.body }), mount(FleetCards, { target: document.body }));
  const before = [endpoints, queue, settings].map((s) => s.lastUpdated);
  await new Promise((r) => setTimeout(r, 5));
  [endpoints, queue, settings].forEach((s) => s.refresh());
  await vi.waitFor(() => [endpoints, queue, settings].forEach((s, i) => expect(s.lastUpdated).not.toBe(before[i])));
  flushSync();
}
const part = (id: string) => document.querySelector(`[data-testid="fleet-${id}"]`);

describe('FleetCards', () => {
  it('shows hosts, clients, ranking and links, all of it as text', async () => {
    await show(
      {
        endpoints: [
          { ...base, paused: 'held', holds: [{ note: EVIL, path: '/run/a.hold', since: new Date(Date.now() - 3.5 * 3600e3).toISOString() }], loaded_models: [{ model: `Big-${EVIL}`, in_use: true, downgradable: false }] },
          { ...base, id: 'b', name: 'host-b', paused: 'switching', coming_model: 'Mid', loaded_models: [], host: { error: { message: EVIL, at: new Date(Date.now() - 150e3).toISOString() }, load: { share: 0.35 }, blocked: { reason: `room for ${EVIL}` }, hardware: { cards: [{ name: EVIL, vram_total: 17179869184, vram_used: 8589934592, vram_other: 1073741824 }], ram_total: 68719476736, ram_available: 34359738368 } }, installed_models: [{ model: EVIL, load_failed: true }, { model: 'Small', context: 262144, slots: 4, images: false, load_s: 60.4 }] },
        ],
        model_ranking: { loaded_at: new Date().toISOString(), file: 'r', error: `line 3: ${EVIL}`, ranking: [['Big'], [EVIL]], tasks: { coding: 'Big', [EVIL]: EVIL } },
      },
      {
        enabled: true, max_wait: '10m0s', waiting: 2, longest_wait_ms: 65000,
        clients: [{ name: 'agents', running: 2, waiting: 2, max_concurrent: 6, longest_wait_ms: 65000, endpoints: { 'host-a': { running: 2, max_concurrent: 3 } } }],
        endpoints: [{ name: 'host-a', running: 2, others: 1, max_active: 4, reserved_slots: 1 }],
      },
      { title: EVIL, links: [{ name: EVIL, url: 'https://a.example', endpoint: 'host-a' }, { name: 'Docs', url: 'https://docs.example' }, { name: 'bad', url: 'javascript:alert(1)' }] }
    );
    const hosts = part('hosts')!.textContent!.replace(/\s+/g, ' ');
    for (const want of [`paused from here, gets no new requests from this Cholla ${EVIL} · since 3h ago`, 'unranked', 'in use', '3 / 4 places busy', '1 from elsewhere', '1 reserved', 'switching Mid (35%)', `room for ${EVIL}`, `last load failed 2m ago: ${EVIL}`, `cards 8.00 GB of 16.00 GB, 1.00 GB by others · memory 32.00 GB of 64.00 GB`, 'no model loaded']) {
      expect(hosts).toContain(want);
    }
    expect(hosts).not.toContain('can load');
    const clients = part('clients')!.textContent!.replace(/\s+/g, ' ');
    for (const want of ['2 waiting, longest 1m', 'up to 10m', '2 / 6 running', 'host-a: 2 / 3']) expect(clients).toContain(want);
    expect(part('ranking')!.textContent).toContain('last good one stays in force: line 3');
    expect(part('ranking')!.querySelector('.pill')!.textContent).toBe('coding');

    expect(document.querySelector('h1')!.textContent).toBe(EVIL);
    expect(document.querySelector('img[onerror]')).toBeNull();
    const anchors = [...document.querySelectorAll<HTMLAnchorElement>('a.site-link')];
    expect(anchors.map((a) => a.getAttribute('href'))).toEqual(['https://docs.example', 'https://a.example']);
    expect(anchors.every((a) => a.rel.includes('noopener'))).toBe(true);
  });

  it('names the class of a host on its card', async () => {
    const other = { enabled: false, clients: [], endpoints: [] };
    await show(
      {
        endpoints: [
          { ...base, id: 'first', name: 'host-first', load_class: 'all-first', loaded_models: [] },
          { ...base, id: 'front', name: 'host-front', load_class: 'front-loaded', loaded_models: [] },
          { ...base, id: 'normal', name: 'host-normal', load_class: 'normal', loaded_models: [] },
          { ...base, id: 'rear', name: 'host-rear', load_class: 'rear-loaded', loaded_models: [] },
          { ...base, id: 'last', name: 'host-last', load_class: 'all-last', loaded_models: [] },
        ],
      },
      other,
      {}
    );
    const lines = [...part('hosts')!.querySelectorAll('article')].map((c) => c.textContent!.replace(/\s+/g, ' '));
    expect(lines[0]).toContain('gets every new chat while it has a place');
    expect(lines[1]).toContain('gets new chats before the normal ones, one place at a time');
    expect(lines[2]).not.toContain('gets every new chat');
    expect(lines[2]).not.toContain('before the normal ones');
    expect(lines[2]).not.toContain('once the hosts before it are');
    expect(lines[2]).not.toContain('only when every other host is full');
    expect(lines[3]).toContain('gets new chats once the hosts before it are half full');
    expect(lines[4]).toContain('gets a new chat only when every other host is full');
  });

  it('shows what each host did over the last minutes, where the can-load line was', async () => {
    const other = { enabled: false, clients: [], endpoints: [] };
    const recent = { window_s: 300, turns: 12, turns_per_min: 2.4, read_tps: 48.2, write_tps: 12, total_write_tps: 30 };
    await show({ endpoints: [{ ...base, recent, installed_models: [{ model: 'Small' }] }] }, other, {});
    const line = part('hosts')!.querySelector('[data-testid="card-recent"]')!;
    expect(line.textContent!.replace(/\s+/g, ' ')).toBe('48 read tok/s · 12 write tok/s · 2.4 turns/min');
    expect(line.getAttribute('title')).toBe('over the last 5 min · wrote 30 tok/s in all, running answers included');
    expect(part('hosts')!.textContent).not.toContain('can load');
  });

  it('shows two Saguaros of one machine behind one link as two hosts, each with its own numbers', async () => {
    const other = { enabled: false, clients: [], endpoints: [] };
    const behind = (name: string, read: number) => ({ id: name, name, type: 'saguaro', status: 'healthy', loaded_models: [{ model: 'Big', in_use: true }], recent: { window_s: 300, turns: 3, turns_per_min: 0.6, read_tps: read } });
    const site = { ...base, id: 'p', name: 'box', peer: true, type: 'openai-compatible', hosts: [behind('box-1', 120), behind('box-2', 90)] };
    await show({ endpoints: [site] }, other, {});
    const rows = [...part('hosts')!.querySelectorAll('article')].map((c) => [c.getAttribute('aria-label'), c.querySelector('[data-testid="card-recent"]')!.textContent!.replace(/\s+/g, ' ')]);
    expect(rows).toEqual([['box-1 (via peer box)', '120 read tok/s · 0.6 turns/min'], ['box-2 (via peer box)', '90 read tok/s · 0.6 turns/min']]);
  });

  it('says when the window holds nothing, and dims the last known speeds with their age', async () => {
    const other = { enabled: false, clients: [], endpoints: [] };
    const at = new Date(Date.now() - 2 * 3600e3 - 300e3).toISOString();
    await show({ endpoints: [{ ...base, recent: { window_s: 300, turns: 0, turns_per_min: 0, last: { read_tps: 48, write_tps: null, at } } }] }, other, {});
    const line = part('hosts')!.querySelector('[data-testid="card-recent"]')!;
    expect(line.textContent!.replace(/\s+/g, ' ')).toBe('no turns in the last 5 min · last 48 tok/s read, 2h ago');
  });

  it('shows the numbers of a host behind a gateway, and none for the gateway itself', async () => {
    const other = { enabled: false, clients: [], endpoints: [] };
    const recent = { window_s: 300, turns: 3, turns_per_min: 0.6, read_tps: 120 };
    const gpu = { id: 'x', name: 'gpu', type: 'saguaro', status: 'healthy', loaded_models: [{ model: 'Big', in_use: true }], recent };
    const site = { ...base, id: 'p', name: 'site', peer: true, type: 'openai-compatible', hosts: [gpu], recent };
    await show({ endpoints: [site] }, other, {});
    const gateway = part('peers')!.querySelector('article')!;
    expect(gateway.querySelector('[data-testid="card-recent"]')).toBeNull();
    const line = part('hosts')!.querySelector('[data-testid="card-recent"]')!;
    expect(line.textContent!.replace(/\s+/g, ' ')).toBe('120 read tok/s · 0.6 turns/min');
    expect(line.getAttribute('title')).toBe('over the last 5 min');
  });

  it('says what is wrong with the config file, and nothing if it is fine', async () => {
    const other = { enabled: false, clients: [], endpoints: [] };
    const config = { loaded_at: new Date(Date.now() - 150e3).toISOString(), file: 'c' };
    await show({ endpoints: [base], config: { ...config, error: `client "a": ${EVIL}`, needs_restart: ['server.port', EVIL] } }, other, {});
    const text = part('config')!.textContent!.replace(/\s+/g, ' ');
    expect(text).toContain(`the clients and endpoints read 2m ago stay in force: client "a": ${EVIL}`);
    expect(text).toContain(`only used after a restart: server.port, ${EVIL}`);
    expect(document.querySelector('img[onerror]')).toBeNull();

    await show({ endpoints: [base], config }, other, {});
    expect(part('config')).toBeNull();
  });

  it('says what answers unknown model names, if anything does', async () => {
    const other = { enabled: false, clients: [], endpoints: [] };
    await show({ endpoints: [base], unknown_names: { answered_by: EVIL, unavailable: true } }, other, {});
    expect(part('default')!.textContent!.replace(/\s+/g, ' ')).toContain(`are answered by ${EVIL}, which no endpoint has at the moment`);
    expect(document.querySelector('img[onerror]')).toBeNull();

    await show({ endpoints: [base], unknown_names: { answered_by: 'chat' } }, other, {});
    expect(part('default')!.textContent).not.toContain('no host');
    await show({ endpoints: [base], unknown_names: {} }, other, {});
    expect(part('default')).toBeNull();
  });

  it('says when a host goes back to the default model', async () => {
    const other = { enabled: false, clients: [], endpoints: [] };
    const at = (ms: number) => ({ ...base, loaded_models: [{ model: 'Big', in_use: false, downgradable: false, goes_back_to: EVIL, goes_back_at: new Date(ms).toISOString() }] });
    const text = () => part('hosts')!.textContent!.replace(/\s+/g, ' ');
    const soon = new Date(2099, 0, 5, 14, 30).getTime();
    await show({ endpoints: [at(soon)] }, other, {});
    expect(text()).toContain(`goes back to ${EVIL} at 14:30`);
    await show({ endpoints: [at(Date.now() - 5000)] }, other, {});
    expect(text()).toContain(`goes back to ${EVIL} once nobody uses it`);
    expect(document.querySelector('img[onerror]')).toBeNull();
  });

  it('shows versions, and warns of linked gateways from another release', async () => {
    const peer = { ...base, id: 'p', peer: true, type: 'openai-compatible' };
    await show(
      {
        endpoints: [
          { ...base, host: { program: 'Saguaro', version: '1.4.5' } },
          { ...peer, name: 'site-b', host: { program: 'Cholla', version: `0.8.1${EVIL}`, version_differs: true } },
          { ...peer, id: 'q', name: 'site-c', host: { program: 'Cholla', version: '0.9.2' } },
          { ...peer, id: 'r', name: 'site-d' },
        ],
      },
      { enabled: false, clients: [], endpoints: [], waiting: 0 }, { links: [] }
    );
    const cards = [...document.querySelectorAll('article')].map((c) => c.textContent!.replace(/\s+/g, ' '));
    expect(cards[0]).toContain('Saguaro 1.4.5');
    expect(cards[1]).toContain(`Cholla 0.8.1${EVIL}`);
    expect(cards[3]).not.toContain('Cholla');
    const warning = document.querySelector('[data-testid="version-warning"]')!.textContent;
    expect(warning).toContain(`site-b has 0.8.1${EVIL}`);
    expect(warning).not.toContain('site-c');
    expect(document.querySelector('img[onerror]')).toBeNull();
  });

  it('shows hosts behind a linked gateway like own ones, with a marker', async () => {
    const gpu = {
      id: 'x', name: 'gpu', type: 'saguaro', status: 'healthy', places: { running: 1, others: 1, max_active: 4 }, share: { places: 3, in_use: 1 },
      loaded_models: [{ model: `Big-${EVIL}`, in_use: true }], installed_models: [{ model: 'Small' }],
      host: { program: 'Saguaro', version: '1.4.5', error: { message: EVIL }, hardware: { ram_total: 68719476736, ram_available: 34359738368 } },
    };
    const site = { ...base, id: 'p', name: `site-${EVIL}`, peer: true, type: 'openai-compatible', paused: 'held', join_at_percent: 50, holds: [{ path: '/run/x.hold', note: `tests ${EVIL}` }], host: { program: 'Cholla', version: '0.11.0' } };
    await show(
      {
        endpoints: [
          { ...base, name: 'gpu', host: { version: '1' } },
          { ...site, hosts: [gpu, { id: 'y', name: 'other', type: 'ollama', status: 'offline', paused: 'loading', coming_model: 'Mid' }] },
        ],
        model_ranking: { loaded_at: '', file: 'r', ranking: [[`Big-${EVIL}`]] },
      },
      { enabled: true, waiting: 0, clients: [], endpoints: [{ name: site.name, running: 1, others: 0, max_active: 3 }] },
      { links: [{ name: 'Its page', url: 'https://x.example', endpoint: `${site.name}/gpu` }] }
    );
    const cards = [...part('hosts')!.querySelectorAll('article')];
    const texts = cards.map((c) => c.textContent!.replace(/\s+/g, ' '));
    const gateways = [...part('peers')!.querySelectorAll('article')];
    expect(gateways.map((c) => c.getAttribute('aria-label'))).toEqual([site.name]);
    expect(cards.map((c) => c.getAttribute('aria-label'))).toEqual(['gpu', `gpu (via peer ${site.name})`, `other (via peer ${site.name})`]);
    expect(gateways[0].textContent!.replace(/\s+/g, ' ').trim()).toBe(`${site.name} ●healthy paused from here its hosts: gpu, other Cholla 0.11.0`);
    for (const text of texts.slice(1)) {
      for (const want of ['paused from here, gets no new requests from this Cholla', `tests ${EVIL}`, 'you may use 3, 1 in use, shared by 2 endpoints', 'gets new chats once the endpoints before it are 50% full']) expect(text).toContain(want);
    }
    for (const want of [`via peer ${site.name}`, '2 / 4 places busy', '1 / 3 in use of the places allowed here', `Big-${EVIL}`, 'level 1 of 1 · in use', `last load failed: ${EVIL}`, 'memory 32.00 GB of 64.00 GB', 'Saguaro 1.4.5']) expect(texts[1]).toContain(want);
    expect(texts[1]).not.toContain('can load');
    expect(texts[0]).not.toContain('via');
    for (const text of [texts[0], texts[2]]) expect(text).not.toContain('places allowed here');
    expect(texts[2]).toContain('loading Mid');
    expect(cards[1].querySelector('a')!.getAttribute('href')).toBe('https://x.example');
    expect(part('ranking')!.textContent).toContain(`loaded on gpu (via peer ${site.name})`);
    expect(document.querySelector('img[onerror]')).toBeNull();
  });

  it('tells a hold from here from what the host says and from a hold of a linked gateway', async () => {
    const north = { ...base, id: 'p', name: 'north', peer: true, type: 'openai-compatible', hosts: [{ id: 'x', name: 'far', type: 'saguaro', status: 'healthy', paused: 'held' }] };
    const holds = [{ path: '/run/a.hold', note: 'a test' }];
    await show(
      {
        endpoints: [
          { ...base, name: 'busy', paused: 'held', host_paused: 'blocked', holds, host: { blocked: { reason: 'cards held' } } },
          { ...base, id: 'b', name: 'idle', paused: 'held', holds },
          { ...base, id: 'c', name: 'full', paused: 'blocked', host: { blocked: { reason: 'cards held' } } },
          north,
        ],
      },
      { enabled: false, clients: [], endpoints: [], waiting: 0 }, { links: [] }
    );
    const pauses = [...part('hosts')!.querySelectorAll('article')].map((c) => [...c.querySelectorAll('.card-pause')].map((p) => p.textContent!.replace(/\s+/g, ' ').trim()));
    const here = 'paused from here, gets no new requests from this Cholla a test';
    const itself = 'blocked, takes no new requests cards held';
    expect(pauses).toEqual([[here, itself], [here], [itself], ['paused by peer north, which sends it no new requests']]);
  });

  it('tells a gateway from a host behind it with the same name', async () => {
    const north = { ...base, id: 'p', name: 'north', peer: true, type: 'openai-compatible', loaded_models: [{ model: 'Big', in_use: false }] };
    const links = [{ name: 'Gateway page', url: 'https://g.example', endpoint: 'north' }, { name: 'Host page', url: 'https://h.example', endpoint: 'north/north' }];
    const behind = { id: 'x', name: 'north', type: 'saguaro', status: 'healthy', places: { running: 1, max_active: 4 }, loaded_models: [{ model: 'Big', in_use: true }] };
    await show(
      { endpoints: [{ ...north, hosts: [behind] }], model_ranking: { loaded_at: '', file: 'r', ranking: [['Big']] } },
      { enabled: true, waiting: 0, clients: [{ name: 'me', running: 2, endpoints: { north: { running: 2 } } }], endpoints: [{ name: 'north', running: 2, others: 0, max_active: 3 }] },
      { links }
    );
    const card = (id: string) => [...part(id)!.querySelectorAll('article')].map((c) => [c.getAttribute('aria-label'), c.textContent!.includes('Big'), c.querySelector('.card-places strong')?.textContent, c.querySelector('a')!.textContent]);
    expect(card('hosts')).toEqual([['north (via peer north)', true, '1 / 4', 'Host page']]);
    expect(card('peers')).toEqual([['north', false, undefined, 'Gateway page']]);
    expect(part('hosts')!.textContent).toMatch(/you may use 3, 2 in use(?!, shared)/);
    expect(part('peers')!.textContent).toContain('its host: north');
    expect(part('clients')!.textContent!.replace(/\s+/g, ' ')).toContain('north (via peer north): 2');
    expect(part('ranking')!.textContent).toContain('loaded on north (via peer north)');
  });

  it('shows what an older gateway has, which says nothing about its hosts', async () => {
    const old = { ...base, name: 'south', peer: true, type: 'openai-compatible', loaded_models: [{ model: 'Big', in_use: false }] };
    await show(
      { endpoints: [old], model_ranking: { loaded_at: '', file: 'r', ranking: [['Big']] } },
      { enabled: true, waiting: 0, clients: [], endpoints: [{ name: 'south', running: 1, others: 0, max_active: 3 }] }, { links: [] }
    );
    expect(part('hosts')).toBeNull();
    for (const want of ['Big', '1 / 3']) expect(part('peers')!.textContent).toContain(want);
    expect(part('ranking')!.textContent).toContain('loaded on peer south');
  });

  it('does not warn when all are from the same release', async () => {
    await show({ endpoints: [{ ...base, host: { program: 'Cholla', version: '0.9.2' } }] }, { enabled: false, clients: [], endpoints: [], waiting: 0 }, { links: [] });
    expect(part('hosts')!.textContent).toContain('Cholla 0.9.2');
    expect(document.querySelector('[data-testid="version-warning"]')).toBeNull();
  });

  it('shows nothing for features that are off', async () => {
    await show({ endpoints: [base] }, { enabled: false, clients: [], endpoints: [], waiting: 0 }, { links: [] });
    expect(['hosts', 'peers', 'clients', 'ranking'].map(part)).toEqual([null, null, null, null]);
    expect(document.querySelector('h1')!.textContent).toBe('Cholla');
    expect(document.querySelector('.site-link')).toBeNull();
  });
});
