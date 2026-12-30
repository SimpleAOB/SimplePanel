<script>
  // Asks for the project's name before deleting it.
  import { api } from '../lib/api.js';
  import { ui, go, loadProjects } from '../lib/state.svelte.js';
  import Modal from './Modal.svelte';

  // withData: how many of the project's services have stored data.
  let { project, withData, onclose } = $props();

  let confirmName = $state('');
  let deleteData = $state(true);
  let error = $state('');
  let busy = $state(false);

  async function remove(e) {
    e.preventDefault();
    if (confirmName !== project.name || busy) return;
    busy = true;
    error = '';
    try {
      const r = await api.del(`/projects/${project.id}${withData && deleteData ? '?deleteData=1' : ''}`);
      if (r?.warnings?.length) ui.flash = r.warnings.join(' ');
      await loadProjects();
      go('/');
    } catch (err) {
      error = err.message;
    } finally {
      busy = false;
    }
  }
</script>

<Modal title="Delete {project.name}" {onclose}>
  <form onsubmit={remove}>
    <p class="muted">Removes every app and database in this project, and their domains.</p>
    {#if withData}
      <label class="check"><input type="checkbox" bind:checked={deleteData} /> Also delete their data</label>
      {#if deleteData}
        <p class="warn">The data of {withData} {withData === 1 ? 'service' : 'services'} will be deleted for good. Back it up first if you might need it.</p>
      {:else}
        <p class="muted">Their data stays in Docker volumes on the server's disk. New services with the same names would start on top of it.</p>
      {/if}
    {/if}
    <label class="field">
      <span>Type the project name to confirm</span>
      <input type="text" bind:value={confirmName} placeholder={project.name} autocomplete="off" spellcheck="false" {@attach (node) => node.focus()} />
    </label>
    {#if error}<p class="error">{error}</p>{/if}
    <div class="row end">
      <button type="button" class="btn" onclick={onclose}>Cancel</button>
      <button class="btn danger" disabled={confirmName !== project.name || busy}>Delete project</button>
    </div>
  </form>
</Modal>

<style>
  form {
    display: flex;
    flex-direction: column;
    gap: var(--sp-space-3);
  }
  .check {
    display: flex;
    align-items: center;
    gap: var(--sp-space-2);
    font-size: var(--sp-text-sm);
  }
  .warn {
    color: var(--sp-warning);
    font-size: var(--sp-text-sm);
  }
  .end {
    justify-content: flex-end;
  }
</style>
