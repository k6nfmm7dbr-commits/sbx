/* Generate an offline page for WebKit layout checks. From repo root:
 * node tests/panel_layout_fixture.js > /tmp/sbx-panel-layout.html
 * Open the HTML in Safari/WebKit at 320px (or another width <= 600px),
 * and read document.documentElement.dataset.layoutResult in the console.
 */
'use strict';
const fs = require('node:fs');
const path = require('node:path');
const read = name => fs.readFileSync(path.join(__dirname, '../internal/webui/static', name), 'utf8');

function mockAPI() {
  const originalURL = window.URL;
  window.URL = class extends originalURL {
    constructor(url, base) { super(url, /^https?:/.test(base) ? base : 'https://fixture.invalid'); }
  };
  history.replaceState(null, '', '#manage');
  const access = { services: { mode: 'allowlist', selected: ['Google'], dns: false, probes: false },
    sources: { mode: 'allowlist', provinces: ['广东'] }, issues: [] };
  const nodes = [{ id: 1, name: '窄屏布局测试节点', type: 'ss', port: 8388, access }];
  const fixtures = {
    '/api/nodes': { nodes },
    '/api/summary': { nodes, day: '2026-11-20', tz: 'Asia/Shanghai', today: { rx: 0, tx: 0 }, total: { rx: 0, tx: 0 } },
    '/api/nodes/1/access': { access, revision: 'fixture', status: { services: 'configured', sources: 'applied' } },
    '/api/access-options': {
      services: { groups: [{ name: 'G', items: [{ name: 'Google', label: '谷歌', cached: true }] }], presets: [] },
      sources: { ipv4_only: true, data: { verified: true }, groups: [{ name: '华南', items: [{ name: '广东', label: '广东' }] }] }
    }
  };
  window.fetch = async (url, opts) => {
    const data = fixtures[new URL(url).pathname];
    if (!data || (opts && opts.method && opts.method !== 'GET')) throw Error('Unexpected fixture request');
    return { ok: true, status: 200, json: async () => data, text: async () => JSON.stringify(data) };
  };
  window.EventSource = class { addEventListener() {} };
}

async function checkLayout() {
  const root = document.documentElement;
  const rect = el => el.getBoundingClientRect();
  const $ = s => document.querySelector(s);
  const check = (ok, msg) => { if (!ok) throw Error(msg); };
  const frame = () => new Promise(resolve => requestAnimationFrame(resolve));
  const fits = el => { const r = rect(el); return r.width > 0 && r.left >= -1 && r.right <= root.clientWidth + 1; };
  const buttons = selector => [...document.querySelectorAll(selector)];
  const row = (items, expected) => items.length === expected && items.every((el, i) =>
    fits(el) && rect(el).height >= 44 && Math.abs(rect(el).top - rect(items[0]).top) < 1 &&
    (!i || rect(el).left >= rect(items[i - 1]).right - 1));
  try {
    await frame();
    check(root.clientWidth <= 600, 'Set viewport width to 600px or less, then reload');
    check(row(buttons('.manage-actions .btn:not(.hidden)'), 3), 'Manage toolbar must have one usable row');
    check(row(buttons('.manage-node-actions .mini-btn'), 4), 'Node actions must fit one usable row');
    $('#node-batch-manage').click();
    await frame();
    const card = $('.manage-node.selectable');
    check(card && fits($('.node-pick')) && fits($('#node-batch-delete')), 'Batch controls must fit');
    check(rect($('.node-pick')).right <= rect($('.manage-node-main')).left, 'Checkbox must not overlap details');
    check(row(buttons('.manage-node-actions .mini-btn'), 4), 'Batch node actions must fit one usable row');
    $('.node-pick').click();
    check(!$('#node-batch-delete').disabled, 'Selecting a node enables batch delete');
    $('[data-node-access]').click();
    // Wait for mocked data, then for the drawer transform to complete.
    await new Promise(resolve => setTimeout(resolve, 500));
    for (const id of ['#access-service-search', '#access-source-search']) {
      const search = $(id);
      search.blur();
      const border = getComputedStyle(search).borderColor;
      search.focus();
      await frame();
      const css = getComputedStyle(search);
      check(document.activeElement === search && fits(search), id + ' must focus and fit');
      check(rect(search).height >= 44 && parseFloat(css.fontSize) >= 16 && css.borderColor !== border,
        id + ' must keep its touch target, font size and focus border');
    }
    root.dataset.layoutResult = 'PASS';
  } catch (e) {
    root.dataset.layoutResult = 'FAIL: ' + e.message;
  }
}

process.stdout.write(read('index.html')
  .replace('<link rel="stylesheet" href="style.css">', () => '<style>' + read('style.css') + '</style>')
  .replace('<script src="access.js"></script>', () => `<script>(${mockAPI})();\n${read('access.js')}</script>`)
  .replace('<script src="app.js"></script>', () => `<script>${read('app.js')}\n(${checkLayout})();</script>`));
