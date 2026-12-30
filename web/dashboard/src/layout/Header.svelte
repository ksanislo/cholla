<script lang="ts">
  import ThemeToggle from '../components/ThemeToggle.svelte';
  import logo from '../assets/logo/cholla.svg';
  import { getNow } from '../lib/clock.svelte';
  import { pageTitle } from '../lib/title';

  const title = $derived(pageTitle());

  // Live clock ticking once per second, grounding the operator that "this
  // view is live, the data is from N seconds ago". Sourced from the shared
  // clock rather than a component-local setInterval, so it gets the
  // visibility backoff for free like every other live-updating value.
  const clockText = $derived(
    new Date(getNow()).toLocaleTimeString('en-AU', { hour12: false })
  );
</script>

<div class="brand-row">
  <div class="brand">
    <!-- "./" is the front page both here and behind a proxy that serves it at "/". -->
    <a class="brand-link" href="./" title="Front page">
      <img class="brand-logo" src={logo} alt="Teddy bear cholla cactus logo" />
      <span class="brand-text">
        <h1 class:long={title.length > 10}>{title}</h1>
        <span class="tag">garden status</span>
      </span>
    </a>
  </div>
  <span class="clock" aria-live="off">{clockText}</span>
  <ThemeToggle />
</div>
