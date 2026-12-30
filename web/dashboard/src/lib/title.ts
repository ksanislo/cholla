// The page's name. The server writes it into index.html, so it is right from the first
// paint; the settings poll only follows a later change.
import { settings } from './stores/settings.svelte';

export const DEFAULT_TITLE = 'Cholla';

export function pageTitle(): string {
  if (settings.data) return settings.data.title || DEFAULT_TITLE;
  const served = document.querySelector<HTMLMetaElement>('meta[name="application-name"]')?.content;
  return served || DEFAULT_TITLE;
}
