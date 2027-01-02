import { describe, expect, it } from 'vitest';
import { clientsText, contextRange, coversText, hostNote, largestContext, markOf, markText, paramCount, settingsText, shownHosts, sizeBytes, twinNote } from './models';
import type { CatalogueHost, ModelSummary } from './types';

const model = (hosts: ModelSummary['hosts']): ModelSummary => ({ name: 'm', last_seen: '', endpoints: [], hosts });

describe('paramCount', () => {
  it.each([
    ['35B', 35e9],
    ['1.5b', 1.5e9],
    ['135M', 135e6],
    ['8x7B', 56e9],
    ['E4B', 4e9],
    ['', 0],
    [undefined, 0],
    ['large', 0],
  ])('%s', (text, want) => expect(paramCount(text)).toBe(want));
});

describe('numbers of a model', () => {
  it('shows a range only where hosts differ', () => {
    const m = model([{ name: 'a', id: '1', context: 262144 }, { name: 'b', id: '2', context: 1048576 }, { name: 'c', id: '3' }]);
    expect([contextRange(m), largestContext(m)]).toEqual(['256K–1M', 1048576]);
    expect(contextRange(model([{ name: 'a', id: '1', context: 131072 }]))).toBe('128K');
    expect([contextRange(model(undefined)), largestContext(model([]))]).toEqual(['', undefined]);
  });

  it('reads sizes, and none where there is none', () => {
    expect([sizeBytes('1.5 KB'), sizeBytes('19 GB'), sizeBytes(''), sizeBytes(undefined), sizeBytes('big')]).toEqual([1536, 19 * 1024 ** 3, undefined, undefined, undefined]);
  });
});

describe('what a host has', () => {
  const on: CatalogueHost = { name: 'a', id: '1', status: 'healthy', lists: 'installed' };
  const brief = (...args: Parameters<typeof markText>) => {
    const { text, more } = markText(...args);
    return [text, more].filter(Boolean).join(', ');
  };

  it('puts each mark into words', () => {
    expect(brief({ state: 'loaded', free: 3 }, on)).toBe('loaded, 3 free');
    expect(brief({ state: 'loaded', free: 0 }, on)).toBe('loaded, full');
    expect(brief({ state: 'loaded' }, on)).toBe('loaded');
    expect(brief({ state: 'loaded', free: 3 }, { ...on, paused: 'held' })).toBe('loaded, paused from here');
    expect(brief({ state: 'available' }, on)).toBe('there');
    expect(brief({ state: 'absent' }, on)).toBe('no');
    expect(brief({ state: 'installed', kept_away: 'only_when_loaded' }, on)).toBe('installed, not loaded for requests');
    expect(brief({ state: 'installed', kept_away: 'load_failed' }, on)).toBe('load failed');
    expect(brief({ state: 'unknown', kept_away: 'own_name' }, on)).toBe('left out, name used here');
    expect(markText({ state: 'loaded', kept_away: 'model_filter', rule: 'exclude: x*' }, on)).toMatchObject({ text: 'kept away', title: "The endpoint's model_filter keeps it from requests (exclude: x*)" });
  });

  it('does not take what is not known for a no', () => {
    for (const mark of [{ state: 'unknown' } as const, undefined]) expect(markText(mark, { ...on, lists: 'loaded' })).toMatchObject({ text: '?', order: undefined });
    expect(markText({ state: 'unknown' }, { ...on, lists: 'loaded' }).title).toContain('only the model that it runs');
    expect(markText({ state: 'absent' }, { ...on, peer: true }).title).toBe('The linked gateway does not offer it');
  });

  it('adds the details that the host gives', () => {
    expect(markText({ state: 'installed' }, on, { name: 'a', id: '1', quant: 'Q8_0', slots: 2, load_s: 40, error: { message: 'no room' } }).title).toBe(
      'Installed, not loaded · last load failed: no room · 2 places · Q8_0 · loads in 40s'
    );
    // The mark for a failed load and its reason live here now that the fleet card no longer lists them.
    expect(markText({ state: 'installed', kept_away: 'load_failed' }, on, { name: 'a', id: '1', error: { message: 'no room' } }).title).toBe(
      'It could not be loaded lately · last load failed: no room'
    );
  });

  it('describes the host', () => {
    expect([hostNote(on), hostNote({ ...on, status: 'offline' }), hostNote({ ...on, paused: 'held' }), hostNote({ ...on, status: 'offline', paused: 'loading' })]).toEqual(['', 'offline', 'paused from here', 'loading']);
    expect(coversText({ ...on, lists: undefined })).toBe('nothing so far');
    expect(coversText({ ...on, lists: 'installed', models_from: '2026-05-04T00:00:00Z' })).toContain(', as of 2026-05-04: not seen since');
    expect(settingsText(on)).toBe('');
    expect(settingsText({ ...on, only_when_loaded: true, model_filter: { include: ['a*', 'b'], exclude: ['*x'] } })).toBe('only a*, b · not *x · never loads for a request');
  });
});

describe('columns for linked gateways', () => {
  const link = { name: 'north', id: 'p', status: 'healthy', peer: true, paused: 'held', clients: ['agents'] };
  const behind = (id: string) => ({ name: id, id, status: 'healthy', via: 'north', via_id: 'p' });

  it('leaves out the gateway only if its hosts have columns, which get its settings', () => {
    expect(shownHosts([link]).map((s) => s.host)).toEqual([link]);
    const shown = shownHosts([{ name: 'own', id: 'o', status: 'healthy' }, link, behind('a'), behind('b')]);
    expect(shown.map((s) => [s.host.name, s.index, s.host.paused, s.host.clients, s.alone])).toEqual([
      ['own', 0, undefined, undefined, undefined],
      ['a', 2, 'held', ['agents'], false],
      ['b', 3, 'held', ['agents'], false],
    ]);
  });

  it('says whose hold it is', () => {
    const held = { ...behind('a'), paused: 'held' };
    const notes = (...all: CatalogueHost[]) => shownHosts(all).map((s) => hostNote(s.host));
    expect(notes({ ...link, paused: undefined }, held)).toEqual(['paused by peer north']);
    expect(notes(link, held)).toEqual(['paused from here']);
    expect(notes(link, behind('a'))).toEqual(['paused from here']);
  });

  it('says where a host is only if another one has its name', () => {
    const own = { name: 'gpu', id: 'o', status: 'healthy' };
    const twin = { ...behind('t'), name: 'gpu' };
    expect(twinNote(behind('a'), [own, behind('a')])).toBe('');
    expect([twinNote(own, [own, twin]), twinNote(twin, [own, twin])]).toEqual(['', 'via peer north']);
    const two = { ...twin, via: 'south', via_id: 'q' };
    expect([twin, two].map((h) => twinNote(h, [twin, two]))).toEqual(['via peer north', 'via peer south']);
    expect(twinNote(link, [own, link])).toBe('peer');
  });

  it('says who may use a host, also one behind a link', () => {
    const all = { ...link, clients: ['a', 'b'], all_clients: true };
    expect(shownHosts([all, behind('x')]).map((s) => clientsText(s.host))).toEqual(['all clients']);
    expect(clientsText({ ...all, all_clients: undefined })).toBe('a, b');
    expect(clientsText({ ...all, clients: ['a'] })).toBe('a');
    expect(clientsText({ ...all, clients: [], all_clients: undefined })).toBe('none');
  });

  it('keeps what only the mark of the gateway says', () => {
    const [one] = shownHosts([link, behind('a')]);
    const [two] = shownHosts([link, behind('a'), behind('b')]);
    expect(markOf([{ state: 'loaded', kept_away: 'own_name' }, { state: 'loaded' }], one)?.kept_away).toBe('own_name');
    expect(markOf([{ state: 'loaded', kept_away: 'own_name' }, { state: 'absent' }, { state: 'loaded' }], two)?.state).toBe('unknown');
    expect(markOf([{ state: 'loaded', free: 1 }, { state: 'absent' }], one)).toEqual({ state: 'loaded', free: 1 });
    expect(markOf([{ state: 'absent' }, { state: 'installed' }], one)).toEqual({ state: 'installed' });
    expect(markOf([{ state: 'absent' }, { state: 'absent' }], one)).toEqual({ state: 'absent' });
  });
});
