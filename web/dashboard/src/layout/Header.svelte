<script lang="ts">
  import ThemeToggle from '../components/ThemeToggle.svelte';
  import ollaThumb from '../assets/logo/olla-thumb.png';
  import { getNow } from '../lib/clock.svelte';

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
    <a
      class="brand-link"
      href="https://tensorfoundry.io/products/olla"
      target="_blank"
      rel="noopener noreferrer"
      title="Olla on TensorFoundry"
    >
      <img class="brand-logo" src={ollaThumb} alt="Olla llama head logo" />
      <span class="brand-text">
        <h1>OLLA</h1>
        <span class="tag">herd status</span>
      </span>
    </a>
  </div>
  <span class="clock" aria-live="off">{clockText}</span>
  <ThemeToggle />
  <!-- Sign out is a POST: a GET would let a cross-site image tag end the
       session, and the handler rejects cross-origin posts. -->
  <form method="post" action="/internal/ui/logout" class="signout">
    <button type="submit" title="End this operator session">Sign out</button>
  </form>
</div>

<style>
  .signout {
    margin: 0;
  }
  .signout button {
    background: transparent;
    border: 1px solid var(--border);
    border-radius: 6px;
    color: var(--text-dim);
    font: inherit;
    font-size: 0.75rem;
    padding: 4px 9px;
    cursor: pointer;
  }
  .signout button:hover {
    color: var(--text);
    border-color: var(--text-faint);
  }
</style>
