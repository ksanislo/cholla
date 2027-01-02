<script lang="ts">
  // Every model that any host has or the ranking names, against every host. What a host
  // does not say is shown as not known, which is something else than "no".
  import { models } from '../lib/stores/models.svelte';
  import SortableTable from '../components/SortableTable.svelte';
  import type { Column } from '../components/SortableTable.svelte';
  import StatusBanner from '../components/StatusBanner.svelte';
  import { clientsText, columnNote, twinNote, contextRange, coversText, hostNote, largestContext, markOf, markText, paramCount, settingsText, shownHosts, sizeBytes } from '../lib/models';
  import { stableId } from '../lib/dom-id';
  import { jumpToEndpoint } from '../lib/jump-to-endpoint';
  import type { CatalogueModel } from '../lib/types';

  interface ModelRow extends Record<string, unknown> {
    name: string;
    model: CatalogueModel;
  }

  // Mounted only when active (App.svelte does the routing). The payload is a large one, so
  // it is only asked for while the page is open.
  $effect(() => {
    models.start();
    return () => models.stop();
  });

  const loading = $derived(models.status === 'loading');
  const shown = $derived(shownHosts(models.data?.catalogue?.hosts ?? []));
  const hosts = $derived(shown.map((s) => s.host));
  const list = $derived(models.data?.catalogue?.models ?? []);
  const ranked = $derived(list.some((m) => m.level));
  const anyGuess = $derived(list.some((m) => m.guessed?.some((g) => g !== 'family')));
  const marks = $derived(new Set(list.flatMap((m) => shown.map((s) => markOf(m.marks, s)?.state))));
  const keyed = $derived(hosts.some((h) => h.clients));
  const limited = $derived(hosts.some((h) => settingsText(h)));

  const columns: Column[] = $derived([
    { key: 'name', label: 'Model', sortable: true, sticky: true },
    ...(ranked ? [{ key: 'level', label: 'Level', sortable: true, num: true, align: 'right', hideNarrow: true, title: 'Place in the model ranking, 1 is the best' } as Column] : []),
    { key: 'params', label: 'Params', sortable: true, num: true, hideNarrow: true },
    { key: 'size', label: 'Size', sortable: true, num: true, align: 'right', hideNarrow: true, title: 'Of its files' },
    { key: 'quant', label: 'Quant', sortable: true, hideNarrow: true },
    { key: 'context', label: 'Context', sortable: true, num: true, align: 'right', hideNarrow: true, title: 'The longest chat in tokens, as a range where endpoints differ' },
    { key: 'images', label: 'Images', sortable: true, num: true, hideNarrow: true, title: 'Whether it reads pictures' },
    ...hosts.map((h) => ({ key: `on:${h.id}`, label: h.name, note: columnNote(h), sortable: true, num: true, cls: 'model-host', title: h.via ? `An endpoint behind the linked gateway ${h.via}` : h.peer ? 'A linked gateway, with all its endpoints' : undefined })),
  ]);

  // undefined is what is not known, which the table puts last either way.
  function rowOf(m: CatalogueModel): ModelRow {
    const row: ModelRow = {
      name: m.name,
      model: m,
      level: m.level,
      params: paramCount(m.params) || undefined,
      size: sizeBytes(m.size),
      quant: m.quant || undefined,
      context: largestContext(m),
      images: m.images === undefined ? undefined : Number(m.images),
    };
    shown.forEach((s) => (row[`on:${s.host.id}`] = markText(markOf(m.marks, s), s.host).order));
    return row;
  }

  const about = (m: CatalogueModel, hostId: string) => m.hosts?.find((h) => h.id === hostId);
</script>

{#snippet guessable(m: CatalogueModel, field: string, text: string | undefined)}
  {#if text && m.guessed?.includes(field)}<em class="guess" title="Read from the model's name">{text}</em>{:else}{text || '—'}{/if}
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
      {#each Array(6) as _}<div class="skeleton row-skel" style="margin:6px 10px"></div>{/each}
    </div>
  {:else if list.length}
    <SortableTable {columns} rows={list.map(rowOf)} rowId={(r) => r.name} rowDomId={(r) => `model-${stableId(r.name)}`} tableClass="models">
      {#snippet rowSnippet({ row, cellClass })}
        {@const m = row.model}
        <td class="col-sticky model-name">
          <strong>{m.name}</strong>
          {#if m.aliases?.length}<div class="model-dim model-aliases">{m.aliases.join(', ')}</div>{/if}
          <div class="model-dim model-short">
            {#if m.level}level {m.level}{' · '}{/if}{#if m.params}{@render guessable(m, 'params', m.params)}{' · '}{/if}{#if m.size}{m.size}{' · '}{/if}{#if m.quant}{@render guessable(m, 'quant', m.quant)}{:else}quant unknown{/if}{#if contextRange(m)}{' · '}{contextRange(m)}{/if}{#if m.images}{' · '}images{/if}
          </div>
          {#if m.tasks?.length}<div class="model-dim model-tasks" title="Tasks of the ranking that it may answer">for {m.tasks.join(', ')}</div>{/if}
        </td>
        {#if ranked}<td class={cellClass('level')}>{m.level || '—'}</td>{/if}
        <td class={cellClass('params')}>
          {@render guessable(m, 'params', m.params)}
          {#if m.active_params}<div class="model-dim">{@render guessable(m, 'active_params', `${m.active_params} active`)}</div>{/if}
        </td>
        <td class={cellClass('size')}>{m.size || '—'}</td>
        <td class={cellClass('quant')}>{@render guessable(m, 'quant', m.quant)}</td>
        <td class={cellClass('context')}>{contextRange(m) || '—'}</td>
        <td class={cellClass('images')}>{m.images === undefined ? '—' : m.images ? 'yes' : 'no'}</td>
        {#each shown as s}
          {@const h = s.host}
          {@const mark = markOf(m.marks, s)}
          {@const cell = markText(mark, h, about(m, h.id))}
          <td class={cellClass(`on:${h.id}`)} data-mark={mark?.kept_away ?? mark?.state} title={cell.title}>
            {cell.text}{#if cell.more}{' '}<div class="model-dim">{cell.more}</div>{/if}
          </td>
        {/each}
      {/snippet}
    </SortableTable>

    <p class="models-note">
      {#if anyGuess}<em class="guess">Values in italics</em> are read from the model's name. {/if}
      {#if marks.has('unknown')}<strong>?</strong> means that the endpoint does not say whether it has the model. {/if}
      {#if marks.has('absent')}<strong>no</strong> means that it does not have it.{/if}
    </p>

    <div class="section" data-testid="models-hosts">
      <div class="section-head"><h3>Endpoints</h3></div>
      <div class="table-scroll">
        <table class="model-hosts">
          <thead>
            <tr>
              {#each ['Endpoint', 'State', 'Its list of models has', ...(limited ? ['Settings'] : []), ...(keyed ? ['Clients that may use it'] : [])] as label}
                <th><span class="sort-btn" style="cursor:default">{label}</span></th>
              {/each}
            </tr>
          </thead>
          <tbody>
            {#each hosts as h}
              <tr>
                <td><button type="button" class="host-link" data-endpoint-id={h.via_id ?? h.id} title="Open {h.via ?? 'it'} on the Endpoints page" onclick={() => jumpToEndpoint(h.via_id ?? h.id)}>{h.name}</button>{#if twinNote(h, hosts)}{' '}<span class="model-dim">{twinNote(h, hosts)}</span>{/if}</td>
                <td>{hostNote(h) || 'ready'}</td>
                <td class="host-text">{coversText(h)}</td>
                {#if limited}<td class="host-text">{settingsText(h) || '—'}</td>{/if}
                {#if keyed}<td class="host-text">{clientsText(h)}</td>{/if}
              </tr>
            {/each}
          </tbody>
        </table>
      </div>
    </div>
  {:else if models.hasData}
    <!-- Gated on hasData (data !== null), not just an empty list: a failed
         fetch also leaves that empty, and this text would then say "no
         models" next to StatusBanner's error, when the real story was "the
         request failed". -->
    <p class="panel-intro">No models discovered yet. Once backends respond to discovery, models will appear here.</p>
  {/if}
  </div>
</div>

<style>
  .guess {
    font-style: italic;
    color: var(--text-dim);
  }
  .models-note {
    margin: var(--space-2) 0 var(--space-4);
    font-size: 0.72rem;
    color: var(--text-dim);
  }
  .model-dim {
    font-size: 0.65rem;
    color: var(--text-faint);
    font-weight: normal;
  }
  /* Long names wrap, so that the sticky column leaves room for the others. */
  .model-name {
    min-width: 150px;
    max-width: 260px;
    overflow-wrap: anywhere;
    white-space: normal;
  }
  .model-short {
    display: none;
  }
  :global(table.models .model-host) {
    white-space: normal;
    min-width: 90px;
    max-width: 130px;
    overflow-wrap: break-word;
  }
  [data-mark='loaded'] {
    color: var(--accent);
  }
  [data-mark='absent'],
  [data-mark='unknown'],
  [data-mark='offline'] {
    color: var(--text-faint);
  }
  table.model-hosts {
    min-width: 0;
  }
  .host-text {
    white-space: normal;
    overflow-wrap: anywhere;
  }
  .host-link {
    cursor: pointer;
    background: transparent;
    border: none;
    padding: 0;
    font: inherit;
    color: inherit;
    text-decoration: underline;
    text-underline-offset: 2px;
  }
  .host-link:hover {
    color: var(--accent);
  }
  .host-link:focus-visible {
    outline: var(--focus-ring);
    outline-offset: 1px;
  }
  @media (max-width: 600px) {
    :global(table.models .hide-narrow) {
      display: none;
    }
    :global(table.models) {
      min-width: 0;
    }
    .model-short {
      display: block;
    }
    .model-name {
      min-width: 140px;
      max-width: 170px;
    }
  }
</style>
