// Browser examples use Daptin's normal sign-in action. No token persistence.
window.addEventListener('DOMContentLoaded', () => {
  const token = document.getElementById('token'), base = document.getElementById('base') || document.getElementById('url');
  if (!token || !base) return;
  if (location.protocol === 'https:' || location.protocol === 'http:') base.value = location.origin;
  const advanced = document.createElement('details');
  const summary = document.createElement('summary');
  summary.textContent = 'Advanced: use an API token';
  const label = token.closest('label');
  label.before(advanced); advanced.append(summary, label);
  const form = document.createElement('form');
  form.innerHTML = '<details open><summary>Sign in to Daptin</summary><fieldset><legend>Sign in to Daptin</legend><label>Email <input id="email" type="email" autocomplete="username" required></label><label>Password <input id="password" type="password" autocomplete="current-password" required></label><button id="signin" type="submit">Sign in</button><p id="authstatus" role="status">Use the account your administrator granted access to.</p></fieldset></details>';
  advanced.before(form);
  form.onsubmit = async event => {
    event.preventDefault(); const button = form.querySelector('button'), status = form.querySelector('#authstatus');
    button.disabled = true;
    try {
      const response = await fetch(base.value.replace(/\/$/, '') + '/action/user_account/signin', {
        method: 'POST', headers: {'Content-Type': 'application/json'},
        body: JSON.stringify({attributes: {email: form.querySelector('#email').value, password: form.querySelector('#password').value}})
      });
      if (!response.ok) throw Error('Sign in failed: HTTP ' + response.status);
      const value = (await response.json()).find(row => row.ResponseType === 'client.store.set' && row.Attributes?.key === 'token')?.Attributes.value;
      if (!value) throw Error('Sign in returned no token');
      token.value = value; form.querySelector('#password').value = ''; status.textContent = 'Signed in. Choose your room or workflow below.'; form.querySelector('details').open = false; form.querySelector('summary').textContent = 'Signed in as ' + form.querySelector('#email').value;
    } catch (error) { status.textContent = error.message; }
    finally { button.disabled = false; }
  };
});
