import { flushSync, mount, unmount } from 'svelte';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { stableId } from '../lib/dom-id';
import { models } from '../lib/stores/models.svelte';
import ModelsPanel from './ModelsPanel.svelte';

let component: ReturnType<typeof mount> | undefined;
afterEach(() => {
  if (component) unmount(component);
  document.body.innerHTML = '';
});

const big = 'Qwen9-35B-A3B-UD-Q4_K_XL';
const payload = {
  ranked_on_no_host: ['gone-1', '<b>gone-2</b>'],
  model_groups: [
    {
      family: 'qwen',
      model_count: 2,
      endpoints: ['a', 'b'],
      models: [
        {
          name: big, params: '35B', active_params: '3B', quant: 'Q4_K', size: '19.56 GB', images: true, level: 1, tasks: ['chat', 'coding'],
          guessed: ['family', 'params', 'active_params'], endpoints: ['a', 'b'], endpoint_ids: ['ia', 'ib'],
          hosts: [
            { name: 'a', id: 'ia', state: 'loaded', context: 262144, slots: 4 },
            { name: 'b', id: 'ib', state: 'installed', context: 131072, slots: 4, load_s: 60 },
          ],
        },
        { name: 'qwen-8b', params: '8B', guessed: ['family', 'params'], images: false, endpoints: ['b'], endpoint_ids: ['ib'],
          hosts: [{ name: 'b', id: 'ib', state: 'offline' }] },
      ],
    },
  ],
};

async function show() {
  global.fetch = vi.fn(async () => ({ status: 200, ok: true, headers: { get: () => null }, json: async () => payload })) as unknown as typeof fetch;
  component = mount(ModelsPanel, { target: document.body });
  models.refresh();
  await vi.waitFor(() => expect(models.data?.ranked_on_no_host?.length).toBe(2));
  flushSync();
}
const cells = (name: string) =>
  [...document.getElementById(`model-${stableId(name)}`)!.querySelectorAll('td')].map((td) => td.textContent!.trim().replace(/\s+/g, ' '));

describe('ModelsPanel details', () => {
  it('shows what the hosts report and where the model is loaded', async () => {
    await show();
    expect(cells(big).slice(0, 9)).toEqual([
      `${big} for chat, coding`, '35B 3B active', 'Q4_K', '19.56 GB', '128K–256K', 'yes', '4', '1', 'a loadedb installed',
    ]);
    expect(cells('qwen-8b').slice(1, 9)).toEqual(['8B', '—', '—', '—', 'no', '—', '—', 'b offline']);
    expect(document.querySelectorAll('thead th').length).toBe(cells(big).length);
  });

  it('marks guesses, and only those', async () => {
    await show();
    const row = document.getElementById(`model-${stableId(big)}`)!;
    expect([...row.querySelectorAll('em.guess')].map((e) => e.textContent)).toEqual(['35B', '3B active']);
  });

  it('lists ranked models that no host has apart from the rows', async () => {
    await show();
    expect(document.querySelector('.ranked-missing')!.textContent).toBe('Ranked, on no host: gone-1, <b>gone-2</b>');
    expect(document.querySelectorAll('tbody tr:not(.family-row)').length).toBe(2);
  });

  it('sorts parameters by number', async () => {
    await show();
    const names = () => [...document.querySelectorAll('tbody tr:not(.family-row) strong')].map((e) => e.textContent);
    const button = [...document.querySelectorAll<HTMLButtonElement>('thead button')].find((b) => b.textContent!.includes('Params'))!;
    button.click();
    flushSync();
    expect(names()).toEqual([big, 'qwen-8b']);
    button.click();
    flushSync();
    expect(names()).toEqual(['qwen-8b', big]);
  });
});
