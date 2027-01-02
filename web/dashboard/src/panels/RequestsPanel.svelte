<script lang="ts">
  // What every request does now, and how long the turns of each model take on each
  // host. The table is ordered by time per turn: a model that says less can be the
  // faster one with fewer tokens per second.
  import SortableTable, { type Column, type SortState } from '../components/SortableTable.svelte';
  import StatusBanner from '../components/StatusBanner.svelte';
  import { requests } from '../lib/stores/requests.svelte';
  import { endpoints } from '../lib/stores/endpoints.svelte';
  import { queue } from '../lib/stores/queue.svelte';
  import { classesText, countText, DASH, endsText, endText, hostSortKey, hostText, leftOutText, notStartedByClient, notStartedText, promptText, secondsText, speedText, timesText, timesTitle } from '../lib/requests';
  import { fmtAgo, fmtInt, fmtUntil } from '../lib/format';
  import { getNow } from '../lib/clock.svelte';
  import type { RequestSummary } from '../lib/types';

  $effect(() => {
    requests.start();
    queue.start();
    endpoints.start();
    return () => {
      requests.stop();
      queue.stop();
      endpoints.stop();
    };
  });

  const now = $derived(getNow());
  const data = $derived(requests.data);
  const known = $derived(endpoints.data?.endpoints ?? []);

  // Whether a name is a linked gateway: the machine that answers is behind it, and the name
  // is only ever a note, never the host. The endpoints list is what says which is which.
  const isLink = (name: string): boolean => name !== '' && known.some((e) => e.name === name && e.peer);

  interface SummaryRow extends Record<string, unknown> {
    id: string;
    name: string;
    host: string;
    count: number;
    turn: number | undefined; // the table puts what is not known last
    summary: RequestSummary;
  }

  function rowOf(s: RequestSummary): SummaryRow {
    return {
      // The machine behind the link is part of what makes a line its own.
      id: JSON.stringify([s.model, s.host, s.behind, s.task]),
      name: s.model || s.task || 'unknown model',
      host: hostSortKey(s.host, s.behind),
      summary: s,
      count: s.count,
      turn: s.turn_s?.mean,
      median: s.turn_s?.median,
      p90: s.turn_s?.p90,
      output: s.output_tokens?.mean,
      read: s.read_tps,
      write: s.write_tps,
      chat: s.chat_s?.mean,
      estimate: s.estimate?.seconds,
    };
  }

  const number = { sortable: true, num: true, align: 'right' } as const;
  const shared: Column[] = [
    { key: 'count', label: 'Turns', ...number, title: 'Requests that ended; those that failed, were given up, or whose end is unknown are left out of all other columns' },
    { key: 'turn', label: 'Time per turn', ...number, title: 'Mean, from the arrival of a request to the end of its answer' },
    { key: 'median', label: 'Median', ...number, hideNarrow: true, title: 'Half of the turns took less' },
    { key: 'p90', label: '90%', ...number, hideNarrow: true, title: 'Nine of ten turns took less' },
    { key: 'output', label: 'Tokens per turn', ...number, title: 'Mean output, with thinking' },
    { key: 'read', label: 'Read/s', ...number, hideNarrow: true, title: 'Prompt tokens per second, without those that were cached. Only from hosts that report how long they read' },
    { key: 'write', label: 'Write/s', ...number, hideNarrow: true, title: 'Output tokens per second' },
    { key: 'chat', label: 'Time per chat', ...number, hideNarrow: true, title: 'Mean of all turns of a chat together' },
  ];
  const modelColumns: Column[] = [
    { key: 'name', label: 'Model', sortable: true, sticky: true },
    { key: 'host', label: 'Endpoint', sortable: true, title: 'The endpoint that answered, and the peer it was reached through' },
    ...shared,
    { key: 'estimate', label: 'Estimate', ...number, hideNarrow: true, title: "A turn with the model's usual prompt, from this host's speeds" },
  ];
  const taskColumns: Column[] = [{ key: 'name', label: 'Task', sortable: true, sticky: true }, ...shared];
  const fastest: SortState = { key: 'turn', dir: 'asc' };
</script>

<!-- The same markup as in SortableTable, whose padding is on what is inside the th. -->
{#snippet headings(columns: [label: string, cls?: string][])}
  {#each columns as [label, cls]}<th class={cls}><span class="sort-btn" style="cursor:default">{label}</span></th>{/each}
{/snippet}

{#snippet hostCell(link: string, behind: string)}
  {@const linked = isLink(link)}
  <td class="request-party" title={hostText(link, behind, linked)}>{behind || (!linked && link) || DASH}{' '}{#if behind || linked}<div class="request-dim request-via">via peer {link}</div>{/if}</td>
{/snippet}

{#snippet summaryTable(rows: SummaryRow[], columns: Column[], ofModels: boolean)}
  <SortableTable {columns} {rows} initialSort={fastest} rowId={(r) => r.id} tableClass="requests">
    {#snippet rowSnippet({ row, cellClass })}
      {@const s = row.summary}
      <td class="col-sticky request-name"><strong>{row.name}</strong></td>
      {#if ofModels}{@render hostCell(s.host, s.behind)}{/if}
      <td class={cellClass('count')} title={endsText(s.ends)}>{fmtInt(s.count)}{#if leftOutText(s.ends)}<div class="request-dim">{leftOutText(s.ends)}</div>{/if}</td>
      <td class={cellClass('turn')} title={classesText(s.classes)}>{secondsText(s.turn_s?.mean)}</td>
      <td class={cellClass('median')}>{secondsText(s.turn_s?.median)}</td>
      <td class={cellClass('p90')}>{secondsText(s.turn_s?.p90)}</td>
      <td class={cellClass('output')} title={s.output_tokens && `median ${countText(s.output_tokens.median)}, 90% below ${countText(s.output_tokens.p90)}`}>{countText(s.output_tokens?.mean)}</td>
      <td class={cellClass('read')}>{speedText(s.read_tps)}</td>
      <td class={cellClass('write')}>{speedText(s.write_tps)}</td>
      <td class={cellClass('chat')} title={s.chat_s && `${fmtInt(s.chat_s.samples)} chats, ${s.turns_per_chat?.mean.toFixed(1)} turns each`}>{secondsText(s.chat_s?.mean)}</td>
      {#if ofModels}<td class={cellClass('estimate')} title={s.estimate && `from ${fmtInt(s.estimate.samples)} turns`}>{secondsText(s.estimate?.seconds)}</td>{/if}
    {/snippet}
  </SortableTable>
{/snippet}

<div id="panel-requests" class="panel is-active" role="tabpanel" aria-labelledby="tab-requests" tabindex="0">
  <StatusBanner store={requests} />
  <div class="panel-data" data-state={requests.status === 'error' || requests.status === 'stale' ? requests.status : null}>
    {#if data}
      <div class="section" data-testid="requests-live">
        <div class="section-head"><h3>Now</h3><span class="section-note">{fmtInt(data.live.length)} request{data.live.length === 1 ? '' : 's'}</span></div>
        {#if data.live.length > 0}
          <div class="table-scroll">
            <table class="requests">
              <thead>
                <tr>{@render headings([['State'], ['Model'], ['Endpoint'], ['Client'], ['Since', 'align-right'], ['Prompt', 'align-right hide-narrow'], ['Output', 'align-right'], ['Write/s', 'align-right hide-narrow']])}</tr>
              </thead>
              <tbody>
                {#each data.live as r}
                  <tr>
                    <td data-request-state={r.state}>{r.state}{#if r.waits_for}<div class="request-dim" title="What is loaded there cannot answer this request, and other chats have used it lately. It is replaced when they have been quiet for long enough">for recent chats with {r.waits_for.model} on {r.waits_for.host}, over {fmtUntil(r.waits_for.until, now)}</div>{/if}{#if r.attempts > 1}<div class="request-dim">attempt {r.attempts}</div>{/if}</td>
                    <td class="request-name"><strong>{r.model || DASH}</strong>{#if r.task}<div class="request-dim">for {r.task}</div>{/if}</td>
                    {@render hostCell(r.host, r.behind)}
                    <td class="request-party" title={r.client}>{r.client || DASH}</td>
                    <td class="num align-right">{secondsText(r.total_s)}</td>
                    <td class="num align-right hide-narrow">{promptText(r)}</td>
                    <td class="num align-right">{countText(r.output_tokens)}</td>
                    <td class="num align-right hide-narrow">{speedText(r.write_tps)}</td>
                  </tr>
                {/each}
              </tbody>
            </table>
          </div>
        {/if}
        {#if queue.data?.since}
          <p class="request-refusals" data-testid="requests-refusals" title="Requests that never got to a host. They are in none of the tables">
            Since {fmtAgo(queue.data.since, now)}: {notStartedText(queue.data) || 'none refused or given up while waiting'}{#each notStartedByClient(queue.data) as client}{' · '}{client}{/each}
          </p>
        {/if}
      </div>

      {#if data.kept === 0}
        <p class="panel-intro">No request has ended since {fmtAgo(data.since, now) || 'the start'}. How long turns take is shown here once some have.</p>
      {:else}
        <div class="section" data-testid="requests-models">
          <div class="section-head">
            <h3>Models</h3>
            <span class="section-note">the last {fmtInt(data.kept)} requests, counted since {fmtAgo(data.since, now)}</span>
          </div>
          {@render summaryTable(data.models.map(rowOf), modelColumns, true)}
        </div>

        {#if data.tasks.length > 0}
          <div class="section" data-testid="requests-tasks">
            <div class="section-head"><h3>Tasks</h3></div>
            {@render summaryTable(data.tasks.map(rowOf), taskColumns, false)}
          </div>
        {/if}

        <div class="section" data-testid="requests-recent">
          <div class="section-head"><h3>Last ended</h3></div>
          <div class="table-scroll">
            <table class="requests">
              <thead>
                <tr>{@render headings([['Ended'], ['Model'], ['Endpoint'], ['Client'], ['With'], ['Took', 'align-right'], ['Wait / read / write', 'align-right hide-narrow'], ['Prompt', 'align-right hide-narrow'], ['Output', 'align-right']])}</tr>
              </thead>
              <tbody>
                {#each data.recent as r}
                  <tr>
                    <td>{fmtAgo(r.ended, now)}</td>
                    <td class="request-name"><strong>{r.model || DASH}</strong>{#if r.task}<div class="request-dim">for {r.task}</div>{/if}</td>
                    {@render hostCell(r.host, r.behind)}
                    <td class="request-party" title={r.client}>{r.client || DASH}</td>
                    <td>{r.end === 'unknown' ? 'unknown' : endText(r.end)}</td>
                    <td class="num align-right">{secondsText(r.total_s)}</td>
                    <td class="num align-right hide-narrow" title={timesTitle(r)}>{timesText(r)}{#if r.paused_s}<div class="request-dim">paused {secondsText(r.paused_s)}</div>{/if}</td>
                    <td class="num align-right hide-narrow">{promptText(r)}</td>
                    <td class="num align-right">{countText(r.output_tokens)}{#if r.thinking_tokens}<div class="request-dim">{fmtInt(r.thinking_tokens)} thinking</div>{/if}</td>
                  </tr>
                {/each}
              </tbody>
            </table>
          </div>
        </div>
      {/if}
    {:else if requests.status === 'loading'}
      <div class="skeleton row-skel"></div>
    {/if}
  </div>
</div>

<style>
  .request-name {
    min-width: 120px;
    max-width: 320px;
    overflow-wrap: anywhere;
  }
  /* Both may be up to 200 characters long. */
  .request-party {
    max-width: 160px;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .request-dim {
    font-size: 0.65rem;
    color: var(--text-faint);
  }
  .request-via {
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .request-refusals {
    margin: var(--space-2) 0 0;
    font-size: 0.72rem;
    color: var(--text-dim);
    overflow-wrap: anywhere;
  }
  [data-request-state='writing'] {
    color: var(--accent);
  }
  @media (max-width: 600px) {
    :global(table.requests .hide-narrow) {
      display: none;
    }
  }
</style>
