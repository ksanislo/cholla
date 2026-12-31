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
