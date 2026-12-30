<script>
  import { api } from '../lib/api.js';
  import Logo from './Logo.svelte';
  import { brand } from '../lib/branding.svelte.js';

  let { mode, ondone, needsCode = false } = $props();
  let code = $state('');
  // svelte-ignore state_referenced_locally
  let username = $state(mode === 'setup' ? 'admin' : '');
  let password = $state('');
  let confirm = $state('');
  let otp = $state('');
  let needsOtp = $state(false); // the password was right; now the code
  let help = $state(false);
  let error = $state('');
  let busy = $state(false);

  async function submit(e) {
    e.preventDefault();
    error = '';
    if (mode === 'setup' && password !== confirm) {
      error = "Passwords don't match.";
      return;
    }
    busy = true;
    try {
      const u = await api.post(mode === 'setup' ? '/setup' : '/login', mode === 'setup' ? { username, password, code: code.trim() } : { username, password, otp: otp.trim() });
      ondone(u);
    } catch (err) {
      if (err.data?.code === 'two_factor') {
        error = needsOtp ? err.message : '';
        needsOtp = true;
        otp = '';
      } else {
        error = err.message;
      }
    } finally {
      busy = false;
    }
  }

  function startOver() {
    needsOtp = false;
    otp = password = error = '';
  }
</script>

<div class="wrap">
  <form class="card box" onsubmit={submit}>
    <div class="brand">
      <Logo size={40} />
      {#if brand.name}<div class="named"><h1>{brand.name}</h1><small class="faint">SimplePanel</small></div>{:else}<h1>SimplePanel</h1>{/if}
    </div>
    {#if mode === 'setup'}
      <p class="muted">Welcome! Create the admin account to claim this server.</p>
      {#if needsCode}
        <label class="field">
          <span>Setup code</span>
          <input type="text" bind:value={code} autocomplete="one-time-code" spellcheck="false" class="mono" required />
          <small>The installer printed it when it finished. Lost it? Run <code>docker service inspect simplepanel --format '&#123;&#123;json .Spec.TaskTemplate.ContainerSpec.Env&#125;&#125;'</code> on the server.</small>
        </label>
      {/if}
    {:else if needsOtp}
      <p class="muted">Enter the code from your authenticator app for <strong>{username}</strong>.</p>
    {:else}
      <p class="muted">Sign in to continue.</p>
    {/if}
    {#if needsOtp}
      <label class="field">
        <span>Code</span>
        <!-- svelte-ignore a11y_autofocus -->
        <input type="text" class="mono" bind:value={otp} autocomplete="one-time-code" spellcheck="false" autocapitalize="none" autofocus required />
        <small>Lost your phone? Type one of your backup codes instead.</small>
      </label>
    {:else}
    <label class="field">
      <span>Username</span>
      <input type="text" bind:value={username} autocomplete="username" required />
    </label>
    <label class="field">
      <span>Password</span>
      <input type="password" bind:value={password} autocomplete={mode === 'setup' ? 'new-password' : 'current-password'} required />
      {#if mode === 'setup'}<small>At least 10 characters.</small>{/if}
    </label>
    {#if mode === 'setup'}
      <label class="field">
        <span>Confirm password</span>
        <input type="password" bind:value={confirm} autocomplete="new-password" required />
      </label>
    {/if}
    {/if}
    {#if error}<p class="error">{error}</p>{/if}
    <button class="btn primary" disabled={busy}>{mode === 'setup' ? 'Create account' : 'Sign in'}</button>
    {#if mode === 'login'}
      <div class="links">
        {#if needsOtp}<button type="button" class="link" onclick={startOver}>Back</button>{/if}
        <button type="button" class="link" aria-expanded={help} onclick={() => (help = !help)}>Can't sign in?</button>
      </div>
      {#if help}
        <div class="help">
          <p><strong>Invited users:</strong> ask an admin. They can send you a new password link or turn off two-factor sign-in for you, under Settings → Users.</p>
          <p><strong>Owner:</strong> open a terminal on the server itself (for example over SSH) and run:</p>
          <code>sudo simplepanel-recover</code>
          <p class="faint">Command not found? Run SimplePanel's install command again first; it adds it.</p>
        </div>
      {/if}
    {/if}
  </form>
</div>

<style>
  .wrap {
    min-height: 100%;
    display: grid;
    place-items: center;
    padding: var(--sp-space-4);
    background: var(--sp-bg-rail);
  }
  .box {
    width: 100%;
    max-width: 380px;
    display: flex;
    flex-direction: column;
    gap: var(--sp-space-4);
    padding: var(--sp-space-6) var(--sp-space-5);
    background: var(--sp-bg-main);
    box-shadow: var(--sp-shadow);
  }
  .brand {
    display: flex;
    align-items: center;
    gap: var(--sp-space-3);
  }
  .links {
    display: flex;
    justify-content: space-between;
    gap: var(--sp-space-3);
  }
  .link {
    border: 0;
    padding: 0;
    background: none;
    color: var(--sp-text-muted);
    font: inherit;
    font-size: var(--sp-text-sm);
    text-decoration: underline;
    cursor: pointer;
  }
  .link:hover {
    color: var(--sp-text);
  }
  .help {
    display: flex;
    flex-direction: column;
    gap: var(--sp-space-2);
    font-size: var(--sp-text-sm);
    color: var(--sp-text-muted);
  }
  .help code {
    padding: var(--sp-space-2) var(--sp-space-3);
    user-select: all;
  }
  .named {
    display: flex;
    flex-direction: column;
    min-width: 0;
    overflow-wrap: anywhere;
  }
</style>
