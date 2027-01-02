<script lang="ts">
  // What the fleet is doing: links, a card per host, clients and the queue, and
  // the model ranking. Each part is hidden while its feature is off or has never
  // answered. Read-only.
  import StatusTag from '../components/StatusTag.svelte';
  import { endpoints } from '../lib/stores/endpoints.svelte';
  import { overview } from '../lib/stores/overview.svelte';
  import { queue } from '../lib/stores/queue.svelte';
  import { settings } from '../lib/stores/settings.svelte';
  import { allowedText, cardsText, classText, clientLabel, hardwareText, hostCards, levelText, loadText, looseLinks, modelStateText, nameVia, partyOf, partyText, pausedText, places, rankingLevels, recentEmptyText, recentLastText, recentParts, recentTitle, shortWait, unansweredTasks, versionWarning, dayText, viaText } from '../lib/fleet';
  import { fmtAgo, fmtClock, fmtDuration, fmtInt } from '../lib/format';
  import { issueList } from '../lib/herd';
  import { jumpToEndpoint } from '../lib/jump-to-endpoint';
  import { getNow } from '../lib/clock.svelte';
  import type { HoldStatus, SiteLink } from '../lib/types';

  // The panel around this owns the endpoints store.
  $effect(() => {
    queue.start();
    return () => queue.stop();
  });

  const now = $derived(getNow());
  const list = $derived(endpoints.data?.endpoints ?? []);
  const links = $derived(settings.data?.links ?? []);
  const cards = $derived(hostCards(list, queue.data, links));
  // A linked gateway is no host, and may have the name of one behind it.
  const sections = $derived(
    [
      { id: 'hosts', title: 'Endpoints', cards: cards.filter((c) => !c.endpoint.peer) },
      { id: 'peers', title: 'Peers', cards: cards.filter((c) => c.endpoint.peer) },
    ].filter((s) => s.cards.length > 0)
  );
  const otherRelease = $derived(versionWarning(list, overview.data?.system?.version));
  const loose = $derived(looseLinks(links, cards));
  const ranking = $derived(endpoints.data?.model_ranking);
  const config = $derived(endpoints.data?.config);
  const unknown = $derived(endpoints.data?.unknown_names);
  const levels = $derived(ranking ? rankingLevels(ranking, list) : []);
  const unanswered = $derived(ranking ? unansweredTasks(ranking) : []);
  const clients = $derived(queue.data?.clients ?? []);
  const showClients = $derived(!!queue.data && (queue.data.enabled || clients.length > 0));

  const degraded = (s: string) => (s === 'error' || s === 'stale' ? s : null);
</script>

{#snippet pageLink(link: SiteLink)}
  <a class="site-link" href={link.url} target="_blank" rel="noopener noreferrer">{link.name}</a>
{/snippet}

{#snippet holdReasons(holds: HoldStatus[] | undefined)}
  {#each holds ?? [] as hold}
    <div class="card-hold" title={hold.path}>
      {hold.note || 'no reason given'}{#if hold.since}{' · '}since {fmtAgo(hold.since, now)}{/if}
    </div>
  {/each}
{/snippet}

{#if loose.length > 0}
  <nav class="site-links" aria-label="Other pages">
    {#each loose as link}{@render pageLink(link)}{/each}
  </nav>
{/if}

{#if config?.error || config?.needs_restart?.length}
  <div class="section" data-testid="fleet-config">
    {#if config.error}
      <div class="banner stale" role="alert">
        <span class="glyph" aria-hidden="true">◐</span>
        <span class="banner-message">The config file cannot be used, the clients and endpoints read {fmtAgo(config.loaded_at, now)} stay in force: {config.error}</span>
      </div>
    {/if}
    {#if config.needs_restart?.length}
      <div class="banner stale" role="status">
        <span class="banner-message">Changed in the config file, but only used after a restart: {config.needs_restart.join(', ')}</span>
      </div>
    {/if}
  </div>
{/if}

{#each sections as section (section.id)}
  <div class="section" data-testid="fleet-{section.id}">
    <div class="section-head"><h3>{section.title}</h3></div>
    {#if otherRelease && section.id === 'peers'}
      <div class="banner stale" role="status" data-testid="version-warning">
        <span class="glyph" aria-hidden="true">◐</span>
        <span class="banner-message">{otherRelease}</span>
      </div>
    {/if}
    <div class="card-grid" data-state={degraded(endpoints.status)}>
      {#each section.cards as { endpoint: e, load, links: pages, via, viaLoad }, i (`${e.id}-${i}`)}
        <!-- A linked gateway whose hosts have cards is only the way to them. -->
        {@const linkOnly = !!e.hosts?.length}
        <!-- What the host says about itself, or the gateway before it. Holds from here are not that. -->
        {@const state = linkOnly ? undefined : !via && e.paused === 'held' ? e.host_paused : e.paused}
        <article class="fleet-card" aria-label={via ? nameVia(e, via) : e.name}>
          <header>
            <button type="button" class="card-name" title="Open {(via ?? e).name} in the Endpoints panel" onclick={() => jumpToEndpoint((via ?? e).id ?? (via ?? e).url ?? (via ?? e).name)}>{e.name}</button>
            <StatusTag status={e.status} issues={issueList(e.issues)} />
          </header>

          {#if via}
            <div class="card-dim"><span class="card-via" title="This endpoint is behind the linked gateway {via.name}, which decides what runs on it">{viaText(via)}</span></div>
          {/if}

          {#if linkOnly}
            {#if e.paused}<div class="card-pause"><strong>{pausedText(e.paused)}</strong></div>{/if}
          {:else if (via ?? e).paused === 'held'}
            <div class="card-pause" title="Only this Cholla keeps to this hold. It is no state of the endpoint, and others may still use it">
              <strong>{pausedText('held')}</strong>, gets no new requests from this Cholla
              {@render holdReasons((via ?? e).holds)}
            </div>
          {:else if via?.paused && !e.paused}
            <div class="card-pause"><strong>{via.paused}</strong>, gets no new requests</div>
          {/if}

          {#if state === 'held' && via}
            <div class="card-pause"><strong>{pausedText('held', `peer ${via.name}`)}</strong>, which sends it no new requests</div>
          {:else if state}
            <div class="card-pause">
              <strong>{modelStateText(state, e)}</strong>{#if loadText(e.host, now)}{' '}({loadText(e.host, now)}){/if}, takes no new requests
              {#if e.host?.blocked?.reason}<div class="card-hold">{e.host.blocked.reason}{#if e.host.blocked.since}{' · '}since {fmtAgo(e.host.blocked.since, now)}{/if}</div>{/if}
            </div>
          {/if}

          {#if e.host?.error && !linkOnly}
            <div class="card-hold">last load failed{#if e.host.error.at}{' '}{fmtAgo(e.host.error.at, now)}{/if}: {e.host.error.message || e.host.error.code || 'no reason given'}</div>
          {/if}

          {#if e.loaded_models && !linkOnly}
            <ul class="card-models">
              {#each e.loaded_models as m}
                {@const level = levelText(m.model, m.tier, ranking)}
                <li>
                  <span class="model-name">{m.model}</span>
                  <span class="card-dim">
                    {#if level}{level}{' · '}{/if}{m.in_use ? 'in use' : 'idle'}{#if m.loaded_since}{' · '}loaded {fmtAgo(m.loaded_since, now)}{/if}{#if m.goes_back_to && m.goes_back_at}{' · '}goes back to {m.goes_back_to} {Date.parse(m.goes_back_at) > now ? `at ${fmtClock(m.goes_back_at)}` : 'once nobody uses it'}{/if}
                  </span>
                </li>
              {:else}
                <li class="card-dim">no model loaded</li>
              {/each}
            </ul>
          {/if}

          {#if e.models_from && !linkOnly}
            <div class="card-dim" title="Its models are those that it listed then">not seen since this Cholla was started, last on {dayText(e.models_from)}</div>
          {/if}

          {#if e.recent && !linkOnly}
            {@const p = e.recent}
            {@const last = recentLastText(p, now)}
            <div class="card-places" data-testid="card-recent" title={recentTitle(p)}>
              {#if p.turns > 0}
                <span>{#each recentParts(p) as part, i}{#if i > 0}<span class="card-dim">{' · '}</span>{/if}<strong>{part.number}</strong> <span class="card-dim">{part.words}</span>{/each}</span>
              {:else}
                <span>{recentEmptyText(p)}{#if last}<span class="card-dim">{' · '}{last}</span>{/if}</span>
              {/if}
            </div>
          {/if}

          {#if load && !linkOnly}
            {@const p = places(load)}
            <div class="card-places">
              <span><strong>{p.text}</strong> {load.max_active > 0 ? 'places busy' : 'running, no limit'}</span>
              {#if load.max_active > 0}
                <div class="places-bar" aria-hidden="true">
                  <span class="own" style:width="{p.own}%"></span><span class="others" style:width="{p.others}%"></span><span class="free" style:width="{100 - p.own - p.others - p.reserved}%"></span><span class="reserved" style:width="{p.reserved}%"></span>
                </div>
              {/if}
              {#if p.detail}<span class="card-dim">{p.detail}</span>{/if}
            </div>
          {/if}

          {#if via && e.share}
            <div class="card-places" title="What the gateway there allows this Cholla of the endpoint, of all it has">
              <span><strong>{e.share.in_use} / {e.share.places}</strong> in use of the places allowed here</span>
            </div>
          {/if}

          {#if via && allowedText(via, viaLoad)}
            <div class="card-dim">{allowedText(via, viaLoad)}</div>
          {/if}

          {#if e.hosts?.length}
            <div class="card-dim">its host{e.hosts.length === 1 ? '' : 's'}: {e.hosts.map((h) => h.name).join(', ')}</div>
          {/if}

          {#if (via ?? e).join_at_percent && !linkOnly}
            <div class="card-dim">gets new chats once the endpoints before it are {(via ?? e).join_at_percent}% full</div>
          {/if}

          {#if classText(via ?? e) && !linkOnly}
            <div class="card-dim">{classText(via ?? e)}</div>
          {/if}

          {#if hardwareText(e.host) && !linkOnly}
            <div class="card-dim" title={cardsText(e.host)}>{hardwareText(e.host)}</div>
          {/if}

          {#if e.host?.version}
            <div class="card-dim">{e.host.program ? `${e.host.program} ` : ''}{e.host.version}</div>
          {/if}

          {#if pages.length > 0}
            <div class="card-links">{#each pages as link}{@render pageLink(link)}{/each}</div>
          {/if}
        </article>
      {/each}
    </div>
  </div>
{/each}

{#if showClients && queue.data}
  <div class="section" data-testid="fleet-clients">
    <div class="section-head">
      <h3>Clients</h3>
      <span class="section-note">
        {#if queue.data.enabled}
          {fmtInt(queue.data.waiting)} waiting{#if queue.data.waiting > 0}, longest {fmtDuration(queue.data.longest_wait_ms)}{/if}{#if queue.data.max_wait}{' · '}may wait up to {shortWait(queue.data.max_wait)}{/if}
        {:else}
          queue is off
        {/if}
      </span>
    </div>
    <div class="card-grid" data-state={degraded(queue.status)}>
      {#each clients as c}
        <article class="fleet-card" aria-label={clientLabel(c)}>
          <header><span class="card-name">{clientLabel(c)}</span></header>
          <div>
            <strong>{c.running}{#if c.max_concurrent > 0}{' / '}{c.max_concurrent}{/if}</strong> running{#if c.waiting > 0}, <strong class="card-waiting">{c.waiting}</strong> waiting, longest {fmtDuration(c.longest_wait_ms)}{/if}
          </div>
          {#if c.endpoints.length > 0}
            <ul class="card-dim">
              {#each c.endpoints as e}
                <li>{partyText(partyOf(e.name, list))}: {e.running}{#if e.max_concurrent > 0}{' / '}{e.max_concurrent}{/if}</li>
              {/each}
            </ul>
          {/if}
        </article>
      {:else}
        <article class="fleet-card card-dim">nothing has run since the start</article>
      {/each}
    </div>
  </div>
{/if}

{#if unknown?.answered_by}
  <div class="section card-dim" data-testid="fleet-default" title="default_model in the config, or the task called default in the ranking">
    Unknown or missing model names are answered by <strong>{unknown.answered_by}</strong>{#if unknown.unavailable}, which no endpoint has at the moment{/if}
  </div>
{/if}

{#if ranking}
  <div class="section" data-testid="fleet-ranking">
    <div class="section-head">
      <h3>Model ranking</h3>
      <span class="section-note">best first · a task takes its level or better · read {fmtAgo(ranking.loaded_at, now)}</span>
    </div>
    {#if ranking.error}
      <div class="banner stale" role="alert">
        <span class="glyph" aria-hidden="true">◐</span>
        <span class="banner-message">The ranking file cannot be used, the last good one stays in force: {ranking.error}</span>
      </div>
    {/if}
    {#if ranking.shadowed_models?.length}
      <div class="banner stale" role="alert">
        <span class="banner-message">These models cannot be asked for, because a task has their name: {ranking.shadowed_models.join(', ')}</span>
      </div>
    {/if}
    <ol class="ranking" data-state={degraded(endpoints.status)}>
      {#each levels as level (level.level)}
        <li>
          <span class="card-dim">{level.level}</span>
          <div class="ranking-models">
            {#each level.models as m}
              <div>
                <span class="model-name">{m.model}</span>
                {#if m.loadedOn.length > 0}<span class="ranking-loaded">loaded on {m.loadedOn.join(', ')}</span>{/if}
              </div>
            {/each}
          </div>
          <div class="ranking-tasks">
            {#each level.tasks as task}<span class="pill">{task}</span>{/each}
          </div>
        </li>
      {/each}
    </ol>
    {#if unanswered.length > 0}
      <div class="card-dim" title="No endpoint has the model where they start, or a better one">no endpoint can answer: {unanswered.join(', ')}</div>
    {/if}
  </div>
{/if}
