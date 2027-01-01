import { flushSync, mount, unmount } from 'svelte';
import { describe, it, expect, afterEach, vi } from 'vitest';
import { models } from '../lib/stores/models.svelte';
import ModelsPanel from './ModelsPanel.svelte';

let component: ReturnType<typeof mount> | undefined;
afterEach(() => {
  if (component) unmount(component);
  document.body.innerHTML = '';
});

function jsonResponse(body: unknown) {
  return {
    status: 200,
    ok: true,
    headers: { get: () => null },
    json: async () => body,
  };
}

async function refreshWith(payload: Record<string, unknown>, ready: () => void) {
  global.fetch = vi.fn(async () => jsonResponse(payload));
  models.refresh();
  // Wait for the specific payload via a caller-supplied sentinel rather
  // than status alone: the store is a module singleton reused across
  // tests, so status may already read 'ok' from a previous test before
  // this refresh resolves.
  await vi.waitFor(() => ready());
  flushSync();
}

const payload = {
  catalogue: { hosts: [{ name: 'a', id: 'i1', status: 'healthy' }], models: [{ name: 'm', endpoints: ['a'], last_seen: '', marks: [{ state: 'available' }] }] },
};

describe('ModelsPanel banner isolation from panel dim', () => {
  // Structural regression, mirrors OverviewPanel's equivalent: opacity/filter
  // on an ancestor compound down the subtree, so a CSS override on .banner is
  // a no-op. The banner must live OUTSIDE the [data-state]-bearing wrapper to
  // stay at full contrast during an outage. Assert the DOM structure, not
  // computed style - jsdom has no layout.
  it('renders the StatusBanner as a sibling of, not inside, the data-state wrapper', async () => {
    component = mount(ModelsPanel, { target: document.body });
    flushSync();

    await refreshWith(payload, () => expect(models.data?.catalogue?.models.length).toBe(1));

    // Force the store into error status so the wrapper carries data-state='error'.
    global.fetch = vi.fn(async () => ({ status: 500, ok: false, headers: { get: () => null } }));
    models.refresh();
    await vi.waitFor(() => expect(models.status === 'error' || models.status === 'stale').toBe(true));
    flushSync();

    const panel = document.getElementById('panel-models')!;
    expect(panel).toBeTruthy();
    const dimmed = panel.querySelector('[data-state="stale"], [data-state="error"]');
    expect(dimmed).toBeTruthy();

    const banner = panel.querySelector('.banner');
    expect(banner).toBeTruthy();
    // The banner must NOT be inside the dimmed wrapper - it should be a
    // sibling of it within the panel root.
    expect(dimmed!.contains(banner)).toBe(false);
    expect(banner!.parentElement).toBe(panel);
  });
});

describe('ModelsPanel hosts behind a linked gateway', () => {
  it('gives each a column of its own that says where it is, also when all have one name', async () => {
    component = mount(ModelsPanel, { target: document.body });
    const hosts = [
      { name: 'gpu', id: 'i1', status: 'healthy', lists: 'installed', clients: ['agents'] },
      { name: 'gpu', id: 'i2', status: 'healthy', lists: 'offered', peer: true, clients: ['agents'], model_filter: { exclude: ['x*'] } },
      { name: 'gpu', id: 'i3', status: 'healthy', lists: 'installed', paused: 'held', via: 'gpu', via_id: 'i2' },
    ];
    const marks = [{ state: 'absent' }, { state: 'loaded', free: 1 }, { state: 'loaded' }];
    await refreshWith(
      { catalogue: { hosts, models: [{ name: 'behind', endpoints: ['site'], last_seen: '', marks, hosts: [{ name: 'gpu', id: 'i3', context: 262144 }] }] } },
      () => expect(models.data?.catalogue?.models[0]?.name).toBe('behind')
    );
    const heads = [...document.querySelectorAll('table.models th')].map((h) => h.textContent!.replace(/\s+/g, ' ').trim());
    expect(heads.at(-1)).toContain('via peer gpu, paused by peer gpu');
    expect(heads.at(-2)).not.toContain('peer');
    const cells = [...document.querySelectorAll('td.model-host')];
    expect(cells.map((c) => (c as HTMLElement).dataset.mark)).toEqual(['absent', 'loaded']);
    expect(cells[1].getAttribute('title')).toContain('256K');
    const rows = [...document.querySelectorAll('[data-testid="models-hosts"] tbody tr')].map((r) => r.textContent!.replace(/\s+/g, ' '));
    expect(rows).toHaveLength(2);
    for (const want of ['gpu via peer gpu', 'not x*', 'agents']) expect(rows[1]).toContain(want);
    expect([...document.querySelectorAll<HTMLElement>('.host-link')].map((l) => l.dataset.endpointId)).toEqual(['i1', 'i2']);
  });
});
