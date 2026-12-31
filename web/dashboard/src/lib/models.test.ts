import { describe, expect, it } from 'vitest';
import { contextRange, coversText, hostNote, largestContext, markText, paramCount, settingsText, sizeBytes } from './models';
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
    expect(brief({ state: 'loaded', free: 3 }, { ...on, paused: 'held' })).toBe('loaded, on hold');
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
  });

  it('describes the host', () => {
    expect([hostNote(on), hostNote({ ...on, status: 'offline' }), hostNote({ ...on, paused: 'held' }), hostNote({ ...on, status: 'offline', paused: 'loading' })]).toEqual(['', 'offline', 'on hold', 'loading']);
    expect(coversText({ ...on, lists: undefined })).toBe('nothing so far');
    expect(settingsText(on)).toBe('');
    expect(settingsText({ ...on, only_when_loaded: true, model_filter: { include: ['a*', 'b'], exclude: ['*x'] } })).toBe('only a*, b · not *x · never loads for a request');
  });
});
