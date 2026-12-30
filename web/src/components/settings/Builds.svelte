<script>
  // Limits on image builds, for owners and admins. The private network is
  // always closed to builds, so that is a fact here, not a setting.
  import { onMount } from 'svelte';
  import { api } from '../../lib/api.js';
  import { ui } from '../../lib/state.svelte.js';
  import { fmtMB } from '../../lib/memory.svelte.js';

  let st = $state(null);
  let f = $state({ cpus: 0, memoryMb: 0, minutes: 0, concurrent: 0 });
  let err = $state('');
  let msg = $state('');
  let saveErr = $state('');

  function fill(s) {
    st = s;
    f = { ...s.settings };
  }
  onMount(async () => {
    try {
      fill(await api.get('/builds/settings'));
    } catch (e) {
      err = e.message;
    }
  });

  async function save(e) {
    e.preventDefault();
    msg = saveErr = '';
    try {
      const body = Object.fromEntries(Object.entries(f).map(([k, v]) => [k, Number(v) || 0]));
      fill(await api.put('/builds/settings', body));
      msg = 'Saved. New builds use these limits.';
    } catch (e2) {
      saveErr = e2.message;
    }
  }

  let cores = $derived(st ? `${st.server.cpus} CPU core${st.server.cpus === 1 ? '' : 's'}` : '');
</script>

{#if err}<p class="error">{err}</p>{/if}
{#if st}
  <form class="card" onsubmit={save}>
    <h3>Builds</h3>
    <p class="muted">
      Git apps and static sites are built in temporary containers that are removed afterwards. Builds can use the internet, but never
      this server's private network, your other containers or your databases.
    </p>
    <div class="grid">
      <label class="field">
        <span>CPU limit</span>
        <div class="unit"><input type="number" min="0" max={st.server.cpus} step="any" bind:value={f.cpus} /><span class="faint">cores</span></div>
        <small>0 = automatic: any of the {cores} that running apps don't need.</small>
      </label>
      <label class="field">
        <span>Memory limit</span>
        <div class="unit"><input type="number" min="0" max={st.server.memTotalMb || undefined} step="any" bind:value={f.memoryMb} /><span class="faint">MB</span></div>
        <small>0 = automatic{st.autoMemoryMb ? ` (${fmtMB(st.autoMemoryMb)})` : ''}. A build that needs more fails.</small>
      </label>
      <label class="field">
        <span>Time limit</span>
        <div class="unit"><input type="number" min="0" max="240" bind:value={f.minutes} /><span class="faint">minutes</span></div>
        <small>0 = automatic (30 minutes).</small>
      </label>
      {#if ui.advanced}
        <label class="field">
          <span>Builds at once</span>
          <div class="unit"><input type="number" min="0" max="8" bind:value={f.concurrent} /><span class="faint">builds</span></div>
          <small>0 = automatic (2). Each one gets the limits above; more builds wait their turn.</small>
        </label>
      {/if}
    </div>
    <div class="row end">
      {#if msg}<span class="ok">{msg}</span>{/if}
      {#if saveErr}<span class="error">{saveErr}</span>{/if}
      <button class="btn primary">Save</button>
    </div>
  </form>
{/if}

<style>
  .grid {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(190px, 1fr));
    gap: var(--sp-space-3);
  }
  .unit {
    display: flex;
    align-items: center;
    gap: var(--sp-space-2);
  }
  .unit input {
    width: 110px;
  }
  .end {
    justify-content: flex-end;
    align-items: center;
  }
</style>
