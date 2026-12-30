// /internal/stats/queue poller: who is running and waiting, and how full each
// host is. Same pace as the endpoints store, whose cards it completes.
import type { QueueStats } from '../types';
import { createPollStore } from './poll-store.svelte';
import { parseQueue } from '../fleet';

export const queue = createPollStore<QueueStats>({
  name: 'queue',
  url: '/internal/stats/queue',
  intervalMs: 5000,
  parse: parseQueue,
});
