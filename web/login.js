(function () {
  'use strict';
  var form = document.getElementById('login-form');
  var btn = document.getElementById('login-btn');
  var err = document.getElementById('login-error');

  function showError(msg) {
    err.textContent = msg;
    err.hidden = !msg;
  }

  form.addEventListener('submit', async function (e) {
    e.preventDefault();
    var username = document.getElementById('username').value.trim();
    var password = document.getElementById('password').value;
    if (!username || !password) { showError('Ingrese usuario y contraseña.'); return; }
    btn.disabled = true;
    btn.textContent = 'Verificando…';
    showError('');
    try {
      var r = await fetch('api/auth/login', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        credentials: 'same-origin',
        body: JSON.stringify({ username: username, password: password }),
      });
      if (r.ok) { location.replace('/'); return; }
      var body = await r.json().catch(function () { return {}; });
      showError(body.message || 'No se pudo iniciar sesión.');
      document.getElementById('password').value = '';
      document.getElementById('password').focus();
    } catch (ex) {
      showError('Sin conexión con el servidor.');
    } finally {
      btn.disabled = false;
      btn.textContent = 'Ingresar';
    }
  });
})();
