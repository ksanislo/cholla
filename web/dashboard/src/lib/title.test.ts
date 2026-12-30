import { afterEach, describe, expect, it } from 'vitest';
import { flushSync, mount, unmount } from 'svelte';
import Header from '../layout/Header.svelte';
import { pageTitle } from './title';

afterEach(() => {
  document.head.innerHTML = '';
  document.body.innerHTML = '';
});

describe('page title', () => {
  it('is Cholla when the page carries no name', () => {
    expect(pageTitle()).toBe('Cholla');
  });

  it('is the served name before any settings have loaded, shown as text', () => {
    document.head.innerHTML = '<meta name="application-name" content="&lt;b&gt;Our &amp; models&lt;/b&gt;">';
    const header = mount(Header, { target: document.body });
    flushSync();
    expect(document.querySelector('h1')!.textContent).toBe('<b>Our & models</b>');
    expect(document.querySelector('h1 b')).toBeNull();
    unmount(header);
  });
});
