/* SBX 流量面板 —— 前端逻辑（无外部依赖） */
'use strict';

var state = { nodeId: null, summary: null, live: null };
var forwarding = {rows:[], seq:0, writing:false, loading:false};
var activeView = 'home';

var inflight = {};
function api(path, params, fresh) {
  var key = path + JSON.stringify(params || {});
  if (!fresh && inflight[key]) return inflight[key];
  var u = new URL(path, location.origin);
  if (params) Object.keys(params).forEach(function (k) { u.searchParams.set(k, params[k]); });
  var req = fetch(u, { cache: 'no-store' }).then(function (r) {
    if (r.status === 401) { location.replace('/login'); throw new Error('未登录'); }
    if (!r.ok) throw new Error('请求失败 ' + r.status);
    return r.json();
  });
  if (fresh) return req;
  req = req.finally(function () { delete inflight[key]; });
  inflight[key] = req;
  return req;
}

/* ---------- 格式化 ---------- */
var UNITS = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB'];
function fmtBytes(n) {
  n = Number(n) || 0;
  var i = 0, v = n;
  while (v >= 1024 && i < UNITS.length - 1) { v /= 1024; i++; }
  var d = v < 10 && i > 0 ? 2 : (v < 100 && i > 0 ? 1 : 0);
  return v.toFixed(d) + ' ' + UNITS[i];
}
function fmtRate(n) { return fmtBytes(n) + '/s'; }
function esc(s) {
  return String(s == null ? '' : s).replace(/[&<>"']/g, function (c) {
    return { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c];
  });
}

function toast(msg) {
  var el = document.getElementById('toast');
  el.textContent = msg; el.classList.add('show');
  clearTimeout(toast._t);
  toast._t = setTimeout(function () { el.classList.remove('show'); }, 4000);
}
function setText(id, txt) {
  var el = document.getElementById(id);
  if (el && el.textContent !== txt) el.textContent = txt;
}

/* ---------- 数值缓动（按需 rAF，尊重 prefers-reduced-motion） ---------- */
var reducedMotion = !!(window.matchMedia && window.matchMedia('(prefers-reduced-motion: reduce)').matches);
var eased = {};
function easeTo(id, target, fmt) {
  if (reducedMotion) { setText(id, fmt(target)); return; }
  var e = eased[id];
  if (!e) { e = eased[id] = { cur: target, target: target, fmt: fmt }; setText(id, fmt(target)); return; }
  e.target = target; e.fmt = fmt;
  kickEase();
}
function tickEase() {
  var any = false;
  for (var id in eased) {
    var e = eased[id];
    var diff = e.target - e.cur;
    if (Math.abs(diff) < Math.max(1, Math.abs(e.target) * 0.005)) e.cur = e.target;
    else { e.cur += diff * 0.22; any = true; }
    setText(id, e.fmt(e.cur));
  }
  return any;
}
// 按需 rAF 调度：有动画才跑，收敛或页面隐藏即停，不再 25FPS 永久轮询。
var easeRunning = false;
function easeLoop() {
  if (document.hidden) { easeRunning = false; return; }
  if (!tickEase()) { easeRunning = false; return; }
  requestAnimationFrame(easeLoop);
}
function kickEase() {
  if (easeRunning || reducedMotion) return;
  easeRunning = true;
  requestAnimationFrame(easeLoop);
}

/* ---------- 渲染：概览（低频 summary） ---------- */
var lastPolicyErr = '';
function renderSummary(s) {
  var previous = state.summary;
  var previousNode = state.nodeId;
  state.summary = s;
  easeTo('kpi-today-total', s.today.rx + s.today.tx, fmtBytes);
  easeTo('kpi-all-total', s.total.rx + s.total.tx, fmtBytes);
  setText('kpi-nodes', s.nodes.length);
  if (activeView === 'home') {
    renderNodeCards(s);
    if (state.live) renderLive(state.live);
    else renderConnectionCounts(s);
  }
  renderNodeSelect(s);
  if (activeView === 'node' && state.nodeId != null && state.nodeId === previousNode &&
      (!previous || previous.day !== s.day || previous.tz !== s.tz)) {
    drawNodeDaily();
    loadNodeDomains(false);
  }
  if (s.error) toast(s.error);
  // 策略 enforcement 错误（如 nft 规则应用失败）：变化时提醒一次，
  // 不每 8s 重复弹——它是稳态条件而非瞬时事件。
  var pe = s.policy_error || '';
  if (pe && pe !== lastPolicyErr) toast(pe);
  lastPolicyErr = pe;
}

/* ---------- 节点卡片 ---------- */
// 卡片结构不变时复用实时数据节点列表，省掉每 2s 一次的全文档查询。
var liveCache = null;
function liveElements() {
  if (!liveCache) {
    liveCache = {
      live: Array.prototype.slice.call(document.querySelectorAll('[data-node-live]')),
      ips: Array.prototype.slice.call(document.querySelectorAll('[data-node-ips]'))
    };
  }
  return liveCache;
}
function portText(n) { return n.port != null ? n.port : '—'; }
function rateText(n) {
  return n.rate_limit_enabled && n.rate_limit_mbps > 0 ? (n.rate_limit_mbps + ' Mbps') : '不限';
}
function nodeStatus(n) {
  if (n.paused) return '<span class="status-pill paused">已暂停</span>';
  if (n.ip_limit_state === 'exceeded') return '<span class="status-pill warn">IP 已达上限</span>';
  return '<span class="status-pill ok">正常</span>';
}
function renderNodeCards(s) {
  var host = document.getElementById('node-cards');
  if (!host) return;
  var nodes = s.nodes || [];
  var signature = JSON.stringify(nodes.map(function (n) { return [n.id, n.name, n.type, n.port]; }));
  if (host._nodeStructure !== signature) {
    host._nodeStructure = signature;
    liveCache = null;
    if (!nodes.length) {
      host.innerHTML = '<div class="empty first-node"><svg viewBox="0 0 48 48" width="48" height="48" fill="none" stroke="currentColor" stroke-width="3" aria-hidden="true"><circle cx="24" cy="10" r="6"/><circle cx="10" cy="36" r="6"/><circle cx="38" cy="36" r="6"/><path d="M24 16v7M10 30v-4q0-3 3-3h22q3 0 3 3v4"/></svg><strong>还没有节点</strong><button type="button" class="btn primary" data-quick-create>添加节点</button></div>';
      return;
    }
    host.innerHTML = nodes.map(function (n) {
      var id = esc(n.id);
      return '<div class="node-card' + (n.paused ? ' paused' : '') + '">' +
        '<div class="node-top"><div class="node-title">' +
          '<div class="node-name"><span data-node-name></span><span class="node-paused-tag hidden" data-node-paused>暂停</span></div>' +
          '<div class="node-meta-line"><span class="chip">' + esc(n.type || '—') + '</span><span class="port">端口 ' + esc(portText(n)) + '</span></div>' +
        '</div><div class="node-rate">' +
          '<b class="up" data-node-live="' + id + '" data-kind="rate-up">—</b>' +
          '<b class="down" data-node-live="' + id + '" data-kind="rate-down">—</b>' +
        '</div></div>' +
        '<div class="node-stats">' +
          '<div class="node-stat"><span>累计 / 今日</span><b><span data-node-total></span><span class="sep">/</span><span data-node-today></span></b></div>' +
          '<div class="node-stat"><span>限速</span><b data-node-rate></b></div>' +
          '<div class="node-stat"><span>TCP / UDP</span><b><i data-node-live="' + id + '" data-kind="conns">—</i><span class="sep">/</span><i data-node-live="' + id + '" data-kind="conns_udp">—</i></b></div>' +
        '</div>' +
        '<button class="ip-strip" data-view-ips="' + id + '"><span class="ip-strip-label">在线 IP</span>' +
          '<span class="ip-strip-val" data-node-ips="' + id + '">—</span><span class="ip-strip-arrow">›</span></button>' +
        '<div class="node-foot"><div data-node-status></div><div class="node-actions"><button class="mini-btn primary" data-manage="' + id + '">管理</button></div></div>' +
      '</div>';
    }).join('');
  }
  for (var i = 0; i < nodes.length; i++) {
    var n = nodes[i], card = host.children[i];
    if (!card) continue;
    var total = (n.total && (n.total.rx + n.total.tx)) || 0;
    var today = (n.today && (n.today.rx + n.today.tx)) || 0;
    card.classList.toggle('paused', !!n.paused);
    var r = cardRefs(card);
    if (r.name.textContent !== (n.name || '')) r.name.textContent = n.name || '';
    r.paused.classList.toggle('hidden', !n.paused);
    var totalTxt = fmtBytes(total), todayTxt = fmtBytes(today), rateTxt = rateText(n);
    if (r.total.textContent !== totalTxt) r.total.textContent = totalTxt;
    if (r.today.textContent !== todayTxt) r.today.textContent = todayTxt;
    if (r.rate.textContent !== rateTxt) r.rate.textContent = rateTxt;
    // status 是 innerHTML：值没变就别重新解析 DOM。
    var st = nodeStatus(n);
    if (card._status !== st) { card._status = st; r.status.innerHTML = st; }
    var ipVal = (n.active_ip_count || 0) + (n.ip_limit_enabled ? ' / ' + n.ip_limit_max : '');
    if (r.ips.textContent !== ipVal) r.ips.textContent = ipVal;
  }
}

// 缓存卡片内固定子节点，避免每次 summary 刷新都做 7×N 次 querySelector。
function cardRefs(card) {
  if (!card._refs) {
    card._refs = {
      name: card.querySelector('[data-node-name]'),
      paused: card.querySelector('[data-node-paused]'),
      total: card.querySelector('[data-node-total]'),
      today: card.querySelector('[data-node-today]'),
      rate: card.querySelector('[data-node-rate]'),
      status: card.querySelector('[data-node-status]'),
      ips: card.querySelector('[data-node-ips]')
    };
  }
  return card._refs;
}

var detailRules = [], rulesRequest = 0;
function renderNodeSelect(s) {
  var sel = document.getElementById('node-select');
  var nodes = s.nodes || [];
  var history = s.history_nodes || [];
  var previous = state.nodeId == null ? '' : String(state.nodeId);
  // 已删除节点的历史同样可选：删除节点不再清空流量记录，那份数据必须看得到，
  // 否则"保留"只是躺在库里而已。
  var exists = nodes.some(function (n) { return String(n.id) === previous; }) ||
               history.some(function (h) { return String(h.id) === previous; });
  var fallback = nodes.length ? String(nodes[0].id) : (history.length ? String(history[0].id) : '');
  if (!fallback && detailRules.length) fallback='f:'+detailRules[0].id;
  var want = exists || detailRules.some(r=>'f:'+r.id===previous) ? previous : fallback;
  var sig = nodes.map(function (n) { return n.id + ':' + n.name; }).join('|') +
            '#' + history.map(function (h) { return h.id + ':' + h.name; }).join('|');
  sig += JSON.stringify(detailRules.map(r=>[r.id,r.name,r.listen_port,r.enabled]));
  if (sel._sig !== sig) {
    sel._sig = sig;
    var html = nodes.map(function (n) { return '<option value="' + esc(n.id) + '">' + esc(n.name) + '</option>'; }).join('');
    if (history.length) {
      html += '<optgroup label="历史节点（已删除）">' + history.map(function (h) {
        return '<option value="' + esc(h.id) + '">' + esc(h.name) + '</option>';
      }).join('') + '</optgroup>';
    }
    if(detailRules.length) html += '<optgroup label="转发规则">'+detailRules.map(r=>'<option value="f:'+esc(r.id)+'">转发 · '+esc(r.name || '未命名')+' :'+esc(r.listen_port)+(r.enabled?'':'（停用）')+'</option>').join('')+'</optgroup>';
    sel.innerHTML = html;
  }
  if (want && sel.value !== want) sel.value = want;
  state.nodeId = want || null;
  if(!want){drawNodeDaily(); ['node-domains-table','node-domains-meta','domain-source'].forEach(k=>setText(k,''));}
  if (previous !== want && want && activeView === 'node') loadNodeDaily();
}

/* ---------- 渲染：实时（高频 live） ---------- */
function renderConnectionCounts(v) {
  function countText(value, compact) {
    if (v.conns_status === 'unavailable') return compact ? '—' : '不可用';
    if (typeof value !== 'number') return '—';
    if (v.conns_status === 'stale') return compact ? '≈' + value : value + '（过期）';
    return String(value);
  }
  setText('kpi-conns', countText(v.conns_total, false));
  setText('kpi-conns-udp', countText(v.conns_udp_total, false));
  var byId = new Map((v.nodes || []).map(function (n) { return [String(n.id), n]; }));
  var els = liveElements().live;
  for (var i = 0; i < els.length; i++) {
    var el = els[i], kind = el.getAttribute('data-kind');
    if (kind !== 'conns' && kind !== 'conns_udp') continue;
    var n = byId.get(el.getAttribute('data-node-live'));
    var value = n && (kind === 'conns' ? n.conns_tcp : n.conns_udp);
    var text = countText(value, true);
    if (el.textContent !== text) el.textContent = text;
  }
}

function renderLive(v) {
  state.live = v;
  if (activeView !== 'home') return;
  var live = v.rate_known !== false;

  var rt = v.rate_total || { rx: 0, tx: 0 };
  var share = document.querySelector('.speed-share');
  var total = live ? rt.rx + rt.tx : 0;
  share.classList.toggle('idle', !total);
  share.firstElementChild.style.width = (total ? 100 * rt.rx / total : 0) + '%';
  easeTo('hero-rate', live ? rt.rx + rt.tx : 0, function (n) { return live ? fmtRate(n) : '—'; });
  easeTo('hero-up', live ? rt.rx : 0, function (n) { return live ? fmtRate(n) : '—'; });
  easeTo('hero-down', live ? rt.tx : 0, function (n) { return live ? fmtRate(n) : '—'; });
  renderConnectionCounts(state.summary && state.summary.now > v.now ? state.summary : v);

  var byId = {};
  (v.nodes || []).forEach(function (n) { byId[n.id] = n; });
  var pausedById = {};
  if (state.summary && state.summary.nodes) {
    state.summary.nodes.forEach(function (n) { if (n.paused) pausedById[String(n.id)] = true; });
  }
  var els = liveElements();
  for (var i = 0; i < els.live.length; i++) {
    var el = els.live[i], kind = el.getAttribute('data-kind');
    if (kind !== 'rate-up' && kind !== 'rate-down') continue;
    var id = el.getAttribute('data-node-live'), n = byId[id];
    var txt = '—';
    if (live && n && n.rate && !n.paused && !pausedById[id]) {
      txt = kind === 'rate-up' ? '↑ ' + fmtRate(n.rate.rx) : '↓ ' + fmtRate(n.rate.tx);
    }
    // 值相同就不写：无谓的 textContent 赋值会白白触发样式/布局失效。
    if (el.textContent !== String(txt)) el.textContent = txt;
  }
  // 在线 IP 数（高频刷新：TCP 断开后立即回落）
  for (var j = 0; j < els.ips.length; j++) {
    var iel = els.ips[j];
    var iid = iel.getAttribute('data-node-ips'), inode = byId[iid];
    if (!inode) continue;
    var val = (typeof inode.active_ip_count === 'number') ? inode.active_ip_count : 0;
    var ipTxt = inode.ip_limit_enabled ? (val + ' / ' + inode.ip_limit_max) : String(val);
    if (iel.textContent !== ipTxt) iel.textContent = ipTxt;
  }
}

/* ---------- 明细表格 ---------- */
var cache = { nodeDaily: Object.create(null) };
var dailyRequest = 0, nodeDailyRequest = 0;
var trend = { source: null, cursors: [''], oldest: '' };
var newer = document.getElementById('daily-newer'), older = document.getElementById('daily-older');
newer.onclick = function () { loadDaily(false, trend.cursors.slice(0, -1)); };
older.onclick = function () { loadDaily(false, trend.cursors.concat(trend.oldest)); };

function renderTable(hostId, rows) {
  var host = document.getElementById(hostId); if (!host) return;
  if (!rows || !rows.length) { host.innerHTML = '<div class="empty">暂无数据</div>'; return; }
  var html = '<div class="table-scroll"><table><thead><tr>' +
    '<th>日期</th><th class="up">上传</th><th class="down">下载</th><th>合计</th>' +
    '</tr></thead><tbody>';
  rows.slice().reverse().forEach(function (r) {
    html += '<tr><td class="date">' + esc(r.day) + '</td>' +
      '<td class="up">' + fmtBytes(r.rx) + '</td>' +
      '<td class="down">' + fmtBytes(r.tx) + '</td>' +
      '<td><b>' + fmtBytes(r.rx + r.tx) + '</b></td></tr>';
  });
  html += '</tbody></table></div>';
  host.innerHTML = html;
}
// 两类历史接口顺序和方向字段不同，统一成升序，游标始终排除边界日。
async function historyRows(source, scope, limit, before) {
  const params = { limit };
  if (before) params.before = before;
  if (scope) params.scope = scope;
  const path = source ? '/api/port-forwards' + (source === 'all' ? '' : '/' + encodeURIComponent(source)) + '/history' : '/api/daily';
  const data = await api(path, params, true);
  return (data.days || []).map(r => source ? { day:r.day, rx:r.up, tx:r.down } : r)
    .sort((a,b) => a.day.localeCompare(b.day));
}

async function loadDaily(force, cursors) {
  const sel = document.getElementById('daily-source'), source = sel.value;
  const request = ++dailyRequest, size = 90;
  const current = () => request === dailyRequest && sel.value === source;
  if (trend.source !== source) {
    trend = { source, cursors:[''], oldest:'' };
    setText('daily-table','正在加载…');
  }
  const target = cursors || trend.cursors;
  newer.disabled = older.disabled = true;
  setText('daily-page','加载中…');
  try {
    const rows = await historyRows(source, '', size + 1, target[target.length - 1]);
    if (!current()) return;
    const page = rows.slice(-size);
    trend = { source, cursors:target, oldest:rows.length > size ? page[0].day : '' };
    renderTable('daily-table', page);
    setText('daily-page', '第 ' + target.length + ' 页');
  } catch (e) {
    if (!current()) return;
    setText('daily-page','加载失败');
    if (target.length === 1 && !trend.oldest) setText('daily-table', '历史不可用：' + e.message);
    toast(e.message);
  } finally {
    if (current()) {
      newer.disabled = trend.cursors.length <= 1;
      older.disabled = !trend.oldest;
    }
  }
}

/* ---------- 节点详情：用日历选日期 ---------- */
// 节点有长期历史记录，平铺成表格既长又看不出哪天有流量，所以换成日历：
// 有记录的日期可点，选中后上面的汇总与下面的访问域名一起切到那一天。
var calState = { nodeId: null, day: null, picked: false, y: 0, m: 0 };

function pad2(n) { return (n < 10 ? '0' : '') + n; }
// day 已由统计时区算好；tz 可能是 Local 或自定义偏移，不能用浏览器时钟重算。
function statisticalDay() { return state.summary && state.summary.day; }
function selectedNodeDay(id) {
  return (calState.nodeId === id && calState.day) || statisticalDay();
}

// resetCalendar 在切换到另一个节点时清掉选中日期，避免把上一个节点的
// 日期带过来（那个日期在新节点上可能根本没有记录）。
function resetCalendar(id) {
  if (calState.nodeId === id) return;
  ++domainsRequest;
  cache.nodeDaily = Object.create(null);
  calState.nodeId = id;
  calState.day = null;
  calState.picked = false;
  calState.y = 0;
  calState.m = 0;
}

function nodeDayRows() {
  var entry = cache.nodeDaily[String(state.nodeId)];
  var byDay = {};
  ((entry && entry.days) || []).forEach(function (r) { byDay[r.day] = r; });
  return byDay;
}

function drawNodeDaily() {
  var host = document.getElementById('node-cal');
  var sum = document.getElementById('node-day-summary');
  if (!host) return;
  if (state.nodeId == null) {
    host.innerHTML = '';
    if (sum) sum.innerHTML = '';
    return;
  }
  var entry = cache.nodeDaily[String(state.nodeId)];
  if (!entry) { host.innerHTML = '<div class="empty">正在加载…</div>'; return; }

  resetCalendar(String(state.nodeId));
  var byDay = nodeDayRows();
  var days = entry.days || [];
  var today = statisticalDay();
  if (!today) return;
  // 默认选统计日；没有记录则退到最近有记录的一天。刷新不覆盖手选日期。
  if (!calState.picked) {
    var defaultDay = byDay[today] ? today : (days.length ? days[days.length - 1].day : today);
    if (calState.day !== defaultDay) {
      calState.day = defaultDay;
      calState.y = 0;
    }
  }
  var sel = calState.day;
  if (!calState.y) {
    var parts = sel.split('-');
    calState.y = Number(parts[0]);
    calState.m = Number(parts[1]) - 1;
  }
  var y = calState.y, m = calState.m;
  var startDow = new Date(Date.UTC(y, m, 1)).getUTCDay();
  var dayCount = new Date(Date.UTC(y, m + 1, 0)).getUTCDate();

  var cells = '';
  for (var i = 0; i < startDow; i++) cells += '<span class="cal-cell pad"></span>';
  for (var d = 1; d <= dayCount; d++) {
    var iso = y + '-' + pad2(m + 1) + '-' + pad2(d);
    var row = byDay[iso];
    var cls = 'cal-cell' + (row ? ' has' : '') + (iso === sel ? ' sel' : '') + (iso === today ? ' today' : '');
    cells += '<button type="button" class="' + cls + '" data-day="' + iso + '"' +
      (row ? '' : ' disabled') + '><b>' + d + '</b>' + (row ? '<i class="dot"></i>' : '') + '</button>';
  }

  host.innerHTML =
    '<div class="cal-head">' +
      '<button type="button" class="cal-nav" data-cal="-1" aria-label="上个月">‹</button>' +
      '<span class="cal-title">' + y + ' 年 ' + (m + 1) + ' 月</span>' +
      '<button type="button" class="cal-nav" data-cal="1" aria-label="下个月">›</button>' +
    '</div>' +
    '<div class="cal-week"><span>日</span><span>一</span><span>二</span><span>三</span>' +
      '<span>四</span><span>五</span><span>六</span></div>' +
    '<div class="cal-grid">' + cells + '</div>';

  var cur = byDay[sel];
  if (sum) {
    sum.innerHTML = '<span class="ds-date" title="统计时区：' + esc(state.summary.tz) + '">' + esc(sel) + (sel === today ? '（今天）' : '') + '</span>' +
      (cur
        ? '<span class="ds-item"><small>上传</small><b class="up">' + fmtBytes(cur.rx) + '</b></span>' +
          '<span class="ds-item"><small>下载</small><b class="down">' + fmtBytes(cur.tx) + '</b></span>' +
          '<span class="ds-item"><small>合计</small><b>' + fmtBytes(cur.rx + cur.tx) + '</b></span>'
        : '<span class="ds-none">该日没有流量记录</span>');
  }
}

function bindCalendar() {
  var host = document.getElementById('node-cal');
  if (!host || host.dataset.bound) return;
  host.dataset.bound = '1';
  host.addEventListener('click', function (e) {
    var nav = e.target && e.target.closest ? e.target.closest('[data-cal]') : null;
    if (nav) {
      var d = new Date(Date.UTC(calState.y, calState.m + Number(nav.getAttribute('data-cal')), 1));
      calState.y = d.getUTCFullYear();
      calState.m = d.getUTCMonth();
      calState.picked = true;
      calState.day = calState.y + '-' + pad2(calState.m + 1) + '-01';
      ++domainsRequest;
      cache.nodeDaily[String(state.nodeId)] = {days:[]};
      drawNodeDaily();
      ['node-domains-title','node-domains-table','node-domains-meta','domain-source'].forEach(k => setText(k,''));
      setText('node-day-summary','正在加载…');
      loadNodeDaily(true, true);
      return;
    }
    var cell = e.target && e.target.closest ? e.target.closest('[data-day]') : null;
    if (!cell || cell.disabled) return;
    var day = cell.getAttribute('data-day');
    calState.picked = true;
    if (day === calState.day) return;
    calState.day = day;
    drawNodeDaily();
    loadNodeDomains(true);  // 域名跟着切到选中那天
  });
}
async function loadNodeDaily(force, navigating) {
  if (state.nodeId == null) return;
  const id = String(state.nodeId);
  resetCalendar(id);
  const request = ++nodeDailyRequest;
  const current = () => request === nodeDailyRequest && String(state.nodeId) === id && activeView === 'node';
  const cached = cache.nodeDaily[id];
  if (!force && cached && Date.now() - cached.fetchedAt < 60000) {
    drawNodeDaily();
    loadNodeDomains(false);
    return;
  }
  if (!cached) {
    ['node-day-summary','node-domains-title','node-domains-table','node-domains-meta','domain-source'].forEach(k=>setText(k,''));
    setText('node-cal','正在加载节点趋势…');
  }
  // 首次请求最近 31 条以兼容已删除节点；翻月后按下月首日定位。
  const month = calState.picked ? calState.day.slice(0,7) : '';
  const before = month ? new Date(Date.UTC(calState.y,calState.m+1,1)).toISOString().slice(0,10) : '';
  const forward = id.startsWith('f:');
  try {
    let days = await historyRows(forward ? id.slice(2) : '', forward ? '' : 'node:' + id, 31, before);
    if (!current()) return;
    if (month) days = days.filter(row => row.day.startsWith(month + '-'));
    if (navigating && days.length) calState.day = days[days.length - 1].day;
    cache.nodeDaily[id] = { days, fetchedAt: Date.now() };
    drawNodeDaily();
    loadNodeDomains(force);
  } catch (e) {
    if (!current()) return;
    if (!cached || navigating) setText('node-day-summary','历史加载失败');
    if (!cached) setText('node-cal','');
    toast(e.message);
  }
}

/* ---------- 节点配置页：新增 / 查看分享 / 编辑 / 删除 ---------- */
var manageNodes = [];
var editingNode = null;
var nodeEditorSession = null;

function loadManageNodes() {
  return api('/api/nodes').then(function (d) {
    manageNodes = d.nodes || [];
    renderManageNodes();
  }).catch(function (e) {
    if (e.message !== '未登录') toast(e.message);
  });
}

/* ---------- 删除确认：输入「我已确定」 ----------
   面板可能跑在 App 的 WebView 里，window.confirm / window.prompt 会被静默
   屏蔽（返回 undefined 或直接不弹），删除动作就变成「点了没反应」。所以
   确认界面自己画：单节点删除与批量删除共用，文案与交互完全一致。 */
var typedConfirmResolve = null;
var typedConfirmPhrase = '我已确定';

function typedConfirm(opts) {
  var o = opts || {};
  typedConfirmPhrase = o.phrase || '我已确定';
  document.getElementById('typed-confirm-title').textContent = o.title || '确认删除';
  document.getElementById('typed-confirm-body').innerHTML = o.body || '';
  document.getElementById('typed-confirm-hint').textContent = '请输入「' + typedConfirmPhrase + '」以继续：';
  document.getElementById('typed-confirm-ok').textContent = o.okText || '确定';
  var input = document.getElementById('typed-confirm-input');
  input.value = '';
  document.getElementById('typed-confirm-ok').disabled = true;
  document.getElementById('typed-confirm-mask').classList.add('on');
  document.getElementById('typed-confirm').classList.add('on');
  return new Promise(function (resolve) { typedConfirmResolve = resolve; });
}

function syncTypedConfirm() {
  var input = document.getElementById('typed-confirm-input');
  document.getElementById('typed-confirm-ok').disabled = input.value.trim() !== typedConfirmPhrase;
}

function closeTypedConfirm(ok) {
  document.getElementById('typed-confirm-mask').classList.remove('on');
  document.getElementById('typed-confirm').classList.remove('on');
  var fn = typedConfirmResolve;
  typedConfirmResolve = null;
  if (fn) fn(ok);
}

function typedConfirmList(names, limit) {
  var shown = names.slice(0, limit || 6);
  var items = shown.map(function (n) { return '<li>' + esc(n) + '</li>'; }).join('');
  if (names.length > shown.length) {
    items += '<li class="more">等共 ' + names.length + ' 个节点</li>';
  }
  return '<ul class="typed-confirm-list">' + items + '</ul>';
}

var deleteHistoryNote = '该节点的流量历史会完整保留（每日明细与累计都留着），之后仍可在「日报 → 节点」下拉的「历史节点（已删除）」里查看。';
var batchDeleteHistoryNote = '这些节点的流量历史会完整保留（每日明细与累计都留着），之后仍可在「日报 → 节点」下拉的「历史节点（已删除）」里查看。';

function refreshAfterNodeMutation() {
  trend.source = null;
  cache.nodeDaily = Object.create(null);
  domainsCache = {};
  ++domainsRequest;
  ++dailyRequest;
  ++nodeDailyRequest;
  return Promise.all([loadManageNodes(), loadSummary()]).then(function () {
    if (activeView === 'daily') return loadDaily();
    if (activeView === 'node') return loadNodeDaily(true);
  });
}

function renderManageNodes() {
  var host = document.getElementById('node-manage-list');
  if (!host) return;
  if (!manageNodes.length) {
    host.innerHTML = '<div class="empty">暂无节点，点击“添加节点”创建</div>';
    return;
  }
  var conflicts = manageNodes.filter(function (n) {
    return Array.isArray(n.port_conflict_with) && n.port_conflict_with.length > 0;
  });
  var warning = conflicts.length
    ? '<div class="err node-conflict-notice">发现历史重复监听端口，防火墙变更会保持 fail-closed。请编辑冲突节点改为不同端口，或删除多余节点；修复前不能新增或分享冲突节点。</div>'
    : '';
  var cards = manageNodes.map(function (n) {
    var protocol = n.protocol || n.type;
    var meta = [n.type || protocol, '端口 ' + n.port];
    if (n.paused) meta.push('已暂停');
    var badges = AccessUI.summaries(n.access);
    var peers = Array.isArray(n.port_conflict_with) ? n.port_conflict_with : [];
    if (peers.length) meta.push('端口重复，与节点 #' + peers.join(', #') + ' 冲突');
    var checkbox = manageSelectMode
      ? '<input type="checkbox" class="node-pick" data-node-pick="' + esc(n.id) + '"' +
        (manageSelected[String(n.id)] ? ' checked' : '') + ' aria-label="选择 ' + esc(n.name) + '">'
      : '';
    return '<article class="manage-node' + (manageSelectMode ? ' selectable' : '') +
      (n.paused ? ' paused' : '') + (peers.length ? ' conflict' : '') +
      (manageSelected[String(n.id)] ? ' picked' : '') + '">' +
      checkbox +
      '<div class="manage-node-main"><strong>' + esc(n.name) + '</strong>' +
      '<span>' + esc(meta.join(' · ')) + '</span>' +
      '<div class="access-card-badges"><span class="access-badge">' + esc(badges.services) + '</span>' +
      '<span class="access-badge">' + esc(badges.sources) + '</span>' +
      (badges.issues ? '<span class="access-badge issue">配置需检查</span>' : '') + '</div></div>' +
      '<div class="manage-node-actions">' +
      '<button type="button" class="mini-btn" data-node-links="' + esc(n.id) + '"' + (peers.length ? ' disabled title="请先解决端口冲突"' : '') + '>分享</button>' +
      '<button type="button" class="mini-btn" data-node-access="' + esc(n.id) + '">访问控制</button>' +
      '<button type="button" class="mini-btn" data-node-edit="' + esc(n.id) + '">编辑</button>' +
      '<button type="button" class="mini-btn danger" data-node-delete="' + esc(n.id) + '">删除</button>' +
      '</div></article>';
  }).join('');
  // 列表内容没变就不重建：定时刷新与视图切换都会调到这里，
  // 无脑 innerHTML 替换会让浏览器重新解析、布局整份列表（节点多时可见掉帧）。
  var signature = JSON.stringify(manageNodes.map(function (n) {
    return [n.id, n.name, n.type, n.port, n.paused, n.access || null,
            (n.port_conflict_with || []).join(',')];
  })) + (manageSelectMode ? '|sel' : '|view');
  if (host._sig !== signature) {
    host._sig = signature;
    host.innerHTML = warning + cards;
    host.querySelectorAll('[data-node-links]').forEach(function (btn) {
      btn.addEventListener('click', function () { showNodeLinks(btn.getAttribute('data-node-links')); });
    });
  }
  updateBatchDeleteButton();
}

// updateBatchDeleteButton 单独抽出：勾选变化只改这一行按钮，
// 不必重建整份列表（重建会让刚点过的复选框失焦，也是一次不必要的重排）。
function updateBatchDeleteButton() {
  var delBtn = document.getElementById('node-batch-delete');
  if (!delBtn) return;
  var count = Object.keys(manageSelected).length;
  delBtn.classList.toggle('hidden', !manageSelectMode || count === 0);
  delBtn.textContent = '删除所选（' + count + '）';
}

/* ---- 批量管理模式：勾选节点后一次删除。默认关闭。 ---- */
var manageSelectMode = false;
var manageSelected = {};

function setManageSelectMode(on) {
  manageSelectMode = on;
  if (!on) manageSelected = {};
  document.getElementById('node-batch-manage').textContent = on ? '取消选择' : '多选删除';
  document.getElementById('node-batch-manage').classList.toggle('on', on);
  document.getElementById('node-batch-delete').classList.add('hidden');
  renderManageNodes();
}

function findManageNode(id) {
  return manageNodes.filter(function (n) { return String(n.id) === String(id); })[0] || null;
}

function updateNodeFormFields() {
  var protocol = editingNode ? editingNode.protocol : document.getElementById('node-form-type').value;
  document.querySelectorAll('.node-form-sni').forEach(function (el) {
    el.classList.toggle('hidden', ['vless', 'trojan', 'anytls'].indexOf(protocol) < 0);
  });
  document.querySelectorAll('.node-form-ss').forEach(function (el) { el.classList.toggle('hidden', protocol !== 'shadowsocks'); });
  document.querySelectorAll('.node-form-snell').forEach(function (el) { el.classList.toggle('hidden', protocol !== 'snell'); });
  document.querySelectorAll('.node-form-psk').forEach(function (el) { el.classList.toggle('hidden', !editingNode || protocol !== 'snell'); });
}

function isNodeDNSIP(value) {
  if (/^(?:(?:0|[1-9][0-9]{0,2})\.){3}(?:0|[1-9][0-9]{0,2})$/.test(value)) {
    return value.split('.').every(function (octet) { return Number(octet) <= 255; });
  }
  if (value.indexOf(':') < 0 || !/^[0-9a-f:.]+$/i.test(value)) return false;
  try {
    new URL('http://[' + value + ']/'); // Parse IPv6 without changing its spelling.
    return true;
  } catch (_) {
    return false;
  }
}

function updateNodeDNSField() {
  var mode = document.getElementById('node-form-dns').value;
  document.getElementById('node-form-dns-custom').classList.toggle('hidden', mode !== 'custom');
  document.getElementById('node-form-dns-plain').classList.toggle('hidden', mode !== 'plain');
}

function openNodeEditor(id) {
  var node = id == null ? null : findManageNode(id);
  if (id != null && !node) { toast('节点不存在或列表尚未加载'); return; }
  editingNode = node;
  nodeEditorSession = {};
  document.getElementById('node-editor-title').textContent = editingNode ? '编辑节点' : '添加节点';
  document.getElementById('node-editor-type-section').classList.toggle('hidden', !!editingNode);
  document.getElementById('node-form-type').value = editingNode ? (editingNode.protocol || 'vless') : 'vless';
  document.getElementById('node-form-name').value = editingNode ? editingNode.name : '';
  document.getElementById('node-form-name').disabled = !!editingNode;
  document.getElementById('node-form-port').value = editingNode ? editingNode.port : '443';
  document.getElementById('node-form-sni').value = editingNode ? (editingNode.sni || '') : '';
  var dns = editingNode && editingNode.node_dns || '';
  var dnsSelect = document.getElementById('node-form-dns');
  dnsSelect.value = isNodeDNSIP(dns) ? 'plain' : dns;
  if (dnsSelect.selectedIndex < 0) dnsSelect.value = 'custom';
  document.getElementById('node-form-dns-url').value = dnsSelect.value === 'custom' ? dns : '';
  document.getElementById('node-form-dns-ip').value = dnsSelect.value === 'plain' ? dns : '';
  updateNodeDNSField();
  var methodSel = document.getElementById('node-form-method');
  methodSel.value = editingNode ? (editingNode.method || '2022-blake3-aes-128-gcm') : '2022-blake3-aes-128-gcm';
  var versionSel = document.getElementById('node-form-version');
  versionSel.value = editingNode ? String(editingNode.version || 5) : '5';
  // 加密算法与 Snell 版本都不允许在编辑时改：换算法必须连带换凭据，
  // 而旧凭据早就分发到客户端了，改了会表现为「节点突然连不上」且查不出原因。
  methodSel.disabled = !!editingNode;
  versionSel.disabled = !!editingNode;
  setFieldNote(methodSel, editingNode ? '加密算法（不可修改，换算法请删除后重建）' : '加密算法');
  setFieldNote(versionSel, editingNode ? 'Snell 版本（不可修改）' : 'Snell 版本');
  document.getElementById('node-form-psk').value = '';
  document.getElementById('node-form-error').classList.add('hidden');
  // 访问控制在独立抽屉读取和保存。编辑基本信息绝不提交访问控制字段。
  var btn = document.getElementById('node-form-save');
  btn.disabled = false; btn.textContent = editingNode ? '保存修改' : '添加节点';
  updateNodeFormFields();
  openDrawer('node-editor-drawer');
}

function nodeRequest(path, method, body) {
  return fetch(path, {
    method: method,
    cache: 'no-store',
    credentials: 'same-origin',
    headers: body ? { 'Content-Type': 'application/json' } : undefined,
    body: body ? JSON.stringify(body) : undefined
  }).then(function (r) {
    if (r.status === 401) { location.replace('/login'); throw new Error('未登录'); }
    return r.json().then(function (d) { if (!r.ok) throw new Error(d.error || ('请求失败 ' + r.status)); return d; });
  });
}

// setFieldNote 改字段上方那行小标题的文案。
//
// 编辑模式下有几个字段被锁死（加密算法、Snell 版本），光靠 disabled 用户只会
// 觉得「点了没反应」，得直接说明为什么。
function setFieldNote(el, text) {
  if (!el || !el.closest) return;
  var label = el.closest('label');
  var note = label ? label.querySelector('small') : null;
  if (note) note.textContent = text;
}

function saveNodeConfig() {
  var port = Number(document.getElementById('node-form-port').value);
  if (!(port >= 1 && port <= 65535)) { showNodeFormError('端口必须在 1–65535'); return; }
  var body, path, method;
  if (editingNode) {
    body = { port: port };
    var protocol = editingNode.protocol || '';
    if (['vless', 'trojan', 'anytls'].indexOf(protocol) >= 0) body.sni = document.getElementById('node-form-sni').value.trim();
    // 刻意不提交 method：加密算法不允许改（见 openNodeEditor 的说明）。
    if (protocol === 'snell') body.psk = document.getElementById('node-form-psk').value.trim();
    path = '/api/nodes/' + editingNode.id; method = 'PUT';
  } else {
    body = {
      type: document.getElementById('node-form-type').value,
      name: document.getElementById('node-form-name').value.trim(),
      port: port,
      sni: document.getElementById('node-form-sni').value.trim(),
      method: document.getElementById('node-form-method').value,
      version: Number(document.getElementById('node-form-version').value)
    };
    path = '/api/nodes'; method = 'POST';
  }
  var dns = document.getElementById('node-form-dns').value;
  if (dns === 'custom') {
    dns = document.getElementById('node-form-dns-url').value.trim();
    try {
      if (!/^https:\/\/[^/\s\\?#]+/i.test(dns) || /[\s\\]/.test(dns)) throw new Error();
      new URL(dns); // The server validates the full DoH endpoint contract.
    } catch (_) {
      showNodeFormError('请输入有效的 HTTPS DoH 地址，或选择继承默认 DNS');
      return;
    }
  } else if (dns === 'plain') {
    dns = document.getElementById('node-form-dns-ip').value.trim();
    // The server is authoritative on whether the address is public.
    if (!isNodeDNSIP(dns)) {
      showNodeFormError('请输入一个公网 IPv4 或 IPv6 地址，不带协议、方括号或端口，或选择继承默认 DNS');
      return;
    }
  }
  // Omit unchanged DNS, but send an explicit empty string to clear an override.
  if (dns !== (editingNode && editingNode.node_dns || '')) body.node_dns = dns;
  document.getElementById('node-form-error').classList.add('hidden');
  var session = nodeEditorSession;
  var btn = document.getElementById('node-form-save');
  if (!session || btn.disabled) return;
  var updating = !!editingNode;
  btn.disabled = true; btn.textContent = '处理中…';
  nodeRequest(path, method, body).then(function (d) {
    if (nodeEditorSession === session) {
      closeDrawer('node-editor-drawer');
      toast(d.warning || (updating ? '节点已更新' : '节点已添加'));
    }
    return refreshAfterNodeMutation();
  }).catch(function (e) {
    if (nodeEditorSession === session && e.message !== '未登录') showNodeFormError(e.message);
  }).finally(function () {
    if (nodeEditorSession !== session) return;
    btn.disabled = false; btn.textContent = updating ? '保存修改' : '添加节点';
  });
}

function showNodeFormError(message) {
  var el = document.getElementById('node-form-error');
  el.textContent = message; el.classList.remove('hidden');
}

/* ---------- 节点访问域名（来自 sing-box 连接表采样） ---------- */
// 数据说明：只统计存活超过采样间隔（约 2 秒）的连接，因此列表里的流量
// 是估算值。接口额外给出「未归类」的量，界面把它单独列一行，让偏差可见。
var domainsCache = {};
var domainsRequest = 0;

// 域名是「按天」查的：日历选到哪天就查哪天，缓存键也要带上日期，
// 否则切日期时会把上一天的列表又画一遍。
function loadNodeDomains(force) {
  if (state.nodeId == null) return;
  var id = String(state.nodeId);
  var day = selectedNodeDay(id);
  if (!day) return;
  var title = document.getElementById('node-domains-title');
  if (title) title.textContent = (day === statisticalDay() ? '今日访问域名' : day + ' 访问域名');
  if(id.startsWith('f:')) {
    ++domainsRequest;
    setText('domain-source','数据来源：nftables · 仅统计流量');
    setText('node-domains-meta','');
    setText('node-domains-table','端口转发不采集访问域名。加密隧道内的域名请在落地节点查看。');
    return;
  }
  setText('domain-source','数据来源：sing-box · 仅显示已识别的访问域名');
  var key = id + '@' + day;
  var cached = domainsCache[key];
  if (!force && cached && Date.now() - cached.fetchedAt < 30000) { drawNodeDomains(); return; }
  var request = ++domainsRequest;
  if (cached) {
    drawNodeDomains();
  } else {
    setText('node-domains-meta', '');
    var host0 = document.getElementById('node-domains-table');
    if (host0) host0.innerHTML = '<div class="empty">正在加载…</div>';
  }
  api('/api/node-domains', { id: id, day: day, limit: 100 }, !!force).then(function (d) {
    if (!isCurrent()) return;
    if (Object.keys(domainsCache).length >= 32) domainsCache = {};
    domainsCache[key] = { data: d, fetchedAt: Date.now() };
    if (isCurrent()) drawNodeDomains();
  }).catch(function (e) { if (isCurrent() && e.message !== '未登录') toast(e.message); });

  function isCurrent() {
    return activeView === 'node' && String(state.nodeId) === id &&
      selectedNodeDay(id) === day && request === domainsRequest;
  }
}

function drawNodeDomains() {
  if (state.nodeId == null) return;
  var id = String(state.nodeId);
  var day = selectedNodeDay(id);
  if (!day) return;
  var host = document.getElementById('node-domains-table');
  var meta = document.getElementById('node-domains-meta');
  if (!host) return;
  var entry = domainsCache[id + '@' + day];
  if (!entry) return;
  var d = entry.data || {}, rows = d.domains || [], total = d.total || 0;
  if (meta) {
    meta.textContent = total > 0
      ? '合计 ' + fmtBytes(total) + (d.unclassified > 0 ? ' · 未归类 ' + fmtBytes(d.unclassified) : '')
      : '暂无流量';
  }
  if (!rows.length) {
    host.innerHTML = '<div class="empty">' + (total > 0
      ? '该日有流量，但尚未采到域名明细——只统计存活超过约 2 秒的连接。'
      : '该日没有流量记录。') + '</div>';
    return;
  }
  var body = rows.map(function (r, i) {
    return '<tr>' +
      '<td class="dom-rank">' + (i + 1) + '</td>' +
      '<td class="dom-name" title="' + esc(r.domain) + '">' + esc(r.domain) + '</td>' +
      '<td class="dom-num">' + fmtBytes(r.total) + '</td>' +
      '<td class="dom-num">' + (r.hits || 0) + '</td>' +
      '</tr>';
  }).join('');
  var foot = '';
  if (d.unclassified > 0) {
    foot = '<tr class="dom-rest"><td></td><td>未归类（短连接）</td>' +
      '<td class="dom-num">' + fmtBytes(d.unclassified) + '</td><td></td></tr>';
  }
  host.innerHTML = '<table class="dom-table"><thead><tr>' +
    '<th>#</th><th>域名</th><th>流量</th><th>次数</th>' +
    '</tr></thead><tbody>' + body + foot + '</tbody></table>';
}

function deleteNodeConfig(id) {
  var n = findManageNode(id);
  if (!n) return;
  typedConfirm({
    title: '删除节点',
    body: '<p>即将删除节点「' + esc(n.name) + '」。</p>' +
      '<p class="muted">' + deleteHistoryNote + '</p>'
  }).then(function (ok) {
    if (!ok) return;
    return nodeRequest('/api/nodes/' + id, 'DELETE').then(function (d) {
      toast(d.warning || (d.history_cleared ? '节点已删除；每日与采样历史已按要求清理，累计流量保留' : '节点已删除；流量历史与累计均已保留'));
      return refreshAfterNodeMutation();
    }).catch(function (e) { if (e.message !== '未登录') toast(e.message); });
  });
}

var nodeLinksSession = null;

// copyText 在 http 明文环境（navigator.clipboard 不可用）下退回到
// execCommand；两条路都失败时让用户手动长按复制。
function copyText(text) {
  if (navigator.clipboard && window.isSecureContext) {
    return navigator.clipboard.writeText(text);
  }
  return new Promise(function (resolve, reject) {
    var ta = document.createElement('textarea');
    ta.value = text;
    ta.style.position = 'fixed';
    ta.style.opacity = '0';
    document.body.appendChild(ta);
    ta.focus();
    ta.select();
    var ok = false;
    try { ok = document.execCommand('copy'); } catch (e) { ok = false; }
    document.body.removeChild(ta);
    if (ok) resolve(); else reject(new Error('复制失败，请长按文本手动复制'));
  });
}

// 仅按点击通过本地 Blob 下载；文件名固定，凭据永不进入网址。
function downloadNodeConfig(config, ipv6) {
  var a = document.createElement('a');
  if (!('download' in a) || !URL.createObjectURL || !URL.revokeObjectURL) throw new Error('下载不可用');
  var url = URL.createObjectURL(new Blob([JSON.stringify(config, null, 2) + '\n'], { type: 'application/json;charset=utf-8' }));
  try {
    a.href = url;
    a.download = ipv6 ? 'sbx-node-ipv6.json' : 'sbx-node.json';
    a.hidden = true;
    document.body.appendChild(a);
    a.click();
  } finally {
    a.remove();
    // 给浏览器留出启动下载的时间，即使抽屉已关闭。
    setTimeout(function () { URL.revokeObjectURL(url); }, 1000);
  }
}

function showNodeLinks(id) {
  var n = findManageNode(id);
  document.getElementById('node-links-title').textContent = n ? n.name : '节点分享';
  var session = nodeLinksSession = { items: [] };
  var host = document.getElementById('node-links-list');
  host.innerHTML = '<div class="empty">正在加载分享链接…</div>';
  openDrawer('node-links-drawer');
  nodeRequest('/api/nodes/' + id + '/links', 'GET').then(function (d) {
    if (nodeLinksSession !== session) return;
    var items = session.items;
    var configs = d.sing_box || {};
    if (d.ipv4) items.push({ label: 'IPv4 / 域名', text: d.ipv4, config: configs.ipv4 });
    if (d.ipv6) items.push({ label: 'IPv6', text: d.ipv6, config: configs.ipv6, ipv6: true });
    (d.surge || []).forEach(function (line, i) {
      items.push({ label: 'Surge [Proxy]' + (i ? ' IPv6' : ''), text: line });
    });
    var hasConfig = items.some(function (it) { return it.config; });
    var insecure = items.some(function (it) {
      var outbound = it.config && it.config.outbounds[0];
      return outbound && outbound.tls && outbound.tls.insecure;
    });
    var hint = items.length ? '<p class="node-secret-note">' + (hasConfig
      ? 'JSON 仅含所选地址的一个 sing-box 出站；请合并到客户端的 outbounds，不是订阅。'
      : d.surge && d.surge.length ? '不提供 Snell 的 sing-box JSON；可复制链接或 Surge 配置。'
        : '没有可用的 sing-box JSON，请检查分享地址及节点配置。') +
      '分享内容含节点凭据，请妥善保管。' +
      (insecure ? '此自签名 TLS 配置不验证服务器证书，请在客户端设置证书信任后再启用验证。' : '') + '</p>' : '';
    host.innerHTML = hint + items.map(function (it, i) {
      var label = esc(it.label);
      var download = it.config ? '<button type="button" class="mini-btn" data-download-config="' + i + '" aria-label="下载 sing-box JSON：' + label + '">下载 JSON</button>' : '';
      return '<div class="link-field"><div class="link-field-head"><small>' + label + '</small>' +
        '<div class="link-actions"><button type="button" class="mini-btn" data-copy-link="' + i + '" aria-label="复制：' + label + '">复制</button>' +
        download + '</div></div><pre>' + esc(it.text) + '</pre></div>';
    }).join('') || '<div class="empty">没有可用的分享链接</div>';
  }).catch(function (e) {
    if (nodeLinksSession === session && e.message !== '未登录') host.innerHTML = '<div class="err">' + esc(e.message) + '</div>';
  });
}

function bindNodeManageUI() {
  document.getElementById('node-create-open').addEventListener('click', function () { openNodeEditor(null); });
  document.getElementById('node-form-type').addEventListener('change', updateNodeFormFields);
  document.getElementById('node-form-dns').addEventListener('change', updateNodeDNSField);
  document.getElementById('node-form-save').addEventListener('click', saveNodeConfig);
  document.getElementById('node-form-cancel').addEventListener('click', function () { closeDrawer('node-editor-drawer'); });
  document.getElementById('node-editor-close').addEventListener('click', function () { closeDrawer('node-editor-drawer'); });
  document.getElementById('node-links-close').addEventListener('click', function () { closeDrawer('node-links-drawer'); });
  document.getElementById('node-links-done').addEventListener('click', function () { closeDrawer('node-links-drawer'); });
  var linksList = document.getElementById('node-links-list');
  linksList.addEventListener('click', function (e) {
    var btn = e.target.closest('[data-copy-link], [data-download-config]');
    var session = nodeLinksSession;
    if (!session || !btn || !linksList.contains(btn)) return;
    var index = btn.getAttribute('data-download-config');
    var download = index !== null;
    var item = session.items[Number(download ? index : btn.getAttribute('data-copy-link'))];
    if (!item) return;
    if (download) {
      if (!item.config) return;
      try { downloadNodeConfig(item.config, item.ipv6); } catch (err) { toast('无法下载 JSON，请复制链接'); }
      return;
    }
    copyText(item.text).then(function () {
      if (nodeLinksSession === session) toast('已复制到剪贴板');
    }).catch(function (err) {
      if (nodeLinksSession === session) toast(err.message || '复制失败');
    });
  });
  window.addEventListener('pagehide', function () {
    if (nodeLinksSession) closeDrawer('node-links-drawer');
  });
  document.getElementById('node-manage-list').addEventListener('click', function (e) {
    var el = e.target.closest('[data-node-access]'); if (el) { AccessUI.open(el.getAttribute('data-node-access'), el); return; }
    el = e.target.closest('[data-node-edit]'); if (el) { openNodeEditor(el.getAttribute('data-node-edit')); return; }
    el = e.target.closest('[data-node-delete]'); if (el) deleteNodeConfig(el.getAttribute('data-node-delete'));
  });
  document.getElementById('node-manage-list').addEventListener('change', function (e) {
    var box = e.target.closest('[data-node-pick]');
    if (!box) return;
    var id = box.getAttribute('data-node-pick');
    if (box.checked) manageSelected[id] = true; else delete manageSelected[id];
    var card = box.closest ? box.closest('.manage-node') : null;
    if (card) card.classList.toggle('picked', box.checked);
    updateBatchDeleteButton();
  });
  document.getElementById('node-batch-manage').addEventListener('click', function () {
    setManageSelectMode(!manageSelectMode);
  });
  document.getElementById('node-batch-delete').addEventListener('click', function () {
    var ids = Object.keys(manageSelected);
    if (!ids.length) return;
    if (ids.length > 50) { toast('一次最多删除 50 个节点，请分批操作'); return; }
    var names = ids.map(function (id) {
      var n = findManageNode(id);
      return n ? n.name : '节点 #' + id;
    });
    typedConfirm({
      title: '删除 ' + ids.length + ' 个节点',
      body: '<p>即将删除以下节点：</p>' + typedConfirmList(names, 6) +
        '<p class="muted">' + batchDeleteHistoryNote + '</p>'
    }).then(function (ok) {
      if (!ok) return;
      var btn = document.getElementById('node-batch-delete');
      btn.disabled = true;
      return nodeRequest('/api/nodes/delete-batch', 'POST', { ids: ids, clear_history: false }).then(function (d) {
        toast(d.warning || ('已删除 ' + ids.length + ' 个节点；流量历史与累计均已保留'));
        setManageSelectMode(false);
        return refreshAfterNodeMutation();
      }).catch(function (e) {
        if (e.message !== '未登录') toast(e.message);
      }).finally(function () { btn.disabled = false; });
    });
  });
  document.getElementById('node-batch-open').addEventListener('click', function () {
    document.getElementById('node-batch-prefix').value = '';
    document.getElementById('node-batch-count').value = 3;
    document.getElementById('node-batch-port').value = '';
    document.getElementById('node-batch-method').value = '2022-blake3-aes-128-gcm';
    document.getElementById('node-batch-version').value = '5';
    updateBatchTypeFields();
    openDrawer('node-batch-drawer');
  });
  document.getElementById('node-batch-type').addEventListener('change', updateBatchTypeFields);
  document.getElementById('node-batch-close').addEventListener('click', function () { closeDrawer('node-batch-drawer'); });
  document.getElementById('node-batch-cancel').addEventListener('click', function () { closeDrawer('node-batch-drawer'); });
  document.getElementById('node-batch-save').addEventListener('click', saveNodeBatch);
}

function updateBatchTypeFields() {
  var type = document.getElementById('node-batch-type').value;
  var ss = document.querySelectorAll('.node-batch-ss');
  for (var i = 0; i < ss.length; i++) ss[i].classList.toggle('hidden', type !== 'shadowsocks');
  var snell = document.querySelectorAll('.node-batch-snell');
  for (var j = 0; j < snell.length; j++) snell[j].classList.toggle('hidden', type !== 'snell');
}

function saveNodeBatch() {
  var type = document.getElementById('node-batch-type').value;
  var prefix = document.getElementById('node-batch-prefix').value.trim();
  var count = Number(document.getElementById('node-batch-count').value);
  var portRaw = document.getElementById('node-batch-port').value.trim();
  var body = { type: type, name_prefix: prefix, count: count };
  if (type === 'shadowsocks') {
    body.method = document.getElementById('node-batch-method').value;
  } else if (type === 'snell') {
    body.version = Number(document.getElementById('node-batch-version').value);
  }
  if (portRaw !== '') {
    if (!/^\d+$/.test(portRaw)) { toast('起始端口必须是数字'); return; }
    body.port_start = Number(portRaw);
  }
  var btn = document.getElementById('node-batch-save');
  btn.disabled = true;
  nodeRequest('/api/nodes/batch', 'POST', body).then(function (d) {
    closeDrawer('node-batch-drawer');
    toast('已创建 ' + d.count + ' 个节点');
    loadManageNodes();
    if (d.warning) toast(d.warning);
  }).catch(function (e) {
    if (e.message !== '未登录') toast(e.message);
  }).finally(function () { btn.disabled = false; });
}

/* ---------- 事件 ---------- */
document.getElementById('node-select').addEventListener('change', function (e) {
  state.nodeId = e.target.value || null;
  loadNodeDaily();
});

/* ---------- 底部导航 ---------- */
(function initNav() {
  var valid = { home: 1, daily: 1, node: 1, manage: 1, forwarding: 1 }, positions = { home: 0, daily: 0, node: 0, manage: 0, forwarding: 0 };
  var current = (location.hash || '#home').slice(1); if (!valid[current]) current = 'home';
  function show(name, push) {
    if (!valid[name]) name = 'home';
    if (name !== 'manage' && nodeLinksSession) closeDrawer('node-links-drawer');
    positions[current] = window.scrollY || 0; current = name; activeView = name;
    document.querySelectorAll('.view').forEach(function (v) { v.classList.toggle('on', v.id === 'view-' + name); });
    document.querySelectorAll('.tab[data-view]').forEach(function (b) { b.classList.toggle('on', b.dataset.view === name);
      if (b.dataset.view === name) b.setAttribute('aria-current', 'page');
      else b.removeAttribute('aria-current'); });
    setText('screen-title', {home:'总览', daily:'每日流量', node:'节点详情', manage:'节点配置', forwarding:'端口转发'}[name]);
    if (push && location.hash !== '#' + name) history.pushState(null, '', '#' + name);
    requestAnimationFrame(function () { window.scrollTo(0, positions[name] || 0); });
    if (name === 'home') {
      if (state.summary) renderNodeCards(state.summary);
      if (state.live) renderLive(state.live);
      loadSummary();
      loadLive();
    }
    if (name === 'daily') loadDaily();
    if (name === 'node') refreshNodeView(false);
    if (name === 'manage') {
      loadManageNodes();
    }
    if (name === 'forwarding') forwardLoad();
  }
  document.querySelectorAll('.tab[data-view]').forEach(function (b) {
    b.addEventListener('click', function () { show(b.dataset.view, true); });
  });
  document.getElementById('view-home').addEventListener('click', function (e) {
    if (!e.target.closest('[data-quick-create]')) return;
    show('manage', true);
    document.getElementById('node-create-open').click();
  });
  window.addEventListener('popstate', function () { show((location.hash || '#home').slice(1), false); });
  show(current, false);
})();

document.getElementById('logout-button').addEventListener('click', function () {
  fetch('/api/logout', { method: 'POST', cache: 'no-store', credentials: 'same-origin' })
    .then(function (r) {
      if (r.status === 401) { location.replace('/login'); return; }
      if (!r.ok) throw new Error('登出失败 ' + r.status);
      location.replace('/login');
    })
    .catch(function (e) { toast(e.message); });
});

/* ---------- 启动与轮询 ---------- */
// 定时刷新复用整条渲染链，主动刷新立即取新数据，旧请求不能覆盖新结果。
function loadPanel(loader, path, render, poll) {
  if (poll && loader.pending) return loader.pending;
  var request = api(path, null, true).then(function (data) {
    if (loader.pending !== request) return false;
    render(data);
    return true;
  }).catch(function (e) {
    if (loader.pending !== request) return false;
    if (loader === loadSummary && e.message !== '未登录') toast(e.message);
  }).finally(function () {
    if (loader.pending === request) loader.pending = null;
  });
  loader.pending = request;
  return request;
}
function loadSummary(poll) { return loadPanel(loadSummary, '/api/summary', renderSummary, poll); }
function loadLive(poll) { return loadPanel(loadLive, '/api/live', renderLive, poll); }
function refreshNodeView(force) {
  const req=++rulesRequest;
  api('/api/port-forwards',{view:'selector'},true).then(data=>{
    if(req!==rulesRequest)return;
    detailRules=data.rules||[];
    if(state.summary && activeView==='node')renderNodeSelect(state.summary);
  }).catch(()=>{if(req===rulesRequest && activeView==='node')toast('转发列表暂不可用');});
  if (force && loadSummary.pending) return loadSummary.pending;
  return loadSummary().then(function (current) {
    if (current !== false && activeView === 'node') return loadNodeDaily(force);
  });
}

// 滚动期间跳过轮询的 DOM 写入：一次 2s/8s 刷新正好落在滑动中途，就是肉眼可见的
// 那一下「抽帧」。滚动停下 180ms 后立刻补最后一次，数据不会缺。
var scrolling = false, scrollTimer = 0, pendingLive = false, pendingSummary = false;
function markScrolling() {
  scrolling = true;
  clearTimeout(scrollTimer);
  scrollTimer = setTimeout(function () {
    scrolling = false;
    if (activeView !== 'home') return;
    if (pendingLive) { pendingLive = false; loadLive(true); }
    if (pendingSummary) { pendingSummary = false; loadSummary(true); }
  }, 180);
}
window.addEventListener('scroll', markScrolling, { passive: true });

// 首页和节点详情已由初始导航加载概览。
if (activeView === 'daily' || activeView === 'manage') loadSummary();
startEvents();
setInterval(function () {
  if (document.hidden || activeView !== 'home') return;
  if (scrolling) { pendingLive = true; return; }
  loadLive(true);
}, 2000);
setInterval(function () {
  if (document.hidden || activeView !== 'home') return;
  if (scrolling) { pendingSummary = true; return; }
  loadSummary(true);
}, 8000);
setInterval(function () {
  if (document.hidden) return;
  if (activeView === 'daily') loadDaily(true);
  else if (activeView === 'node') refreshNodeView(true);
}, 60000);
document.addEventListener('visibilitychange', function () {
  if (document.hidden) return;
  if (activeView === 'home') {
    loadSummary();
    loadLive();
  } else if (activeView === 'node') {
    refreshNodeView(false);
  }
});

/* ==================== 节点策略管理（暂停 / IP Limit / Rate Limit） ==================== */
var policyState = { nodeId: null, summaryNode: null };

/* ---------- SSE 实时在线 IP ---------- */
var ipState = {};           // nodeId -> NodeIPSnapshot
var ipsDrawerSession = null; // 每次打开都有独立的 HTTP fallback

function nodeIPText(nodeId) {
  var s = ipState[String(nodeId)];
  if (!s) return null;
  return s.limited ? (s.granted_count + ' / ' + s.max_ips) : String(s.granted_count);
}

// 局部 patch 单节点在线 IP 数量（不整页/整卡刷新）。
function renderNodeIPCount(nodeId) {
  var txt = nodeIPText(nodeId);
  if (txt == null) return;
  var el = document.querySelector('[data-node-ips="' + String(nodeId) + '"]');
  if (el && el.textContent !== txt) el.textContent = txt;
}

function escIPEntry(e) {
  var v6 = e.ip.indexOf(':') >= 0;
  var proto = '在线 · ' + (e.tcp || 0) + ' TCP · ' + (e.udp || 0) + ' UDP';
  return '<div class="ip-item">' +
    '<div class="ip-line"><span class="ip-addr">' + esc(e.ip) + ' · ' + esc(e.province || '地区未知') + '</span>' +
    '<span class="ip-tag">' + (v6 ? 'IPv6' : 'IPv4') + '</span></div>' +
    '<span class="ip-meta">' + proto + '</span></div>';
}

function escRejectedEntry(e) {
  return '<div class="ip-item rejected">' +
    '<div class="ip-line"><span class="ip-addr">' + esc(e.ip) + ' · ' + esc(e.province || '地区未知') + '</span>' +
    '<span class="ip-tag danger">已拒绝</span></div>' +
    '<span class="ip-meta">原因：在线 IP 已达上限</span></div>';
}

function renderIPList() {
  if (!ipsDrawerSession) return;
  var id = ipsDrawerSession.nodeId;
  var list = document.getElementById('ips-list');
  var s = ipState[id];
  if (!list) return;
  // SSE 快照里内容不变时直接跳过：抽屉内滚动时，重复重建整个列表是最贵的操作。
  var sig = id + '|' + JSON.stringify(s ? (s.ips || []) : null) +
            '|' + JSON.stringify(s ? (s.rejected || []) : null);
  if (list._sig === sig) return;
  list._sig = sig;
  if (!s || ((s.ips || []).length === 0 && (s.rejected || []).length === 0)) {
    list.innerHTML = '<div class="empty">暂无在线 IP</div>';
    return;
  }
  var html = (s.ips || []).map(escIPEntry).join('') + (s.rejected || []).map(escRejectedEntry).join('');
  list.innerHTML = html;
}

function onSnapshot(msg) {
  ipState = {};
  (msg.nodes || []).forEach(function (ns) { ipState[String(ns.node_id)] = ns; });
  // 完整快照也能确认当前节点已经不存在。
  if (ipsDrawerSession) ipsDrawerSession.receivedSSE = true;
  Object.keys(ipState).forEach(renderNodeIPCount);
  renderIPList();
}

function onNodeEvent(ns) {
  var id = String(ns.node_id);
  ipState[id] = ns;
  renderNodeIPCount(id);
  if (ipsDrawerSession && ipsDrawerSession.nodeId === id) {
    ipsDrawerSession.receivedSSE = true;
    renderIPList();
  }
}

function startEvents() {
  // EventSource 原生自动重连；服务重启后重连即收到完整 snapshot。
  var es = new EventSource('/api/events');
  es.addEventListener('snapshot', function (e) { try { onSnapshot(JSON.parse(e.data)); } catch (err) {} });
  es.addEventListener('node', function (e) { try { onNodeEvent(JSON.parse(e.data)); } catch (err) {} });
  es.onerror = function () { /* 断线由 EventSource 自动重连，无需手工处理 */ };
}

function showPolicy(nodeId) {
  var n = (state.summary && state.summary.nodes || []).filter(function (x) { return String(x.id) === String(nodeId); })[0];
  if (!n) return;
  policyState.nodeId = String(nodeId);
  policyState.summaryNode = n;
  document.getElementById('drawer-node-name').textContent = n.name;
  document.getElementById('pol-node-enabled').checked = !n.paused;
  document.getElementById('pol-ip-active').textContent = (n.active_ip_count || 0);
  document.getElementById('pol-ip-enable').checked = !!n.ip_limit_enabled;
  document.getElementById('pol-ip-box').classList.toggle('hidden', !n.ip_limit_enabled);
  document.getElementById('pol-ip-max').value = n.ip_limit_max > 0 ? n.ip_limit_max : '';
  document.getElementById('pol-rate-enable').checked = !!n.rate_limit_enabled;
  document.getElementById('pol-rate-box').classList.toggle('hidden', !n.rate_limit_enabled);
  document.getElementById('pol-rate-mbps').value = n.rate_limit_mbps > 0 ? n.rate_limit_mbps : '';
  hidePolError();
  openDrawer('policy-drawer');
}

function openDrawer(id) {
  document.getElementById('drawer-mask').classList.add('on');
  document.getElementById(id).classList.add('on');
}
function closeDrawer(id) {
  if (id === 'node-editor-drawer') {
    nodeEditorSession = null;
    editingNode = null;
  }
  if (id === 'node-links-drawer') {
    nodeLinksSession = null;
    document.getElementById('node-links-list').textContent = '';
  }
  if (id === 'ips-drawer') ipsDrawerSession = null;
  document.getElementById('drawer-mask').classList.remove('on');
  document.getElementById(id).classList.remove('on');
}
function hidePolError() { document.getElementById('pol-error').classList.add('hidden'); }
function showPolError(msg) {
  var el = document.getElementById('pol-error');
  el.textContent = msg; el.classList.remove('hidden');
}

function savePolicy() {
  var ipOn = document.getElementById('pol-ip-enable').checked;
  var rateOn = document.getElementById('pol-rate-enable').checked;
  var ipMax = document.getElementById('pol-ip-max');
  var rateMbps = document.getElementById('pol-rate-mbps');

  var body = {
    paused: !document.getElementById('pol-node-enabled').checked,
    ip_limit_enabled: ipOn,
    ip_limit_max: ipOn ? ipMax.valueAsNumber : 0,
    rate_limit_enabled: rateOn,
    rate_limit_mbps: rateOn ? rateMbps.valueAsNumber : 0
  };
  if (ipOn && (!Number.isInteger(body.ip_limit_max) || !ipMax.validity.valid)) {
    showPolError('最大 IP 数必须是 1–' + ipMax.max + ' 之间的整数');
    ipMax.focus();
    return;
  }
  if (rateOn && (!Number.isInteger(body.rate_limit_mbps) || !rateMbps.validity.valid)) {
    showPolError('限速值必须是 1–' + rateMbps.max + ' 之间的整数（Mbps）');
    rateMbps.focus();
    return;
  }
  hidePolError();

  var btn = document.getElementById('pol-save');
  btn.disabled = true; btn.textContent = '保存中…';
  fetch('/api/nodes/' + policyState.nodeId + '/policy', {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body)
  }).then(function (r) {
    if (r.status === 401) { location.replace('/login'); throw new Error('未登录'); }
    return r.json().then(function (d) { if (!r.ok) throw new Error(d.error || ('请求失败 ' + r.status)); return d; });
  }).then(function () {
    btn.disabled = false; btn.textContent = '保存修改';
    closeDrawer('policy-drawer');
    toast('已保存'); loadSummary();
  }).catch(function (e) {
    btn.disabled = false; btn.textContent = '保存修改';
    if (e.message !== '未登录') showPolError(e.message);
  });
}

function showActiveIPs(nodeId) {
  var id = nodeId != null ? String(nodeId) : policyState.nodeId;
  if (id == null) return;
  var session = { nodeId: id, receivedSSE: false };
  ipsDrawerSession = session;
  function isCurrent() { return ipsDrawerSession === session && !session.receivedSSE; }
  var name = '';
  var found = (state.summary && state.summary.nodes || []).filter(function (x) { return String(x.id) === id; })[0];
  if (found) name = found.name;
  else if (policyState.summaryNode && String(policyState.summaryNode.id) === id) name = policyState.summaryNode.name;
  document.getElementById('ips-node-name').textContent = name;
  openDrawer('ips-drawer');
  // 先显示缓存，只有本次打开还没收到更新的 SSE 时才应用 HTTP 响应。
  renderIPList();
  fetch('/api/nodes/' + id + '/ip-state')
    .then(function (r) {
      if (!isCurrent()) return null;
      if (r.status === 401) { location.replace('/login'); throw new Error('未登录'); }
      return r.json().then(function (d) { if (!r.ok) throw new Error(d.error || '请求失败'); return d; });
    })
    .then(function (ns) {
      if (!isCurrent() || !ns) return;
      ipState[id] = ns;
      renderIPList();
    })
    .catch(function (e) { if (isCurrent() && e.message !== '未登录') toast(e.message); });
}

/* 事件委托：节点卡片上的在线 IP 条 + 管理按钮（动态渲染） */
document.getElementById('node-cards').addEventListener('click', function (e) {
  var ips = e.target.closest('[data-view-ips]');
  if (ips) { showActiveIPs(ips.getAttribute('data-view-ips')); return; }
  var mg = e.target.closest('[data-manage]');
  if (mg) { showPolicy(mg.getAttribute('data-manage')); return; }
});
document.getElementById('drawer-close').addEventListener('click', function () { closeDrawer('policy-drawer'); });
document.getElementById('drawer-mask').addEventListener('click', function () {
  if (AccessUI.isOpen()) { AccessUI.requestClose(); return; }
  closeDrawer('policy-drawer'); closeDrawer('ips-drawer'); closeDrawer('node-editor-drawer'); closeDrawer('node-links-drawer'); closeDrawer('node-batch-drawer');
});

/* 删除确认框：输入匹配才放行；Enter 提交、Esc / 点遮罩取消。 */
(function bindTypedConfirm() {
  var input = document.getElementById('typed-confirm-input');
  var ok = document.getElementById('typed-confirm-ok');
  input.addEventListener('input', syncTypedConfirm);
  input.addEventListener('compositionend', syncTypedConfirm);
  input.addEventListener('keydown', function (e) {
    if (e.key === 'Enter' && !ok.disabled) { e.preventDefault(); closeTypedConfirm(true); }
  });
  // 移动端软键盘会盖住下半屏：聚焦后把输入框滚到视口中部。
  input.addEventListener('focus', function () {
    setTimeout(function () { input.scrollIntoView({ block: 'center', behavior: 'smooth' }); }, 260);
  });
  ok.addEventListener('click', function () { if (!ok.disabled) closeTypedConfirm(true); });
  document.getElementById('typed-confirm-cancel').addEventListener('click', function () { closeTypedConfirm(false); });
  document.getElementById('typed-confirm-mask').addEventListener('click', function (e) {
    if (e.target === document.getElementById('typed-confirm-mask')) closeTypedConfirm(false);
  });
  document.addEventListener('keydown', function (e) {
    if (e.key === 'Escape' && document.getElementById('typed-confirm').classList.contains('on')) closeTypedConfirm(false);
  });
})();
document.getElementById('pol-cancel').addEventListener('click', function () { closeDrawer('policy-drawer'); });
document.getElementById('pol-save').addEventListener('click', savePolicy);
document.getElementById('ips-close').addEventListener('click', function () { closeDrawer('ips-drawer'); });
document.getElementById('pol-ip-enable').addEventListener('change', function (e) {
  document.getElementById('pol-ip-box').classList.toggle('hidden', !e.target.checked);
});
document.getElementById('pol-rate-enable').addEventListener('change', function (e) {
  document.getElementById('pol-rate-box').classList.toggle('hidden', !e.target.checked);
});
function loadTelegramSettings() { fetch('/api/telegram/config').then(function(r){return r.json()}).then(function(v){ document.getElementById('telegram-token-state').textContent=v.token_configured?'已配置':'未配置'; document.getElementById('telegram-admin-ids').value=(v.allowed_ids||[]).join(','); }).catch(function(e){document.getElementById('telegram-message').textContent=e.message}); }
function bindTelegramSettings() { var save=document.getElementById('telegram-save'), test=document.getElementById('telegram-test'); if (!save || !test) return; loadTelegramSettings(); save.addEventListener('click',function(){ var ids=document.getElementById('telegram-admin-ids').value.split(',').map(function(x){return Number(x.trim())}).filter(function(x){return Number.isSafeInteger(x)&&x>0}); fetch('/api/telegram/config',{method:'PUT',headers:{'Content-Type':'application/json'},body:JSON.stringify({token:document.getElementById('telegram-token').value,allowed_ids:ids})}).then(function(r){return r.json().then(function(v){if(!r.ok)throw Error(v.error||'保存失败');return v})}).then(function(){document.getElementById('telegram-token').value='';document.getElementById('telegram-message').textContent='已保存（Token 不回显）';loadTelegramSettings()}).catch(function(e){document.getElementById('telegram-message').textContent=e.message}); }); document.getElementById('telegram-test').addEventListener('click',function(){ fetch('/api/telegram/test',{method:'POST'}).then(function(r){return r.json().then(function(v){if(!r.ok)throw Error(v.error||'测试失败');return v})}).then(function(){document.getElementById('telegram-message').textContent='连接成功'}).catch(function(e){document.getElementById('telegram-message').textContent=e.message}); }); }
bindTelegramSettings();
(function () {
  const dialog = document.getElementById('bot-dialog');
  document.getElementById('bot-entry').onclick = () => dialog.showModal();
  document.getElementById('bot-close').onclick = () => dialog.close();
  dialog.addEventListener('close', () => {
    document.getElementById('telegram-token').value = '';
    document.getElementById('telegram-message').textContent = '';
  });
})();
bindNodeManageUI();

AccessUI.bind();
bindCalendar();

/* ---------- 端口转发 ---------- */

function forwardingAddress(host) {
  if (host && host !== '0.0.0.0' && host !== '::') return host;
  const v6 = host === '::';
  const ip = location.hostname.replace(/^\[|\]$/g,'');
  if (v6 && ip.includes(':') && !/^(::1?$|f[cd]|fe[89ab])/i.test(ip)) return ip;
  if (!v6 && /^\d+\.\d+\.\d+\.\d+$/.test(ip) && !/^(0|127|10|192\.168|169\.254|172\.(1[6-9]|2\d|3[01])|100\.(6[4-9]|[7-9]\d|1[01]\d|12[0-7]))\./.test(ip)) return ip;
  return (v6 ? forwarding.ip6 : forwarding.ip4) || (v6 ? '所有 IPv6 地址' : '所有 IPv4 地址');
}
function forwardField(k){return document.getElementById('forward-'+k);}
function forwardTitle(r){return r.name || '端口 '+r.listen_port;}
const dailySource=document.getElementById('daily-source');
let dailyListRequest = 0;
dailySource.onchange=()=>{
  const request = ++dailyListRequest;
  trend.source = null;
  setText('daily-table','正在加载…');
  if(dailySource.value==='all') api('/api/port-forwards').then(v=>{
    if(request!==dailyListRequest || dailySource.value!=='all')return;
    dailySource.length=2;
    for(const r of v.rules||[])dailySource.add(new Option('转发 · '+forwardTitle(r),String(r.id)));
  }).catch(()=>toast('无法加载转发列表'));
  loadDaily();
};
async function forwardLoad(){
  const seq=++forwarding.seq;forwarding.loading=true;
  try{
    const v=await api('/api/port-forwards',null,true);
    if(seq!==forwarding.seq)return;
    Object.assign(forwarding,{ip4:v.public_ipv4,ip6:v.public_ipv6,rows:v.rules||v.port_forwards||[],provinces:v.provinces||[]});
    const count36=document.getElementById('count36');if(count36)count36.textContent=`${forwarding.rows.length} 条规则 · ${forwarding.rows.filter(x=>x.enabled!==false).length} 条启用`;
    const box=forwardField('list');
    const active=box.contains(document.activeElement)?document.activeElement:null;
    const focusID=active?.closest('article')?.dataset.forwardId;
    const focusSelector=active&&['summary','.refresh-dns','.forward-toggle','.forward-edit','.forward-delete'].find(x=>active.matches(x));
    const expanded=new Set(Array.from(box.querySelectorAll('details[open]'),d=>d.closest('article').dataset.forwardId));
    if(!forwarding.rows.length){box.innerHTML=v.syncing?'转发规则同步中…':v.applied===false?'转发规则同步失败，内核状态待核对':'<div class="empty-state">暂无转发规则<br><small>添加一条规则开始转发</small></div>';return;}
    box.innerHTML=forwarding.rows.map(r=>{
      const id=r.id,s=v.stats?.[id],ips=v.online && (v.online[id]||[]),on=r.enabled!==false,p=r.policy||{};
      const status=r.policy_invalid?'策略损坏 · 已隔离':v.syncing?'同步中':v.applied===false?'同步失败':!on?'已停用':r.dns_status==='unresolved'?'解析失败 · 重试中':r.dns_status==='stale'?'暂用上次 IP':'已启用';
      const stats=s?['today','yesterday','total'].map((key,i)=>{
        const d=s[key];return `<span>${['今日','昨日','累计'][i]}<b>${d?fmtBytes(d.up+d.down):'—'}</b></span>`;
      }).join(''):'';
      const limits=[p.max_ips && `最多 ${p.max_ips} IP`,p.up_mbps && `↑ ${p.up_mbps} Mbps`,p.down_mbps && `↓ ${p.down_mbps} Mbps`,{allowlist:'允许名单',denylist:'禁止名单'}[p.mode],p.provinces?.length && '省份限制'].filter(Boolean).join(' · ');
      const addr=(host,port)=>`<span>${esc(host)}</span><b>${esc(port)}</b>`;
      return `<article class="forward-row slim" data-forward-id="${esc(id)}">
        <header><strong>${esc(forwardTitle(r))}</strong><small>${esc((r.protocol||'tcp').toUpperCase())}</small><label aria-label="${status}"><input type="checkbox" class="sw-input forward-toggle" ${r.policy_invalid||v.syncing?'disabled':''} ${on?'checked':''}><span class="sw"></span></label></header>
        <div class="path36"><div><em>监听</em>${addr(forwardingAddress(r.listen_host),r.listen_port)}</div><div><em>目标</em>${addr(r.target_host,r.target_port)}</div></div>
        ${s?`<div class="vol36"><span>↑ 上传 <b>${fmtRate(s.rate_up)}</b></span><span>↓ 下载 <b>${fmtRate(s.rate_down)}</b></span></div>`:''}
        <footer><button class="fold36" aria-expanded="${expanded.has(String(id))}">${ips?`在线 IP ${ips.length} · ${ips.reduce((n,x)=>n+x.tcp+x.udp,0)} 连接`:'查看详情'} <i></i></button><button class="forward-edit">编辑</button></footer>
        <details ${expanded.has(String(id))?'open':''}><summary hidden></summary>
        ${on&&!r.policy_invalid&&r.target_host&&!r.target_host.includes(':')&&!/^[0-9.]+$/.test(r.target_host)?`<div class="forward-dns"><span>当前解析 IP</span><b>${esc(r.resolved_ip||'暂不可用')}${r.dns_status==='stale'?'（缓存）':''}</b><button class="refresh-dns" type="button" aria-label="刷新解析" ${v.syncing?'disabled':''}>↻</button></div>`:''}
        ${limits?`<p>${esc(limits)}</p>`:''}${s?`<div class="forward-stats">${stats}</div>`:'<p>暂无流量统计</p>'}
        ${ips?ips.map(x=>`<div class="forward-peer">${esc(x.ip)} ${esc(x.province)}<small>TCP ${x.tcp} · UDP ${x.udp}</small></div>`).join('')||'<p>暂无连接</p>':v.syncing?'同步中':'在线数据不可用'}<button class="forward-delete">删除规则</button></details></article>`;
    }).join('');
    if(focusID&&focusSelector){
      const row=Array.from(box.querySelectorAll('article')).find(el=>el.dataset.forwardId===focusID);
      row?.querySelector(focusSelector)?.focus({preventScroll:true});
    }
  }catch(e){if(seq===forwarding.seq)forwardField('list').textContent='加载失败：'+e.message;}
  finally{if(seq===forwarding.seq)forwarding.loading=false;}
}
setInterval(()=>{if(activeView==='forwarding'&&!document.hidden&&!forwardField('modal-mask').classList.contains('show')&&!typedConfirmResolve&&!forwarding.writing&&!forwarding.loading)forwardLoad();},5000);
function forwardOpen(r) {
  const form = document.getElementById('forward-form');
  form.reset();
  form.querySelector('[role=alert]').textContent = '';
  const p=r?.policy||{};
  if(r?.policy_invalid)form.querySelector('[role=alert]').textContent='旧策略损坏，规则已隔离。请重新配置访问控制，确认后再启用。';
  for(const [key,value] of Object.entries({name:r?.name,mode:p.mode||'all',max:p.max_ips,cidrs:(p.cidrs||[]).join('\n'),up:p.up_mbps,down:p.down_mbps}))forwardField(key).value=value||'';
  const selected=p.provinces||[];
  forwardField('provinces').innerHTML=Array.from(new Set([...(forwarding.provinces||[]),...selected]),x=>`<label><input type="checkbox" value="${esc(x)}" ${selected.includes(x)?'checked':''}>${esc(x)}</label>`).join('')||'暂无可用省份';
  const allBtn=document.getElementById('forward-province-all'), noneBtn=document.getElementById('forward-province-none');
  if(allBtn) allBtn.onclick=()=>forwardField('provinces').querySelectorAll('input').forEach(x=>x.checked=true);
  if(noneBtn) noneBtn.onclick=()=>forwardField('provinces').querySelectorAll('input').forEach(x=>x.checked=false);
  const target=forwardField('target-host'),family=forwardField('family');
  family.value=r?.listen_host?.includes(':')?'::':'0.0.0.0';
  target.oninput=()=>{
    const name=target.value.trim();
    const show=!!name&&!name.includes(':')&&!/^[0-9.]+$/.test(name);
    forwardField('family-row').hidden=!show;
    forwardField('family-row').style.display=show?'grid':'none';
    family.disabled=!!r?.listen_host&&!['0.0.0.0','::'].includes(r.listen_host);
  };
  target.oninput();
  form.querySelectorAll('details').forEach(d=>d.open=false);
  form.scrollTop=0;
  document.getElementById('forward-id').value = r ? r.id : '';
  for (const key of ['protocol','listen_port','target_host','target_port']) {
    document.getElementById('forward-'+key.replace('_','-')).value = r ? r[key] : key === 'protocol' ? 'tcp+udp' : '';
  }
  document.getElementById('forward-form-title').textContent = r ? '编辑转发规则' : '添加转发规则';
  document.getElementById('forward-modal-mask').classList.add('show');
  document.querySelector('main.wrap').inert=true;
  document.querySelector('.dock').inert=true;
  form.tabIndex=-1; form.focus({preventScroll:true});
}
async function forwardWrite(path, method, body) {
  const res = await fetch('/api/port-forwards'+path, {method, headers:{'Content-Type':'application/json'},body:JSON.stringify(body)});
  if (!res.ok) {
    const reason = await res.json().catch(()=>({}));
    const messages = {400:'请检查目标域名、地址族、端口及系统转发开关',401:'登录已过期，请重新登录',403:'请求来源校验失败',404:'规则或接口不存在，请刷新',409:'端口已占用或与面板、节点、已有转发冲突',500:'转发规则应用失败，请检查 nftables'};
    throw Error((((res.status===400 || reason.error_code) && reason.error) || messages[res.status] || reason.error || '请求失败')+'（HTTP '+res.status+'）');
  }
  if(path.endsWith('/refresh-dns'))return res.json();
}
function bindForwarding() {
  const form=document.getElementById('forward-form'); if(!form)return;
  const close=()=>{
    document.getElementById('forward-modal-mask').classList.remove('show');
    document.querySelector('main.wrap').inert=false;
    document.querySelector('.dock').inert=false;
    document.getElementById('forward-create-open').focus({preventScroll:true});
  };
  form.addEventListener('keydown',e=>{if(e.key==='Escape')close();});
  form.addEventListener('invalid',e=>{const section=e.target.closest('details');if(section)section.open=true;},true);
  const error=document.createElement('div');error.setAttribute('role','alert');
  form.querySelector('.typed-confirm-actions').before(error);
  document.getElementById('forward-create-open').onclick=()=>forwardOpen();
  document.getElementById('forward-cancel').onclick=close;
  form.onsubmit=async function(e){
    e.preventDefault();const btn=form.querySelector('[type=submit]');if(btn.disabled)return;
    const read=k=>document.getElementById('forward-'+k).value.trim();
    const id=read('id'), prev=forwarding.rows.find(x=>String(x.id)===id), host=read('target-host');
    const bind=prev && !['0.0.0.0','::'].includes(prev.listen_host) ? prev.listen_host : host.includes(':') ? '::' : /^[0-9.]+$/.test(host) ? '0.0.0.0' : read('family');
    const policy={mode:read('mode'),cidrs:read('cidrs').split(/[\s,，]+/).filter(Boolean),provinces:Array.from(form.querySelectorAll('#forward-provinces input:checked'),x=>x.value),max_ips:Number(read('max')),up_mbps:Number(read('up')),down_mbps:Number(read('down'))};
    const body={name:read('name'),policy,protocol:read('protocol'),listen_host:bind,listen_port:Number(read('listen-port')),target_host:host,target_port:Number(read('target-port'))};
    error.textContent='';btn.disabled=true;
    try {await forwardWrite(id?'/'+id:'',id?'PUT':'POST',body);close();await forwardLoad();toast('规则已保存');}
    catch(ex){error.textContent=ex.message;}finally{btn.disabled=false;}
  };
  document.getElementById('forward-list').onclick=async function(e){
    const row=e.target.closest('[data-forward-id]');if(!row)return;
    if(e.target.closest('.fold36')){const d=row.querySelector('details');d.open=!d.open;e.target.setAttribute('aria-expanded',d.open);return;}
    const id=row.dataset.forwardId,rule=forwarding.rows.find(x=>String(x.id)===id);
    if(forwarding.writing||!rule)return;
    if(e.target.closest('.forward-edit'))return forwardOpen(rule);
    if(!e.target.closest('.refresh-dns,.forward-delete,.forward-toggle'))return;
    forwarding.writing=true;++forwarding.seq;forwarding.loading=false;
    try{
    const refresh=e.target.closest('.refresh-dns');
    if(refresh){
      if(refresh.disabled)return;
      refresh.disabled=true;refresh.textContent='…';
      try{
        const result=await forwardWrite('/'+id+'/refresh-dns','POST',{});
        toast(result.changed?'解析成功，IP 已更新':'解析成功，IP 未变化');
      }
      finally{refresh.disabled=false;refresh.textContent='↻';}
    }else if(e.target.closest('.forward-delete')){
      const phrase='删除规则';
      if(!await typedConfirm({title:phrase,phrase,okText:phrase,body:`<p>${esc(forwardTitle(rule))} · ${esc(rule.listen_port)}</p><p>该规则将被删除。此操作无法撤销。</p>`}))return;
      await forwardWrite('/'+id,'DELETE');
      if(dailySource.value===id)dailySource.value='all';
      toast('规则已删除');
    }
    else if(e.target.closest('.forward-toggle'))await forwardWrite('/'+id+'/toggle','POST',{enabled:e.target.checked});
    else return;
    }catch(ex){toast(ex.message);}
    finally{forwarding.writing=false;}
    await forwardLoad();
  };
}
bindForwarding();
