// /internal/stats/history poller, with the question that the History panel asks.
import type { GroupName, GroupNames, RequestHistory } from '../types';
import { createPollStore } from './poll-store.svelte';
import { GROUP_NAMES, historyURL, parseHistory, RANGES, type Range } from '../groups';

class Question {
  range: Range = $state(RANGES[0]);
  by: GroupName[] = $state(['task', 'host']);
  where: GroupNames = $state({});

  url = (): string => historyURL(this.range, this.by, this.where, Date.now());

  setRange(range: Range): void {
    this.range = range;
    groups.refresh();
  }

  /** The last one stays: without any there would be nothing to compare. */
  toggle(name: GroupName): void {
    const by = GROUP_NAMES.filter((n) => (n === name ? !this.by.includes(n) : this.by.includes(n)));
    if (by.length === 0) return;
    this.by = by;
    groups.refresh();
  }

  only(name: GroupName, value: string | undefined): void {
    this.where = { ...this.where, [name]: value };
    groups.refresh();
  }
}

export const question = new Question();

export const groups = createPollStore<RequestHistory>({
  name: 'history',
  url: question.url,
  intervalMs: 60_000, // it changes slowly
  parse: parseHistory,
});
