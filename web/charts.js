/* Gráfico de líneas SVG ligero, sin dependencias.
 * - línea 2px, área al 10% (una sola serie), rejilla hairline, un solo eje Y
 * - leyenda con valor actual cuando hay >= 2 series
 * - crosshair + tooltip al pasar el mouse
 */
(function () {
  const SVGNS = 'http://www.w3.org/2000/svg';
  const M = { top: 10, right: 14, bottom: 22, left: 56 };

  function niceStep(range, ticks) {
    const raw = range / ticks;
    const mag = Math.pow(10, Math.floor(Math.log10(raw)));
    const n = raw / mag;
    return (n <= 1 ? 1 : n <= 2 ? 2 : n <= 2.5 ? 2.5 : n <= 5 ? 5 : 10) * mag;
  }

  // Escalas "bonitas" para bytes/s (múltiplos 1-2-5 de potencias de 1024)
  function niceBytesMax(max) {
    if (max <= 0) return 1024;
    const units = Math.pow(1024, Math.floor(Math.log(max) / Math.log(1024)));
    const step = niceStep(max / units, 4) * units;
    return Math.ceil(max / step) * step;
  }

  function fmtTime(t) {
    const d = new Date(t);
    return d.toLocaleTimeString('es', { hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false });
  }

  class LineChart {
    /**
     * @param {HTMLElement} el
     * @param {{series:{key:string,label:string,color:string}[], format:(v:number)=>string,
     *          axisFormat?:(v:number)=>string, yMax?:number, bytes?:boolean, windowMs?:number}} opts
     */
    constructor(el, opts) {
      this.el = el;
      this.opts = opts;
      this.data = [];
      this.hoverX = null;
      this.tooltip = document.getElementById('tooltip');
      el.innerHTML = '';
      if (opts.series.length > 1) {
        this.legend = document.createElement('div');
        this.legend.className = 'legend';
        el.parentElement.insertBefore(this.legend, el);
      }
      this.svg = document.createElementNS(SVGNS, 'svg');
      this.svg.setAttribute('role', 'img');
      el.appendChild(this.svg);
      this.svg.addEventListener('pointermove', (e) => { this.hoverX = e.clientX; this.drawHover(); });
      this.svg.addEventListener('pointerleave', () => { this.hoverX = null; this.drawHover(); });
      this.ro = new ResizeObserver(() => this.render());
      this.ro.observe(el);
    }

    destroy() {
      this.ro.disconnect();
      this.tooltip.hidden = true;
      if (this.legend) this.legend.remove();
    }

    setData(points) {
      this.data = points;
      this.render();
    }

    color(s) {
      return getComputedStyle(this.el).getPropertyValue(s.color).trim() || s.color;
    }

    render() {
      const w = this.el.clientWidth, h = this.el.clientHeight;
      if (!w || !h) return;
      const { series, format, axisFormat = format, bytes } = this.opts;
      const pts = this.data;
      const iw = w - M.left - M.right, ih = h - M.top - M.bottom;
      this.svg.setAttribute('viewBox', `0 0 ${w} ${h}`);

      // Leyenda (texto en tinta de texto; el color va en la muestra)
      if (this.legend) {
        const last = pts[pts.length - 1] || {};
        this.legend.innerHTML = series.map((s) =>
          `<span class="legend-item"><span class="swatch" style="background:var(${s.color})"></span>${s.label}` +
          ` <b>${last[s.key] == null ? '–' : format(last[s.key])}</b></span>`).join('');
      }

      let html = '';
      if (pts.length < 2) {
        html = `<text class="empty-msg" x="${w / 2}" y="${h / 2}" text-anchor="middle">Recolectando datos…</text>`;
        this.svg.innerHTML = html;
        this.scale = null;
        return;
      }

      // Dominio X: ventana fija para que el gráfico "corra" de derecha a izquierda
      const t1 = pts[pts.length - 1].t;
      const t0 = this.opts.windowMs ? Math.min(pts[0].t, t1 - 1000) : pts[0].t;
      const tMin = this.opts.windowMs ? Math.max(t0, t1 - this.opts.windowMs) : t0;

      let max = 0;
      for (const p of pts) for (const s of series) if (p[s.key] != null && p[s.key] > max) max = p[s.key];
      let yMax;
      if (this.opts.yMax) yMax = this.opts.yMax;
      else if (bytes) yMax = niceBytesMax(max * 1.1);
      else { const st = niceStep(Math.max(max, 1) * 1.1, 4); yMax = Math.ceil(Math.max(max, 1) * 1.1 / st) * st; }

      const x = (t) => M.left + ((t - tMin) / Math.max(1, t1 - tMin)) * iw;
      const y = (v) => M.top + ih - (Math.min(v, yMax) / yMax) * ih;
      this.scale = { x, y, tMin, t1, iw, ih, w, h };

      // Rejilla + ticks Y
      const step = bytes ? yMax / 4 : niceStep(yMax, 4);
      html += '<g class="grid">';
      for (let v = 0; v <= yMax + 1e-9; v += step) {
        const yy = Math.round(y(v)) + 0.5;
        if (v > 0) html += `<line x1="${M.left}" x2="${w - M.right}" y1="${yy}" y2="${yy}"/>`;
        html += `<text class="tick" x="${M.left - 8}" y="${yy + 4}" text-anchor="end">${axisFormat(v)}</text>`;
      }
      html += '</g>';
      const by = Math.round(y(0)) + 0.5;
      html += `<line class="baseline" x1="${M.left}" x2="${w - M.right}" y1="${by}" y2="${by}"/>`;

      // Ticks X (tiempo)
      const nx = Math.max(2, Math.min(6, Math.floor(iw / 110)));
      for (let i = 0; i <= nx; i++) {
        const t = tMin + ((t1 - tMin) * i) / nx;
        const anchor = i === 0 ? 'start' : i === nx ? 'end' : 'middle';
        html += `<text class="tick" x="${x(t)}" y="${h - 4}" text-anchor="${anchor}">${fmtTime(t)}</text>`;
      }

      // Series
      const visible = pts.filter((p) => p.t >= tMin);
      for (const s of series) {
        const c = `var(${s.color})`;
        let d = '', first = null, lastPt = null, pen = false;
        for (const p of visible) {
          const v = p[s.key];
          if (v == null) { pen = false; continue; }
          const px = x(p.t).toFixed(1), py = y(v).toFixed(1);
          d += (pen ? 'L' : 'M') + px + ',' + py;
          pen = true;
          if (!first) first = [px, py];
          lastPt = [px, py];
        }
        if (!lastPt) continue;
        if (series.length === 1) {
          html += `<path class="area" fill="${c}" d="${d}L${lastPt[0]},${by}L${first[0]},${by}Z"/>`;
        }
        html += `<path class="line" stroke="${c}" d="${d}"/>`;
        html += `<circle class="dot" r="4" cx="${lastPt[0]}" cy="${lastPt[1]}" fill="${c}"/>`;
      }
      html += '<g class="hover"></g>';
      // Área de captura del puntero (más grande que las marcas)
      html += `<rect x="${M.left}" y="0" width="${iw}" height="${h}" fill="transparent"/>`;
      this.svg.innerHTML = html;
      this.svg.setAttribute('aria-label', series.map((s) => {
        const last = pts[pts.length - 1][s.key];
        return `${s.label}: ${last == null ? 'sin dato' : format(last)}`;
      }).join(', '));
      this.drawHover();
    }

    drawHover() {
      const g = this.svg.querySelector('.hover');
      if (!g || !this.scale || this.hoverX == null) {
        if (g) g.innerHTML = '';
        if (this._tt) { this.tooltip.hidden = true; this._tt = false; }
        return;
      }
      const rect = this.svg.getBoundingClientRect();
      const { x, y, tMin, t1, iw } = this.scale;
      const px = this.hoverX - rect.left;
      const t = tMin + ((px - M.left) / iw) * (t1 - tMin);
      let best = null;
      for (const p of this.data) {
        if (p.t < tMin) continue;
        if (!best || Math.abs(p.t - t) < Math.abs(best.t - t)) best = p;
      }
      if (!best) return;
      const cx = x(best.t);
      let html = `<line class="cross" x1="${Math.round(cx) + 0.5}" x2="${Math.round(cx) + 0.5}" y1="${M.top}" y2="${M.top + this.scale.ih}"/>`;
      let rows = '';
      for (const s of this.opts.series) {
        const v = best[s.key];
        if (v != null) html += `<circle class="dot" r="4" cx="${cx}" cy="${y(v)}" fill="var(${s.color})"/>`;
        rows += `<div class="tt-row"><span><span class="swatch" style="background:var(${s.color})"></span>${s.label}</span>` +
          `<b>${v == null ? '–' : this.opts.format(v)}</b></div>`;
      }
      g.innerHTML = html;
      const tt = this.tooltip;
      tt.innerHTML = `<div class="tt-time">${fmtTime(best.t)}</div>${rows}`;
      tt.hidden = false;
      this._tt = true;
      const tw = tt.offsetWidth, th = tt.offsetHeight;
      let left = rect.left + cx + 14;
      if (left + tw > window.innerWidth - 8) left = rect.left + cx - tw - 14;
      tt.style.left = left + 'px';
      tt.style.top = Math.max(8, rect.top + M.top) + 'px';
      if (rect.top + M.top + th > window.innerHeight) tt.style.top = (window.innerHeight - th - 8) + 'px';
    }
  }

  window.LineChart = LineChart;
})();
