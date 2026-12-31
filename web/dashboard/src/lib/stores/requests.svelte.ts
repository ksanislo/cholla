// /internal/stats/requests poller: what every request does now, and how long turns take.
import type { RequestStats } from '../types';
import { createPollStore } from './poll-store.svelte';
import { parseRequests } from '../requests';

export const requests = createPollStore<RequestStats>({
  name: 'requests',
  url: '/internal/stats/requests',
  intervalMs: 5000,
  parse: parseRequests,
});
