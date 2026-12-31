import { createRawSnippet, flushSync, mount, unmount } from 'svelte';
import { afterEach, describe, expect, it, vi } from 'vitest';
import DashboardLayout from './DashboardLayout.svelte';
import { overview } from '../lib/stores/overview.svelte';

let component: ReturnType<typeof mount> | undefined;
afterEach(() => {
  if (component) unmount(component);
  document.body.innerHTML = '';
});

async function footer(system: unknown) {
  global.fetch = vi.fn(async () => ({ status: 200, ok: true, headers: { get: () => null }, json: async () => ({ system, endpoints: [] }) })) as never;
  const children = createRawSnippet(() => ({ render: () => '<p></p>' }));
  component = mount(DashboardLayout, { target: document.body, props: { children } });
  const before = overview.lastUpdated;
  await new Promise((r) => setTimeout(r, 5));
  overview.refresh();
  await vi.waitFor(() => expect(overview.lastUpdated).not.toBe(before));
  flushSync();
  return document.querySelector('footer')!.textContent!.replace(/\s+/g, ' ');
}

describe('footer', () => {
  it('names both programs with their versions', async () => {
    expect(await footer({ status: 'healthy', version: '0.10.0+3.g1a2b3c4', based_on: 'Olla 0.2.0' })).toContain('Cholla 0.10.0+3.g1a2b3c4, based on Olla 0.2.0 by TensorFoundry');
  });
  it('does without what an older build leaves out', async () => {
    expect(await footer({ status: 'healthy', version: '0.9.0' })).toContain('Cholla 0.9.0, based on Olla by TensorFoundry');
  });
});
