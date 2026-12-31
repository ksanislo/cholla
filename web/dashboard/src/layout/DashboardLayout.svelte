<script lang="ts">
  import type { Snippet } from 'svelte';
  import Header from './Header.svelte';
  import StatusStrip from './StatusStrip.svelte';
  import NavTabs from './NavTabs.svelte';
  import SparkStrip from '../components/SparkStrip.svelte';

  import { pageTitle } from '../lib/title';
  import { overview } from '../lib/stores/overview.svelte';

  let { children }: { children: Snippet<[]> } = $props();

  // "Olla 0.2.0"; the name itself is the link.
  const system = $derived(overview.data?.system);
  const upstream = $derived(system?.based_on?.replace(/^Olla\s*/, '') ?? '');
</script>

<header class="site-header">
  <Header />
  <StatusStrip />
  <SparkStrip />
  <NavTabs />
</header>

<main>
  {@render children?.()}
</main>

<footer>
  <span>{pageTitle()} is a self-hosted gateway to your own models.</span>
  <span>
    <a class="footer-link" href="https://github.com/ksanislo/cholla" target="_blank" rel="noopener noreferrer">Cholla</a>{#if system?.version}{' '}{system.version}{/if}, based on
    <a class="footer-link" href="https://github.com/thushan/olla" target="_blank" rel="noopener noreferrer">Olla</a>{#if upstream}{' '}{upstream}{/if} by TensorFoundry
  </span>
</footer>
