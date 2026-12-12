<script>
  import { onMount } from 'svelte';
  import { api, setUnauthorizedHandler } from './lib/api.js';
  import { data, ui, startRouter, go } from './lib/state.svelte.js';
  import Auth from './components/Auth.svelte';
  import Shell from './components/Shell.svelte';
  import Invite from './components/Invite.svelte';
  import BrandStrip from './components/BrandStrip.svelte';
  import { brand, setBrand, loadBrand, applyBrand } from './lib/branding.svelte.js';

  let needsCode = $state(false);
  let phase = $state('loading'); // loading | setup | login | ready | error
  let loadError = $state('');

  async function boot() {
    try {
      const s = await api.get('/setup');
      // Only there if the admin chose to show it on the sign-in page.
      setBrand(s.branding);
      if (s.needsSetup) {
        needsCode = !!s.needsCode;
        phase = 'setup';
        return;
      }
      try {
        data.user = await api.get('/me');
        await loadBrand();
        phase = 'ready';
      } catch {
        phase = 'login';
      }
    } catch (e) {
      loadError = e.message;
      phase = 'error';
    }
  }

  setUnauthorizedHandler(() => {
    data.user = null;
    if (!brand.signIn) setBrand(null);
    phase = 'login';
  });

  function signedIn(u) {
    data.user = u;
    loadBrand();
  }

  // Keep the tab icon's colour in step with the theme's strip colours.
  $effect(() => {
    ui.theme;
    applyBrand();
  });

  onMount(() => {
    startRouter();
    boot();
  });
</script>

{#if phase !== 'loading' && phase !== 'error'}<BrandStrip />{/if}
<div class="body">
{#if ui.route.view === 'invite' && phase !== 'loading'}
  <Invite token={ui.route.token} ondone={(u) => { signedIn(u); phase = 'ready'; go('/'); }} />
{:else if phase === 'loading'}
  <div class="center muted">Loading…</div>
{:else if phase === 'error'}
  <div class="center"><p class="error">Can't reach SimplePanel: {loadError}</p></div>
{:else if phase === 'setup' || phase === 'login'}
  <Auth mode={phase} {needsCode} ondone={(u) => { signedIn(u); phase = 'ready'; }} />
{:else}
  <Shell />
{/if}
</div>

<style>
  .body {
    flex: 1;
    min-height: 0;
  }
  .center {
    height: 100%;
    display: grid;
    place-items: center;
    padding: var(--sp-space-4);
  }
</style>
