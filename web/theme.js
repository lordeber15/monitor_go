// Aplica el tema guardado antes de pintar (evita parpadeo). Archivo externo por la CSP.
(function () {
  try { var t = localStorage.getItem('theme'); if (t) document.documentElement.dataset.theme = t; } catch (e) {}
})();
