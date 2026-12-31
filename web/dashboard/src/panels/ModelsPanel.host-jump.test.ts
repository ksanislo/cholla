import { flushSync, mount, unmount } from 'svelte';
import { describe, it, expect, afterEach, beforeAll, vi } from 'vitest';
import { models } from '../lib/stores/models.svelte';
import { navigation } from '../lib/stores/navigation.svelte';
import { stableId } from '../lib/dom-id';
import ModelsPanel from './ModelsPanel.svelte';

// Coverage: a host's name jumps to the matching EndpointsPanel row by STABLE ID (not
// display name). Two endpoints can share a display name (EndpointsPanel.dup-names.test).
//
// The server emits ids as ALREADY-hashed opaque tokens, and EndpointsPanel renders each
// row's DOM id as ep-${stableId(id)}, so the rows planted here use that too.

// jsdom doesn't implement scrollIntoView; stub it so the jump helper doesn't
// throw and so the test can assert it ran.
beforeAll(() => {
  Element.prototype.scrollIntoView = vi.fn();
});

// The shared jump helper now consults endpoints.hasData before DOM-polling for
// the target row (cold deep-link wait). These tests pre-plant the row and
// exercise the fast path, so report hasData=true to bypass the cold wait.
vi.mock('../lib/stores/endpoints.svelte', () => ({
  endpoints: {
    get hasData() {
      return true;
    },
  },
}));

let component: ReturnType<typeof mount> | undefined;
afterEach(() => {
  if (component) unmount(component);
  component = undefined;
  document.body.innerHTML = '';
  navigation.set('overview');
  history.replaceState(null, '', '#overview');
  vi.useRealTimers();
});

function jsonResponse(body: unknown) {
  return {
    status: 200,
    ok: true,
    headers: { get: () => null },
    json: async () => body,
  };
}

async function show() {
  const hosts = ['sid-aaa', 'sid-bbb'].map((id) => ({ name: 'ollama', id, status: 'healthy' }));
  const catalogue = { hosts, models: [{ name: 'm', endpoints: [], last_seen: '', marks: [{ state: 'loaded' }, { state: 'absent' }] }] };
  global.fetch = vi.fn(async () => jsonResponse({ catalogue })) as unknown as typeof fetch;
  component = mount(ModelsPanel, { target: document.body });
  models.refresh();
  await vi.waitFor(() => expect(models.data?.catalogue?.hosts.length).toBe(2));
  flushSync();
  return [...document.querySelectorAll<HTMLButtonElement>('button.host-link')];
}

function plantRow(id: string) {
  const row = document.createElement('div');
  row.id = `ep-${stableId(id)}`;
  row.tabIndex = -1;
  document.body.append(row);
  return row;
}

describe('ModelsPanel host click-through', () => {
  it('goes to the row with the id of the host that was clicked', async () => {
    const links = await show();
    expect(links.map((l) => l.dataset.endpointId)).toEqual(['sid-aaa', 'sid-bbb']);
    plantRow('sid-aaa');
    const row = plantRow('sid-bbb');
    links[1]!.click();
    await vi.waitFor(() => expect(Element.prototype.scrollIntoView).toHaveBeenCalledWith({ block: 'center' }));
    expect(navigation.current).toBe('endpoints');
    expect(location.hash).toBe(`#endpoints/${row.id}`);
    expect(document.activeElement).toBe(row);
  });

  it('waits for the row when the Endpoints page is not there yet', async () => {
    const links = await show();
    vi.useFakeTimers();
    links[1]!.click();
    await vi.advanceTimersByTimeAsync(110);
    const row = plantRow('sid-bbb');
    await vi.advanceTimersByTimeAsync(60);
    expect(document.activeElement).toBe(row);
    expect(navigation.current).toBe('endpoints');
  });
});
