/* LogSim dashboard — vanilla JS, no build step, no external dependencies. */
'use strict';

/* ============================ utilities ============================ */

const $ = (sel, root = document) => root.querySelector(sel);
const $$ = (sel, root = document) => Array.from(root.querySelectorAll(sel));

function esc(s) {
  return String(s == null ? '' : s)
    .replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;').replace(/'/g, '&#39;');
}

function fmtCount(n) {
  n = Number(n) || 0;
  if (Math.abs(n) < 1000) return String(n);
  const u = ['', 'K', 'M', 'B', 'T'];
  let v = n, i = 0;
  while (Math.abs(v) >= 1000 && i < u.length - 1) { v /= 1000; i++; }
  return (v >= 100 ? v.toFixed(0) : v >= 10 ? v.toFixed(1) : v.toFixed(2)) + u[i];
}
function fmtBytes(b) {
  b = Number(b) || 0;
  if (b <= 0) return '0B';
  const u = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  let v = b, i = 0;
  while (v >= 1024 && i < u.length - 1) { v /= 1024; i++; }
  return (i === 0 ? String(b) : v.toFixed(v >= 100 ? 0 : 1)) + u[i];
}
function fmtPct(x, d = 1) { return (x * 100).toFixed(d) + '%'; }
function fmtHours(sec) { return (Number(sec) / 3600).toFixed(2) + 'h'; }

const BASE_TIME = Date.UTC(2026, 10, 18, 0, 0, 0); // Go BaseTime = 2026-11-18 UTC (JS month 10)
function fmtClock(sec, withDay = true) {
  const d = new Date(BASE_TIME + Number(sec) * 1000);
  const p = (n) => String(n).padStart(2, '0');
  const hm = `${p(d.getUTCHours())}:${p(d.getUTCMinutes())}`;
  if (!withDay) return hm;
  return `${p(d.getUTCMonth() + 1)}-${p(d.getUTCDate())} ${hm}`;
}
function fmtClockShort(sec) {
  const d = new Date(BASE_TIME + Number(sec) * 1000);
  const p = (n) => String(n).padStart(2, '0');
  return `${p(d.getUTCMonth() + 1)}-${p(d.getUTCDate())} ${p(d.getUTCHours())}:${p(d.getUTCMinutes())}`;
}

async function api(path, opts) {
  const res = await fetch(path, opts);
  if (!res.ok) {
    let msg = res.statusText;
    try { const j = await res.json(); msg = j.error || msg; } catch (_) {}
    throw new Error(msg);
  }
  return res.json();
}
function postJSON(path, body) {
  return api(path, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
}

const SEV_RANK = { critical: 0, high: 1, medium: 2, low: 3 };
const SEV_LABEL = { critical: '严重', high: '高', medium: '中', low: '低' };
const RULE_LABEL = {
  rate_tight: '限速过紧/丢弃',
  memory_storage: '内存存储',
  retention_short: '回看不足 1 天',
  forward_backlog: '转发积压',
  critical_not_isolated: '关键服务未隔离',
  cap_over_volume: '上限超卷容量',
  reconcile_failed: '对账失败',
};
const PALETTE = ['#4493f8', '#f85149', '#3fb950', '#d29922', '#bc8cff', '#39c5cf',
  '#ffa657', '#ff7b72', '#7ee787', '#79c0ff', '#e3b341', '#db61a2'];
function svcColor(name, idx) {
  let h = 0;
  for (let i = 0; i < name.length; i++) h = (h * 31 + name.charCodeAt(i)) >>> 0;
  return PALETTE[h % PALETTE.length];
}

/* Normalize Go nil slices/maps that serialize as null so template code and
   chart engines can always call .map/.length. */
function normResult(r) {
  if (!r) return r;
  r.topDropWindows = r.topDropWindows || [];
  r.reboots = r.reboots || [];
  r.serviceResults = r.serviceResults || [];
  r.serviceResults.forEach((s) => {
    s.minuteOffered = s.minuteOffered || [];
    s.minuteDropped = s.minuteDropped || [];
    s.minuteAccepted = s.minuteAccepted || [];
    s.topWindows = s.topWindows || [];
  });
  r.stores = r.stores || [];
  r.stores.forEach((st) => {
    st.segments = st.segments || [];
    st.removedSegments = st.removedSegments || [];
    st.minuteBytes = st.minuteBytes || [];
    st.minuteEvents = st.minuteEvents || [];
    st.headCriticalRetained = st.headCriticalRetained || {};
    st.config = st.config || {};
  });
  if (r.forward) {
    r.forward.minuteQueueMax = r.forward.minuteQueueMax || [];
    r.forward.minuteForwarded = r.forward.minuteForwarded || [];
  }
  return r;
}
function normDetail(d) {
  if (!d) return d;
  if (d.check) d.check.issues = d.check.issues || [];
  if (d.result) normResult(d.result);
  return d;
}

/* global tooltip */
const tipEl = $('#chartTooltip');
function tipShow(html, x, y) {
  tipEl.innerHTML = html;
  tipEl.style.display = 'block';
  tipEl.style.position = 'fixed';
  const w = tipEl.offsetWidth, h = tipEl.offsetHeight;
  let left = x + 14, top = y + 14;
  if (left + w > window.innerWidth - 8) left = x - w - 14;
  if (top + h > window.innerHeight - 8) top = y - h - 14;
  tipEl.style.left = left + 'px';
  tipEl.style.top = top + 'px';
}
function tipHide() { tipEl.style.display = 'none'; }

/* ============================ chart engine ============================ */

/**
 * Renders a compact SVG time series chart.
 * opts: { height, xCount, xLabel(i), yFormat(v), yMax, series:[{name,color,values,kind:'line'|'area',width}],
 *         bands:[{from,to,color,label}], markers:[{x,color,label}], tip(idx) -> html }
 * x is a bin index in [0, xCount-1].
 */
function renderTimeChart(container, opts) {
  container.innerHTML = '';
  const W = 1200, H = opts.height || 260;
  const M = { l: 60, r: 18, t: 16, b: 30 };
  const iw = W - M.l - M.r, ih = H - M.t - M.b;
  const N = opts.xCount;
  const X = (i) => M.l + (N <= 1 ? 0 : (i / (N - 1)) * iw);

  let yMax = opts.yMax || 0;
  if (!yMax) {
    for (const s of opts.series) for (const v of s.values) if (v > yMax) yMax = v;
    if (yMax === 0) yMax = 1;
    yMax = yMax * 1.08;
  }
  const Y = (v) => M.t + ih - Math.min(v, yMax) / yMax * ih;

  const svgNS = 'http://www.w3.org/2000/svg';
  const svg = document.createElementNS(svgNS, 'svg');
  svg.setAttribute('viewBox', `0 0 ${W} ${H}`);
  svg.style.width = '100%';
  svg.style.height = 'auto';
  svg.style.display = 'block';
  container.appendChild(svg);

  // grid + y labels
  const ticks = 4;
  for (let i = 0; i <= ticks; i++) {
    const v = yMax * (1 - i / ticks);
    const y = Y(v);
    const ln = document.createElementNS(svgNS, 'line');
    ln.setAttribute('x1', M.l); ln.setAttribute('x2', W - M.r);
    ln.setAttribute('y1', y); ln.setAttribute('y2', y);
    ln.setAttribute('stroke', '#222d3b'); ln.setAttribute('stroke-width', 1);
    svg.appendChild(ln);
    const tx = document.createElementNS(svgNS, 'text');
    tx.setAttribute('x', M.l - 8); tx.setAttribute('y', y + 4);
    tx.setAttribute('text-anchor', 'end');
    tx.setAttribute('fill', '#6b7a8d'); tx.setAttribute('font-size', 11);
    tx.setAttribute('font-family', 'Menlo, Consolas, monospace');
    tx.textContent = opts.yFormat ? opts.yFormat(v) : fmtCount(v);
    svg.appendChild(tx);
  }
  // x ticks every 3h for minute bins (180 bins) or generic
  const stepBins = opts.xTickStep || (N > 100 ? 180 : Math.ceil(N / 8));
  for (let i = 0; i < N; i += stepBins) {
    const x = X(i);
    const tx = document.createElementNS(svgNS, 'text');
    tx.setAttribute('x', x); tx.setAttribute('y', H - 8);
    tx.setAttribute('text-anchor', 'middle');
    tx.setAttribute('fill', '#6b7a8d'); tx.setAttribute('font-size', 11);
    tx.setAttribute('font-family', 'Menlo, Consolas, monospace');
    tx.textContent = opts.xLabel ? opts.xLabel(i) : String(i);
    svg.appendChild(tx);
  }

  // bands (e.g. incident head window)
  for (const band of opts.bands || []) {
    const x1 = X(Math.max(0, band.from)), x2 = X(Math.min(N - 1, band.to));
    const r = document.createElementNS(svgNS, 'rect');
    r.setAttribute('x', x1); r.setAttribute('y', M.t);
    r.setAttribute('width', Math.max(1, x2 - x1)); r.setAttribute('height', ih);
    r.setAttribute('fill', band.color || 'rgba(248,81,73,.10)');
    svg.appendChild(r);
    if (band.label) {
      const t = document.createElementNS(svgNS, 'text');
      t.setAttribute('x', x1 + 6); t.setAttribute('y', M.t + 14);
      t.setAttribute('fill', band.labelColor || '#ff7b72'); t.setAttribute('font-size', 11);
      t.setAttribute('font-weight', 700);
      t.textContent = band.label;
      svg.appendChild(t);
    }
  }
  // vertical markers
  for (const mk of opts.markers || []) {
    const x = X(mk.x);
    const ln = document.createElementNS(svgNS, 'line');
    ln.setAttribute('x1', x); ln.setAttribute('x2', x);
    ln.setAttribute('y1', M.t); ln.setAttribute('y2', M.t + ih);
    ln.setAttribute('stroke', mk.color || '#d29922');
    ln.setAttribute('stroke-width', 1.5); ln.setAttribute('stroke-dasharray', '4 3');
    svg.appendChild(ln);
    if (mk.label) {
      const t = document.createElementNS(svgNS, 'text');
      t.setAttribute('x', x + 4); t.setAttribute('y', M.t + 12);
      t.setAttribute('fill', mk.color || '#d29922'); t.setAttribute('font-size', 10.5);
      t.setAttribute('font-weight', 700);
      t.textContent = mk.label;
      svg.appendChild(t);
    }
  }

  // series
  for (const s of opts.series) {
    const vals = s.values;
    if (!vals || !vals.length) continue;
    let dLine = '', dArea = '';
    const step = Math.max(1, Math.floor(N / 1400)); // downsample path density
    for (let i = 0; i < N; i += step) {
      const v = vals[Math.min(i, vals.length - 1)] || 0;
      const px = X(i), py = Y(v);
      dLine += (i === 0 ? 'M' : 'L') + px.toFixed(1) + ' ' + py.toFixed(1);
    }
    const lastI = N - 1;
    dLine += 'L' + X(lastI).toFixed(1) + ' ' + Y(vals[lastI] || 0).toFixed(1);
    if (s.kind === 'area') {
      dArea = dLine + `L${X(lastI).toFixed(1)} ${Y(0)} L${X(0).toFixed(1)} ${Y(0)} Z`;
      const path = document.createElementNS(svgNS, 'path');
      path.setAttribute('d', dArea);
      path.setAttribute('fill', s.color); path.setAttribute('fill-opacity', s.fillOpacity || 0.18);
      svg.appendChild(path);
    }
    const path = document.createElementNS(svgNS, 'path');
    path.setAttribute('d', dLine);
    path.setAttribute('fill', 'none');
    path.setAttribute('stroke', s.color);
    path.setAttribute('stroke-width', s.width || 1.6);
    path.setAttribute('stroke-linejoin', 'round');
    path.setAttribute('stroke-linecap', 'round');
    if (s.dash) path.setAttribute('stroke-dasharray', s.dash);
    svg.appendChild(path);
  }

  // hover layer
  const hoverLine = document.createElementNS(svgNS, 'line');
  hoverLine.setAttribute('y1', M.t); hoverLine.setAttribute('y2', M.t + ih);
  hoverLine.setAttribute('stroke', '#e6edf3'); hoverLine.setAttribute('stroke-width', 1);
  hoverLine.setAttribute('opacity', 0);
  svg.appendChild(hoverLine);
  const dots = opts.series.map(() => {
    const c = document.createElementNS(svgNS, 'circle');
    c.setAttribute('r', 3.5); c.setAttribute('fill', '#fff');
    c.setAttribute('stroke-width', 2); c.setAttribute('opacity', 0);
    svg.appendChild(c);
    return c;
  });
  const overlay = document.createElementNS(svgNS, 'rect');
  overlay.setAttribute('x', M.l); overlay.setAttribute('y', M.t);
  overlay.setAttribute('width', iw); overlay.setAttribute('height', ih);
  overlay.setAttribute('fill', 'transparent');
  overlay.style.cursor = 'crosshair';
  svg.appendChild(overlay);

  overlay.addEventListener('mousemove', (e) => {
    const rect = svg.getBoundingClientRect();
    const sx = W / rect.width;
    const mx = (e.clientX - rect.left) * sx;
    let idx = Math.round(((mx - M.l) / iw) * (N - 1));
    idx = Math.max(0, Math.min(N - 1, idx));
    const hx = X(idx);
    hoverLine.setAttribute('x1', hx); hoverLine.setAttribute('x2', hx);
    hoverLine.setAttribute('opacity', 0.5);
    opts.series.forEach((s, si) => {
      const v = s.values[Math.min(idx, s.values.length - 1)] || 0;
      const dot = dots[si];
      dot.setAttribute('cx', hx); dot.setAttribute('cy', Y(v));
      dot.setAttribute('stroke', s.color); dot.setAttribute('opacity', 1);
    });
    let html = opts.tip ? opts.tip(idx) : defaultTip(opts, idx);
    tipShow(html, e.clientX, e.clientY);
  });
  overlay.addEventListener('mouseleave', () => {
    hoverLine.setAttribute('opacity', 0);
    dots.forEach((d) => d.setAttribute('opacity', 0));
    tipHide();
  });
}

function defaultTip(opts, idx) {
  const time = opts.xLabel ? opts.xLabel(idx) : idx;
  let rows = opts.series.map((s) => {
    const v = s.values[Math.min(idx, s.values.length - 1)] || 0;
    return `<div class="tt-row"><span><span class="dot" style="background:${s.color}"></span> ${esc(s.name)}</span><b>${opts.yFormat ? opts.yFormat(v) : fmtCount(v)}</b></div>`;
  }).join('');
  return `<div class="tt-time">${esc(time)}</div>${rows}`;
}

/* segment track + tips */
function segTipHTML(seg, meta) {
  const reason = seg.endReason === 'evicted' ? '轮转删除（最老整段）'
    : seg.endReason === 'reboot-wipe' ? '重启清空（内存）' : '保留中';
  return `<div class="tt-time">${esc(seg.storeId)} · 段 #${seg.id}</div>
    <div class="tt-row"><span>时间</span><b>${fmtClockShort(seg.startSec)} → ${fmtClockShort(seg.endSec)}</b></div>
    <div class="tt-row"><span>大小</span><b>${fmtBytes(seg.bytes)}</b></div>
    <div class="tt-row"><span>事件数</span><b>${fmtCount(seg.events)}</b></div>
    <div class="tt-row"><span>状态</span><b>${reason}</b></div>`;
}

function renderTracks(container, result, meta) {
  const H = meta.horizonSec;
  const pos = (sec) => Math.max(0, Math.min(100, sec / H * 100));
  let html = '';
  for (const st of result.stores) {
    const sc = st.config;
    html += `<div style="margin-bottom:10px">
      <div class="legend" style="margin:0 0 2px">
        <span class="lg"><span class="sw" style="background:#1c5aa8"></span>${esc(sc.id)} · ${esc(sc.backend)} · 上限 ${fmtBytes(sc.maxUseBytes)} · 回看 ${fmtHours(st.lookbackSec)}</span>
      </div>
      <div class="track" data-track>
        ${st.removedSegments.map((seg) => `
          <div class="seg ${seg.endReason === 'reboot-wipe' ? 'wiped' : 'removed'}"
               style="left:${pos(seg.startSec)}%;width:${Math.max(0.15, pos(seg.endSec) - pos(seg.startSec))}%"
               data-tip='${esc(JSON.stringify(seg))}'></div>`).join('')}
        ${st.segments.map((seg) => `
          <div class="seg live"
               style="left:${pos(seg.startSec)}%;width:${Math.max(0.15, pos(seg.endSec) - pos(seg.startSec))}%"
               data-tip='${esc(JSON.stringify(seg))}'></div>`).join('')}
        <div class="marker" style="left:${pos(meta.incidentStartSec)}%" title="故障起点 t=24h"></div>
        ${(result.config.rebootsSec || []).map((r) => `<div class="marker reboot" style="left:${pos(r)}%" title="机器重启 ${fmtClockShort(r)}"></div>`).join('')}
      </div>
      <div class="track-labels"><span>${fmtClockShort(0)}</span><span style="color:#d29922">▼ 故障 ${fmtClockShort(meta.incidentStartSec)}</span><span>${fmtClockShort(H)}</span></div>
    </div>`;
  }
  container.innerHTML = html;
  $$('.seg[data-tip]', container).forEach((node) => {
    node.addEventListener('mousemove', (e) => {
      let seg;
      try { seg = JSON.parse(node.dataset.tip); } catch (_) { return; }
      tipShow(segTipHTML(seg, meta), e.clientX, e.clientY);
    });
    node.addEventListener('mouseleave', tipHide);
  });
}

/* ============================ global state / router ============================ */

const STATE = {
  meta: null,
  fleet: null,           // {rows, summary}
  checks: null,
  machineCache: new Map(),
  compareCache: new Map(),
  fleetCompare: null,
};

function route() {
  const hash = location.hash || '#/';
  $$('#navTabs a').forEach((a) => {
    const r = a.dataset.route;
    let active = false;
    if (r === 'overview') active = hash === '#/' || hash === '' || hash.startsWith('#/m/');
    if (r === 'checks') active = hash.startsWith('#/checks');
    if (r === 'compare') active = hash.startsWith('#/compare');
    a.classList.toggle('active', active);
  });
  $$('.view').forEach((v) => v.classList.remove('active'));
  if (hash === '#/' || hash === '' || hash === '#') {
    $('#view-overview').classList.add('active'); renderOverview();
  } else if (hash.startsWith('#/m/')) {
    const id = decodeURIComponent(hash.slice(4).split('?')[0]);
    $('#view-machine').classList.add('active'); renderMachine(id);
  } else if (hash.startsWith('#/checks')) {
    $('#view-checks').classList.add('active'); renderChecks();
  } else if (hash.startsWith('#/compare')) {
    const id = hash.split('/')[2] || null;
    $('#view-compare').classList.add('active'); renderCompare(id);
  } else {
    location.hash = '#/';
  }
  window.scrollTo(0, 0);
}
window.addEventListener('hashchange', route);

async function boot() {
  try {
    STATE.meta = await api('/api/meta');
    $('#topMeta').textContent =
      `种子 ${STATE.meta.seed} · ${STATE.meta.machines} 机 / ${STATE.meta.services} 服务 · ${STATE.meta.horizonHours}h 轴 · 故障 t=${STATE.meta.incidentStartHours}h`;
    STATE.fleet = await api('/api/fleet');
    (STATE.fleet.rows || []).forEach((r) => { r.topRules = r.topRules || []; });
    route();
  } catch (e) {
    document.body.insertAdjacentHTML('afterbegin', `<div class="card" style="color:var(--bad)">初始化失败：${esc(e.message)}</div>`);
  }
}

/* ============================ overview view ============================ */

const ovFilter = { q: '', profile: 'all', risk: 'all', sortKey: 'dropped', sortDir: -1 };

function renderOverview() {
  const v = $('#view-overview');
  const s = STATE.fleet.summary;
  const m = STATE.meta;
  const missed = STATE.fleet.rows.filter((r) => r.ourRisk && !r.naiveFlagged)
    .sort((a, b) => b.criticalCount - a.criticalCount || b.issueTotal - a.issueTotal).slice(0, 8);

  const ruleCards = Object.entries(s.ruleCounts).sort((a, b) => b[1] - a[1])
    .map(([rule, n]) => `<span class="badge ${rule === 'rate_tight' || rule === 'memory_storage' || rule === 'retention_short' ? 'critical' : 'high'}">${esc(RULE_LABEL[rule] || rule)} <b style="margin-left:4px">${n}</b></span>`).join('');

  v.innerHTML = `
    <h1 class="page-title">舰队总览</h1>
    <p class="page-sub">${m.machines} 台机器 · ${m.services} 个服务 · 确定性合成数据（种子 ${m.seed}）· 时间轴 ${m.baseTime} 起 ${m.horizonHours} 小时，故障风暴始于 t=${m.incidentStartHours}h（${fmtClock(m.incidentStartSec)}），关键头窗口 ${m.headMinutes} 分钟。</p>

    <div class="grid kpis">
      <div class="kpi accent"><div class="label">日志来量（36h）</div><div class="value">${fmtCount(s.offered)}</div><div class="sub">${s.machines} 机 / ${s.services} 服务逐条仿真</div></div>
      <div class="kpi bad"><div class="label">限速丢弃</div><div class="value">${fmtCount(s.dropped)}</div><div class="sub">${fmtPct(s.dropRatio, 2)} of 来量 · 逐窗口对账一致</div></div>
      <div class="kpi good"><div class="label">通过限速进入存储</div><div class="value">${fmtCount(s.accepted)}</div><div class="sub">含每窗一条 Suppressed 汇总行</div></div>
      <div class="kpi warn"><div class="label">配置问题</div><div class="value">${Object.values(s.ruleCounts).reduce((a, b) => a + b, 0)}</div><div class="sub">严重 ${sumSeverity('critical')} · 高 ${sumSeverity('high')}</div></div>
      <div class="kpi bad"><div class="label">朴素磁盘检查漏报</div><div class="value">${s.missedByNaive}</div><div class="sub">我们标记高风险但磁盘剩余充足</div></div>
      <div class="kpi good"><div class="label">仿真对账</div><div class="value" style="font-size:20px;padding-top:6px">${allReconcileOK() ? '全部一致 ✓' : '存在不一致'}</div><div class="sub">逐条事件 vs 窗口推演</div></div>
    </div>

    <div class="grid two">
      <div class="card">
        <h3>两种检查口径对比 <span class="hint">只看磁盘剩余空间会漏掉什么</span></h3>
        <div class="vs-grid">
          <div class="vs-col before">
            <h4>朴素检查（仅磁盘剩余 &lt;10%）</h4>
            <div class="vs-metric"><span>告警机器</span><span class="v delta-bad">${s.naiveFlagged}</span></div>
            <div class="vs-metric"><span>可见风险</span><span class="v muted">仅磁盘满</span></div>
            <div class="vs-metric"><span>限速丢弃 / 内存重启 / 回看不足 / 转发积压</span><span class="v delta-bad">完全无感</span></div>
          </div>
          <div class="vs-mid" style="align-self:center"><span class="compare-arrow">⇄</span></div>
          <div class="vs-col after">
            <h4>本工具：仿真 + 配置规则检查</h4>
            <div class="vs-metric"><span>高风险机器</span><span class="v delta-good">${s.ourFlagged}</span></div>
            <div class="vs-metric"><span>规则覆盖</span><span class="v">${Object.keys(s.ruleCounts).length} 类问题</span></div>
            <div class="vs-metric"><span>被朴素检查漏掉</span><span class="v delta-bad">${s.missedByNaive} 台</span></div>
          </div>
        </div>
        <div style="margin-top:12px" class="legend">${ruleCards}</div>
      </div>
      <div class="card">
        <h3>朴素检查漏掉的高风险机器（Top ${missed.length}）</h3>
        <div class="table-wrap">
          <table class="data">
            <thead><tr><th>机器</th><th>画像</th><th class="num">磁盘剩余</th><th class="num">严重/高</th><th>命中规则</th></tr></thead>
            <tbody>
              ${missed.map((r) => `<tr onclick="location.hash='#/m/${r.id}'">
                <td class="mono">${r.id}<div class="faint" style="font-size:11px">${esc(r.hostname)}</div></td>
                <td><span class="badge ghost">${r.profile}</span></td>
                <td class="num mono">${r.naiveFreePct.toFixed(1)}%</td>
                <td class="num"><span class="badge critical">${r.criticalCount}</span> <span class="badge high">${r.highCount}</span></td>
                <td class="faint" style="font-size:11.5px">${r.topRules.slice(0, 3).map((x) => RULE_LABEL[x] || x).join('、')}</td>
              </tr>`).join('')}
            </tbody>
          </table>
        </div>
        <p class="faint" style="font-size:12px;margin:8px 0 0">这些机器卷上还有几十 GB 空闲——磁盘空间指标健康，但日志已经在限速层被丢、或被整文件轮转删到回看不到一天、或转发在积压。</p>
      </div>
    </div>

    <div class="card">
      <h3>机器清单 <span class="hint">点击行进入单机详情：速率曲线 / 丢弃窗口 / 磁盘覆盖 / 问题 / 交互推演 / 建议重放</span></h3>
      <div class="toolbar">
        <input type="search" id="ovSearch" placeholder="搜索机器名 / 主机名 / 角色…" value="${esc(ovFilter.q)}">
        <div class="filter-chips" id="ovProfileChips">
          ${['all', ...new Set(STATE.fleet.rows.map((r) => r.profile))].map((p) =>
            `<span class="chip ${ovFilter.profile === p ? 'active' : ''}" data-profile="${p}">${p === 'all' ? '全部画像' : p}<span class="n">${p === 'all' ? STATE.fleet.rows.length : STATE.fleet.rows.filter((r) => r.profile === p).length}</span></span>`).join('')}
        </div>
        <div class="filter-chips" id="ovRiskChips">
          ${[['all', '全部'], ['risk', '有严重/高风险'], ['naive', '朴素磁盘告警']].map(([k, label]) =>
            `<span class="chip ${ovFilter.risk === k ? 'active' : ''}" data-risk="${k}">${label}</span>`).join('')}
        </div>
      </div>
      <div class="table-wrap">
        <table class="data" id="ovTable">
          <thead><tr>
            <th data-sort="id">机器</th>
            <th>画像 / 角色</th>
            <th class="num" data-sort="services">服务</th>
            <th class="num" data-sort="dropped">丢弃量</th>
            <th class="num" data-sort="dropRatio">丢弃率</th>
            <th class="num" data-sort="minLookbackH">最短回看</th>
            <th class="num" data-sort="headRetained">关键头保留</th>
            <th class="num" data-sort="fwdDropped">转发丢弃</th>
            <th class="num" data-sort="criticalCount">问题</th>
            <th>磁盘剩余</th>
            <th>状态</th>
          </tr></thead>
          <tbody id="ovTbody"></tbody>
        </table>
      </div>
    </div>`;

  $('#ovSearch').addEventListener('input', (e) => { ovFilter.q = e.target.value.trim(); renderOvRows(); });
  $$('#ovProfileChips .chip').forEach((c) => c.addEventListener('click', () => {
    ovFilter.profile = c.dataset.profile; $$('#ovProfileChips .chip').forEach((x) => x.classList.toggle('active', x === c)); renderOvRows();
  }));
  $$('#ovRiskChips .chip').forEach((c) => c.addEventListener('click', () => {
    ovFilter.risk = c.dataset.risk; $$('#ovRiskChips .chip').forEach((x) => x.classList.toggle('active', x === c)); renderOvRows();
  }));
  $$('#ovTable th[data-sort]').forEach((th) => th.addEventListener('click', () => {
    const k = th.dataset.sort;
    if (ovFilter.sortKey === k) ovFilter.sortDir *= -1; else { ovFilter.sortKey = k; ovFilter.sortDir = (k === 'id' ? 1 : -1); }
    renderOvRows();
  }));
  renderOvRows();
}

function sumSeverity(sev) {
  return STATE.fleet.rows.reduce((a, r) => a + (sev === 'critical' ? r.criticalCount : r.highCount), 0);
}
function allReconcileOK() { return STATE.fleet.rows.every((r) => r.reconcileOk); }

function ovFilteredRows() {
  let rows = STATE.fleet.rows.slice();
  const q = ovFilter.q.toLowerCase();
  if (q) rows = rows.filter((r) => (r.id + ' ' + r.hostname + ' ' + r.role + ' ' + r.zone).toLowerCase().includes(q));
  if (ovFilter.profile !== 'all') rows = rows.filter((r) => r.profile === ovFilter.profile);
  if (ovFilter.risk === 'risk') rows = rows.filter((r) => r.ourRisk);
  if (ovFilter.risk === 'naive') rows = rows.filter((r) => r.naiveFlagged);
  const k = ovFilter.sortKey, d = ovFilter.sortDir;
  rows.sort((a, b) => {
    let va = a[k], vb = b[k];
    if (typeof va === 'string') return va.localeCompare(vb) * d;
    return ((va || 0) - (vb || 0)) * d;
  });
  return rows;
}

function renderOvRows() {
  const tb = $('#ovTbody');
  if (!tb) return;
  const rows = ovFilteredRows();
  tb.innerHTML = rows.map((r) => {
    const lbCls = r.minLookbackH < 24 ? (r.minLookbackH < 6 ? 'delta-bad' : 'delta-bad') : 'delta-good';
    const status = r.criticalCount > 0 ? `<span class="badge critical">${r.criticalCount} 严重</span>`
      : r.highCount > 0 ? `<span class="badge high">${r.highCount} 高</span>`
      : r.issueTotal > 0 ? `<span class="badge medium">${r.issueTotal} 中低</span>`
      : `<span class="badge ok">健康</span>`;
    const naive = r.naiveFlagged
      ? `<span class="badge medium" title="${esc(r.naive.reason || '')}">${r.naiveFreePct.toFixed(1)}%</span>`
      : `<span class="muted mono">${r.naiveFreePct.toFixed(1)}%</span>`;
    return `<tr onclick="location.hash='#/m/${r.id}'">
      <td class="mono"><b>${r.id}</b><div class="faint" style="font-size:11px">${esc(r.hostname)}</div></td>
      <td><span class="badge ghost">${r.profile}</span><div class="faint" style="font-size:11px;margin-top:2px">${esc(r.role)} · ${esc(r.zone)}</div></td>
      <td class="num">${r.services}</td>
      <td class="num mono">${fmtCount(r.dropped)}</td>
      <td class="num mono" style="color:${r.dropRatio > 0.2 ? 'var(--bad)' : r.dropRatio > 0.05 ? 'var(--warn)' : 'var(--text-dim)'}">${fmtPct(r.dropRatio)}</td>
      <td class="num mono ${lbCls}">${r.minLookbackH.toFixed(1)}h</td>
      <td class="num mono">${fmtCount(r.headRetained)}</td>
      <td class="num mono" style="color:${r.fwdDropped > 0 ? 'var(--bad)' : 'var(--text-dim)'}">${r.fwdDropped > 0 ? fmtCount(r.fwdDropped) : '—'}</td>
      <td class="num">${r.issueTotal === 0 ? '<span class="faint">0</span>' : `<b>${r.issueTotal}</b>`}</td>
      <td class="num">${naive}</td>
      <td>${status}</td>
    </tr>`;
  }).join('') || `<tr><td colspan="11" class="loading">没有匹配的机器</td></tr>`;
}

/* ============================ machine detail ============================ */

const mState = {
  id: null, data: null, baseline: null,
  selected: new Set(), metric: 'dropped', showRemoved: true,
  rec: null,
};

async function renderMachine(id) {
  const v = $('#view-machine');
  v.innerHTML = `<div class="loading"><span class="spinner"></span>正在运行/加载 ${esc(id)} 的逐条仿真结果…</div>`;
  try {
    let data = STATE.machineCache.get(id);
    if (!data) { data = normDetail(await api(`/api/machines/${encodeURIComponent(id)}`)); STATE.machineCache.set(id, data); }
    mState.id = id; mState.data = data; mState.baseline = data; mState.rec = null;
    // Default selection: critical services first, then the top-dropped service.
    mState.selected = new Set();
    const r = data.result;
    r.serviceResults.filter((s) => s.critical).forEach((s) => mState.selected.add(s.name));
    const topDrop = r.serviceResults.slice().sort((a, b) => b.dropped - a.dropped)[0];
    if (topDrop && topDrop.dropped > 0) mState.selected.add(topDrop.name);
    mState.metric = 'dropped';
    renderMachineShell();
  } catch (e) {
    console.error('renderMachine failed', e);
    v.innerHTML = `<div class="card" style="color:var(--bad)">加载失败：${esc(e.message)}<br><a href="#/">返回总览</a></div>`;
  }
}

function renderMachineShell() {
  const { result: r, check } = mState.data;
  const cfg = r.config;
  const headRetained = Object.values(r.stores.reduce((acc, st) => {
    for (const [k, val] of Object.entries(st.headCriticalRetained || {})) acc[k] = (acc[k] || 0) + val;
    return acc;
  }, {})).reduce((a, b) => a + b, 0);
  const minLB = Math.min(...r.stores.map((s) => s.lookbackSec));
  const worstIssue = check.issues[0];

  $('#view-machine').innerHTML = `
    <a class="back-link" href="#/">← 返回舰队总览</a>
    <div class="machine-head">
      <div class="title-block">
        <h1>${r.machineId} <span class="mono" style="font-size:15px;color:var(--text-dim)">${esc(r.machineName)}</span>
          <span class="badge ghost">${r.profile}</span>
          <span class="badge info">${esc(cfg.role)} · ${esc(cfg.zone)}</span>
          ${r.reconcileOk ? '<span class="badge ok">对账一致 ✓</span>' : '<span class="badge critical">对账失败</span>'}
        </h1>
        <div class="meta-line">
          <span>卷 ${cfg.volumeBytes / (1 << 30)}GiB / 非日志已用 ${(cfg.otherUsedBytes / (1 << 30)).toFixed(1)}GiB</span>
          <span>默认限速 ${cfg.defaultLimit.intervalSec}s 窗 / ${fmtCount(cfg.defaultLimit.burst)} 条</span>
          <span>转发 ${fmtCount(cfg.forward.ratePerSec)} 条/s</span>
          ${(cfg.rebootsSec || []).length ? `<span style="color:var(--purple)">重启 ${cfg.rebootsSec.length} 次：${cfg.rebootsSec.map((x) => fmtClockShort(x)).join('、')}</span>` : ''}
        </div>
      </div>
      <div style="margin-left:auto;display:flex;gap:8px">
        <a class="btn secondary" href="#/checks">全部检查</a>
        <button class="btn primary" id="goCompareBtn">生成修改方案</button>
      </div>
    </div>

    <div class="grid kpis">
      <div class="kpi"><div class="label">日志来量</div><div class="value">${fmtCount(r.offered)}</div><div class="sub">${r.serviceResults.length} 服务 · 逐条 ${fmtCount(r.eventsProcessed)} 事件 · ${r.durationMs}ms</div></div>
      <div class="kpi bad"><div class="label">限速丢弃</div><div class="value">${fmtCount(r.limiterDropped)}</div><div class="sub">${fmtPct(r.offered ? r.limiterDropped / r.offered : 0, 2)} · Suppressed 汇总行 ${r.summaryLines}</div></div>
      <div class="kpi good"><div class="label">通过限速</div><div class="value">${fmtCount(r.accepted)}</div><div class="sub">进入存储/转发管线</div></div>
      <div class="kpi ${r.headDropped > 0 ? 'bad' : 'good'}"><div class="label">故障头 ${STATE.meta.headMinutes}min · 关键丢弃</div><div class="value">${fmtCount(r.headDropped)}</div><div class="sub">头来量 ${fmtCount(r.headOffered)}</div></div>
      <div class="kpi ${headRetained < r.headOffered * 0.5 ? 'bad' : 'good'}"><div class="label">故障头关键日志仍在盘</div><div class="value">${fmtCount(headRetained)}</div><div class="sub">跨所有存储段汇总</div></div>
      <div class="kpi ${minLB < 86400 ? 'bad' : 'good'}"><div class="label">最短磁盘回看</div><div class="value">${(minLB / 3600).toFixed(1)}h</div><div class="sub">红线 24h</div></div>
      <div class="kpi ${r.forward.queueDropped > 0 ? 'bad' : 'warn'}"><div class="label">转发积压/丢弃</div><div class="value" style="font-size:21px">${fmtCount(r.forward.queueDropped)}</div><div class="sub">最大队列 ${fmtCount(r.forward.maxQueue)} · 延迟 ${r.forward.maxLagSec}s</div></div>
      <div class="kpi ${check.criticalCount ? 'bad' : check.highCount ? 'warn' : 'good'}"><div class="label">配置问题</div><div class="value">${check.issues.length}</div><div class="sub">严重 ${check.criticalCount} · 高 ${check.highCount}</div></div>
    </div>

    <div class="card section-anchor" id="sec-rate">
      <h3>各服务日志速率与丢弃时间分布
        <span class="hint">分钟级曲线 · 红色阴影为故障头窗口（t=24h 起 ${STATE.meta.headMinutes}min）· 点击服务芯片切换</span>
        <span class="seg-toggle" style="margin-left:auto">
          ${[['dropped', '丢弃量'], ['offered', '来量'], ['accepted', '通过量']].map(([k, label]) =>
            `<button data-metric="${k}" class="${mState.metric === k ? 'on' : ''}">${label}</button>`).join('')}
        </span>
      </h3>
      <div class="service-chips" id="svcChips">
        ${r.serviceResults.map((s, i) => {
          const on = mState.selected.has(s.name);
          const col = svcColor(s.name, i);
          return `<span class="svc-chip ${on ? 'on' : ''}" data-svc="${esc(s.name)}" style="${on ? `background:${col};border-color:${col}` : ''}">
            ${s.critical ? '<span class="star">★</span>' : ''}${esc(s.name)}
            <span class="drops">${s.dropped > 0 ? '丢' + fmtCount(s.dropped) : ''}</span>
          </span>`;
        }).join('')}
      </div>
      <div class="chart-box" id="rateChart"></div>
      <div class="legend" id="rateLegend"></div>
    </div>

    <div class="grid two">
      <div class="card section-anchor" id="sec-windows">
        <h3>丢弃窗口 Top ${r.topDropWindows.length} <span class="hint">按单窗丢弃条数排序（窗口=该服务限速窗）</span></h3>
        <div class="table-wrap" style="max-height:430px">
          <table class="data">
            <thead><tr><th>时间</th><th>服务</th><th class="num">窗来量</th><th class="num">丢弃</th><th class="num">通过</th></tr></thead>
            <tbody>
              ${r.topDropWindows.map((w) => `<tr style="cursor:default">
                <td class="mono nowrap">${fmtClockShort(w.startSec)}</td>
                <td class="mono">${esc(w.service)}</td>
                <td class="num mono">${fmtCount(w.offered)}</td>
                <td class="num mono" style="color:var(--bad);font-weight:700">${fmtCount(w.dropped)}</td>
                <td class="num mono muted">${fmtCount(w.accepted)}</td>
              </tr>`).join('') || '<tr><td colspan="5" class="loading">没有丢弃窗口</td></tr>'}
            </tbody>
          </table>
        </div>
      </div>
      <div class="card section-anchor" id="sec-storage">
        <h3>磁盘日志覆盖与轮转删除 <span class="hint">蓝色=仍在盘的段；红色斜纹=整文件轮转删除；紫色斜纹=重启清空；竖线=故障/重启</span>
          <label class="chip" style="margin-left:auto"><input type="checkbox" id="toggleRemoved" ${mState.showRemoved ? 'checked' : ''} style="vertical-align:-2px"> 显示已删除段</label>
        </h3>
        <div id="tracks"></div>
        <h3 style="margin-top:16px">保留字节的时间分布（当前仍在盘）</h3>
        <div class="chart-box" id="coverChart"></div>
      </div>
    </div>

    <div class="grid two">
      <div class="card">
        <h3>转发链路（采集程序那一路，独立限速）</h3>
        <div class="chart-box" id="fwdChart"></div>
        <div class="evidence" style="margin-top:8px">
          <span class="ev">限速 <b>${fmtCount(cfg.forward.ratePerSec)}/s</b></span>
          <span class="ev">突发 <b>${fmtCount(cfg.forward.burstEvents)}</b></span>
          <span class="ev">队列上限 <b>${cfg.forward.queueMaxEvents > 0 ? fmtCount(cfg.forward.queueMaxEvents) : '不限'}</b></span>
          <span class="ev">入队 <b>${fmtCount(r.forward.enqueued)}</b></span>
          <span class="ev">已转发 <b>${fmtCount(r.forward.forwarded)}</b></span>
          <span class="ev">队列丢弃 <b style="color:${r.forward.queueDropped ? 'var(--bad)' : 'inherit'}">${fmtCount(r.forward.queueDropped)}</b></span>
          <span class="ev">重启丢失 <b>${fmtCount(r.forward.rebootLost)}</b></span>
          <span class="ev">最大延迟 <b>${r.forward.maxLagSec}s</b></span>
        </div>
      </div>
      <div class="card">
        <h3>重启事件</h3>
        ${r.reboots.length ? `<div class="table-wrap"><table class="data">
          <thead><tr><th>时刻</th><th>清空的内存存储</th><th class="num">清空事件</th><th class="num">转发队列丢失</th></tr></thead>
          <tbody>${r.reboots.map((rb) => `<tr style="cursor:default">
            <td class="mono">${fmtClock(rb.atSec)}</td>
            <td>${(rb.wipedStores || []).map((x) => `<span class="badge purple">${esc(x)}</span>`).join(' ') || '<span class="muted">无内存存储</span>'}</td>
            <td class="num mono">${fmtCount(rb.wipedEvents)}</td>
            <td class="num mono">${fmtCount(rb.queueLost)}</td>
          </tr>`).join('')}</tbody></table></div>`
          : '<p class="muted">该机器在仿真时间轴内没有重启。</p>'}
        <h3 style="margin-top:16px">逐服务对账（推演 vs 逐条）</h3>
        <p class="muted" style="font-size:13px">
          共核对 <b class="mono">${r.reconcileWindows}</b> 个限速窗口，
          ${r.reconcileOk ? '<span class="badge ok">Offered/Accepted/Dropped 全部一致</span>'
            : `<span class="badge critical">${r.reconcileMismatches.length} 处不一致</span>`}；
          仿真耗时 ${r.durationMs}ms。
        </p>
      </div>
    </div>

    <div class="card section-anchor" id="sec-issues">
      <h3>配置问题清单（${check.issues.length}）</h3>
      ${check.issues.map(issueCard).join('') || '<div class="badge ok">未发现规则问题</div>'}
    </div>

    <div class="card section-anchor" id="sec-sandbox">
      <h3>交互推演：调整这台机器的配置后重跑同一故障曲线
        <span class="hint">只改默认限速 / 默认存储 / 转发；服务曲线与种子不变</span>
      </h3>
      <div class="form-grid">
        <div class="field"><label>默认限速窗口（秒）</label>
          <select id="sbInterval">${[10, 30, 60].map((x) => `<option value="${x}" ${cfg.defaultLimit.intervalSec === x ? 'selected' : ''}>${x}s</option>`).join('')}</select></div>
        <div class="field"><label>每窗口最大条数 Burst</label>
          <div class="unit"><input id="sbBurst" type="number" min="1" value="${cfg.defaultLimit.burst}"><span class="u">条/窗</span></div></div>
        <div class="field"><label>默认存储后端</label>
          <select id="sbBackend">${['disk', 'memory'].map((x) => `<option value="${x}" ${defaultStore(cfg).backend === x ? 'selected' : ''}>${x}${x === 'memory' ? '（tmpfs，重启丢）' : '（磁盘持久）'}</option>`).join('')}</select></div>
        <div class="field"><label>默认存储上限</label>
          <div class="unit"><input id="sbCapMB" type="number" min="1" value="${Math.round(defaultStore(cfg).maxUseBytes / (1 << 20))}"><span class="u">MiB</span></div></div>
        <div class="field"><label>转发限速</label>
          <div class="unit"><input id="sbFwdRate" type="number" min="1" value="${cfg.forward.ratePerSec}"><span class="u">条/s</span></div></div>
        <div class="field"><label>转发队列上限</label>
          <div class="unit"><input id="sbQueue" type="number" min="0" value="${cfg.forward.queueMaxEvents}"><span class="u">条</span></div></div>
      </div>
      <div style="margin-top:14px;display:flex;gap:10px;flex-wrap:wrap">
        <button class="btn primary" id="sbRun">▶ 运行推演</button>
        <button class="btn secondary" id="sbReset">重置为当前配置</button>
        <button class="btn" id="sbApplyRec">应用推荐配置（见下）</button>
      </div>
      <div class="sandbox-result" id="sbResult"></div>
    </div>

    <div class="card section-anchor" id="sec-rec">
      <h3>配置建议与改后重放 <span class="hint">按服务分别限速 · 关键服务单独存 · 扩容 · 内存转磁盘 · 转发提速</span></h3>
      <div id="recBody"><div class="loading">点击右上角「生成修改方案」或下方按钮，将用推荐配置重放同一条故障曲线…</div></div>
      <div style="margin-top:10px"><button class="btn primary" id="recRunBtn">生成推荐方案并重放</button>
        <a class="btn secondary" href="#/compare/${r.machineId}" style="display:inline-block">在对比页查看</a></div>
    </div>`;

  wireMachine();
  drawMachineCharts();
}

function defaultStore(cfg) {
  return cfg.stores.find((s) => s.default) || cfg.stores[0];
}

function issueCard(is) {
  return `<div class="issue ${is.severity}">
    <div class="head">
      <span class="badge ${is.severity}">${SEV_LABEL[is.severity]}</span>
      <span class="badge ghost">${esc(RULE_LABEL[is.rule] || is.rule)}</span>
      ${is.service ? `<span class="pill">服务 ${esc(is.service)}</span>` : ''}
      ${is.storeId ? `<span class="pill">存储 ${esc(is.storeId)}</span>` : ''}
      <span class="title">${esc(is.title)}</span>
    </div>
    <div class="detail">${esc(is.detail)}</div>
    ${is.evidence ? `<div class="evidence">${Object.entries(is.evidence).slice(0, 8).map(([k, val]) =>
      `<span class="ev">${esc(k)}=<b>${typeof val === 'object' ? esc(JSON.stringify(val)) : esc(String(val))}</b></span>`).join('')}</div>` : ''}
    <div class="fix"><b>建议：</b>${esc(is.fixHint)}</div>
  </div>`;
}

function wireMachine() {
  // service chips
  $$('#svcChips .svc-chip').forEach((chip) => chip.addEventListener('click', () => {
    const name = chip.dataset.svc;
    if (mState.selected.has(name)) mState.selected.delete(name); else mState.selected.add(name);
    renderMachineShell(); // re-render keeps state in mState
  }));
  $$('.seg-toggle button').forEach((b) => b.addEventListener('click', () => {
    mState.metric = b.dataset.metric;
    $$('.seg-toggle button').forEach((x) => x.classList.toggle('on', x === b));
    drawRateChart();
  }));
  const tog = $('#toggleRemoved');
  if (tog) tog.addEventListener('change', (e) => { mState.showRemoved = e.target.checked; drawTracks(); });

  $('#goCompareBtn').addEventListener('click', () => { loadRecommendation(); document.getElementById('sec-rec').scrollIntoView({ behavior: 'smooth' }); });
  $('#recRunBtn').addEventListener('click', loadRecommendation);

  $('#sbReset').addEventListener('click', () => { STATE.machineCache.delete(mState.id); renderMachine(mState.id); });
  $('#sbRun').addEventListener('click', runSandbox);
  $('#sbApplyRec').addEventListener('click', async () => {
    await loadRecommendation();
    if (mState.rec) {
      const cfg = JSON.parse(JSON.stringify(mState.rec.recommendation.config));
      const data = normDetail(await postJSON('/api/simulate', { machineId: mState.id, config: cfg }));
      STATE.machineCache.set(mState.id, data);
      mState.data = data;
      renderMachineShell();
      showSandbox(`已应用推荐配置并完成重放：丢弃 ${fmtCount(mState.baseline.result.limiterDropped)} → ${fmtCount(data.result.limiterDropped)}，关键头保留 ${fmtCount(sumHead(data.result))}。`, true);
    }
  });
}

function drawMachineCharts() {
  drawRateChart();
  drawTracks();
  drawCoverChart();
  drawFwdChart();
}

function selectedSeries() {
  const r = mState.data.result;
  const metricKey = { dropped: 'minuteDropped', offered: 'minuteOffered', accepted: 'minuteAccepted' }[mState.metric];
  const out = [];
  r.serviceResults.forEach((s, i) => {
    if (!mState.selected.has(s.name)) return;
    out.push({ name: s.name, color: svcColor(s.name, i), values: s[metricKey], kind: mState.metric === 'dropped' ? 'area' : 'line', width: 1.7 });
  });
  return out;
}

function drawRateChart() {
  const box = $('#rateChart');
  if (!box) return;
  const meta = STATE.meta;
  const series = selectedSeries();
  const metricLabel = { dropped: '丢弃条数/分钟', offered: '来量/分钟', accepted: '通过/分钟' }[mState.metric];
  renderTimeChart(box, {
    height: 300, xCount: STATE.meta ? 2160 : 2160,
    xTickStep: 180,
    xLabel: (i) => fmtClockShort(i * 60).slice(6),
    yFormat: (v) => fmtCount(v),
    series,
    bands: [{ from: meta.incidentStartSec / 60, to: (meta.incidentStartSec + meta.headSec) / 60, color: 'rgba(248,81,73,.12)', label: `故障头 ${meta.headMinutes}min` }],
    markers: [{ x: meta.incidentStartSec / 60, color: '#d29922', label: '故障起点' }],
    tip: (idx) => {
      const t = fmtClock(idx * 60);
      const rows = series.map((s) => {
        const v = s.values[idx] || 0;
        return `<div class="tt-row"><span><span class="dot" style="background:${s.color}"></span> ${esc(s.name)}</span><b>${fmtCount(v)}</b></div>`;
      }).join('');
      return `<div class="tt-time">${t} · ${metricLabel}</div>${rows}`;
    },
  });
  const lg = $('#rateLegend');
  if (lg) lg.innerHTML = series.map((s) => `<span class="lg"><span class="sw" style="background:${s.color}"></span>${esc(s.name)}</span>`).join('')
    || '<span class="faint">未选择服务</span>';
}

function drawTracks() {
  const box = $('#tracks');
  if (!box) return;
  const r = mState.data.result;
  if (!mState.showRemoved) {
    // render only live segments by temporarily filtering
    const stripped = JSON.parse(JSON.stringify(r));
    stripped.stores.forEach((st) => { st.removedSegments = []; });
    renderTracks(box, stripped, STATE.meta);
  } else {
    renderTracks(box, r, STATE.meta);
  }
}

function drawCoverChart() {
  const box = $('#coverChart');
  if (!box) return;
  const r = mState.data.result;
  const series = r.stores.map((st, i) => ({
    name: `${st.config.id} 保留字节`, color: PALETTE[i % PALETTE.length],
    values: st.minuteBytes, kind: 'area', fillOpacity: 0.15, width: 1.4,
  }));
  renderTimeChart(box, {
    height: 170, xCount: 2160, xTickStep: 360,
    xLabel: (i) => fmtClockShort(i * 60).slice(6),
    yFormat: (v) => fmtBytes(v),
    series,
    bands: [{ from: STATE.meta.incidentStartSec / 60, to: (STATE.meta.incidentStartSec + STATE.meta.headSec) / 60, color: 'rgba(248,81,73,.10)' }],
    markers: [{ x: STATE.meta.incidentStartSec / 60, color: '#d29922' }],
  });
}

function drawFwdChart() {
  const box = $('#fwdChart');
  if (!box) return;
  const f = mState.data.result.forward;
  renderTimeChart(box, {
    height: 200, xCount: 2160, xTickStep: 360,
    xLabel: (i) => fmtClockShort(i * 60).slice(6),
    yFormat: (v) => fmtCount(v),
    series: [
      { name: '队列深度(分钟峰值)', color: '#ffa657', values: f.minuteQueueMax, kind: 'area', fillOpacity: 0.16, width: 1.6 },
      { name: '已转发(条/分钟)', color: '#39c5cf', values: f.minuteForwarded, kind: 'line', width: 1.3 },
    ],
    bands: [{ from: STATE.meta.incidentStartSec / 60, to: (STATE.meta.incidentStartSec + STATE.meta.headSec) / 60, color: 'rgba(248,81,73,.10)' }],
    markers: [{ x: STATE.meta.incidentStartSec / 60, color: '#d29922' }],
  });
}

function sumHead(r) {
  let n = 0;
  for (const st of r.stores) for (const v of Object.values(st.headCriticalRetained || {})) n += v;
  return n;
}

function showSandbox(html, ok) {
  const el = $('#sbResult');
  el.className = 'sandbox-result show ' + (ok ? 'ok' : 'err');
  el.innerHTML = html;
}

async function runSandbox() {
  const btn = $('#sbRun');
  btn.disabled = true; btn.innerHTML = '<span class="spinner"></span>推演中…';
  try {
    const cfg = JSON.parse(JSON.stringify(mState.data.result.config));
    cfg.defaultLimit = { intervalSec: parseInt($('#sbInterval').value, 10), burst: parseInt($('#sbBurst').value, 10) };
    const ds = defaultStore(cfg);
    const capMB = parseInt($('#sbCapMB').value, 10);
    ds.backend = $('#sbBackend').value;
    ds.maxUseBytes = Math.max(1, capMB) * (1 << 20);
    ds.segmentMaxBytes = Math.min(64 << 20, Math.max(8 << 20, Math.floor(ds.maxUseBytes / 16)));
    cfg.forward.ratePerSec = parseInt($('#sbFwdRate').value, 10);
    cfg.forward.queueMaxEvents = parseInt($('#sbQueue').value, 10);
    const data = normDetail(await postJSON('/api/simulate', { machineId: mState.id, config: cfg }));
    STATE.machineCache.set(mState.id, data);
    mState.data = data;
    renderMachineShell();
    const b = mState.baseline.result;
    const a = data.result;
    showSandbox(`推演完成（同一曲线/种子）：限速丢弃 <b>${fmtCount(b.limiterDropped)} → ${fmtCount(a.limiterDropped)}</b>；` +
      `关键头保留 <b>${fmtCount(sumHead(b))} → ${fmtCount(sumHead(a))}</b>；最短回看 <b>${(Math.min(...b.stores.map((s) => s.lookbackSec)) / 3600).toFixed(1)}h → ${(Math.min(...a.stores.map((s) => s.lookbackSec)) / 3600).toFixed(1)}h</b>；` +
      `转发丢弃 <b>${fmtCount(b.forward.queueDropped)} → ${fmtCount(a.forward.queueDropped)}</b>；问题数 ${mState.baseline.check.issues.length} → ${data.check.issues.length}。`, true);
  } catch (e) {
    showSandbox('推演失败：' + esc(e.message), false);
  } finally {
    const b2 = $('#sbRun');
    if (b2) { b2.disabled = false; b2.textContent = '▶ 运行推演'; }
  }
}

async function loadRecommendation() {
  const body = $('#recBody');
  if (!body) return;
  body.innerHTML = '<div class="loading"><span class="spinner"></span>正在生成建议并用推荐配置重放同一故障（约 0.5–2s）…</div>';
  try {
    const cmp = await api(`/api/recommend/${encodeURIComponent(mState.id)}`);
    normResult(cmp.after); normResult(cmp.before);
    if (cmp.checkAfter) cmp.checkAfter.issues = cmp.checkAfter.issues || [];
    if (cmp.checkBefore) cmp.checkBefore.issues = cmp.checkBefore.issues || [];
    mState.rec = cmp;
    STATE.compareCache.set(mState.id, cmp);
    renderRecommendation(cmp, body, { rate: 'recRateChart', tracks: 'recTracks' });
  } catch (e) {
    body.innerHTML = `<div class="sandbox-result err show">推荐重放失败：${esc(e.message)}</div>`;
  }
}

function renderRecommendation(cmp, host, ids) {
  const d = cmp.diff;
  host.innerHTML = `
    <div class="vs-grid" style="margin-bottom:14px">
      <div class="vs-col before">
        <h4>修改前（当前配置仿真）</h4>
        ${vsMetrics([
          ['限速丢弃', fmtCount(d.droppedBefore)],
          ['故障头关键丢弃', fmtCount(d.headDroppedBefore)],
          ['故障头关键保留', fmtCount(d.headRetainedBefore)],
          ['轮转+重启损失事件', fmtCount(d.evictedEventsBefore + d.wipedEventsBefore)],
          ['最短回看', (d.minLookbackBeforeSec / 3600).toFixed(1) + 'h'],
          ['转发积压丢弃', fmtCount(d.forwardDropBefore)],
          ['配置问题(严重)', `${d.issuesBefore}（${d.criticalIssuesBefore}）`],
        ])}
      </div>
      <div class="vs-mid" style="align-self:center"><span class="compare-arrow">→</span></div>
      <div class="vs-col after">
        <h4>修改后（推荐配置重放）</h4>
        ${vsMetrics([
          ['限速丢弃', fmtCount(d.droppedAfter), d.droppedAfter < d.droppedBefore ? 'good' : 'bad'],
          ['故障头关键丢弃', fmtCount(d.headDroppedAfter), d.headDroppedAfter < d.headDroppedBefore ? 'good' : 'bad'],
          ['故障头关键保留', fmtCount(d.headRetainedAfter), d.headRetainedAfter > d.headRetainedBefore ? 'good' : 'flat'],
          ['轮转+重启损失事件', fmtCount(d.evictedEventsAfter + d.wipedEventsAfter), 'good'],
          ['最短回看', (d.minLookbackAfterSec / 3600).toFixed(1) + 'h', d.minLookbackAfterSec >= d.minLookbackBeforeSec ? 'good' : 'bad'],
          ['转发积压丢弃', fmtCount(d.forwardDropAfter), d.forwardDropAfter < d.forwardDropBefore ? 'good' : 'flat'],
          ['配置问题(严重)', `${d.issuesAfter}（${d.criticalIssuesAfter}）`, d.issuesAfter < d.issuesBefore ? 'good' : 'flat'],
        ])}
      </div>
    </div>
    <h4 style="margin:6px 0 8px">具体配置变更（${cmp.recommendation.changes.length}）</h4>
    <ul class="change-list">
      ${cmp.recommendation.changes.map((c) => `<li>
        <div class="ch-head"><span class="badge info">${esc(c.kind)}</span><span class="ch-target">${esc(c.target)}</span></div>
        <div class="ch-flow"><span class="before">${esc(c.before)}</span><br>↓<br><span class="after">${esc(c.after)}</span></div>
        <div class="ch-reason">${esc(c.reason)}</div>
      </li>`).join('')}
    </ul>
    ${cmp.checkAfter && cmp.checkAfter.issues && cmp.checkAfter.issues.length ? `
      <h4 style="margin:14px 0 8px;color:var(--warn)">重放后仍残留 ${cmp.checkAfter.issues.length} 个问题（工具不会把建议包装成万能解）</h4>
      ${cmp.checkAfter.issues.map(issueCard).join('')}
    ` : `<div class="sandbox-result ok show" style="margin:6px 0 10px">重放后规则检查全部通过：丢弃归零、关键头保留、回看达标、转发无积压。</div>`}
    <h4 style="margin:14px 0 8px">改后各服务丢弃曲线（应为 0）与存储覆盖</h4>
    <div class="chart-box" id="${ids.rate}"></div>
    <div id="${ids.tracks}" style="margin-top:12px"></div>`;

  // Charts for the after replay.
  const after = cmp.after;
  const meta = STATE.meta;
  const critNames = new Set(after.serviceSpecs.filter((s) => s.critical).map((s) => s.name));
  const series = after.serviceResults
    .filter((s) => critNames.has(s.name) || s.dropped > 0)
    .map((s, i) => ({ name: s.name, color: svcColor(s.name, i), values: s.minuteDropped, kind: 'area', width: 1.6 }));
  renderTimeChart(document.getElementById(ids.rate), {
    height: 240, xCount: 2160, xTickStep: 180,
    xLabel: (i) => fmtClockShort(i * 60).slice(6), yFormat: (v) => fmtCount(v),
    series: series.length ? series : [{ name: '全部服务丢弃', color: '#3fb950', values: new Array(2160).fill(0) }],
    bands: [{ from: meta.incidentStartSec / 60, to: (meta.incidentStartSec + meta.headSec) / 60, color: 'rgba(248,81,73,.10)' }],
    markers: [{ x: meta.incidentStartSec / 60, color: '#d29922' }],
  });
  renderTracks(document.getElementById(ids.tracks), after, meta);
}

function vsMetrics(rows) {
  return rows.map(([label, val, cls]) =>
    `<div class="vs-metric"><span>${esc(label)}</span><span class="v ${cls === 'good' ? 'delta-good' : cls === 'bad' ? 'delta-bad' : ''}">${esc(String(val))}</span></div>`).join('');
}

/* ============================ checks view ============================ */

const chkFilter = { sev: 'all', rule: 'all', q: '' };

async function renderChecks() {
  const v = $('#view-checks');
  v.innerHTML = `<h1 class="page-title">批量配置检查</h1>
    <p class="page-sub">对 ${STATE.meta.machines} 台机器逐一运行规则检查；每条问题都带仿真证据与修复建议。下方同时给出与「只看磁盘剩余空间」检查的逐机对照。</p>
    <div id="chkRuleCards" class="grid" style="grid-template-columns:repeat(auto-fit,minmax(180px,1fr))"></div>
    <div class="card">
      <div class="toolbar">
        <input type="search" id="chkSearch" placeholder="搜索机器 / 服务 / 标题…">
        <div class="filter-chips" id="chkSevChips"></div>
        <select id="chkRuleSel"></select>
      </div>
      <div id="chkList"></div>
    </div>
    <div class="card">
      <h3>与「只看磁盘剩余空间」检查的逐机对照</h3>
      <div class="table-wrap"><table class="data" id="naiveTable">
        <thead><tr><th>机器</th><th>画像</th><th class="num">卷剩余</th><th>朴素检查</th><th>本工具风险</th><th>命中规则</th></tr></thead>
        <tbody></tbody>
      </table></div>
    </div>`;
  if (!STATE.checks) {
    v.querySelector('#chkList').innerHTML = '<div class="loading"><span class="spinner"></span>加载检查结果…</div>';
    const resp = await api('/api/checks');
    STATE.checks = (resp.checks || []).map((c) => ({ ...c, issues: c.issues || [] }));
  }
  drawChecks();
  drawNaiveTable();
  $('#chkSearch').addEventListener('input', (e) => { chkFilter.q = e.target.value.trim(); drawCheckList(); });
}

function drawChecks() {
  const all = STATE.checks.flatMap((c) => c.issues);
  const ruleCounts = {};
  const sevCounts = { critical: 0, high: 0, medium: 0, low: 0 };
  all.forEach((i) => { ruleCounts[i.rule] = (ruleCounts[i.rule] || 0) + 1; sevCounts[i.severity]++; });
  $('#chkRuleCards').innerHTML = Object.entries(ruleCounts).sort((a, b) => b[1] - a[1]).map(([rule, n]) =>
    `<div class="kpi ${rule === 'rate_tight' || rule === 'memory_storage' || rule === 'retention_short' ? 'bad' : 'warn'}" style="cursor:pointer" data-rule="${rule}">
       <div class="label">${esc(RULE_LABEL[rule] || rule)}</div><div class="value">${n}</div></div>`).join('')
    + `<div class="kpi good"><div class="label">严重问题</div><div class="value">${sevCounts.critical}</div><div class="sub">高 ${sevCounts.high} · 中 ${sevCounts.medium} · 低 ${sevCounts.low}</div></div>`;
  $$('#chkRuleCards .kpi[data-rule]').forEach((k) => k.addEventListener('click', () => {
    chkFilter.rule = k.dataset.rule; $('#chkRuleSel').value = k.dataset.rule; drawCheckList();
    document.getElementById('chkList').scrollIntoView({ behavior: 'smooth' });
  }));
  const sevChips = $('#chkSevChips');
  sevChips.innerHTML = [['all', '全部'], ['critical', '严重'], ['high', '高'], ['medium', '中'], ['low', '低']]
    .map(([k, label]) => `<span class="chip ${chkFilter.sev === k ? 'active' : ''}" data-sev="${k}">${label}<span class="n">${k === 'all' ? all.length : sevCounts[k]}</span></span>`).join('');
  $$('#chkSevChips .chip').forEach((c) => c.addEventListener('click', () => {
    chkFilter.sev = c.dataset.sev; $$('#chkSevChips .chip').forEach((x) => x.classList.toggle('active', x === c)); drawCheckList();
  }));
  const sel = $('#chkRuleSel');
  sel.innerHTML = `<option value="all">全部规则</option>` + Object.entries(ruleCounts).map(([r, n]) =>
    `<option value="${r}" ${chkFilter.rule === r ? 'selected' : ''}>${RULE_LABEL[r] || r}（${n}）</option>`).join('');
  sel.addEventListener('change', () => { chkFilter.rule = sel.value; drawCheckList(); });
  drawCheckList();
}

function drawCheckList() {
  const box = $('#chkList');
  if (!box || !STATE.checks) return;
  let issues = STATE.checks.flatMap((c) => c.issues);
  if (chkFilter.sev !== 'all') issues = issues.filter((i) => i.severity === chkFilter.sev);
  if (chkFilter.rule !== 'all') issues = issues.filter((i) => i.rule === chkFilter.rule);
  if (chkFilter.q) {
    const q = chkFilter.q.toLowerCase();
    issues = issues.filter((i) => (i.machineId + i.machineName + i.service + i.storeId + i.title + i.detail).toLowerCase().includes(q));
  }
  issues.sort((a, b) => SEV_RANK[a.severity] - SEV_RANK[b.severity] || a.machineId.localeCompare(b.machineId));
  box.innerHTML = issues.map((is) => `
    <div style="margin-bottom:6px"><a class="mono" href="#/m/${is.machineId}" style="font-size:12.5px">${is.machineId}</a></div>
    ${issueCard(is)}`).join('') || '<div class="loading">没有匹配的问题</div>';
}

function drawNaiveTable() {
  const tb = $('#naiveTable tbody');
  if (!tb) return;
  tb.innerHTML = STATE.fleet.rows.slice().sort((a, b) => Number(b.naiveFlagged) - Number(a.naiveFlagged) || b.criticalCount - a.criticalCount)
    .map((r) => `<tr onclick="location.hash='#/m/${r.id}'">
      <td class="mono"><b>${r.id}</b><div class="faint" style="font-size:11px">${esc(r.hostname)}</div></td>
      <td><span class="badge ghost">${r.profile}</span></td>
      <td class="num mono">${r.naiveFreePct.toFixed(1)}% <span class="faint">(${fmtBytes(r.naive.freeBytes)})</span></td>
      <td>${r.naiveFlagged ? `<span class="badge medium">告警</span><div class="faint" style="font-size:11px">${esc(r.naive.reason || '')}</div>` : '<span class="badge ok">正常</span>'}</td>
      <td>${r.ourRisk ? `<span class="badge critical">高风险 ${r.criticalCount + r.highCount}</span>` : `<span class="badge ${r.issueTotal ? 'medium' : 'ok'}">${r.issueTotal ? r.issueTotal + ' 个问题' : '无'}</span>`}</td>
      <td class="faint" style="font-size:11.5px">${r.topRules.map((x) => RULE_LABEL[x] || x).join('、')}</td>
    </tr>`).join('');
}

/* ============================ compare view ============================ */

async function renderCompare(openId) {
  const v = $('#view-compare');
  v.innerHTML = `<h1 class="page-title">修改前后对比</h1>
    <p class="page-sub">每台机器的建议配置都在<b>同一条确定性故障曲线</b>上重放；下表为全舰队汇总，点击任意行查看该机的配置变更与改后曲线。</p>
    <div id="cmpSummary"><div class="loading"><span class="spinner"></span>全舰队推荐重放中（首次约数秒，服务端已在启动时预热）…</div></div>
    <div class="card"><div class="table-wrap"><table class="data" id="cmpTable">
      <thead><tr><th>机器</th><th>画像</th><th class="num">丢弃 前→后</th><th class="num">关键头保留 前→后</th><th class="num">头丢弃 前→后</th><th class="num">最短回看(h) 前→后</th><th class="num">转发丢弃 前→后</th><th class="num">问题 前→后</th></tr></thead>
      <tbody id="cmpTbody"></tbody></table></div></div>
    <div id="cmpDetail"></div>`;
  try {
    if (!STATE.fleetCompare) STATE.fleetCompare = await api('/api/compare/fleet');
    renderCmpSummary(STATE.fleetCompare.totals);
    renderCmpRows(STATE.fleetCompare.rows);
    if (openId) openCompareDetail(openId);
  } catch (e) {
    $('#cmpSummary').innerHTML = `<div class="sandbox-result err show">对比数据加载失败：${esc(e.message)}<br>可稍后刷新重试。</div>`;
  }
}

function renderCmpSummary(t) {
  const cards = [
    ['限速丢弃总量', fmtCount(t.droppedBefore), fmtCount(t.droppedAfter), t.droppedAfter < t.droppedBefore, 'bad'],
    ['故障头关键日志保留', fmtCount(t.headRetainedBefore), fmtCount(t.headRetainedAfter), t.headRetainedAfter > t.headRetainedBefore, 'good'],
    ['故障头关键丢弃', fmtCount(t.headDroppedBefore), fmtCount(t.headDroppedAfter), t.headDroppedAfter < t.headDroppedBefore, 'good'],
    ['轮转/重启损失事件', fmtCount(t.evictedEventsBefore + t.wipedEventsBefore), fmtCount(t.evictedEventsAfter + t.wipedEventsAfter), true, 'good'],
    ['转发队列丢弃', fmtCount(t.forwardDropBefore), fmtCount(t.forwardDropAfter), t.forwardDropAfter < t.forwardDropBefore, 'good'],
    ['配置问题（严重）', `${t.issuesBefore}（${t.criticalIssuesBefore}）`, `${t.issuesAfter}（${t.criticalIssuesAfter}）`, t.issuesAfter < t.issuesBefore, 'good'],
  ];
  $('#cmpSummary').innerHTML = `<div class="grid kpis">` + cards.map(([label, before, after, improved, kind]) => `
    <div class="kpi ${improved ? 'good' : 'warn'}">
      <div class="label">${label}</div>
      <div class="value" style="font-size:19px;line-height:1.3">
        <span style="color:var(--text-faint);text-decoration:line-through;font-size:15px">${before}</span>
        <span class="compare-arrow"> → </span><span style="color:${improved ? 'var(--good)' : 'var(--warn)'}">${after}</span>
      </div>
    </div>`).join('') + `</div>`;
}

function renderCmpRows(rows) {
  const tb = $('#cmpTbody');
  const sorted = rows.slice().sort((a, b) => b.diff.droppedBefore - a.diff.droppedBefore);
  tb.innerHTML = sorted.map((r) => {
    const d = r.diff;
    const better = d.droppedAfter < d.droppedBefore;
    return `<tr data-id="${r.machineId}">
      <td class="mono"><b>${r.machineId}</b><div class="faint" style="font-size:11px">${esc(r.machineName)}</div></td>
      <td><span class="badge ghost">${r.profile}</span></td>
      <td class="num mono"><span class="delta-bad">${fmtCount(d.droppedBefore)}</span> → <span class="delta-good">${fmtCount(d.droppedAfter)}</span></td>
      <td class="num mono"><span class="delta-bad">${fmtCount(d.headRetainedBefore)}</span> → <span class="delta-good">${fmtCount(d.headRetainedAfter)}</span></td>
      <td class="num mono">${fmtCount(d.headDroppedBefore)} → ${fmtCount(d.headDroppedAfter)}</td>
      <td class="num mono">${(d.minLookbackBeforeSec / 3600).toFixed(1)} → <span class="delta-good">${(d.minLookbackAfterSec / 3600).toFixed(1)}</span></td>
      <td class="num mono">${d.forwardDropBefore > 0 ? `<span class="delta-bad">${fmtCount(d.forwardDropBefore)}</span>` : '—'} → ${d.forwardDropAfter > 0 ? `<span class="delta-bad">${fmtCount(d.forwardDropAfter)}</span>` : '<span class="delta-good">0</span>'}</td>
      <td class="num">${r.issuesBefore} → <b class="${r.issuesAfter < r.issuesBefore ? 'delta-good' : ''}">${r.issuesAfter}</b> ${r.criticalBefore ? `<span class="badge critical">严${r.criticalBefore}→${r.criticalAfter}</span>` : ''}</td>
    </tr>`;
  }).join('');
  $$('#cmpTbody tr').forEach((tr) => tr.addEventListener('click', () => openCompareDetail(tr.dataset.id)));
}

async function openCompareDetail(id) {
  const box = $('#cmpDetail');
  if (!box) return;
  box.innerHTML = `<div class="card"><div class="loading"><span class="spinner"></span>加载 ${esc(id)} 的建议方案与重放结果…</div></div>`;
  try {
    let cmp = STATE.compareCache.get(id);
    if (!cmp) {
      cmp = await api(`/api/recommend/${encodeURIComponent(id)}`);
      normResult(cmp.after); normResult(cmp.before);
      if (cmp.checkAfter) cmp.checkAfter.issues = cmp.checkAfter.issues || [];
      if (cmp.checkBefore) cmp.checkBefore.issues = cmp.checkBefore.issues || [];
      STATE.compareCache.set(id, cmp);
    }
    box.innerHTML = `<div class="card">
      <h3>${cmp.machineId} · ${esc(cmp.machineName)} <span class="badge ghost">${cmp.profile}</span>
        <a class="btn secondary" style="margin-left:auto" href="#/m/${id}">打开单机详情</a></h3>
      <div id="cmpDetailBody"></div>
    </div>`;
    renderRecommendation(cmp, $('#cmpDetailBody'), { rate: 'cmpRecRateChart', tracks: 'cmpRecTracks' });
    box.scrollIntoView({ behavior: 'smooth', block: 'start' });
  } catch (e) {
    box.innerHTML = `<div class="card"><div class="sandbox-result err show">加载失败：${esc(e.message)}</div></div>`;
  }
}

/* ============================ go ============================ */
boot();
