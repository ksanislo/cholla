<script lang="ts">
  // What groups of requests took over the last days: which one got slower, since when, on
  // which endpoint, and where the time went.
  import SortableTable, { type Column, type SortState } from '../components/SortableTable.svelte';
  import StatusBanner from '../components/StatusBanner.svelte';
  import GroupChart from '../components/GroupChart.svelte';
  import EndpointCell from '../components/EndpointCell.svelte';
  import { groups, question } from '../lib/stores/groups.svelte';
  import { endpoints } from '../lib/stores/endpoints.svelte';
  import { GROUP_NAMES, groupId, groupText, HEADINGS, namePart, niceMax, PARTS, RANGES, splitText, splitTotal, troubleText } from '../lib/groups';
  import { countText, endsText, hostSortKey, secondsText, speedText } from '../lib/requests';
  import { isLink } from '../lib/fleet';
  import { fmtAgo, fmtInt } from '../lib/format';
  import { getNow } from '../lib/clock.svelte';
  import type { GroupName, HistoryGroup } from '../lib/types';

  $effect(() => {
    groups.start();
    // Which names are linked gateways, so that no page puts one in the place of an endpoint.
    endpoints.start();
    return () => {
      groups.stop();
      endpoints.stop();
    };
  });

  // More would not be told apart on one screen.
  const MAX_CHARTS = 3;

  const now = $derived(getNow());
  const data = $derived(groups.data);
  const known = $derived(endpoints.data?.endpoints ?? []);

  // Kept while the page refreshes. What was picked of other groups counts for nothing here.
  let picked: string[] = $state([]);
  const shown = $derived.by(() => {
    if (!data) return [];
    const found = data.groups.filter((g) => picked.includes(groupId(g.names, g.behind)));
    return found.length ? found : data.groups.slice(0, 1);
  });
  const shownIds = $derived(shown.map((g) => groupId(g.names, g.behind)));
  const maxTurn = $derived(niceMax(Math.max(0, ...shown.flatMap((g) => g.points.map((p) => p.p90)))));
  const maxSplit = $derived(niceMax(Math.max(0, ...shown.flatMap((g) => g.points.map((p) => (p.split ? splitTotal(p.split) : 0))))));
  const filters = $derived(GROUP_NAMES.flatMap((name) => (question.where[name] === undefined ? [] : [{ name, value: question.where[name] }])));

  function pick(id: string): void {
    picked = shownIds.includes(id) ? shownIds.filter((other) => other !== id) : [...shownIds, id].slice(-MAX_CHARTS);
  }

  interface Row extends Record<string, unknown> {
    id: string;
    group: HistoryGroup;
    host: string;
  }
  const rows = $derived<Row[]>(
    (data?.groups ?? []).map((g) => ({
      id: groupId(g.names, g.behind),
      group: g,
      // The endpoint column is sorted by the machine shown, and by the peer only between two of the same name.
      host: hostSortKey(g.names.host ?? '', g.behind ?? ''),
      task: g.names.task,
      client: g.names.client,
      rank: g.names.rank,
      model: g.names.model,
      count: g.count,
      median: g.turn_s?.median,
      p90: g.turn_s?.p90,
      time: g.split && splitTotal(g.split),
      read: g.read_tps,
      write: g.write_tps,
      output: g.output_tokens,
    })),
  );
  // One column for each thing the answer is grouped by, and none for the rest.
  const nameColumns = $derived.by((): { name: GroupName; col: Column }[] =>
    GROUP_NAMES.filter((n) => (data?.by ?? []).includes(n)).map((name) => ({
      name,
      col: { key: name, label: HEADINGS[name], sortable: true, ...(name === 'host' ? { title: 'The endpoint that answered, and the peer it was reached through' } : {}) },
    })),
  );
  const number = { sortable: true, num: true, align: 'right' } as const;
  const columns: Column[] = $derived([
    { key: 'pick', label: '', sticky: true, title: 'Pick groups for the charts' },
    ...nameColumns.map((n) => n.col),
    { key: 'count', label: 'Requests', ...number, title: 'All that ended or were refused. The times are of those that were answered' },
    { key: 'median', label: 'Median', ...number, title: 'Half of the turns took less' },
    { key: 'p90', label: '90%', ...number, title: 'Nine of ten turns took less' },
    { key: 'time', label: 'Where the time went', sortable: true, num: true, title: 'Shares of a mean turn. Sorted by its length' },
    { key: 'read', label: 'Read/s', ...number, hideNarrow: true, title: 'Prompt tokens per second, without those that were cached' },
    { key: 'write', label: 'Write/s', ...number, hideNarrow: true, title: 'Output tokens per second' },
    { key: 'output', label: 'Tokens per turn', ...number, hideNarrow: true, title: 'Mean output, with thinking' },
  ]);
  const most: SortState = { key: 'count', dir: 'desc' };
</script>

<div id="panel-history" class="panel is-active" role="tabpanel" aria-labelledby="tab-history" tabindex="0">
  <StatusBanner store={groups} />
  <div class="choices">
    <span class="chip-group" role="group" aria-label="Time">
      {#each RANGES as range (range.label)}
        <button class="chip" class:on={question.range.hours === range.hours} aria-pressed={question.range.hours === range.hours} onclick={() => question.setRange(range)}>{range.label}</button>
      {/each}
    </span>
    <span class="chip-group" role="group" aria-label="Groups">
      {#each GROUP_NAMES as name (name)}
        <button class="chip" class:on={question.by.includes(name)} aria-pressed={question.by.includes(name)} onclick={() => question.toggle(name)}>{name}</button>
      {/each}
    </span>
    {#each filters as f (f.name)}
      <button class="picker-btn" title="Show all again" onclick={() => question.only(f.name, undefined)}>only {namePart(f.name, f.value)} ✕</button>
    {/each}
  </div>
  <div class="panel-data" data-state={groups.status === 'error' || groups.status === 'stale' ? groups.status : null}>
    {#if data}
      {#if data.problem}<p class="note" data-testid="history-problem">Not kept over a restart at the moment: {data.problem}</p>{/if}

      <div class="section" data-testid="history-changes">
        <div class="section-head"><h3>Changes</h3><span class="section-note">the last hour against the week before</span></div>
        {#if data.changes.length === 0}
          <p class="note">No group is clearly slower or fails more often. Groups with few requests are not judged.</p>
        {:else}
          <ul>
            {#each data.changes as c (groupId(c.names, c.behind) + c.kind)}
              <li title="{fmtInt(c.now_samples)} requests against {fmtInt(c.before_samples)}"><strong>{groupText(c.names)}</strong>: {c.text}, since {fmtAgo(c.since, now)}</li>
            {/each}
          </ul>
        {/if}
      </div>

      {#if data.groups.length === 0}
        <p class="panel-intro">No request has ended in this time.</p>
      {:else}
        <div class="section" data-testid="history-charts">
          <div class="section-head"><h3>Time per turn</h3><span class="section-note">pick up to {MAX_CHARTS} groups below</span></div>
          <p class="legend" aria-hidden="true">
            <span><i class="line p90"></i>90% below</span><span><i class="line median"></i>median</span>
            {#each PARTS as [part, label] (part)}<span><i class="part-{part}"></i>{label}</span>{/each}
            <span><i class="lost"></i>some failed or were refused</span>
          </p>
          {#each shown as g (groupId(g.names, g.behind))}<GroupChart history={data} group={g} {maxTurn} {maxSplit} />{/each}
        </div>

        <div class="section" data-testid="history-groups">
          <div class="section-head">
            <h3>Groups</h3>
            <span class="section-note">
              {#if data.more_groups > 0}the {fmtInt(data.groups.length)} with the most requests, {fmtInt(data.more_groups)} more are not listed{/if}
              {#if data.since}{data.more_groups > 0 ? ' · ' : ''}known since {fmtAgo(data.since, now)}{/if}{#if !data.on_disk && !data.problem}, lost at a restart{/if}
            </span>
          </div>
          <SortableTable {columns} {rows} initialSort={most} rowId={(r) => r.id} tableClass="requests history">
            {#snippet rowSnippet({ row, cellClass })}
              {@const g = row.group}
              {@const on = shownIds.includes(row.id)}
              {@const trouble = troubleText(g)}
              <td class="col-sticky pick-col">
                <button class="pick" aria-pressed={on} aria-label="Chart of {groupText(g.names)}" title="Show this group in the charts" onclick={() => pick(row.id)}>{on ? '☑' : '☐'}</button>
              </td>
              {#each nameColumns as nc (nc.name)}
                {#if nc.name === 'host'}
                  {@const value = g.names.host ?? ''}
                  <EndpointCell link={value} behind={g.behind ?? ''} linked={isLink(value, known)} cls={cellClass('host')} filter={{ title: `Show only this ${HEADINGS.host.toLowerCase()}`, apply: () => question.only('host', value) }} />
                {:else}
                  {@const value = g.names[nc.name]}
                  <td class={cellClass(nc.name)}>
                    {#if value !== undefined}
                      <button class="part" title={`Show only this ${HEADINGS[nc.name].toLowerCase()}`} onclick={() => question.only(nc.name, value)}>{namePart(nc.name, value)}</button>
                    {/if}
                  </td>
                {/if}
              {/each}
              <td class={cellClass('count')} title={endsText(g.ends)}>{fmtInt(g.count)}{#if trouble.length}<div class="dim">{trouble.join(', ').replaceAll(', (', ' (')}</div>{/if}</td>
              <td class={cellClass('median')}>{secondsText(g.turn_s?.median)}</td>
              <td class={cellClass('p90')}>{secondsText(g.turn_s?.p90)}</td>
              <td class="time">
                {#if g.split}
                  <div class="split">
                    {#each PARTS as [part] (part)}{#if g.split[part] > 0}<div class="part-{part}" style="flex-grow:{g.split[part]}"></div>{/if}{/each}
                  </div>
                  <div class="dim">{splitText(g.split)}{#if g.read_may_wait > 0}<span title="For {fmtInt(g.read_may_wait)} of them the endpoint does not say how long they waited there"> (reading may include waiting)</span>{/if}</div>
                {/if}
              </td>
              <td class={cellClass('read')}>{speedText(g.read_tps)}</td>
              <td class={cellClass('write')}>{speedText(g.write_tps)}</td>
              <td class={cellClass('output')}>{countText(g.output_tokens)}</td>
            {/snippet}
          </SortableTable>
        </div>
      {/if}
    {:else if groups.status === 'loading'}
      <div class="skeleton row-skel"></div>
    {/if}
  </div>
</div>

<style>
  .choices,
  .legend {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--space-2) var(--space-3);
    margin: 0 0 var(--space-3);
  }
  .legend {
    font-size: 0.72rem;
    color: var(--text-dim);
  }
  .legend i {
    display: inline-block;
    width: 10px;
    height: 10px;
    margin-right: 4px;
    vertical-align: -1px;
  }
  .legend .line {
    height: 2px;
    vertical-align: 3px;
  }
  .legend .p90 {
    background: var(--accent);
  }
  .legend .median {
    background: var(--neutral);
  }
  .legend .lost {
    height: 5px;
    background: var(--red);
  }
  .note,
  ul {
    margin: 0;
    font-size: 0.78rem;
    color: var(--text-dim);
  }
  ul {
    padding-left: var(--space-4);
  }
  li {
    margin-bottom: var(--space-1);
    overflow-wrap: anywhere;
  }
  li strong {
    color: var(--text);
  }
  .pick-col {
    width: 3rem;
    text-align: center;
  }
  .pick,
  .part {
    font: inherit;
    padding: 0;
    background: none;
    border: 0;
    color: inherit;
    cursor: pointer;
    text-align: left;
    overflow-wrap: anywhere;
  }
  .part:hover {
    text-decoration: underline;
  }
  .pick:focus-visible,
  .part:focus-visible {
    outline: 2px solid var(--text-dim);
  }
  .dim {
    font-size: 0.65rem;
    color: var(--text-faint);
  }
  :global(table.history td.num) {
    white-space: nowrap;
  }
  /* What went wrong with the requests, under their count as on the Requests page. */
  :global(table.history td.num .dim) {
    white-space: normal;
    max-width: 24ch;
    margin-left: auto;
    overflow-wrap: anywhere;
  }
  .time {
    min-width: 160px;
  }
  .split {
    display: flex;
    gap: 2px;
    height: 10px;
  }
  .split div {
    flex-basis: 0;
    min-width: 0;
  }
  @media (max-width: 600px) {
    :global(table.requests .hide-narrow) {
      display: none;
    }
  }
</style>
