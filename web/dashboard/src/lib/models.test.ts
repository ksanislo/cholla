import { describe, expect, it } from 'vitest';
import { contextRange, hostState, hostText, paramCount, slotRange, speedRange } from './models';
import type { ModelSummary } from './types';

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

describe('host details', () => {
  it('shows a range only where hosts differ', () => {
    const m = model([
      { name: 'a', id: '1', context: 262144, slots: 4 },
      { name: 'b', id: '2', context: 1048576, slots: 4 },
      { name: 'c', id: '3' },
    ]);
    expect(contextRange(m)).toBe('256K–1M');
    expect(slotRange(m)).toBe('4');
    expect(contextRange(model(undefined))).toBe('');
    expect(speedRange(m)).toBe('');
    expect(speedRange(model([{ name: 'a', id: '1', read_tps: 900, write_tps: 9.5 }, { name: 'b', id: '2', write_tps: 40 }]))).toBe('900 / 9.5–40');
  });

  it('says what a host has of the model', () => {
    const h = { name: 'a', id: '1' };
    expect(hostState(undefined)).toBe('');
    expect(hostState(h)).toBe('');
    expect(hostState({ ...h, state: 'loaded', paused: 'held' })).toBe('loaded, on hold');
    expect(hostState({ ...h, state: 'loading', paused: 'loading' })).toBe('loading');
    expect(hostState({ ...h, state: 'installed', load_failed: true })).toBe('load failed');
    expect(hostState({ ...h, state: 'installed', error: { message: 'no room' } })).toBe('load failed');
    expect(hostText({ ...h, error: { message: 'no room' }, load_failed: true, tools: false, thinking: 'always', read_tps: 2400.4, write_tps: 7.25 })).toBe(
      'last load failed: no room · no tools · always thinks · reads 2400 tokens/s · writes 7.3 tokens/s'
    );
    expect(hostText({ ...h, quant: 'Q8_0', slots: 2, images: false })).toBe('2 places · no images · Q8_0');
  });
});
