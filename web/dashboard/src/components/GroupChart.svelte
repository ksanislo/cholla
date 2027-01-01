<script lang="ts">
  // How long the turns of one group took over time, and where that time went. Both plots
  // share their steps and the reading below, which pointer and arrow keys move.
  import type { HistoryGroup, RequestHistory } from '../lib/types';
  import { groupText, linePath, PARTS, slotsOf, splitText } from '../lib/groups';
  import { secondsText } from '../lib/requests';
  import { fmtInt } from '../lib/format';

  interface Props {
    history: RequestHistory;
    group: HistoryGroup;
    // The tops of the two scales, the same for all charts on the page.
    maxTurn: number;
    maxSplit: number;
  }
  let { history, group, maxTurn, maxSplit }: Props = $props();

  const slots = $derived(slotsOf(history, group.points));
  const timed = $derived(slots.map((s) => (s.point?.turns ? s.point : undefined)));
  const p90 = $derived(linePath(timed.map((p) => p?.p90), maxTurn));
  const median = $derived(linePath(timed.map((p) => p?.median), maxTurn));

  let chosen: number | null = $state(null);
  const at = $derived(Math.min(chosen ?? slots.length - 1, slots.length - 1));
  const slot = $derived(slots[at]);

  function timeText(t: number, short = false): string {
    const day = { day: 'numeric', month: 'short' } as const;
    const time = { hour: '2-digit', minute: '2-digit', hour12: false } as const;
    const oneDay = history.step_s <= 3600;
    return new Date(t).toLocaleString('en-AU', short ? (oneDay ? time : day) : { ...day, ...time });
  }

  const reading = $derived.by(() => {
    const p = slot?.point;
    const when = slot ? timeText(slot.t) : '';
    if (!p) return `${when}: no requests`;
    const lost = p.lost ? `, ${fmtInt(p.lost)} failed or refused` : '';
    const times = p.turns ? `. Median ${secondsText(p.median)}, 90% below ${secondsText(p.p90)}. Mean: ${splitText(p.split) || 'under 0.1s'}` : '';
    return `${when}: ${fmtInt(p.count)} request${p.count === 1 ? '' : 's'}${lost}${times}`;
  });

  function point(e: PointerEvent & { currentTarget: HTMLElement }): void {
    const box = e.currentTarget.getBoundingClientRect();
    if (box.width > 0) chosen = Math.max(0, Math.min(slots.length - 1, Math.floor(((e.clientX - box.left) / box.width) * slots.length)));
  }

  function key(e: KeyboardEvent): void {
    const to = { ArrowLeft: at - 1, ArrowRight: at + 1, Home: 0, End: slots.length - 1 }[e.key];
    if (to === undefined) return;
    e.preventDefault();
    chosen = Math.max(0, Math.min(slots.length - 1, to));
  }
</script>

{#if slots.length > 0}
  <div class="chart" data-testid="history-chart">
    <h4>{groupText(group.names)}</h4>
    <div
      class="plots"
      role="slider"
      tabindex="0"
      aria-label="Point in time for {groupText(group.names)}"
      aria-valuemin={0}
      aria-valuemax={slots.length - 1}
      aria-valuenow={at}
      aria-valuetext={reading}
      onpointermove={point}
      onpointerdown={point}
      onpointerleave={() => (chosen = null)}
      onkeydown={key}
    >
      <div class="plot" data-top={secondsText(maxTurn)}>
        <svg viewBox="0 0 {slots.length} 1" preserveAspectRatio="none" aria-hidden="true">
          <path d={median} class="median" />
          <path d={p90} class="p90" />
        </svg>
      </div>
      <div class="plot bars" data-top={secondsText(maxSplit)}>
        {#each slots as s (s.t)}
          <div class="bar">
            {#if s.point?.split}
              {#each PARTS as [part] (part)}
                {#if s.point.split[part] > 0}<div class="part-{part}" style="height:{(s.point.split[part] / maxSplit) * 100}%"></div>{/if}
              {/each}
            {/if}
          </div>
        {/each}
      </div>
      <div class="lost-row">
        {#each slots as s (s.t)}<div class:lost={s.point?.lost}></div>{/each}
      </div>
      {#if chosen !== null}<div class="cursor" style="left:{((at + 0.5) / slots.length) * 100}%"></div>{/if}
    </div>
    <div class="ends"><span>{timeText(slots[0].t, true)}</span><span>{timeText(slots[slots.length - 1].t, true)}</span></div>
    <p class="reading">{reading}</p>
  </div>
{/if}

<style>
  .chart {
    margin-bottom: var(--space-4);
  }
  h4 {
    margin: 0 0 var(--space-1);
    font-size: 0.78rem;
    overflow-wrap: anywhere;
  }
  .plots {
    position: relative;
    touch-action: pan-y;
  }
  .plots:focus-visible {
    outline: 2px solid var(--text-dim);
    outline-offset: 2px;
  }
  .plot {
    position: relative;
    height: 84px;
    margin-bottom: var(--space-2);
    border-top: 1px solid var(--border);
    border-bottom: 1px solid var(--border);
  }
  /* The top of the scale; the bottom is 0. */
  .plot::before {
    content: attr(data-top);
    position: absolute;
    top: 1px;
    left: 2px;
    z-index: 1;
    padding: 0 2px;
    font-size: 0.65rem;
    color: var(--text-dim);
    background: var(--bg);
  }
  svg {
    display: block;
    width: 100%;
    height: 100%;
    overflow: visible;
  }
  path {
    fill: none;
    stroke-width: 2px;
    stroke-linejoin: round;
    stroke-linecap: round;
    vector-effect: non-scaling-stroke;
  }
  .p90 {
    stroke: var(--accent);
  }
  .median {
    stroke: var(--neutral);
  }
  .bars,
  .lost-row {
    display: flex;
  }
  .bar,
  .lost-row div {
    flex: 1 1 0;
    min-width: 0;
    margin: 0 min(1px, 10%);
  }
  .bar {
    display: flex;
    flex-direction: column-reverse;
    align-items: center;
    gap: 1px;
  }
  .bar div {
    width: 100%;
    max-width: 24px;
    flex: 0 1 auto;
  }
  .lost-row {
    height: 5px;
  }
  .lost-row .lost {
    background: var(--red);
  }
  .cursor {
    position: absolute;
    top: 0;
    bottom: 0;
    width: 1px;
    background: var(--text-dim);
    pointer-events: none;
  }
  .ends {
    display: flex;
    justify-content: space-between;
    font-size: 0.65rem;
    color: var(--text-dim);
  }
  /* Two lines are kept free, so that nothing moves while the pointer does. */
  .reading {
    margin: 2px 0 0;
    min-height: 2.8em;
    font-size: 0.72rem;
    line-height: 1.4;
    color: var(--text-dim);
  }
</style>
