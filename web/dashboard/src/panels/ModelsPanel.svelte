<script lang="ts">
  import { models } from '../lib/stores/models.svelte';
  import SortableTable from '../components/SortableTable.svelte';
  import type { Column, SortState } from '../components/SortableTable.svelte';
  import StatusBanner from '../components/StatusBanner.svelte';
  import { fmtAgo } from '../lib/format';
  import { contextRange, hostState, speedRange, hostText, largest, paramCount, slotRange } from '../lib/models';
  import { stableId } from '../lib/dom-id';
  import { jumpToEndpoint } from '../lib/jump-to-endpoint';
  import { getNow as liveNow } from '../lib/clock.svelte';
  import type { ModelSummary } from '../lib/types';

  // View-model row: the contract row plus derived numeric fields the table
  // sorts on (size_bytes from the size string, endpoints_count from the
  // endpoints list length). Omit+intersect so the row type flows through a
  // mapped type, which picks up the implicit index signature required by
  // SortableTable's `Row extends Record<string, unknown>` constraint; a
  // plain `ModelSummary & {...}` intersection does not.
  type ModelRow = Omit<ModelSummary, never> & {
    params_count: number;
    size_bytes: number;
    context_max: number;
    images_known: number;
    slots_max: number;
    write_max: number;
    level_order: number;
    endpoints_count: number;
  };

  const loading = $derived(models.status === 'loading');
  // Mounted only when active (App.svelte does the routing).

  // This panel owns the models store lifecycle. The models payload is
  // the heaviest (detailed+group), so it must only poll while Models is open.
  // start() fires an immediate tick on mount; stop() deactivates and aborts
  // any in-flight request on unmount.
  $effect(() => {
    models.start();
    return () => models.stop();
  });

  // Detailed+group form: model_groups is populated. Fall back to recent_models
  // if the backend didn't honour the query params.
  const groups = $derived(models.data?.model_groups ?? []);
  const flatRecent = $derived(models.data?.recent_models ?? []);

  // Re-evaluated each tick so last_seen_at stays "Xs ago" live.
  const now = $derived(liveNow());

  // Discovery-only columns. Per-model traffic figures (requests/success/
  // p95/p99) are intentionally absent: nothing on the proxy path populates
  // them, so they would always read zero and mislead the operator. Wiring
  // that up on the proxy path is deferred to a later change.
  const ranked = $derived([...groups.flatMap((g) => g.models), ...flatRecent].some((m) => m.level));
  const timed = $derived([...groups.flatMap((g) => g.models), ...flatRecent].some((m) => speedRange(m)));
  const columns: Column[] = $derived([
    { key: 'name', label: 'Model', sortable: true, sticky: true },
    { key: 'params_count', label: 'Params', sortable: true, num: true },
    { key: 'quant', label: 'Quant', sortable: true },
    { key: 'size_bytes', label: 'Size', sortable: true, num: true, align: 'right' },
    { key: 'context_max', label: 'Context', sortable: true, num: true, align: 'right', title: 'The longest chat in tokens, as a range where hosts differ' },
    { key: 'images_known', label: 'Images', sortable: true, num: true, hideNarrow: true, title: 'Whether it reads pictures' },
    { key: 'slots_max', label: 'Slots', sortable: true, num: true, align: 'right', hideNarrow: true, title: 'Requests at once per host, as a range where hosts differ' },
    ...(timed ? [{ key: 'write_max', label: 'Tokens/s', sortable: true, num: true, align: 'right', hideNarrow: true, title: 'Read / written for one chat, as ranges where hosts differ' } as Column] : []),
    ...(ranked ? [{ key: 'level_order', label: 'Level', sortable: true, num: true, align: 'right', hideNarrow: true, title: 'Place in the model ranking, 1 is the best' } as Column] : []),
    { key: 'endpoints_count', label: 'Endpoints', sortable: true, num: true, align: 'right' },
    { key: 'last_seen_at', label: 'Last seen', sortable: false, hideNarrow: true },
  ]);

  const missing = $derived(models.data?.ranked_on_no_host ?? []);
  const anyGuess = $derived([...groups.flatMap((g) => g.models), ...flatRecent].some((m) => m.guessed?.some((g) => g !== 'family')));

  // Derive a numeric size for sort/aria from the model's own size string.
  // Previously this preferred a summed per_endpoint bytes total, but
  // per_endpoint has no prior art in the backend response and was cut.
  function sizeBytesOf(m: ModelSummary): number {
    if (!m.size) return 0;
    const u: Record<string, number> = { B: 1, KB: 1024, MB: 1024 ** 2, GB: 1024 ** 3, TB: 1024 ** 4, PB: 1024 ** 5 };
    const match = String(m.size).match(/^([\d.]+)\s*(B|KB|MB|GB|TB|PB)$/);
    return match ? parseFloat(match[1]) * u[match[2]] : 0;
  }

  function normalise(m: ModelSummary): ModelRow {
    return {
      ...m,
      params_count: paramCount(m.params),
      context_max: largest(m.hosts, 'context'),
      images_known: m.images === undefined ? 0 : m.images ? 2 : 1,
      slots_max: largest(m.hosts, 'slots'),
      write_max: largest(m.hosts, 'write_tps'),
      level_order: m.level || Number.MAX_SAFE_INTEGER, // unranked after the last level
      size_bytes: sizeBytesOf(m),
      endpoints_count: m.endpoints?.length ?? 0,
    };
  }

  // Pill click-through delegates to the shared jumpToEndpoint helper
  // (lib/jump-to-endpoint). Endpoint display names are legitimately
  // non-unique (EndpointsPanel.dup-names.test), so the target must be keyed
  // on the per-model endpoint_ids array, not a name->id lookup. The backend
  // sorts endpoint_ids positionally against endpoints, so endpoints[i] is
  // hosted on endpoint_ids[i]. The helper owns the retry/scroll/focus/flash
  // concerns; see its header comment for the first-navigation fetch race.

  // Group order: alphabetical, with "unknown" pushed to the end (matches backend).
  function groupOrder(g: typeof groups): typeof groups {
    return [...g].sort((a, b) => {
      if (a.family === 'unknown') return 1;
      if (b.family === 'unknown') return -1;
      return a.family < b.family ? -1 : a.family > b.family ? 1 : 0;
    });
  }

  // rowKey is the each-key for the flat path; domId is the DOM id attribute
  // the grouped view sets manually below. Both use the collision-resistant stableId hash
  // (lib/dom-id) rather than the old punctuation-stripping slug, so two
  // model names that collide once slugged ("qwen3:8b" vs a hypothetical
  // "qwen3-8b") cannot resolve to the same DOM id. SortableTable additionally
  // disambiguates any each-key collision as a last line of defence.
  function rowKey(m: ModelRow): string {
    return m.name;
  }
  function domId(m: ModelRow): string {
    return `model-${stableId(m.name)}`;
  }

  const orderedGroups = $derived(groupOrder(groups));

  // Empty rows literal typed against ModelRow so the generic table infers
  // Row = ModelRow. Without this, `rows={[]}` collapses inference to `never`
  // and the groupSnippet's sortRows(list: never[]) cannot accept the
  // normalised model list.
  const emptyRows: ModelRow[] = [];
  const flatInitialSort: SortState = { key: 'name', dir: 'asc' };
</script>

{#snippet guessable(text: string, guessed: boolean | undefined)}
  {#if guessed}<em class="guess" title="Read from the model's name">{text}</em>{:else}{text}{/if}
{/snippet}

{#snippet cells(m: ModelRow, cellClass: (key: string) => string)}
  <td class="col-sticky model-name">
    <strong>{m.name}</strong>
    {#if m.aliases?.length}
      <div class="model-aliases">{m.aliases.join(', ')}</div>
    {/if}
    {#if m.tasks?.length}
      <div class="model-aliases model-tasks" title="Tasks of the ranking that it may answer">for {m.tasks.join(', ')}</div>
    {/if}
  </td>
  <td>
    {@render guessable(m.params || '—', m.guessed?.includes('params'))}
    {#if m.active_params}
      <div class="model-aliases">{@render guessable(`${m.active_params} active`, m.guessed?.includes('active_params'))}</div>
    {/if}
  </td>
  <td>{@render guessable(m.quant || '—', m.guessed?.includes('quant'))}</td>
  <td class={cellClass('size_bytes')}>{m.size || '—'}</td>
  <td class={cellClass('context_max')}>{contextRange(m) || '—'}</td>
  <td class={cellClass('images_known')}>{m.images === undefined ? '—' : m.images ? 'yes' : 'no'}</td>
  <td class={cellClass('slots_max')}>{slotRange(m) || '—'}</td>
  {#if timed}<td class={cellClass('write_max')}>{speedRange(m) || '—'}</td>{/if}
  {#if ranked}<td class={cellClass('level_order')}>{m.level || '—'}</td>{/if}
  <td class={cellClass('endpoints_count')}>
    {#if m.endpoints?.length}
      <div class="endpoint-pills">
        {#each m.endpoints as ep, i}
          {@const id = m.endpoint_ids?.[i]}
          {@const host = id ? m.hosts?.find((h) => h.id === id) : undefined}
          {@const state = hostState(host)}
          {#if id}
            <button
              type="button"
              class="pill pill-link"
              data-endpoint-id={id}
              data-model-state={host?.state}
              title={[`Open ${ep} in the Endpoints panel`, hostText(host)].filter(Boolean).join(' · ')}
              onclick={() => jumpToEndpoint(id)}
            >{ep}{#if state}{' '}<span class="host-state">{state}</span>{/if}</button>
          {:else}
            <span class="pill">{ep}</span>
          {/if}
        {/each}
      </div>
    {:else}
      <span class="dash">0</span>
    {/if}
  </td>
  <td class={cellClass('last_seen_at')}>{fmtAgo(m.last_seen_at, now) || 'never'}</td>
{/snippet}

<div
  id="panel-models"
  class="panel is-active"
  role="tabpanel"
  aria-labelledby="tab-models"
  tabindex="0"
>
  <StatusBanner store={models} />

  <!-- data-state lives on this inner wrapper, not the panel root: opacity/
       filter on an ancestor compound down the subtree, so putting it on the
       root would also dim the StatusBanner and its retry control - the UI
       the operator needs most during an outage. -->
  <div
    class="panel-data"
    data-state={models.status === 'error' || models.status === 'stale' ? models.status : null}
  >
  {#if loading}
    <div class="table-scroll"><div class="scroll-hint">loading…</div>
      {#each Array(6) as _, i}<div class="skeleton row-skel" style="margin:6px 10px"></div>{/each}
    </div>
  {:else if orderedGroups.length}
    <SortableTable
      {columns}
      rows={emptyRows}
      initialSort={null}
      showScrollHint={true}
      tableClass="models"
    >
      {#snippet groupSnippet({ sortRows, cellClass })}
        <!-- The grouped layout is rendered by iterating families here; each
             group's own row list is run through sortRows() so a header click
             (which flips the table's aria-sort) actually reorders rows,
             instead of only flipping the indicator. -->
        {#each orderedGroups as group (group.family)}
          {@const normalised = group.models.map(normalise)}
          {@const sorted = sortRows(normalised)}
          <tr class="family-row">
            <th colspan={columns.length} scope="rowgroup">
              {group.family}
              <span class="family-count">{group.model_count} model{group.model_count === 1 ? '' : 's'} · {group.endpoints.length} endpoint{group.endpoints.length === 1 ? '' : 's'}</span>
            </th>
          </tr>
          {#each sorted as m (m.name)}
            <tr id={domId(m)}>
              {@render cells(m, cellClass)}
            </tr>
          {/each}
        {/each}
      {/snippet}
    </SortableTable>
  {:else if flatRecent.length}
    <SortableTable {columns} rows={flatRecent.map(normalise)} initialSort={flatInitialSort} rowId={rowKey} tableClass="models">
      {#snippet rowSnippet({ row: m, cellClass })}
        {@render cells(m, cellClass)}
      {/snippet}
    </SortableTable>
  {:else if models.hasData}
    <!-- Gated on hasData (data !== null), not just "groups/flatRecent are
         empty": a failed fetch also leaves both empty, and without this
         guard the empty-state copy rendered alongside StatusBanner's error,
         telling the operator "no models" when the real story was "the
         request failed". -->
    <p class="panel-intro">No models discovered yet. Once backends respond to discovery, models will appear here.</p>
  {/if}
  {#if anyGuess}<p class="models-note"><em class="guess">Values in italics</em> are read from the model's name.</p>{/if}
  {#if missing.length}
    <p class="models-note ranked-missing">Ranked, on no host: {missing.join(', ')}</p>
  {/if}
  </div>
</div>

<style>
  /* Clickable pill: visually identical to the plain span pill at rest, with a
     quiet accent hover and the shared focus ring so keyboard users see where
     focus landed. Background/font reset because <button> ships its own. */
  .pill-link {
    cursor: pointer;
    background: transparent;
    font: inherit;
  }
  .pill-link:hover {
    color: var(--accent);
    border-color: var(--accent);
  }
  .pill-link:focus-visible {
    outline: var(--focus-ring);
    outline-offset: 1px;
  }
  .guess {
    font-style: italic;
    color: var(--text-dim);
  }
  .host-state {
    color: var(--text-faint);
  }
  [data-model-state='loaded'] {
    border-color: var(--accent);
  }
  .models-note {
    margin: var(--space-2) 0 0;
    font-size: 0.72rem;
    color: var(--text-dim);
    overflow-wrap: anywhere;
  }
  /* Long names wrap, so that the sticky column leaves room for the others. */
  .model-name {
    min-width: 150px;
    max-width: 320px;
    overflow-wrap: anywhere;
  }
  @media (max-width: 600px) {
    :global(table.models .hide-narrow) {
      display: none;
    }
    :global(table.models) {
      min-width: 640px;
    }
    .model-name {
      min-width: 120px;
      max-width: 150px;
    }
  }
  /* Quiet alias subtext under the model name in the sticky cell. */
  .model-aliases {
    font-size: 0.65rem;
    color: var(--text-faint);
    font-weight: normal;
  }
</style>
