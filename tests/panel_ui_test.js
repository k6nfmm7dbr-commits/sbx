/* Panel regressions with mocked API, clipboard and download handoff; no server or layout engine. */
'use strict';
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
process.env.TZ = 'UTC';
const { JSDOM } = require('jsdom');
const staticDir = path.join(__dirname, '../internal/webui/static');
const read = name => fs.readFileSync(path.join(staticDir, name), 'utf8');
const tick = () => new Promise(resolve => setImmediate(resolve));
const reply = (data, status = 200) => ({ status, ok: status < 400, json: async () => data });
function deferred() {
  let resolve;
  const promise = new Promise(r => { resolve = r; });
  return { promise, resolve };
}

function panel(view, handler) {
  const dom = new JSDOM(read('index.html'), { url: `http://localhost/#${view}`, runScripts: 'outside-only' });
  const { window } = dom;
  Object.defineProperty(window.document, 'hidden', { value: false });
  const nodes = [{ id: 1, name: '节点甲' }, { id: 2, name: '节点乙' }];
  const requests = [], copies = [], intervals = new Map();
  const summary = { day: '2026-11-20', tz: 'UTC+08:00', nodes, today: { rx: 0, tx: 0 }, total: { rx: 0, tx: 0 } };
  window.Date = class extends Date {
    constructor(...args) { super(...(args.length ? args : ['2026-11-19T16:05:00Z'])); }
    static now() { return Date.parse('2026-11-19T16:05:00Z'); }
  };
  window.requestAnimationFrame = () => 0;
  window.matchMedia = () => ({ matches: true });
  const eventListeners = new Map();
  window.EventSource = class {
    addEventListener(type, listener) { eventListeners.set(type, listener); }
  };
  window.setInterval = (fn, ms) => { intervals.set(ms, fn); };
  window.isSecureContext = true;
  window.navigator.clipboard = { writeText: async text => { copies.push(text); } };
  window.fetch = async (url, opts = {}) => {
    const u = new URL(url, 'http://localhost');
    requests.push({ u, opts });
    const mock = handler(u, opts);
    if (mock) return mock;
    if (u.pathname === '/api/summary') return reply({ ...summary });
    if (u.pathname === '/api/nodes') return reply({ nodes });
    if (u.pathname === '/api/live') return reply({});
    if (u.pathname === '/api/telegram/config') return reply({ token_configured: false, allowed_ids: [] });
    throw Error('Unexpected request: ' + u);
  };
  vm.runInContext(read('access.js'), dom.getInternalVMContext(), { filename: 'access.js' });
  vm.runInContext(read('app.js'), dom.getInternalVMContext(), { filename: 'app.js' });
  const el = id => window.document.getElementById(id);
  return { window, el, requests, copies, intervals, summary,
    sse: (type, data) => eventListeners.get(type)({ data: JSON.stringify(data) }),
    query: sel => window.document.querySelector(sel),
    byPath: pathname => requests.filter(r => r.u.pathname === pathname) };
}

const shareSocks = (server, tag) => ({ outbounds: [{ type: 'socks', tag, server, server_port: 443, version: '5' }] });
const shareFixture = (link, ipv6) => ipv6
  ? { ipv4: link, ipv6, sing_box: { ipv6: shareSocks('2001:db8::1', ipv6) } }
  : { ipv4: link, sing_box: { ipv4: shareSocks('node.example', link) } };

async function shareDrawer() {
  const pending = [];
  const h = panel('manage', u => {
    if (!u.pathname.endsWith('/links')) return;
    const request = deferred();
    pending.push(request);
    return request.promise;
  });
  try {
    await tick();
    await tick();
    await tick();
    await tick();
    await tick();
    const open = id => h.query(`[data-node-links="${id}"]`).dispatchEvent(new h.window.MouseEvent('click', { bubbles: true }));
    const host = h.el('node-links-list');
    open(1); open(2);
    pending[1].resolve(reply(shareFixture('node-b-link', 'node-b-v6')));
    await tick();
    pending[0].resolve(reply(shareFixture('node-a-link')));
    await tick();
    assert.equal(h.el('node-links-title').textContent, '节点乙');
    assert.match(host.textContent, /node-b-link/);
    assert.doesNotMatch(host.textContent, /node-a-link/);
    host.querySelector('[data-copy-link="1"]').click();
    assert.deepEqual(h.copies, ['node-b-v6']);
    const oldDownload = host.querySelector('[data-download-config="1"]');
    assert.ok(oldDownload);
    assert.equal(host.querySelector('[data-download-config="0"]'), null, 'Missing IPv4 config stays unavailable');
    let objectURLs = 0;
    h.window.URL.createObjectURL = () => { objectURLs++; throw Error('Unexpected download'); };
    h.window.URL.revokeObjectURL = () => {};

    open(1); open(2);
    assert.equal(host.querySelector('[data-download-config]'), null);
    oldDownload.click();
    pending[2].resolve(reply({ error: 'stale error' }, 500));
    await tick();
    assert.match(host.textContent, /正在加载/);
    pending[3].resolve(reply({ error: 'current error' }, 500));
    await tick();
    assert.match(host.textContent, /current error/);
    assert.equal(host.querySelector('[data-download-config]'), null);

    open(1);
    h.el('node-links-done').click();
    open(1); // Same node, different drawer session.
    pending[4].resolve(reply(shareFixture('closed link')));
    await tick();
    assert.match(host.textContent, /正在加载/);
    assert.equal(host.querySelector('[data-download-config]'), null);
    h.el('drawer-mask').click();
    pending[5].resolve(reply(shareFixture('also closed')));
    await tick();
    assert.equal(host.textContent, '');

    open(1);
    h.window.history.pushState(null, '', '#home');
    h.window.dispatchEvent(new h.window.PopStateEvent('popstate'));
    pending[6].resolve(reply(shareFixture('left manage view')));
    await tick();
    assert.equal(host.textContent, '');
    h.query('.tab[data-view="manage"]').click();
    await tick();
    open(2);
    pending[7].resolve(reply(shareFixture('pagehide link')));
    await tick();
    const pageDownload = host.querySelector('[data-download-config]');
    h.window.dispatchEvent(new h.window.Event('pagehide'));
    pageDownload.click();
    assert.equal(host.textContent, '');
    assert.equal(objectURLs, 0);
  } finally { h.window.close(); }
}

async function shareDownload() {
  const ipv4 = 'anytls://fake-a@node.example:443#%E6%9D%B1%E4%BA%AC';
  const ipv6 = 'anytls://fake-a@[2001:db8::23]:443#IPv6';
  const surge = 'Node = snell, node.example, 443, psk=surge-only, version=5';
  const config = (server, tag) => ({ outbounds: [{ type: 'anytls', tag, server, server_port: 443,
    password: 'p@ss\n<&>', tls: { enabled: true, server_name: 'sni.example', insecure: true } }] });
  const v4 = config('node.example', '東京'), v6 = config('2001:db8::23', '東京-IPv6');
  const path = '/api/nodes/1/links';
  const h = panel('manage', u => {
    if (u.pathname === path) return reply({ ipv4, ipv6, sing_box: { ipv4: v4, ipv6: v6 },
      private_key: 'not-for-export', panel_token: 'not-for-export-either' });
    if (u.pathname === '/api/nodes/2/links') return reply({ ipv4: 'snell://node.example:443', surge: [surge] });
  });
  const { window } = h;
  try {
    const urls = new Map(), downloads = [], timers = [];
    let nextURL = 0;
    window.URL.createObjectURL = blob => {
      const url = `blob:http://localhost/${++nextURL}`;
      urls.set(url, blob);
      return url;
    };
    window.URL.revokeObjectURL = url => { assert.ok(urls.delete(url)); };
    window.HTMLAnchorElement.prototype.click = function () {
      assert.equal(this.isConnected, true);
      downloads.push({ href: this.href, name: this.download, blob: urls.get(this.href) });
    };
    window.setTimeout = (fn, ms) => { timers.push({ fn, ms }); return timers.length; };

    await tick();
    const pageURL = window.location.href, cookies = window.document.cookie;
    assert.equal(h.byPath(path).length, 0, 'Share stays on demand');
    h.query('[data-node-links="1"]').click();
    await tick();
    const host = h.el('node-links-list');
    const [req] = h.byPath(path);
    assert.equal(h.byPath(path).length, 1);
    assert.equal(req.u.href, 'http://localhost' + path);
    assert.equal(req.opts.method, 'GET');
    assert.equal(req.opts.body, undefined);
    assert.equal(req.opts.cache, 'no-store');
    assert.equal(req.opts.credentials, 'same-origin');
    assert.equal(nextURL, 0, 'No Blob URL until a download click');
    assert.equal(host.querySelectorAll('[data-download-config]').length, 2);
    assert.match(host.querySelector('.node-secret-note').textContent, /outbounds.*不是订阅.*含节点凭据.*不验证服务器证书/);
    assert.doesNotMatch(host.textContent, /not-for-export|p@ss/);
    host.querySelector('[data-copy-link="0"]').click();
    assert.deepEqual(h.copies, [ipv4]);
    assert.equal(nextURL, 0);
    await tick();
    timers.length = 0; // Discard the copy toast timer.

    const requestCount = h.requests.length;
    host.querySelector('[data-download-config="1"]').click();
    host.querySelector('[data-download-config="0"]').click();
    assert.equal(downloads.length, 2, 'Both handoffs happen synchronously with their clicks');
    assert.equal(new Set(downloads.map(d => d.href)).size, 2);
    for (const [i, expected] of [v6, v4].entries()) {
      const { href, name, blob } = downloads[i];
      assert.match(href, /^blob:http:\/\/localhost\/\d+$/);
      assert.equal(name, i === 0 ? 'sbx-node-ipv6.json' : 'sbx-node.json');
      assert.equal(blob.type, 'application/json;charset=utf-8');
      const bytes = await new Promise((resolve, reject) => {
        const reader = new window.FileReader();
        reader.onload = () => resolve(Buffer.from(reader.result));
        reader.onerror = () => reject(reader.error);
        reader.readAsArrayBuffer(blob);
      });
      assert.deepEqual(JSON.parse(bytes.toString('utf8')), expected, 'Only the chosen outbound');
    }
    assert.equal(h.query('a[download]'), null);
    assert.equal(h.requests.length, requestCount);
    assert.equal(window.location.href, pageURL);
    assert.equal(window.document.cookie, cookies);
    assert.equal(window.localStorage.length, 0);
    assert.equal(window.sessionStorage.length, 0);

    h.el('node-links-close').click();
    assert.equal(host.textContent, '');
    assert.equal(urls.size, 2, 'Closing does not race the browser handoff');
    assert.equal(timers.length, 2);
    for (const { fn, ms } of timers.splice(0)) { assert.ok(ms > 0); fn(); }
    assert.equal(urls.size, 0);

    h.query('[data-node-links="1"]').click();
    await tick();
    window.HTMLAnchorElement.prototype.click = () => { throw Error('blocked'); };
    host.querySelector('[data-download-config]').click();
    assert.equal(h.query('a[download]'), null, 'Anchor is removed even on handoff failure');
    assert.match(h.el('toast').textContent, /无法下载 JSON，请复制链接/);
    for (const { fn } of timers.splice(0)) fn();
    assert.equal(urls.size, 0, 'Failed handoff also revokes its Blob URL');
    window.URL.createObjectURL = undefined;
    host.querySelector('[data-download-config]').click();
    assert.equal(nextURL, 3, 'Unsupported browsers do not fall back to URL-encoded secrets');
    assert.equal(h.query('a[download]'), null);
    assert.match(h.el('toast').textContent, /无法下载 JSON，请复制链接/);

    h.query('[data-node-links="2"]').click();
    await tick();
    assert.equal(host.querySelector('[data-download-config]'), null);
    assert.match(host.querySelector('.node-secret-note').textContent, /不提供 Snell/);
    host.querySelector('[data-copy-link="1"]').click();
    assert.deepEqual(h.copies, [ipv4, surge]);
    await tick();
  } finally { h.window.close(); }
}

async function dailyTable() {
  const h = panel('daily', u => u.pathname === '/api/daily' ? reply({days:[{day:'2026-11-20',rx:3,tx:4}]}) : undefined);
  try {
    await tick();
    assert.equal(h.query('#daily-table tbody td').textContent, '2026-11-20');
    assert.equal(h.query('#daily-table tbody b').textContent, '7 B');
  } finally { h.window.close(); }
}

async function statisticalDay() {
  let daily = [{ day: '2026-11-19', rx: 1, tx: 2 }, { day: '2026-11-20', rx: 3, tx: 4 }];
  const h = panel('node', u => {
    if (u.pathname === '/api/daily') return reply({ days: u.searchParams.get('scope') === 'node:2' ? [] : daily });
    if (u.pathname === '/api/node-domains') return reply({ domains: [], total: 0 });
  });
  try {
    await tick();
    const current = () => h.query('.cal-cell.today').dataset.day;
    const selected = () => h.query('.cal-cell.sel').dataset.day;
    const queried = () => h.byPath('/api/node-domains').at(-1).u.searchParams.get('day');
    assert.equal(new h.window.Date().getDate(), 19, 'Run tests with TZ=UTC');
    assert.equal(current(), '2026-11-20');
    assert.equal(selected(), current());
    assert.equal(queried(), current());
    assert.equal(h.el('node-domains-title').textContent, '今日访问域名');
    assert.match(h.query('.ds-date').title, /UTC\+08:00/);

    h.summary.day = '2026-11-21';
    daily = [...daily, { day: '2026-11-21', rx: 5, tx: 6 }];
    h.intervals.get(60000)();
    await tick();
    assert.equal(current(), '2026-11-21');
    assert.equal(selected(), current());
    assert.equal(queried(), current());

    h.query('[data-day="2026-11-19"]').click();
    await tick();
    h.summary.day = '2026-11-22';
    h.intervals.get(60000)();
    await tick();
    assert.equal(current(), '2026-11-22');
    assert.equal(selected(), '2026-11-19');
    assert.equal(queried(), selected());
    assert.equal(h.el('node-domains-title').textContent, '2026-11-19 访问域名');

    const select = h.el('node-select');
    select.value = '2';
    select.dispatchEvent(new h.window.Event('change'));
    await tick();
    assert.equal(selected(), current(), 'Empty node defaults to server day');
    assert.equal(queried(), current());
  } finally { h.window.close(); }
}

async function policyNumbers() {
  const h = panel('home', u => u.pathname.endsWith('/policy') ? reply({}) : undefined);
  try {
    await tick();
    const ipOn = h.el('pol-ip-enable'), rateOn = h.el('pol-rate-enable');
    const ip = h.el('pol-ip-max'), rate = h.el('pol-rate-mbps');
    const requests = () => h.byPath('/api/nodes/1/policy');
    const save = () => h.el('pol-save').click();
    const error = () => h.el('pol-error').textContent;
    h.window.showPolicy('1');
    ipOn.checked = rateOn.checked = true;
    for (const bad of ['', '0', '-1', '1.5', '65536', '1e999']) {
      ip.value = bad; rate.value = '1'; save();
      assert.match(error(), /IP.*65535.*整数/);
      assert.equal(requests().length, 0);
    }
    for (const bad of ['', '0', '-1', '1.5', '100001', '1e999']) {
      ip.value = '1'; rate.value = bad; save();
      assert.match(error(), /限速.*100000.*整数.*Mbps/);
      assert.equal(requests().length, 0);
    }
    ip.value = '65535'; rate.value = '100000'; save();
    await tick();
    assert.deepEqual(JSON.parse(requests()[0].opts.body), { paused: false,
      ip_limit_enabled: true, ip_limit_max: 65535, rate_limit_enabled: true, rate_limit_mbps: 100000 });
    h.window.showPolicy('1');
    ipOn.checked = rateOn.checked = false;
    ip.value = '65536'; rate.value = '100001'; save();
    await tick();
    assert.deepEqual(JSON.parse(requests()[1].opts.body), { paused: false,
      ip_limit_enabled: false, ip_limit_max: 0, rate_limit_enabled: false, rate_limit_mbps: 0 });
  } finally { h.window.close(); }
}

async function nodeOutboundDNS() {
  const preset = 'https://dns.google/dns-query';
  const custom = 'https://resolver.example/doh';
  const warning = '共享代理服务已重启';
  let node = { id: 1, name: '节点甲', protocol: 'socks', port: 1080, node_dns: custom };
  let saveError = '';
  const writes = [];
  const h = panel('manage', (u, opts) => {
    if (u.pathname === '/api/nodes' && !opts.method) return reply({ nodes: [node] });
    if (u.pathname !== '/api/nodes' && u.pathname !== '/api/nodes/1') return;
    const body = JSON.parse(opts.body);
    writes.push([u.pathname, opts.method, body]);
    if (saveError) return reply({ error: saveError }, 400);
    if (opts.method === 'PUT') node = { ...node, ...body };
    return reply({ warning });
  });
  try {
    await tick();
    const mode = h.el('node-form-dns'), url = h.el('node-form-dns-url');
    const hidden = () => h.el('node-form-dns-custom').classList.contains('hidden');
    const select = value => { mode.value = value; mode.dispatchEvent(new h.window.Event('change')); };
    const create = () => h.el('node-create-open').click();
    const edit = () => h.query('[data-node-edit="1"]').click();
    const save = async () => { h.el('node-form-save').click(); await tick(); };
    const lastWrite = () => writes.at(-1);

    edit();
    assert.equal(mode.value, 'custom');
    assert.equal(url.value, custom);
    assert.equal(hidden(), false);
    assert.match(h.el('node-dns-note').textContent, /目标域名.*客户端自己的 DNS.*53 端口/);
    assert.match(h.el('node-save-restart-note').textContent, /重启共享.*其他节点/);
    await save();
    assert.deepEqual(lastWrite(), ['/api/nodes/1', 'PUT', { port: 1080 }]);
    edit();
    select('');
    assert.equal(hidden(), true);
    await save();
    assert.deepEqual(lastWrite(), ['/api/nodes/1', 'PUT', { port: 1080, node_dns: '' }]);
    assert.equal(h.el('toast').textContent, warning);
    edit();
    assert.equal(mode.value, '');
    assert.equal(url.value, '');
    select(preset);
    await save();
    assert.deepEqual(lastWrite(), ['/api/nodes/1', 'PUT', { port: 1080, node_dns: preset }]);
    edit();
    assert.equal(mode.value, preset);
    assert.equal(hidden(), true);

    const ip = h.el('node-form-dns-ip');
    const plainHidden = () => h.el('node-form-dns-plain').classList.contains('hidden');
    assert.equal(plainHidden(), true);
    assert.equal(ip.placeholder, '8.8.8.8 / 1.1.1.1');
    select('plain');
    assert.equal(plainHidden(), false);
    assert.equal(hidden(), true);
    assert.match(h.el('node-dns-plain-note').textContent, /UDP 53.*不加密/);
    for (const literal of ['8.8.8.8', '2606:4700:4700:0000::1111']) {
      ip.value = '  ' + literal + '  ';
      await save();
      assert.deepEqual(lastWrite(), ['/api/nodes/1', 'PUT', { port: 1080, node_dns: literal }]);
      edit();
      assert.equal(mode.value, 'plain');
      assert.equal(plainHidden(), false);
      assert.equal(hidden(), true);
      assert.equal(ip.value, literal);
      assert.equal(url.value, '');
      await save();
      assert.deepEqual(lastWrite(), ['/api/nodes/1', 'PUT', { port: 1080 }]);
      edit();
    }
    select('');
    assert.equal(plainHidden(), true);
    await save();
    assert.deepEqual(lastWrite(), ['/api/nodes/1', 'PUT', { port: 1080, node_dns: '' }]);

    create();
    assert.equal(mode.value, '');
    assert.equal(plainHidden(), true);
    assert.equal(ip.value, '');
    assert.equal(hidden(), true);
    h.el('node-form-name').value = '新节点';
    await save();
    assert.deepEqual(lastWrite().slice(0, 2), ['/api/nodes', 'POST']);
    assert.equal(Object.hasOwn(lastWrite()[2], 'node_dns'), false);

    create();
    h.el('node-form-name').value = '自定义节点';
    select('custom');
    const count = writes.length;
    for (const invalid of ['', 'http://resolver.example/doh', 'https:///doh', 'https://']) {
      url.value = invalid;
      await save();
      assert.equal(writes.length, count);
      assert.match(h.el('node-form-error').textContent, /HTTPS DoH/);
    }
    url.value = custom;
    saveError = '服务器拒绝此 DoH 地址';
    await save();
    assert.equal(h.el('node-form-error').textContent, saveError);
    assert.equal(url.value, custom);
    assert.equal(h.el('node-editor-drawer').classList.contains('on'), true);
    saveError = '';
    await save();
    assert.deepEqual(lastWrite().slice(0, 2), ['/api/nodes', 'POST']);
    assert.equal(lastWrite()[2].node_dns, custom);

    create();
    h.el('node-form-name').value = '普通 DNS 节点';
    select('plain');
    const plainCount = writes.length;
    for (const invalid of ['', 'dns.google', 'udp://8.8.8.8', '8.8.8.8:53', '8.8.8.256', '8.8.08.8',
      '[2606:4700:4700::1111]', '2606:4700:4700::1111%eth0', '2606::4700::1111']) {
      ip.value = invalid;
      await save();
      assert.equal(writes.length, plainCount, invalid);
      assert.match(h.el('node-form-error').textContent, /公网 IPv4 或 IPv6/);
    }
    ip.value = '192.168.1.1';
    saveError = '服务器拒绝非公网 DNS 地址';
    await save();
    assert.equal(h.el('node-form-error').textContent, saveError);
    assert.equal(ip.value, '192.168.1.1');
    assert.equal(h.el('node-editor-drawer').classList.contains('on'), true);
    saveError = '';
    ip.value = '1.1.1.1';
    await save();
    assert.deepEqual(lastWrite().slice(0, 2), ['/api/nodes', 'POST']);
    assert.equal(lastWrite()[2].node_dns, '1.1.1.1');
    assert.ok(h.requests.every(r => ['/api/nodes', '/api/nodes/1', '/api/summary', '/api/live', '/api/telegram/config'].includes(r.u.pathname)));
  } finally { h.window.close(); }
}

async function staleNodeEditorSave() {
  const pending = [];
  const h = panel('manage', (u, opts) => {
    if (opts.method === 'PUT') {
      const request = deferred();
      pending.push({ path: u.pathname, ...request });
      return request.promise;
    }
    if (u.pathname === '/api/nodes') return reply({ nodes: [
      { id: 1, name: '节点甲', protocol: 'socks', port: 8001 },
      { id: 2, name: '节点乙', protocol: 'socks', port: 8002 }
    ] });
  });
  try {
    await tick();
    const open = id => h.query(`[data-node-edit="${id}"]`).click();
    const button = h.el('node-form-save');
    const drawer = h.el('node-editor-drawer');
    const error = h.el('node-form-error');
    open(1); button.click(); h.el('node-form-cancel').click();
    open(2); button.click();
    assert.deepEqual(pending.map(r => r.path), ['/api/nodes/1', '/api/nodes/2']);
    pending[0].resolve(reply({ warning: 'stale success' }));
    await tick();
    assert(drawer.classList.contains('on'));
    assert(button.disabled);
    assert.equal(h.el('node-form-name').value, '节点乙');
    h.el('node-editor-close').click();
    open(2); // Reopening the same node still starts a new session.
    h.el('node-form-port').value = '8999';
    pending[1].resolve(reply({ error: 'stale failure' }, 400));
    await tick();
    assert(drawer.classList.contains('on'));
    assert(error.classList.contains('hidden'));
    assert.equal(h.el('node-form-port').value, '8999');
    assert(!button.disabled);
  } finally { h.window.close(); }
}

async function onlineIPDrawer() {
  const pending = [];
  const h = panel('home', u => {
    if (!u.pathname.endsWith('/ip-state')) return;
    const request = deferred();
    pending.push(request);
    return request.promise;
  });
  const ip = (node_id, address) => ({ node_id, granted_count: 1, ips: [{ ip: address, tcp: 1 }] });
  const open = id => h.query(`[data-view-ips="${id}"]`).click();
  const list = h.el('ips-list');
  try {
    await tick();
    open(1);
    const json = deferred();
    pending[0].resolve({ status: 200, ok: true, json: () => json.promise });
    await tick();
    h.sse('node', ip(1, '192.0.2.10'));
    json.resolve(ip(1, '192.0.2.11'));
    await tick();
    assert.match(list.textContent, /192\.0\.2\.10/);
    assert.doesNotMatch(list.textContent, /192\.0\.2\.11/);

    open(1);
    h.sse('snapshot', { nodes: [ip(2, '192.0.2.20')] });
    pending[1].resolve(reply(ip(1, '192.0.2.11')));
    await tick();
    assert.match(list.textContent, /暂无在线 IP/);

    open(1);
    h.sse('node', ip(2, '192.0.2.21'));
    pending[2].resolve(reply(ip(1, '192.0.2.12')));
    await tick();
    assert.match(list.textContent, /192\.0\.2\.12/, 'Unrelated node SSE keeps HTTP fallback valid');

    open(1); open(2);
    pending[3].resolve(reply(ip(1, '192.0.2.11')));
    pending[4].resolve(reply(ip(2, '192.0.2.22')));
    await tick();
    assert.match(list.textContent, /192\.0\.2\.22/);
    open(1);
    assert.match(list.textContent, /192\.0\.2\.12/, 'Switching nodes discards HTTP without overwriting the cache');
    h.el('ips-close').click();
    open(1);
    pending[5].resolve(reply({ error: 'stale HTTP error' }, 500));
    await tick();
    assert.doesNotMatch(h.el('toast').textContent, /stale HTTP error/);
    pending[6].resolve(reply(ip(1, '192.0.2.13')));
    await tick();
    assert.match(list.textContent, /192\.0\.2\.13/);
  } finally { h.window.close(); }
}

async function connectionCountStatus() {
  const firstLive = deferred();
  const h = panel('home', u => {
    if (u.pathname === '/api/live') return firstLive.promise;
    if (u.pathname !== '/api/summary') return;
    return reply({ now: 10, day: '2026-11-20', tz: 'UTC', conns_status: 'unavailable',
      conns_total: 0, conns_udp_total: 0, today: { rx: 0, tx: 0 }, total: { rx: 0, tx: 0 },
      nodes: [{ id: 1, name: '节点甲', conns_tcp: null, conns_udp: null }] });
  });
  try {
    await tick();
    const tcp = () => h.query('[data-node-live="1"][data-kind="conns"]').textContent;
    assert.equal(h.el('kpi-conns').textContent, '不可用');
    assert.equal(h.el('kpi-conns-udp').textContent, '不可用');
    assert.equal(tcp(), '—');
    firstLive.resolve(reply({ now: 9, rate_known: false, conns_total: 0, nodes: [{ id: 1, conns_tcp: 0 }] }));
    await tick();
    assert.equal(h.el('kpi-conns').textContent, '不可用');
    h.window.renderLive({ now: 11, rate_known: false, conns_status: 'stale', conns_total: 7,
      conns_udp_total: 2, nodes: [{ id: 1, conns_tcp: 7, conns_udp: 2 }] });
    assert.equal(h.el('kpi-conns').textContent, '7（过期）');
    assert.equal(tcp(), '≈7');
    h.window.renderLive({ now: 12, rate_known: false, conns_total: 0,
      conns_udp_total: 0, nodes: [{ id: 1, conns_tcp: 0, conns_udp: null }] });
    assert.equal(h.el('kpi-conns').textContent, '0');
    assert.equal(tcp(), '0');
  } finally { h.window.close(); }
}

async function homePolling() {
  const summary = deferred();
  let live = { nodes: [{ id: 1, rate: { rx: 12, tx: 34 } }] };
  const h = panel('home', u => {
    if (u.pathname === '/api/summary') return summary.promise;
    if (u.pathname === '/api/live') return reply(live);
  });
  try {
    await tick();
    let renders = 0;
    const render = h.window.renderNodeCards;
    h.window.renderNodeCards = s => { renders++; render(s); };
    summary.resolve(reply(h.summary));
    await tick();
    assert.deepEqual([renders, h.byPath('/api/live').length], [1, 1]);
    const up = h.query('[data-node-live="1"][data-kind="rate-up"]');
    assert.equal(up.textContent, '↑ 12 B/s');
    live = { nodes: [] };
    h.intervals.get(2000)();
    await tick();
    assert.equal(h.byPath('/api/live').length, 2);
    assert.equal(up.textContent, '—');
    assert.equal(h.query('[data-node-live="1"][data-kind="rate-down"]').textContent, '—');
  } finally { h.window.close(); }
}

async function slowPolling() {
  const summary = [], live = [];
  const h = panel('home', u => {
    const queue = { '/api/summary': summary, '/api/live': live }[u.pathname];
    if (!queue) return;
    const request = deferred();
    queue.push(request);
    return request.promise;
  });
  try {
    const poll = () => { h.intervals.get(2000)(); h.intervals.get(8000)(); };
    let cards = 0;
    const render = h.window.renderNodeCards;
    h.window.renderNodeCards = s => { cards++; render(s); };
    poll(); poll(); poll();
    assert.deepEqual([summary.length, live.length], [1, 1]);
    summary[0].resolve(reply(h.summary));
    live[0].resolve(reply({ nodes: [] }));
    await tick();
    assert.equal(cards, 1);

    poll();
    h.query('.tab[data-view="home"]').click();
    const saved = h.window.refreshAfterNodeMutation();
    assert.deepEqual([summary.length, live.length], [4, 3]);
    summary[2].resolve(reply({}, 500));
    await tick();
    poll();
    assert.deepEqual([summary.length, live.length], [4, 3]);
    assert.doesNotMatch(h.el('toast').textContent, /500/);
    summary[3].resolve(reply({ ...h.summary, now: 30 }));
    live[2].resolve(reply({ now: 30, nodes: [] }));
    await saved;
    summary[1].resolve(reply({ ...h.summary, now: 10 }));
    live[1].resolve(reply({ now: 10, nodes: [] }));
    await tick();
    assert.equal(h.window.state.summary.now, 30);
    assert.equal(h.window.state.live.now, 30);
  } finally { h.window.close(); }
}

(async () => {
  for (const test of [manualDNS, forwardSave, forwardAdvanced, forwardTrend, homePolling, slowPolling, shareDrawer, shareDownload, dailyTable, historyCalendar, statisticalDay, policyNumbers, nodeOutboundDNS, staleNodeEditorSave, onlineIPDrawer, connectionCountStatus]) {
    await test();
    console.log('✓ ' + test.name);
  }
})().catch(e => { console.error(e); process.exitCode = 1; });

async function forwardSave(){
  let data,fail=true;
  const h=panel('forwarding',(u,o)=>{
    if(u.pathname!='/api/port-forwards')return;
    if(o.method==='POST'){data=JSON.parse(o.body);return fail?reply({error:'port'},400):reply(data);}
    return reply({rules:data?[{...data,id:1,enabled:true}]:[]});
  });
  try {
    await tick();h.el('forward-create-open').click();
    const set=(k,v)=>h.el('forward-'+k).value=v;
    set('target-host','198.18.0.6'); set('listen-port',20001);set('target-port',15656);
    const submit=()=>h.query('#forward-form [type=submit]').click();submit();await tick();
    assert.match(h.query('#forward-form [role=alert]').textContent,/HTTP 400/);
    fail=false;submit();await tick();assert.equal(data.protocol,'tcp+udp');assert.equal(data.listen_port,20001);
    h.query('.forward-edit').click();assert.equal(h.el('forward-target-host').value,'198.18.0.6');
    h.el('forward-cancel').click();h.el('forward-create-open').click();
    set('target-host','relay.example.com'); h.el('forward-target-host').dispatchEvent(new h.window.Event('input'));
    assert.equal(h.el('forward-family-row').hidden,false);
    set('family','::');set('listen-port',20002);set('target-port',443);submit();await tick();
    assert.equal(data.target_host,'relay.example.com');assert.equal(data.listen_host,'::');
    h.query('.forward-edit').click();assert.equal(h.el('forward-family').value,'::');
  }finally{h.window.close();}
}

async function forwardAdvanced(){
  const base='/api/port-forwards',pair={up:2,down:3};
  const policy={mode:'allowlist',cidrs:['192.0.2.0/24'],provinces:['北京'],max_ips:2,up_mbps:3,down_mbps:4};
  const rule={id:7,name:'测试<标签>',protocol:'tcp',listen_host:'0.0.0.0',target_host:'192.0.2.3',listen_port:8080,target_port:80,policy};
  const h=panel('forwarding',(u,o)=>{
    if(u.pathname===base)return reply({rules:[rule],public_ipv4:'203.0.113.22',provinces:['北京','上海'],stats:{7:{today:pair,yesterday:pair,month:pair,total:pair,rate_up:10,rate_down:20}},online:{7:[{ip:'192.0.2.5',tcp:2,udp:3,province:'北京'}]}});
    if(u.pathname.startsWith(base))return reply({});
  });
  try{
    await tick();const text=h.query('.forward-row').textContent;
    for(const s of ['测试<标签>','203.0.113.22','10 B/s','20 B/s','昨日5 B','192.0.2.5','在线 IP 1 · 5 连接'])assert.ok(text.includes(s),s);
    const loads=h.byPath(base).length;
    h.query('.forward-row header strong').click();h.query('.fold36').click();await tick();
    assert.equal(h.byPath(base).length,loads);
    assert.ok(h.query('.forward-row details').open);
    h.query('.forward-edit').click();h.query('#forward-form [type=submit]').click();await tick();
    assert.deepEqual(JSON.parse(h.byPath(base+'/7')[0].opts.body).policy,policy);
    h.query('.forward-delete').click();assert.ok(h.el('typed-confirm-ok').disabled);
    const input=h.el('typed-confirm-input');input.value='删除规则';input.dispatchEvent(new h.window.Event('input'));
    h.el('typed-confirm-ok').click();await tick();
    assert.equal(h.byPath(base+'/7').at(-1).opts.method,'DELETE');
  }finally{h.window.close();}
}
async function forwardTrend(){
  const pending=deferred();
  const rows=Array.from({length:181},(_,i)=>new Date(Date.UTC(2026,0,1-i)).toISOString().slice(0,10));
  let slow=false;
  const h=panel('daily',u=>{
    if(u.pathname==='/api/port-forwards')return reply({rules:[{id:7,name:'测试'}]});
    if(u.pathname==='/api/daily'||u.pathname.endsWith('/history')){
      const before=u.searchParams.get('before'),limit=Number(u.searchParams.get('limit'));
      if(slow&&u.pathname.includes('/7/'))return pending.promise;
      const days=rows.filter(r=>!before||r<before).slice(0,limit);
      if(u.pathname==='/api/daily')return reply({days:days.reverse().map(day=>({day,rx:3,tx:4}))});
      return reply({days:days.map(day=>({day,up:10,down:u.pathname.includes('/7/')?1:2}))});
    }
  });
  try{
    await tick();const sel=h.el('daily-source');
    const first=()=>h.query('#daily-table tbody tr td').textContent;
    for(const [key,sum] of [['','7 B'],['all','12 B'],['7','11 B']]){
      sel.value=key;sel.onchange();await tick();assert.ok(h.el('daily-table').textContent.includes(sum));
      assert.equal(first(),rows[0]);
      h.el('daily-older').click();await tick();assert.equal(first(),rows[90]);
      h.intervals.get(60000)();await tick();assert.equal(first(),rows[90]);
      h.el('daily-older').click();await tick();assert.equal(first(),rows[180]);
      assert.ok(h.el('daily-older').disabled);
      h.el('daily-newer').click();await tick();assert.equal(first(),rows[90]);
    }
    slow=true;h.el('daily-older').click();sel.value='';sel.onchange();await tick();
    pending.resolve(reply({days:[]}));await tick();assert.equal(first(),rows[0]);
  }finally{h.window.close();}
}

async function historyCalendar(){
  const pending=deferred();
  const h=panel('node',u=>{
    if(u.pathname==='/api/node-domains')return reply({domains:[],total:0});
    if(u.pathname==='/api/daily'){
      const before=u.searchParams.get('before');
      if(before==='2026-01-01')return pending.promise;
      return reply({days:[{day:before?'2025-11-29':'2026-01-02',rx:1,tx:3}]});
    }
  });
  try{
    await tick();const prev=()=>h.query('[data-cal="-1"]').click();
    prev();prev();await tick();
    pending.resolve(reply({days:[{day:'2025-12-31',rx:1,tx:2}]}));await tick();
    assert.equal(h.query('.cal-cell.sel').dataset.day,'2025-11-29');
    assert.equal(h.byPath('/api/node-domains').at(-1).u.searchParams.get('day'),'2025-11-29');
    assert.equal(h.byPath('/api/daily').at(-1).u.searchParams.get('before'),'2025-12-01');
    assert.ok(h.byPath('/api/daily').every(r=>r.u.searchParams.get('limit')==='31'));
  }finally{h.window.close();}
}

async function manualDNS(){
 let ip='192.0.2.1';const base='/api/port-forwards';
 const h=panel('forwarding',(u,o)=>{
 if(u.pathname===base+'/1/refresh-dns'){assert.equal(o.method,'POST');ip='192.0.2.2';return reply({ok:true,changed:true,resolved_ip:ip});}
 if(u.pathname===base)return reply({rules:['relay.example','192.0.2.8'].map((target_host,i)=>({id:i+1,target_host,listen_host:'0.0.0.0',listen_port:4000+i,target_port:443,protocol:'tcp',enabled:true,resolved_ip:i?'':ip})),online:{}});
 });try{await tick();const box=h.el('forward-list');assert.equal(box.querySelectorAll('.refresh-dns').length,1);h.query('.forward-row summary').click();h.query('.refresh-dns').focus();
 const loads=h.byPath(base).length;h.intervals.get(5000)();await tick();
 assert.equal(h.byPath(base).length,loads+1);assert.ok(h.query('.forward-row details').open);
 assert.equal(h.window.document.activeElement,h.query('.refresh-dns'));h.query('.refresh-dns').click();await tick();await tick();assert.ok(h.query('.forward-row details').open);assert.match(h.query('.forward-dns').textContent,/当前解析 IP192.0.2.2/)}finally{h.window.close()}
}
