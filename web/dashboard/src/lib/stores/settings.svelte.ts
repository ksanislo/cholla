// Title and links from the config. Links change while Olla runs, but seldom, so a
// slow poll is enough to follow that.
import type { DashboardSettings } from '../types';
import { createPollStore } from './poll-store.svelte';
import { parseSettings } from '../fleet';

export const settings = createPollStore<DashboardSettings>({
  name: 'settings',
  url: '/internal/ui/settings.json',
  intervalMs: 60000,
  parse: parseSettings,
});
