import { flushSync, mount, unmount } from 'svelte';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { stableId } from '../lib/dom-id';
import { models } from '../lib/stores/models.svelte';
import type { ModelCatalogue } from '../lib/types';
import ModelsPanel from './ModelsPanel.svelte';

let component: ReturnType<typeof mount> | undefined;
afterEach(() => {
  if (component) unmount(component);
  document.body.innerHTML = '';
});

const big = 'Qwen9-35B-A3B-UD-Q4_K_XL';
const catalogue: ModelCatalogue = {
  hosts: [
    { name: 'new', id: 'i1', status: 'healthy', lists: 'installed', clients: ['agents', '<i>voice</i>'], model_filter: { exclude: ['*-uncut'] } },
    { name: 'old', id: 'i2', status: 'healthy', paused: 'held', lists: 'loaded', clients: [] },
    { name: 'far', id: 'i3', status: 'offline', lists: 'offered', peer: true, clients: ['agents'] },
  ],
  models: [
    {
      name: big, params: '35B', active_params: '3B', quant: 'Q4_K', size: '19.56 GB', images: true, level: 1, tasks: ['chat', 'coding'], aliases: ['best'],
      guessed: ['family', 'params', 'active_params'], endpoints: ['new'], endpoint_ids: ['i1'], last_seen: '',
      hosts: [{ name: 'new', id: 'i1', state: 'loaded', context: 262144, slots: 4 }],
      marks: [{ state: 'loaded', free: 3 }, { state: 'unknown' }, { state: 'absent' }],
    },
    { name: '<b>gone-8B</b>', level: 2, params: '8B', guessed: ['params'], endpoints: [], last_seen: '', marks: [{ state: 'absent' }, { state: 'unknown' }, { state: 'absent' }] },
    { name: 'x-uncut', images: false, endpoints: ['new'], last_seen: '', marks: [{ state: 'installed', kept_away: 'model_filter', rule: 'exclude: *-uncut' }, { state: 'loaded' }, { state: 'offline' }] },
  ],
};

async function show(shown: ModelCatalogue = catalogue) {
  global.fetch = vi.fn(async () => ({ status: 200, ok: true, headers: { get: () => null }, json: async () => ({ catalogue: shown }) })) as unknown as typeof fetch;
  component = mount(ModelsPanel, { target: document.body });
  models.refresh();
  await vi.waitFor(() => expect(models.data?.catalogue).toEqual(shown));
  flushSync();
}
const clean = (e: Element) => e.textContent!.trim().replace(/\s+/g, ' ');
const cells = (name: string) => [...document.getElementById(`model-${stableId(name)}`)!.querySelectorAll('td')].map(clean);
const names = () => [...document.querySelectorAll('table.models tbody strong')].map((e) => e.textContent);
const heads = () => [...document.querySelectorAll('table.models thead th')].map((e) => clean(e).replace(/[↕▲▼]/g, ''));

describe('ModelsPanel', () => {
  it('has a row for every model and a column for every host', async () => {
    await show();
    expect(names()).toEqual([big, '<b>gone-8B</b>', 'x-uncut']);
    expect(heads()).toEqual(['Model', 'Level', 'Params', 'Size', 'Quant', 'Context', 'Images', 'new', 'old paused from here', 'far peer, offline']);
    expect(cells(big).slice(1)).toEqual(['1', '35B 3B active', '19.56 GB', 'Q4_K', '256K', 'yes', 'loaded 3 free', '?', 'no']);
    expect(cells('<b>gone-8B</b>').slice(1)).toEqual(['2', '8B', '—', '—', '—', '—', 'no', '?', 'no']);
    expect(cells('x-uncut').slice(1)).toEqual(['—', '—', '—', '—', '—', 'no', 'kept away model filter', 'loaded paused from here', 'offline']);
    expect(cells(big)[0]).toContain('for chat, coding');
    expect(clean(document.querySelector('.model-aliases')!)).toBe('best');
    // The narrow page has the hidden columns under the name.
    expect(clean(document.querySelector('.model-short')!)).toBe('level 1 · 35B · 19.56 GB · Q4_K · 256K · images');
  });

  it('marks guesses, and only those', async () => {
    await show();
    const row = document.getElementById(`model-${stableId(big)}`)!;
    expect([...row.querySelectorAll('td:not(.model-name) em.guess')].map((e) => e.textContent)).toEqual(['35B', '3B active']);
    expect(document.querySelector('.models-note')!.textContent).toContain('does not say whether it has the model');
  });

  it('says of each host what it lists, keeps away, and who may use it', async () => {
    await show();
    const rows = [...document.querySelectorAll('table.model-hosts tbody tr')].map((r) => [...r.querySelectorAll('td')].map(clean));
    expect(rows).toEqual([
      ['new', 'ready', 'all that it has', 'not *-uncut', 'agents, <i>voice</i>'],
      ['old', 'paused from here', 'only the model it runs, not what else is installed', '—', 'none'],
      ['far peer', 'offline', 'what the linked gateway offers over all its endpoints', '—', 'agents'],
    ]);
  });

  it('leaves out columns that have nothing to say, as for a client', async () => {
    await show({ hosts: [{ name: 'new', id: 'i1', status: 'healthy', lists: 'installed' }], models: [{ name: 'm', endpoints: [], last_seen: '', marks: [{ state: 'available' }] }] });
    expect(heads()).toEqual(['Model', 'Params', 'Size', 'Quant', 'Context', 'Images', 'new']);
    expect(document.querySelectorAll('table.model-hosts th').length).toBe(3);
    expect(cells('m').at(-1)).toBe('there');
    expect(clean(document.querySelector('.models-note')!)).toBe('');
  });

  it('sorts by number and by host, with what is not known last', async () => {
    await show();
    const sortBy = (label: string) => {
      [...document.querySelectorAll<HTMLButtonElement>('table.models thead button')].find((b) => b.textContent!.includes(label))!.click();
      flushSync();
      return names();
    };
    expect(sortBy('Params')).toEqual([big, '<b>gone-8B</b>', 'x-uncut']);
    expect(sortBy('Params')).toEqual(['<b>gone-8B</b>', big, 'x-uncut']);
    expect(sortBy('old')[0]).toBe('x-uncut');
    expect(sortBy('old')[0]).toBe('x-uncut');
  });

  it('says so when there are no models', async () => {
    await show({ hosts: [], models: [] });
    expect(document.body.textContent).toContain('No models discovered yet');
  });
});
