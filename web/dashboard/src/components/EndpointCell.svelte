<script lang="ts">
  // The endpoint that answered, and the peer it was reached through. One cell for every table,
  // so that no page can put a link in the place of an endpoint on its own.
  import { DASH, hostText } from '../lib/requests';

  interface Props {
    // The name as it was recorded: the endpoint itself, or the gateway it was reached through.
    link: string;
    // The endpoint behind that gateway, or "" while it is not known.
    behind: string;
    // Whether `link` is a linked gateway rather than an endpoint of our own.
    linked: boolean;
    cls?: string;
    // Set where the endpoint can also narrow the question, as on the History page.
    filter?: { title: string; apply: () => void };
  }
  let { link, behind, linked, cls = '', filter }: Props = $props();

  const shown = $derived(behind || (!linked && link) || DASH);
</script>

<td class={cls ? `request-party ${cls}` : 'request-party'} title={hostText(link, behind, linked)}>{#if filter}<button class="part" title={filter.title} onclick={filter.apply}>{shown}</button>{:else}{shown}{/if}{' '}{#if behind || linked}<div class="request-dim request-via">via peer {link}</div>{/if}</td>

<style>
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
  button.part {
    font: inherit;
    padding: 0;
    background: none;
    border: 0;
    color: inherit;
    cursor: pointer;
    text-align: left;
  }
  button.part:hover {
    text-decoration: underline;
  }
  button.part:focus-visible {
    outline: 2px solid var(--text-dim);
  }
</style>
