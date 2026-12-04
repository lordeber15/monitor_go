(function () {
  'use strict';

  // ===================== Utilidades de formato =====================
  const $ = (id) => document.getElementById(id);
  const esc = (s) => String(s ?? '').replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));

  // ===================== API (sesión + CSRF) =====================
  let CSRF = '';
  async function api(path, opts = {}) {
    const o = { credentials: 'same-origin', ...opts, headers: { ...(opts.headers || {}) } };
    if (o.body !== undefined && typeof o.body !== 'string') {
      o.body = JSON.stringify(o.body);
      o.headers['Content-Type'] = 'application/json';
    }
    if (o.method && o.method !== 'GET') o.headers['X-CSRF-Token'] = CSRF;
    const r = await fetch(path, o);
    if (r.status === 401) { location.replace('/login'); throw new Error('unauthorized'); }
    const data = await r.json().catch(() => ({}));
    if (!r.ok) { const e = new Error(data.message || 'Error inesperado'); e.code = data.error; e.status = r.status; throw e; }
    return data;
  }

  function fmtBytes(b, dec = 1) {
    if (b == null || isNaN(b)) return '–';
    const u = ['B', 'KB', 'MB', 'GB', 'TB', 'PB'];
    let i = 0, v = Math.abs(b);
    while (v >= 1024 && i < u.length - 1) { v /= 1024; i++; }
    return (i === 0 ? Math.round(v) : v.toFixed(v >= 100 ? 0 : dec)) + ' ' + u[i];
  }
  const fmtRate = (b) => (b == null ? '–' : fmtBytes(b) + '/s');
  const fmtPct = (v, d = 1) => (v == null || isNaN(v) ? '–' : v.toFixed(d) + '%');
  const axisPct = (v) => (Number.isInteger(v) ? v : +v.toFixed(1)) + '%';
  // En el eje: sin decimales salvo que el valor no sea entero (2.5MB, no "3MB")
  function axisBytes(b) {
    if (b === 0) return '0';
    const u = ['B', 'KB', 'MB', 'GB', 'TB'];
    let i = 0, v = b;
    while (v >= 1024 && i < u.length - 1) { v /= 1024; i++; }
    return (Number.isInteger(Math.round(v * 10) / 10) ? Math.round(v) : v.toFixed(1)) + u[i];
  }

  function fmtDuration(sec) {
    sec = Math.max(0, Math.floor(sec));
    const d = Math.floor(sec / 86400), h = Math.floor((sec % 86400) / 3600), m = Math.floor((sec % 3600) / 60);
    if (d) return `${d} d ${h} h`;
    if (h) return `${h} h ${m} min`;
    return `${m} min`;
  }

  // Umbrales de estado (siempre acompañados de texto)
  const level = (p) => (p >= 90 ? 'critical' : p >= 75 ? 'warning' : 'normal');
  const levelText = { warning: 'Alto', critical: 'Crítico' };
  function meter(pct, thin) {
    const p = Math.max(0, Math.min(100, pct || 0));
    return `<div class="meter${thin ? ' thin' : ''}" data-level="${level(p)}" role="meter" aria-valuemin="0" aria-valuemax="100" aria-valuenow="${p.toFixed(0)}"><span style="width:${p}%"></span></div>`;
  }
  function statusBadge(pct) {
    const l = level(pct);
    return l === 'normal' ? '' : `<span class="status" data-s="${l}">${levelText[l]}</span>`;
  }

  // ===================== Estado =====================
  const S = {
    info: null, host: null, hostHistory: [], docker: null, settings: { historySize: 300, hostIntervalMs: 2000 },
    tab: localStorage.getItem('tab') || 'host',
    sort: { key: 'name', dir: 1 },
    search: '', showStopped: false,
    open: null, openHistory: [], openCharts: null, detailRow: null,
    range: 'live', ctRange: 'live',
    df: null, dfRange: '7d', dfChart: null, dfLoadedAt: 0,
    gpu: null, gpuHistory: {}, gpuCharts: {}, gpuKey: '',
  };

  // ===================== Pestañas y tema =====================
  function setTab(tab) {
    S.tab = tab;
    localStorage.setItem('tab', tab);
    document.querySelectorAll('.tab').forEach((b) => b.setAttribute('aria-selected', String(b.dataset.tab === tab)));
    $('panel-host').hidden = tab !== 'host';
    $('panel-docker').hidden = tab !== 'docker';
    $('panel-alerts').hidden = tab !== 'alerts';
    if (tab === 'host') renderHost();
    else if (tab === 'docker') renderDocker();
    else loadAlertsTab();
  }
  document.querySelectorAll('.tab').forEach((b) => b.addEventListener('click', () => setTab(b.dataset.tab)));

  $('theme-btn').addEventListener('click', () => {
    const root = document.documentElement;
    const dark = root.dataset.theme ? root.dataset.theme === 'dark' : matchMedia('(prefers-color-scheme: dark)').matches;
    root.dataset.theme = dark ? 'light' : 'dark';
    localStorage.setItem('theme', root.dataset.theme);
    redrawCharts();
  });

  // ===================== Gráficos del servidor =====================
  const windowMs = () => S.settings.historySize * S.settings.hostIntervalMs;
  const charts = {};
  function initHostCharts() {
    charts.cpu = new LineChart($('chart-cpu'), { series: [{ key: 'cpu', label: 'CPU', color: '--series-1' }], format: fmtPct, axisFormat: axisPct, yMax: 100, windowMs: windowMs() });
    charts.mem = new LineChart($('chart-mem'), { series: [{ key: 'mem', label: 'Memoria', color: '--series-1' }], format: fmtPct, axisFormat: axisPct, yMax: 100, windowMs: windowMs() });
    charts.net = new LineChart($('chart-net'), {
      series: [{ key: 'rx', label: 'Recibido', color: '--series-1' }, { key: 'tx', label: 'Enviado', color: '--series-2' }],
      format: fmtRate, axisFormat: axisBytes, bytes: true, windowMs: windowMs(),
    });
    charts.disk = new LineChart($('chart-disk'), {
      series: [{ key: 'dr', label: 'Lectura', color: '--series-1' }, { key: 'dw', label: 'Escritura', color: '--series-2' }],
      format: fmtRate, axisFormat: axisBytes, bytes: true, windowMs: windowMs(),
    });
  }
  function redrawCharts() {
    Object.values(charts).forEach((c) => c.render());
    if (S.openCharts) S.openCharts.forEach((c) => c.render());
    if (S.dfChart) S.dfChart.render();
    Object.values(S.gpuCharts).forEach((c) => { c.util.render(); c.temp.render(); });
  }

  // ===================== Render: Servidor =====================
  function renderHeader() {
    const i = S.info || {};
    $('hostname').textContent = i.hostname || 'Servidor';
    document.title = `Monitoreo · ${i.hostname || ''}`;
    const parts = [i.platform || i.os, i.kernel && `kernel ${i.kernel}`, i.cpuModel, i.cores && `${i.cores} núcleos`, i.virtualization && `virtualizado (${i.virtualization})`];
    if (S.host) parts.push(`encendido hace ${fmtDuration(S.host.uptime)}`);
    $('host-meta').textContent = parts.filter(Boolean).join(' · ');
  }

  function tile(label, value, unit, foot, pct) {
    return `<div class="tile">
      <div class="tile-label"><span>${label}</span>${pct != null ? statusBadge(pct) : ''}</div>
      <div class="tile-value">${value}${unit ? `<small>${unit}</small>` : ''}</div>
      ${pct != null ? meter(pct) : ''}
      <div class="tile-foot">${foot || '&nbsp;'}</div>
    </div>`;
  }

  function renderHost() {
    renderHeader();
    const h = S.host;
    if (!h) return;
    const root = (h.disks || []).find((d) => d.mount === '/') || (h.disks || []).find((d) => /^c:/i.test(d.mount)) || (h.disks || [])[0];
    const swapPct = h.swapTotal ? (h.swapUsed / h.swapTotal) * 100 : null;

    $('host-tiles').innerHTML = [
      tile('CPU', h.cpu.toFixed(1), '%', h.load ? `Carga promedio ${h.load.map((v) => v.toFixed(2)).join(' · ')}` : `${(h.cores || []).length} núcleos`, h.cpu),
      tile('Memoria', fmtPct(h.memPct), '', `${fmtBytes(h.memUsed)} de ${fmtBytes(h.memTotal)}${h.memCache ? ` · caché ${fmtBytes(h.memCache)}` : ''}`, h.memPct),
      root ? tile(`Disco ${esc(root.mount)}`, fmtPct(root.percent), '', `${fmtBytes(root.used)} de ${fmtBytes(root.total)} · libre ${fmtBytes(root.free)}`, root.percent) : '',
      tile('Red', `↓ ${fmtRate(h.rxSec)}`, '', `↑ ${fmtRate(h.txSec)} enviado`),
      swapPct != null ? tile('Swap', fmtPct(swapPct), '', `${fmtBytes(h.swapUsed)} de ${fmtBytes(h.swapTotal)}`, swapPct) : '',
      ...gpuTiles(),
    ].join('');

    $('cpu-now').textContent = `actual ${fmtPct(h.cpu)}`;
    $('mem-now').textContent = `actual ${fmtBytes(h.memUsed)} (${fmtPct(h.memPct)})`;
    if (S.tab === 'host' && S.range === 'live') setHostCharts(S.hostHistory);
    renderGPU();

    const cores = h.cores || [];
    $('cores-sub').textContent = `${cores.length} núcleos lógicos`;
    $('cores').innerHTML = cores.map((v, i) => `<div class="core"><span>#${i}</span>${meter(v, true)}<b>${v.toFixed(0)}%</b></div>`).join('');

    $('fs-table').tBodies[0].innerHTML = (h.disks || []).map((d) => `<tr>
      <td><span class="mono">${esc(d.mount)}</span><span class="sub">${esc(d.device)}</span></td>
      <td>${esc(d.fsType)}</td>
      <td class="num">${fmtBytes(d.used)}</td><td class="num">${fmtBytes(d.total)}</td>
      <td><div class="meter-cell">${meter(d.percent)}<span class="v">${fmtPct(d.percent)}</span></div></td>
    </tr>`).join('') || '<tr><td colspan="5" class="empty">Sin datos</td></tr>';

    $('if-table').tBodies[0].innerHTML = (h.ifaces || []).map((n) => `<tr>
      <td class="mono">${esc(n.name)}</td>
      <td class="num">${fmtRate(n.rxSec)}</td><td class="num">${fmtRate(n.txSec)}</td>
      <td class="num">${fmtBytes(n.rxTotal)}</td><td class="num">${fmtBytes(n.txTotal)}</td>
    </tr>`).join('') || '<tr><td colspan="5" class="empty">Sin datos</td></tr>';
  }

  // ===================== Rango histórico =====================
  const RANGE_MS = { '1h': 36e5, '6h': 216e5, '24h': 864e5, '7d': 6048e5, '30d': 2592e6 };
  const RANGE_TXT = { '1h': 'última hora', '6h': 'últimas 6 horas', '24h': 'últimas 24 horas', '7d': 'últimos 7 días', '30d': 'últimos 30 días' };
  const bucketTxt = (sec) => (sec < 3600 ? `${sec / 60} min` : `${sec / 3600} h`);
  // ===================== GPU =====================
  const gpuOn = () => !!(S.gpu && (S.gpu.present || S.gpu.error));
  const fmtNum = (v, unit, d = 0) => (v == null ? 'no disponible' : v.toFixed(d) + unit);
  const tempLevel = (t) => (t == null ? 'normal' : t >= 90 ? 'critical' : t >= 80 ? 'warning' : 'normal');
  function tempBadge(t) {
    const l = tempLevel(t);
    return l === 'normal' ? '' : `<span class="status" data-s="${l}">${l === 'critical' ? 'Muy caliente' : 'Caliente'}</span>`;
  }

  function gpuTiles() {
    if (!S.gpu || !S.gpu.present) return [];
    return (S.gpu.gpus || []).map((g) => tile(
      (S.gpu.gpus.length > 1 ? `GPU ${g.index}` : 'GPU') + (g.temp != null ? ` · ${g.temp.toFixed(0)} °C` : ''),
      g.util == null ? '–' : g.util.toFixed(0), g.util == null ? '' : '%',
      `VRAM ${fmtBytes(g.memUsed)} de ${fmtBytes(g.memTotal)} (${fmtPct(g.memPct)})`, g.util));
  }

  // Estructura de tarjetas (solo se recrea si cambian las GPU)
  function buildGPUSection() {
    const gpus = (S.gpu && S.gpu.gpus) || [];
    const key = gpus.map((g) => g.uuid).join(',');
    if (key === S.gpuKey) return;
    S.gpuKey = key;
    Object.values(S.gpuCharts).forEach((c) => { c.util.destroy(); c.temp.destroy(); });
    S.gpuCharts = {};
    $('gpu-section').innerHTML = gpus.map((g) => `<article class="card gpu-card" data-idx="${g.index}">
        <header class="card-head"><h2>GPU ${g.index} · ${esc(g.name)}</h2><span class="card-sub" data-f="sub"></span></header>
        <div class="gpu-stats" data-f="stats"></div>
        <div class="grid-2">
          <div><h3 class="chart-title">Uso y VRAM</h3><div class="chart" data-f="chart-util"></div></div>
          <div><h3 class="chart-title">Temperatura</h3><div class="chart" data-f="chart-temp"></div></div>
        </div>
        <div data-f="procs"></div>
      </article>`).join('');
    for (const g of gpus) {
      const card = $('gpu-section').querySelector(`[data-idx="${g.index}"]`);
      S.gpuCharts[g.index] = {
        util: new LineChart(card.querySelector('[data-f="chart-util"]'), {
          series: [{ key: 'util', label: 'Uso', color: '--series-1' }, { key: 'mem', label: 'VRAM', color: '--series-2' }],
          format: fmtPct, axisFormat: axisPct, yMax: 100, windowMs: windowMs() }),
        temp: new LineChart(card.querySelector('[data-f="chart-temp"]'), {
          series: [{ key: 'temp', label: 'Temperatura', color: '--series-1' }],
          format: (v) => v.toFixed(0) + ' °C', axisFormat: (v) => v + ' °C', windowMs: windowMs() }),
      };
    }
    if (S.range === 'live') setGPULive(); else loadGPURange(S.range);
  }

  function ctNameById(id) {
    const c = S.docker && (S.docker.containers || []).find((x) => x.id === id);
    return c ? c.name : null;
  }

  function renderGPU() {
    const sec = $('gpu-section');
    sec.hidden = !gpuOn();
    if (sec.hidden) return;
    if (!S.gpu.present) {
      sec.innerHTML = `<div class="alert">${esc(S.gpu.error)}</div>`;
      S.gpuKey = '';
      return;
    }
    buildGPUSection();
    for (const g of S.gpu.gpus) {
      const card = sec.querySelector(`[data-idx="${g.index}"]`);
      if (!card) continue;
      card.querySelector('[data-f="sub"]').innerHTML = (S.gpu.available ? '' : '<span class="status" data-s="warning">Sin lectura</span> ') +
        `driver ${esc(g.driver)} · estado ${esc(g.pstate)}${g.clockSm != null ? ` · ${g.clockSm.toFixed(0)} MHz` : ''}`;
      const power = g.power != null ? `${g.power.toFixed(0)} W` : 'no disponible';
      card.querySelector('[data-f="stats"]').innerHTML = [
        ['Uso', fmtNum(g.util, '%'), meter(g.util || 0)],
        ['VRAM', `${fmtBytes(g.memUsed)} <small>de ${fmtBytes(g.memTotal)}</small>`, meter(g.memPct)],
        ['Temperatura', `${fmtNum(g.temp, ' °C')} ${tempBadge(g.temp)}`, ''],
        ['Consumo', power + (g.powerLimit != null ? ` <small>límite ${g.powerLimit.toFixed(0)} W</small>` : ''), ''],
        ['Ventilador', fmtNum(g.fan, '%'), ''],
      ].map(([l, v, m]) => `<div class="gpu-stat"><span>${l}</span><b>${v}</b>${m}</div>`).join('');

      const procs = (S.gpu.processes || []).filter((p) => p.gpu === g.index);
      card.querySelector('[data-f="procs"]').innerHTML = procs.length ? `<div class="table-wrap"><table class="table">
          <thead><tr><th>Proceso</th><th>Contenedor</th><th class="num">VRAM</th></tr></thead>
          <tbody>${procs.sort((a, b) => b.memUsed - a.memUsed).map((p) => `<tr><td class="mono">PID ${p.pid}</td>
            <td>${p.containerId ? esc(ctNameById(p.containerId) || p.containerId.slice(0, 12)) : '<span class="sub">del servidor</span>'}</td>
            <td class="num">${fmtBytes(p.memUsed)}</td></tr>`).join('')}</tbody></table></div>`
        : '<p class="gpu-note">Ningún proceso de cómputo (CUDA) informa uso de esta GPU.</p>';
    }
    if (S.range === 'live') setGPULive();
  }

  function setGPULive() {
    for (const [idx, c] of Object.entries(S.gpuCharts)) {
      const pts = S.gpuHistory[idx] || [];
      c.util.opts.windowMs = c.temp.opts.windowMs = windowMs();
      c.util.setData(pts);
      c.temp.setData(pts);
    }
  }

  async function loadGPURange(range) {
    for (const [idx, c] of Object.entries(S.gpuCharts)) {
      try {
        const d = await api(`api/history/gpu?idx=${idx}&range=${range}`);
        if (S.range !== range) return;
        c.util.opts.windowMs = c.temp.opts.windowMs = RANGE_MS[range];
        c.util.setData(d.points);
        c.temp.setData(d.points.map((p) => ({ t: p.t, temp: p.temp })));
      } catch (e) { /* el aviso de rango ya informa los errores */ }
    }
  }

  function gpuMemOf(c) {
    if (!S.gpu || !S.gpu.present) return 0;
    return (S.gpu.processes || []).filter((p) => p.containerId === c.id).reduce((s, p) => s + p.memUsed, 0);
  }

  function setHostCharts(pts) { Object.values(charts).forEach((c) => c.setData(pts)); }
  function setWindow(list, ms) { list.forEach((c) => { c.opts.windowMs = ms; }); }
  function bindSegmented(el, onChange) {
    el.addEventListener('click', (e) => {
      const b = e.target.closest('button[data-range]');
      if (!b) return;
      el.querySelectorAll('button').forEach((x) => x.setAttribute('aria-checked', String(x === b)));
      onChange(b.dataset.range);
    });
  }

  async function loadHostRange() {
    const range = S.range;
    if (range === 'live') {
      setWindow(Object.values(charts), windowMs());
      setHostCharts(S.hostHistory);
      setGPULive();
      $('range-note').textContent = `Últimos ${Math.round(windowMs() / 60000)} minutos, actualización cada ${S.settings.hostIntervalMs / 1000} s`;
      return;
    }
    $('range-note').textContent = 'Cargando…';
    try {
      const d = await api(`api/history/host?range=${range}`);
      if (S.range !== range) return;
      setWindow(Object.values(charts), RANGE_MS[range]);
      setHostCharts(d.points);
      loadGPURange(range);
      $('range-note').textContent = d.points.length
        ? `${RANGE_TXT[range]} · promedio cada ${bucketTxt(d.bucketSec)} · se guardan ${S.settings.retentionDays || 30} días`
        : 'Aún no hay datos guardados: el historial se registra cada minuto.';
    } catch (e) {
      $('range-note').textContent = 'No se pudo cargar el historial: ' + e.message;
    }
  }
  bindSegmented($('host-range'), (r) => { S.range = r; loadHostRange(); });
  setInterval(() => { if (S.range !== 'live' && S.tab === 'host') loadHostRange(); }, 60000);

  // ===================== Render: Contenedores =====================
  // CPU normalizada al total del host (100% = todos los núcleos), igual que el gráfico del servidor
  const ctCpu = (c) => c.cpu / Math.max(1, c.cpus);

  function healthOf(c) {
    if (c.health === 'unhealthy') return { s: 'critical', t: 'No saludable' };
    if (c.health === 'starting') return { s: 'warning', t: 'Iniciando' };
    if (c.health === 'healthy') return { s: 'good', t: 'Saludable' };
    return { s: 'good', t: 'En ejecución' };
  }
  const uptimeText = (status) => String(status || '').replace(/^Up\s+/i, '').replace(/\s*\(.*\)$/, '');

  function sortValue(c, key) {
    if (key === 'name') return c.name.toLowerCase();
    if (key === 'state') return { critical: 0, warning: 1, good: 2 }[healthOf(c).s];
    if (key === 'cpu') return ctCpu(c);
    if (key === 'rxSec') return c.rxSec + c.txSec;
    if (key === 'readSec') return c.readSec + c.writeSec;
    if (key === 'gpuMem') return gpuMemOf(c);
    return c[key];
  }

  function matches(c) {
    if (!S.search) return true;
    const q = S.search.toLowerCase();
    return [c.name, c.image, c.project].some((v) => v && v.toLowerCase().includes(q));
  }

  function renderDocker() {
    const d = S.docker;
    if (!d) return;
    const running = d.containers || [];
    const stopped = d.stopped || [];
    $('docker-count').textContent = running.length;

    const err = $('docker-error');
    err.hidden = !d.error;
    err.textContent = d.error || '';

    const hostMem = S.host ? S.host.memTotal : 0;
    const totCpu = running.reduce((s, c) => s + ctCpu(c), 0);
    const totMem = running.reduce((s, c) => s + c.memUsed, 0);
    const totRx = running.reduce((s, c) => s + c.rxSec, 0);
    const totTx = running.reduce((s, c) => s + c.txSec, 0);
    const unhealthy = running.filter((c) => c.health === 'unhealthy').length;
    const memPct = hostMem ? (totMem / hostMem) * 100 : null;
    $('docker-tiles').innerHTML = [
      tile('En ejecución', running.length, '', `${stopped.length} detenidos${unhealthy ? ` · <span class="status" data-s="critical">${unhealthy} no saludables</span>` : ''}`),
      tile('CPU de contenedores', fmtPct(totCpu), '', 'del total del servidor', totCpu),
      tile('Memoria de contenedores', fmtBytes(totMem), '', memPct != null ? `${fmtPct(memPct)} de la RAM del servidor` : '', memPct),
      tile('Red de contenedores', `↓ ${fmtRate(totRx)}`, '', `↑ ${fmtRate(totTx)} enviado`),
      d.engine ? tile('Docker', esc(d.engine.version), '', `API ${esc(d.engine.apiVersion)} · ${d.engine.images} imágenes · ${esc(d.engine.storageDriver)}`) : '',
    ].join('');

    $('ct-updated').textContent = d.updatedAt ? `Actualizado ${new Date(d.updatedAt).toLocaleTimeString('es', { hour12: false })}` : '';

    // Tabla principal
    const list = running.filter(matches).sort((a, b) => {
      const va = sortValue(a, S.sort.key), vb = sortValue(b, S.sort.key);
      return (va < vb ? -1 : va > vb ? 1 : 0) * S.sort.dir;
    });
    const tbody = $('ct-table').tBodies[0];
    const showGpu = !!(S.gpu && S.gpu.present);
    $('th-gpu').hidden = !showGpu;
    tbody.innerHTML = list.map((c) => {
      const hs = healthOf(c);
      const cpu = ctCpu(c);
      return `<tr class="row${S.open === c.id ? ' open' : ''}" data-id="${c.id}" tabindex="0" aria-expanded="${S.open === c.id}">
        <td><span class="chev">›</span> <span class="name">${esc(c.name)}</span>
          <span class="sub">${esc(c.image)}${c.project ? ` · ${esc(c.project)}` : ''}</span></td>
        <td><span class="status" data-s="${hs.s}">${hs.t}</span><span class="sub">${esc(uptimeText(c.status))}</span></td>
        <td title="${c.cpu.toFixed(1)}% de 1 núcleo (como docker stats)"><div class="meter-cell">${meter(cpu)}<span class="v">${fmtPct(cpu)}</span></div></td>
        <td><div class="meter-cell">${meter(c.memPct)}<span class="v">${fmtBytes(c.memUsed)}</span></div>
          <span class="sub">${fmtPct(c.memPct)} de ${fmtBytes(c.memLimit)}</span></td>
        <td class="num">${fmtRate(c.rxSec)}<span class="sub">${fmtRate(c.txSec)}</span></td>
        <td class="num">${fmtRate(c.readSec)}<span class="sub">${fmtRate(c.writeSec)}</span></td>
        ${showGpu ? `<td class="num">${gpuMemOf(c) ? fmtBytes(gpuMemOf(c)) : '–'}</td>` : ''}
        <td class="num">${c.pids || '–'}</td>
      </tr>`;
    }).join('');
    $('ct-empty').hidden = list.length > 0;
    $('ct-empty').textContent = running.length ? 'Ningún contenedor coincide con la búsqueda.' : (d.available ? 'No hay contenedores en ejecución.' : 'Docker no disponible.');

    // Fila de detalle persistente (los gráficos no se recrean en cada actualización)
    const open = S.open && running.find((c) => c.id === S.open);
    if (S.open && !open) closeDetail();
    if (open) {
      const row = tbody.querySelector(`tr[data-id="${S.open}"]`);
      if (row) {
        row.after(S.detailRow);
        updateDetailMeta(open);
        if (S.openCharts && S.ctRange === 'live') S.openCharts.forEach((ch) => ch.setData(S.openHistory));
      }
    }

    // Detenidos
    $('stopped-card').hidden = !S.showStopped || stopped.length === 0;
    $('stopped-table').tBodies[0].innerHTML = stopped.filter(matches).map((c) => `<tr>
      <td class="name">${esc(c.name)}</td><td class="mono">${esc(c.image)}</td>
      <td><span class="status" data-s="${c.state === 'exited' && /\(0\)/.test(c.status) ? 'neutral' : c.state === 'restarting' ? 'warning' : 'critical'}">${esc(c.status)}</span></td>
    </tr>`).join('');
    renderDF();
  }

  // ===================== Espacio de Docker =====================
  const DF_ROWS = [
    ['buildCache', 'Caché de build', 'capas intermedias de docker build', 'docker builder prune'],
    ['images', 'Imágenes', 'sin contenedor que las use', 'docker image prune -a'],
    ['containers', 'Contenedores', 'detenidos', 'docker container prune'],
  ];

  // Montaje que contiene una ruta (prefijo más largo), igual que en el servidor
  function mountOf(path, disks) {
    let best = null;
    for (const d of disks || []) {
      const m = d.mount;
      if ((path === m || m === '/' || path.startsWith(m.replace(/\/$/, '') + '/')) && (!best || m.length > best.mount.length)) best = d;
    }
    return best;
  }

  function renderDF() {
    const df = S.df;
    const sub = $('df-sub');
    const tbody = $('df-table').tBodies[0];
    if (!df || df.pending) {
      sub.textContent = 'Calculando… (Docker puede tardar unos minutos la primera vez)';
      tbody.innerHTML = '';
      $('df-disk').textContent = '';
      return;
    }
    if (!df.available) {
      sub.innerHTML = `<span class="status" data-s="warning">No disponible</span> ${esc(df.error || '')}`;
      tbody.innerHTML = '';
      $('df-disk').textContent = '';
      return;
    }
    const mins = Math.round((Date.now() - df.updatedAt) / 60000);
    sub.textContent = `Actualizado ${mins < 1 ? 'hace menos de 1 min' : `hace ${mins} min`} · se recalcula cada ${Math.round(df.intervalSec / 60)} min`;

    const disk = df.rootDir && S.host ? mountOf(df.rootDir, S.host.disks) : null;
    $('df-disk').innerHTML = disk
      ? `Docker guarda sus datos en <code>${esc(df.rootDir)}</code>, dentro del disco <b>${esc(disk.mount)}</b>: ${fmtPct(disk.percent)} usado, ${fmtBytes(disk.free)} libres ${statusBadge(disk.percent)}`
      : (df.rootDir ? `Docker guarda sus datos en <code>${esc(df.rootDir)}</code>.` : '');

    tbody.innerHTML = DF_ROWS.map(([k, label, what, cmd]) => {
      const u = df[k] || {};
      const pct = u.size ? (u.reclaimable / u.size) * 100 : 0;
      return `<tr>
        <td><span class="name">${label}</span><span class="sub">${u.count ?? 0} en total · ${u.active ?? 0} en uso</span></td>
        <td class="num">${fmtBytes(u.size)}</td>
        <td><div class="meter-cell">${meter(pct)}<span class="v">${fmtBytes(u.reclaimable)}</span></div><span class="sub">${what}</span></td>
        <td><span class="cmd"><code>${cmd}</code><button type="button" class="btn ghost copy" data-cmd="${cmd}" aria-label="Copiar ${cmd}">Copiar</button></span></td>
      </tr>`;
    }).join('');
    if (S.tab === 'docker' && Date.now() - S.dfLoadedAt > 5 * 60000) loadDFHistory();
  }

  $('df-table').addEventListener('click', async (e) => {
    const b = e.target.closest('button.copy');
    if (!b) return;
    try {
      await navigator.clipboard.writeText(b.dataset.cmd);
      b.textContent = 'Copiado';
    } catch (err) {
      b.textContent = 'No se pudo copiar';
    }
    setTimeout(() => { b.textContent = 'Copiar'; }, 1500);
  });

  async function loadDFHistory() {
    const range = S.dfRange;
    S.dfLoadedAt = Date.now();
    if (!S.dfChart) {
      S.dfChart = new LineChart($('chart-df'), {
        series: [{ key: 'bc', label: 'Caché de build', color: '--series-1' }, { key: 'img', label: 'Imágenes', color: '--series-2' }],
        format: (v) => fmtBytes(v), axisFormat: axisBytes, bytes: true, windowMs: RANGE_MS[range],
      });
    }
    try {
      const d = await api(`api/history/docker-disk?range=${range}`);
      if (S.dfRange !== range) return;
      S.dfChart.opts.windowMs = RANGE_MS[range];
      S.dfChart.setData(d.points);
      $('df-range-note').textContent = d.points.length
        ? `Espacio ocupado, ${RANGE_TXT[range]}`
        : 'Aún no hay datos: se guarda un punto en cada cálculo.';
    } catch (e) {
      $('df-range-note').textContent = 'No se pudo cargar el historial: ' + e.message;
    }
  }
  bindSegmented($('df-range'), (r) => { S.dfRange = r; loadDFHistory(); });

  function updateDetailMeta(c) {
    const el = S.detailRow.querySelector('.detail-meta');
    el.innerHTML = [
      ['ID', `<span class="mono">${esc(c.shortId)}</span>`],
      ['Imagen', esc(c.image)],
      ['Creado', new Date(c.created).toLocaleString('es')],
      ['Puertos', c.ports && c.ports.length ? esc(c.ports.join(', ')) : 'ninguno publicado'],
      ['CPU', `${c.cpu.toFixed(1)}% de 1 núcleo · ${c.cpus} núcleos visibles`],
      ['Red total', `↓ ${fmtBytes(c.rxTotal)} · ↑ ${fmtBytes(c.txTotal)}`],
      ['Disco total', `L ${fmtBytes(c.readTotal)} · E ${fmtBytes(c.writeTotal)}`],
    ].map(([k, v]) => `<span>${k}: <b>${v}</b></span>`).join('');
  }

  function closeDetail() {
    if (S.openCharts) S.openCharts.forEach((c) => c.destroy());
    if (S.detailRow) S.detailRow.remove();
    S.open = null; S.openCharts = null; S.detailRow = null; S.openHistory = [];
  }

  async function openDetail(id) {
    const was = S.open;
    closeDetail();
    if (was === id) { renderDocker(); return; }
    S.open = id;
    const tr = document.createElement('tr');
    tr.className = 'detail';
    S.ctRange = 'live';
    tr.innerHTML = `<td colspan="7"><div class="detail-meta"></div>
      <div class="chart-range"><div class="segmented" role="radiogroup" aria-label="Rango del contenedor">
        <button type="button" role="radio" data-range="live" aria-checked="true">En vivo</button>
        <button type="button" role="radio" data-range="1h" aria-checked="false">1 h</button>
        <button type="button" role="radio" data-range="24h" aria-checked="false">24 h</button>
        <button type="button" role="radio" data-range="7d" aria-checked="false">7 d</button>
        <button type="button" role="radio" data-range="30d" aria-checked="false">30 d</button>
      </div></div><div class="detail-grid">
      <div class="card"><header class="card-head"><h2>CPU</h2><span class="card-sub">% del total del servidor</span></header><div class="chart" data-c="cpu"></div></div>
      <div class="card"><header class="card-head"><h2>Memoria</h2><span class="card-sub">sin caché de páginas</span></header><div class="chart" data-c="mem"></div></div>
      <div class="card"><header class="card-head"><h2>Red</h2></header><div class="chart" data-c="net"></div></div>
    </div></td>`;
    S.detailRow = tr;
    renderDocker();
    const c = S.docker.containers.find((x) => x.id === id);
    const ctWindow = S.settings.historySize * S.settings.dockerIntervalMs;
    S.openCharts = [
      new LineChart(tr.querySelector('[data-c="cpu"]'), { series: [{ key: 'cpuN', label: 'CPU', color: '--series-1' }], format: fmtPct, axisFormat: axisPct, windowMs: ctWindow }),
      new LineChart(tr.querySelector('[data-c="mem"]'), { series: [{ key: 'mem', label: 'Memoria', color: '--series-1' }], format: (v) => fmtBytes(v), axisFormat: axisBytes, bytes: true, windowMs: ctWindow }),
      new LineChart(tr.querySelector('[data-c="net"]'), {
        series: [{ key: 'rx', label: 'Recibido', color: '--series-1' }, { key: 'tx', label: 'Enviado', color: '--series-2' }],
        format: fmtRate, axisFormat: axisBytes, bytes: true, windowMs: ctWindow,
      }),
    ];
    bindSegmented(tr.querySelector('.segmented'), async (range) => {
      S.ctRange = range;
      if (range === 'live') {
        setWindow(S.openCharts, ctWindow);
        S.openCharts.forEach((ch) => ch.setData(S.openHistory));
        return;
      }
      try {
        const d = await api(`api/history/container?name=${encodeURIComponent(c.name)}&range=${range}`);
        if (S.open !== id || S.ctRange !== range) return;
        setWindow(S.openCharts, RANGE_MS[range]);
        S.openCharts.forEach((ch) => ch.setData(d.points));
      } catch (e) { /* se mantiene la vista anterior */ }
    });
    try {
      const hist = await api(`api/containers/${encodeURIComponent(id)}/history`);
      if (S.open === id) {
        const cpus = c ? c.cpus : 1;
        S.openHistory = hist.map((p) => ({ ...p, cpuN: p.cpu / Math.max(1, cpus) }));
        if (S.ctRange === 'live') S.openCharts.forEach((ch) => ch.setData(S.openHistory));
      }
    } catch (e) { /* se llenará con el stream */ }
  }

  $('ct-table').tBodies[0].addEventListener('click', (e) => {
    const tr = e.target.closest('tr.row');
    if (tr) openDetail(tr.dataset.id);
  });
  $('ct-table').tBodies[0].addEventListener('keydown', (e) => {
    const tr = e.target.closest('tr.row');
    if (tr && (e.key === 'Enter' || e.key === ' ')) { e.preventDefault(); openDetail(tr.dataset.id); }
  });
  $('ct-table').tHead.addEventListener('click', (e) => {
    const th = e.target.closest('th[data-sort]');
    if (!th) return;
    const key = th.dataset.sort;
    S.sort = { key, dir: S.sort.key === key ? -S.sort.dir : (key === 'name' ? 1 : -1) };
    th.parentElement.querySelectorAll('th').forEach((x) => x.removeAttribute('aria-sort'));
    th.setAttribute('aria-sort', S.sort.dir === 1 ? 'ascending' : 'descending');
    renderDocker();
  });
  $('ct-search').addEventListener('input', (e) => { S.search = e.target.value.trim(); renderDocker(); });
  $('ct-stopped').addEventListener('change', (e) => { S.showStopped = e.target.checked; renderDocker(); });

  // ===================== Datos en vivo =====================
  function pushHostPoint(h) {
    S.hostHistory.push({ t: h.t, cpu: h.cpu, mem: h.memPct, rx: h.rxSec, tx: h.txSec, dr: h.readSec, dw: h.writeSec });
    if (S.hostHistory.length > S.settings.historySize) S.hostHistory.splice(0, S.hostHistory.length - S.settings.historySize);
  }

  function setLive(state, label) {
    $('live').dataset.state = state;
    $('live-label').textContent = label;
  }

  function connect() {
    const es = new EventSource('api/stream');
    es.onopen = () => setLive('live', 'En vivo');
    es.onerror = () => {
      setLive('error', 'Reconectando…');
      api('api/auth/me').catch(() => {}); // si la sesión expiró, redirige al login
    };
    es.addEventListener('logout', () => location.replace('/login'));
    es.addEventListener('host', (e) => {
      const h = JSON.parse(e.data);
      S.host = h;
      pushHostPoint(h);
      setLive('live', 'En vivo');
      if (S.tab === 'host') renderHost(); else renderHeader();
    });
    es.addEventListener('gpu', (e) => {
      S.gpu = JSON.parse(e.data);
      if (S.gpu.updatedAt && S.gpu.available) {
        for (const g of S.gpu.gpus) {
          const h = S.gpuHistory[g.index] || (S.gpuHistory[g.index] = []);
          const last = h[h.length - 1];
          if (!last || last.t < S.gpu.updatedAt) {
            h.push({ t: S.gpu.updatedAt, util: g.util, mem: g.memPct, temp: g.temp });
            if (h.length > S.settings.historySize) h.shift();
          }
        }
      }
      if (S.tab === 'host') renderHost();
    });
    es.addEventListener('dockerdf', (e) => {
      S.df = JSON.parse(e.data);
      S.dfLoadedAt = 0; // hay un punto nuevo en el historial
      if (S.tab === 'docker') renderDF();
    });
    es.addEventListener('docker', (e) => {
      S.docker = JSON.parse(e.data);
      if (S.open) {
        const c = S.docker.containers.find((x) => x.id === S.open);
        if (c && S.docker.updatedAt) {
          const last = S.openHistory[S.openHistory.length - 1];
          if (!last || last.t < S.docker.updatedAt) {
            S.openHistory.push({ t: S.docker.updatedAt, cpu: c.cpu, cpuN: ctCpu(c), mem: c.memUsed, rx: c.rxSec, tx: c.txSec });
            if (S.openHistory.length > S.settings.historySize) S.openHistory.shift();
          }
        }
      }
      $('docker-count').textContent = (S.docker.containers || []).length;
      if (S.tab === 'docker') renderDocker();
    });
  }

  // ===================== Alertas =====================
  let alertSettings = null;
  let alertsDirty = false;
  const fmtDate = (t) => new Date(t).toLocaleString('es', { day: '2-digit', month: '2-digit', hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false });
  const getPath = (o, path) => path.split('.').reduce((x, k) => (x == null ? x : x[k]), o);

  function syncThresholdInputs() {
    const f = $('alerts-form');
    for (const el of f.querySelectorAll('input[name$=".value"]')) {
      const sw = f.elements.namedItem(el.name.replace('.value', '.enabled'));
      el.disabled = sw ? !sw.checked : false;
    }
  }

  function fillAlertsForm(s) {
    const f = $('alerts-form');
    for (const el of f.elements) {
      if (!el.name) continue;
      const v = getPath(s, el.name);
      if (el.type === 'checkbox') el.checked = !!v;
      else if (el.name === 'ignoreContainers') el.value = (v || []).join(', ');
      else el.value = v ?? '';
    }
    syncThresholdInputs();
    alertsDirty = false;
  }

  function readAlertsForm() {
    const s = JSON.parse(JSON.stringify(alertSettings));
    for (const el of $('alerts-form').elements) {
      if (!el.name) continue;
      const path = el.name.split('.');
      let o = s;
      for (let i = 0; i < path.length - 1; i++) o = o[path[i]];
      const k = path[path.length - 1];
      if (el.type === 'checkbox') o[k] = el.checked;
      else if (el.name === 'ignoreContainers') o[k] = el.value.split(',').map((x) => x.trim()).filter(Boolean);
      else o[k] = Number(el.value);
    }
    return s;
  }

  function validateAlerts(s) {
    for (const [k, label] of [['cpu', 'CPU'], ['mem', 'Memoria'], ['disk', 'Disco'], ['swap', 'Swap'], ['containerMem', 'Memoria de contenedor']]) {
      const v = s[k].value;
      if (!Number.isFinite(v) || v < 1 || v > 100) return `El umbral de ${label} debe estar entre 1 y 100.`;
    }
    for (const [k, label] of [['gpuMem', 'VRAM'], ['gpuUtil', 'uso de GPU']]) {
      const v = s[k].value;
      if (!Number.isFinite(v) || v < 1 || v > 100) return `El umbral de ${label} debe estar entre 1 y 100.`;
    }
    if (!Number.isFinite(s.gpuTemp.value) || s.gpuTemp.value < 30 || s.gpuTemp.value > 120) return 'El umbral de temperatura de GPU debe estar entre 30 y 120 °C.';
    const bcv = s.buildCacheGb.value;
    if (!Number.isFinite(bcv) || bcv < 1 || bcv > 100000) return 'El umbral de la caché de build debe estar entre 1 y 100000 GB.';
    if (!Number.isInteger(s.durationMin) || s.durationMin < 0 || s.durationMin > 1440) return 'La duración debe estar entre 0 y 1440 minutos.';
    if (!Number.isInteger(s.cooldownMin) || s.cooldownMin < 1 || s.cooldownMin > 1440) return 'El tiempo entre avisos debe estar entre 1 y 1440 minutos.';
    return '';
  }

  function alertsMsg(text, state) {
    const m = $('alerts-msg');
    m.textContent = text;
    if (state) m.dataset.s = state; else delete m.dataset.s;
  }

  const sevStatus = (sev) => (sev === 'critical' ? 'critical' : sev === 'good' ? 'good' : 'warning');
  const stateTxt = { firing: 'Disparada', resolved: 'Recuperada', info: 'Seguridad' };
  const auditTxt = {
    login_ok: ['good', 'Inicio de sesión'], login_failed: ['warning', 'Intento fallido'], account_locked: ['critical', 'Cuenta bloqueada'],
    logout: ['neutral', 'Cierre de sesión'], password_changed: ['good', 'Contraseña cambiada'],
    password_change_failed: ['warning', 'Cambio de contraseña fallido'], settings_changed: ['neutral', 'Configuración modificada'],
    admin_created: ['neutral', 'Administrador creado'], admin_reset: ['warning', 'Contraseña restablecida'],
  };

  function renderActive(active) {
    $('alerts-count').hidden = !active.length;
    $('alerts-count').textContent = active.length;
    $('active-sub').textContent = active.length ? `${active.length} en curso` : '';
    $('active-list').innerHTML = active.length
      ? active.sort((a, b) => new Date(a.since) - new Date(b.since)).map((a) => `<div class="active-item">
          <span class="status" data-s="${sevStatus(a.severity)}">${a.severity === 'critical' ? 'Crítica' : 'Advertencia'}</span>
          <span>${esc(a.message)}</span><span class="since">desde ${fmtDate(a.since)}</span></div>`).join('')
      : '<p class="ok-line"><span class="status" data-s="good">Todo normal</span> No hay alertas activas.</p>';
  }

  async function refreshAlertBadge() {
    try {
      const d = await api('api/alerts/events');
      renderActive(d.active || []);
      if (S.tab === 'alerts') renderEvents(d.events || []);
    } catch (e) { /* sin cambios */ }
  }

  function renderEvents(events) {
    $('events-table').tBodies[0].innerHTML = events.map((e) => `<tr>
      <td class="nowrap">${fmtDate(e.at)}</td>
      <td><span class="status" data-s="${e.state === 'resolved' ? 'good' : sevStatus(e.severity)}">${stateTxt[e.state] || esc(e.state)}</span></td>
      <td class="msg">${esc(e.message)}${e.notified ? '<span class="sub">enviada a Telegram</span>' : ''}</td>
    </tr>`).join('') || '<tr><td colspan="3" class="empty">Sin alertas registradas.</td></tr>';
  }

  async function loadAlertsTab() {
    try {
      const [cfg, ev, audit] = await Promise.all([api('api/alerts/settings'), api('api/alerts/events'), api('api/audit')]);
      if (!alertsDirty) {
        alertSettings = cfg.settings;
        fillAlertsForm(alertSettings);
      }
      $('tg-status').innerHTML = cfg.telegram
        ? `<span class="status" data-s="good">Telegram conectado</span> · chat ${esc(cfg.telegramChatId)}`
        : '<span class="status" data-s="warning">Telegram no configurado</span> · defínalo en el .env';
      $('tg-test').disabled = !cfg.telegram;
      document.querySelector('.gpu-thresholds').hidden = !(S.gpu && S.gpu.present);
      renderActive(ev.active || []);
      renderEvents(ev.events || []);
      $('audit-table').tBodies[0].innerHTML = audit.map((a) => {
        const [st, txt] = auditTxt[a.event] || ['neutral', a.event];
        return `<tr><td class="nowrap">${fmtDate(a.at)}</td>
          <td><span class="status" data-s="${st}">${txt}</span><span class="sub">${esc(a.user)}${a.detail && a.event !== 'login_ok' ? ' · ' + esc(a.detail) : ''}</span></td>
          <td class="mono">${esc(a.ip)}</td></tr>`;
      }).join('') || '<tr><td colspan="3" class="empty">Sin registros.</td></tr>';
    } catch (e) {
      alertsMsg('No se pudo cargar: ' + e.message, 'error');
    }
  }
  setInterval(() => { if (S.tab === 'alerts') loadAlertsTab(); }, 30000);

  $('alerts-form').addEventListener('input', () => { alertsDirty = true; syncThresholdInputs(); alertsMsg(''); });
  $('alerts-form').addEventListener('change', () => { alertsDirty = true; syncThresholdInputs(); });
  $('alerts-reset').addEventListener('click', () => { if (alertSettings) fillAlertsForm(alertSettings); alertsMsg(''); });
  $('alerts-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const s = readAlertsForm();
    const err = validateAlerts(s);
    if (err) { alertsMsg(err, 'error'); return; }
    $('alerts-save').disabled = true;
    try {
      const d = await api('api/alerts/settings', { method: 'PUT', body: s });
      alertSettings = d.settings;
      fillAlertsForm(alertSettings);
      alertsMsg('Configuración guardada', 'ok');
    } catch (ex) {
      alertsMsg(ex.message, 'error');
    } finally {
      $('alerts-save').disabled = false;
    }
  });
  $('tg-test').addEventListener('click', async () => {
    $('tg-test').disabled = true;
    alertsMsg('Enviando mensaje de prueba…');
    try {
      await api('api/alerts/test', { method: 'POST' });
      alertsMsg('Mensaje de prueba enviado a Telegram', 'ok');
    } catch (ex) {
      alertsMsg(ex.message, 'error');
    } finally {
      $('tg-test').disabled = false;
    }
  });

  // ===================== Usuario y contraseña =====================
  let pwForced = false;
  function openPw(forced) {
    pwForced = forced;
    $('pw-form').reset();
    $('pw-error').hidden = true;
    $('pw-cancel').hidden = forced;
    $('pw-title').textContent = forced ? 'Cambie la contraseña inicial' : 'Cambiar contraseña';
    $('pw-modal').hidden = false;
    $('pw-current').focus();
  }
  function closePw() { if (!pwForced) $('pw-modal').hidden = true; }
  function pwError(msg) { $('pw-error').textContent = msg; $('pw-error').hidden = !msg; }

  $('pw-cancel').addEventListener('click', closePw);
  $('pw-modal').addEventListener('keydown', (e) => { if (e.key === 'Escape') closePw(); });
  $('pw-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const cur = $('pw-current').value, nw = $('pw-new').value, cf = $('pw-confirm').value;
    if (!cur || !nw) { pwError('Complete todos los campos.'); return; }
    if (nw.length < 12) { pwError('La nueva contraseña debe tener al menos 12 caracteres.'); return; }
    if (nw !== cf) { pwError('Las contraseñas nuevas no coinciden.'); return; }
    $('pw-save').disabled = true;
    try {
      await api('api/auth/password', { method: 'POST', body: { current: cur, new: nw } });
      location.reload(); // la sesión se renovó: se recarga con el nuevo token CSRF
    } catch (ex) {
      pwError(ex.message);
    } finally {
      $('pw-save').disabled = false;
    }
  });

  const menu = $('user-menu');
  $('user-btn').addEventListener('click', (e) => {
    e.stopPropagation();
    menu.hidden = !menu.hidden;
    $('user-btn').setAttribute('aria-expanded', String(!menu.hidden));
  });
  document.addEventListener('click', () => { menu.hidden = true; $('user-btn').setAttribute('aria-expanded', 'false'); });
  $('menu-password').addEventListener('click', () => openPw(false));
  $('menu-logout').addEventListener('click', async () => {
    try { await api('api/auth/logout', { method: 'POST' }); } catch (e) { /* igual se redirige */ }
    location.replace('/login');
  });


  async function init() {
    let me;
    try {
      me = await api('api/auth/me');
    } catch (e) { return; }
    CSRF = me.csrf;
    $('user-name').textContent = me.username;
    if (me.mustChangePassword) { openPw(true); return; }
    try {
      const snap = await api('api/snapshot');
      S.info = snap.info;
      S.host = snap.host;
      S.docker = snap.docker;
      S.df = snap.dockerDf || null;
      S.gpu = snap.gpu || null;
      S.gpuHistory = snap.gpuHistory || {};
      S.settings = snap.settings || S.settings;
      S.hostHistory = snap.hostHistory || [];
    } catch (e) {
      setLive('error', 'Sin conexión');
    }
    initHostCharts();
    setTab(['docker', 'alerts'].includes(S.tab) ? S.tab : 'host');
    loadHostRange();
    if (S.docker) $('docker-count').textContent = (S.docker.containers || []).length;
    connect();
    refreshAlertBadge();
    setInterval(refreshAlertBadge, 60000);
  }

  init();
})();
