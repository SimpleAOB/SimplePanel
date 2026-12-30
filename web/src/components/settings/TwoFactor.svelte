<script>
  // Two-factor sign-in for the signed-in user's own account.
  import { onMount } from 'svelte';
  import { api } from '../../lib/api.js';
  import { data } from '../../lib/state.svelte.js';
  import { copyText } from '../../lib/clipboard.js';
  import Modal from '../Modal.svelte';

  let status = $state(null); // { enabled, backupCodesLeft }
  let step = $state(''); // '' | password | scan | codes | off | newcodes
  let password = $state('');
  let code = $state('');
  let setup = $state(null); // { secret, uri, qr }
  let codes = $state([]);
  let error = $state('');
  let loadErr = $state('');
  let busy = $state(false);
  let copied = $state('');

  async function load() {
    try {
      status = await api.get('/me/2fa');
      if (data.user) data.user.twoFactor = status.enabled;
    } catch (e) {
      loadErr = e.message;
    }
  }
  onMount(load);

  function open(s) {
    password = code = error = '';
    step = s;
  }
  function close() {
    // Don't keep secrets around in the page.
    password = code = error = '';
    setup = null;
    codes = [];
    step = '';
  }

  async function run(fn) {
    error = '';
    busy = true;
    try {
      await fn();
    } catch (e) {
      error = e.message;
      code = '';
    } finally {
      busy = false;
    }
  }
  const submit = (fn) => (e) => {
    e.preventDefault();
    run(fn);
  };

  const begin = submit(async () => {
    setup = await api.post('/me/2fa/setup', { password });
    password = '';
    step = 'scan';
  });
  const enable = submit(async () => {
    codes = (await api.post('/me/2fa/enable', { code })).backupCodes;
    code = '';
    setup = null;
    step = 'codes';
    await load();
  });
  const disable = submit(async () => {
    await api.post('/me/2fa/disable', { password, code });
    close();
    await load();
  });
  const renew = submit(async () => {
    codes = (await api.post('/me/2fa/codes', { password, code })).backupCodes;
    password = code = '';
    step = 'codes';
    await load();
  });

  async function copy(text, what) {
    try {
      await copyText(text);
      copied = what;
      setTimeout(() => (copied = ''), 1500);
    } catch {
      /* clipboard unavailable */
    }
  }
  function download() {
    const text = `SimplePanel backup codes for ${data.user?.username} on ${location.host}\nEach code works once.\n\n${codes.join('\n')}\n`;
    const a = document.createElement('a');
    a.href = URL.createObjectURL(new Blob([text], { type: 'text/plain' }));
    a.download = 'simplepanel-backup-codes.txt';
    a.click();
    URL.revokeObjectURL(a.href);
  }
</script>

<section class="card">
  <div class="row between">
    <h2>Two-factor sign-in {#if status?.enabled}<span class="on">On</span>{/if}</h2>
    {#if status && !status.enabled}<button class="btn primary" onclick={() => open('password')}>Turn on</button>{/if}
  </div>
  {#if loadErr}
    <p class="error">{loadErr}</p>
  {:else if status?.enabled}
    <p class="muted">Signing in takes your password and a code from your authenticator app.</p>
    <p class:warn={status.backupCodesLeft < 3} class="small">
      {status.backupCodesLeft} backup {status.backupCodesLeft === 1 ? 'code' : 'codes'} left.
      {#if status.backupCodesLeft < 3}Create new ones so you can still get in without your phone.{/if}
    </p>
    <div class="row">
      <button class="btn" onclick={() => open('newcodes')}>New backup codes</button>
      <button class="btn ghost" onclick={() => open('off')}>Turn off</button>
    </div>
  {:else}
    <p class="muted">Ask for a code from an app on your phone as well as your password, so a stolen password isn't enough to get into this server.</p>
  {/if}
</section>

{#if step}
  <Modal
    title={{ password: 'Turn on two-factor sign-in', scan: 'Turn on two-factor sign-in', codes: 'Save your backup codes', off: 'Turn off two-factor sign-in?', newcodes: 'New backup codes' }[step]}
    onclose={close}
  >
    {#if step === 'password'}
      <form class="form" onsubmit={begin}>
        <p class="muted">You need an authenticator app, such as Google Authenticator, 1Password, Bitwarden or Aegis.</p>
        <input type="text" autocomplete="username" value={data.user?.username} hidden readonly />
        <label class="field">
          <span>Your password</span>
          <!-- svelte-ignore a11y_autofocus -->
          <input type="password" bind:value={password} autocomplete="current-password" autofocus required />
        </label>
        {#if error}<p class="error">{error}</p>{/if}
        <div class="row end">
          <button type="button" class="btn ghost" onclick={close}>Cancel</button>
          <button class="btn primary" disabled={busy}>Continue</button>
        </div>
      </form>
    {:else if step === 'scan'}
      <form class="form" onsubmit={enable}>
        <div class="scan">
          <!-- Always dark on white: many apps can't read inverted codes. -->
          <svg class="qr" viewBox="-4 -4 {setup.qr.size + 8} {setup.qr.size + 8}" role="img" aria-label="QR code for your authenticator app" shape-rendering="crispEdges">
            <rect x="-4" y="-4" width={setup.qr.size + 8} height={setup.qr.size + 8} fill="#fff" />
            <path d={setup.qr.path} fill="#000" />
          </svg>
          <div class="steps">
            <p><strong>1.</strong> Scan this with your authenticator app.</p>
            <div class="small muted">
              Can't scan it? Enter this key instead:
              <div class="key mono">{setup.secret.match(/.{1,4}/g).join(' ')}</div>
              <button type="button" class="btn ghost small" onclick={() => copy(setup.secret, 'key')}>{copied === 'key' ? 'Copied' : 'Copy key'}</button>
            </div>
            <label class="field">
              <span><strong>2.</strong> Type the 6-digit code the app shows</span>
              <!-- svelte-ignore a11y_autofocus -->
              <input type="text" class="mono code" bind:value={code} inputmode="numeric" autocomplete="one-time-code" maxlength="7" placeholder="123456" autofocus required />
            </label>
          </div>
        </div>
        {#if error}<p class="error">{error}</p>{/if}
        <div class="row end">
          <button type="button" class="btn ghost" onclick={close}>Cancel</button>
          <button class="btn primary" disabled={busy}>Turn on</button>
        </div>
      </form>
    {:else if step === 'codes'}
      <p>If you lose your phone, each of these codes signs you in once. They won't be shown again.</p>
      <ul class="codes mono">
        {#each codes as c (c)}<li>{c}</li>{/each}
      </ul>
      <p class="muted small">Keep them in your password manager or on paper, not on this server.</p>
      <div class="row end">
        <button class="btn" onclick={() => copy(codes.join('\n'), 'codes')}>{copied === 'codes' ? 'Copied' : 'Copy'}</button>
        <button class="btn" onclick={download}>Download</button>
        <button class="btn primary" onclick={close}>I saved them</button>
      </div>
    {:else}
      <form class="form" onsubmit={step === 'off' ? disable : renew}>
        <p class="muted">
          {step === 'off' ? 'After this, your password alone signs you in. Your backup codes stop working.' : 'This replaces your current backup codes, which stop working.'}
        </p>
        <input type="text" autocomplete="username" value={data.user?.username} hidden readonly />
        <label class="field">
          <span>Your password</span>
          <!-- svelte-ignore a11y_autofocus -->
          <input type="password" bind:value={password} autocomplete="current-password" autofocus required />
        </label>
        <label class="field">
          <span>Code from your app, or a backup code</span>
          <input type="text" class="mono" bind:value={code} autocomplete="one-time-code" spellcheck="false" required />
        </label>
        {#if error}<p class="error">{error}</p>{/if}
        <div class="row end">
          <button type="button" class="btn ghost" onclick={close}>Cancel</button>
          <button class="btn {step === 'off' ? 'danger' : 'primary'}" disabled={busy}>{step === 'off' ? 'Turn off' : 'Create new codes'}</button>
        </div>
      </form>
    {/if}
  </Modal>
{/if}

<style>
  .on {
    font-size: var(--sp-text-xs);
    font-weight: var(--sp-weight-bold);
    padding: 1px var(--sp-space-2);
    border-radius: var(--sp-radius-round);
    border: 1px solid var(--sp-success);
    color: var(--sp-success);
    vertical-align: middle;
  }
  .small {
    font-size: var(--sp-text-sm);
  }
  .warn {
    color: var(--sp-warning);
  }
  .form {
    display: flex;
    flex-direction: column;
    gap: var(--sp-space-4);
  }
  .scan {
    display: flex;
    gap: var(--sp-space-5);
    flex-wrap: wrap;
  }
  .qr {
    width: 220px;
    height: 220px;
    border-radius: var(--sp-radius-md);
    flex: none;
  }
  .steps {
    flex: 1;
    min-width: 220px;
    display: flex;
    flex-direction: column;
    gap: var(--sp-space-4);
  }
  .key {
    margin: var(--sp-space-1) 0;
    color: var(--sp-text);
    overflow-wrap: anywhere;
  }
  .code {
    font-size: var(--sp-text-lg);
    letter-spacing: 0.2em;
  }
  .codes {
    list-style: none;
    margin: 0;
    padding: var(--sp-space-4);
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(130px, 1fr));
    gap: var(--sp-space-2);
    background: var(--sp-bg-elevated);
    border: 1px solid var(--sp-border);
    border-radius: var(--sp-radius-md);
  }
</style>
