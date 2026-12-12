/*
 * Node + jsdom 界面回归：仅在隔离 DOM 中运行，不连接真实服务器。
 * npm install --prefix /tmp/sbx-ui-deps jsdom@26.1.0 --no-audit --no-fund
 * NODE_PATH=/tmp/sbx-ui-deps/node_modules node tests/access_ui_test.js
 */
'use strict';
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const { JSDOM } = require('jsdom');
const root = path.resolve(__dirname, '..');
const accessSource = fs.readFileSync(path.join(root, 'internal/webui/static/access.js'), 'utf8');
const indexSource = fs.readFileSync(path.join(root, 'internal/webui/static/index.html'), 'utf8');
const appSource = fs.readFileSync(path.join(root, 'internal/webui/static/app.js'), 'utf8');
const pure = require('../internal/webui/static/access.js');
const clone = (x) => JSON.parse(JSON.stringify(x));
const wait = () => new Promise((resolve) => setTimeout(resolve, 15));
const deferred = () => { let resolve; const promise = new Promise((r) => { resolve = r; }); return { promise, resolve }; };
const reply = (data, status = 200) => {
  if (data && data.access && !data.revision) data = Object.assign({ revision: 'fixture-v1' }, data);
  return { status, ok: status >= 200 && status < 300, text: () => Promise.resolve(JSON.stringify(data)) };
};
const optionFixture = () => ({
  services: {
    groups: [{ name: 'A', items: Array.from({ length: 55 }, (_, i) => ({ name: 'Service' + i, label: '服务' + i, cached: i % 2 === 0 })) },
      { name: 'G', items: [{ name: 'Google', label: '谷歌', cached: true }, { name: 'GitHub', label: 'GitHub', cached: false }] }],
    presets: [{ name: 'office', label: '办公', selected: ['Google', 'GitHub'] }]
  },
  sources: { ipv4_only: true, data: { verified: true, source_commit: '0123456789abcdef' },
    groups: [{ name: '华南', items: [{ name: '广东', label: '广东' }, { name: '广西', label: '广西' }] },
      { name: '华北', items: [{ name: '北京', label: '北京' }] }] }
});
const accessFixture = () => ({ services: { mode: 'allowlist', selected: ['Google'], dns: false, probes: true },
  sources: { mode: 'allowlist', provinces: ['广东'] }, issues: [] });
const detail = (a = accessFixture(), status = { services: 'configured', sources: 'applied' }, warnings = []) => ({ access: clone(a), status, warnings });

function harness(handler) {
  const window = new JSDOM(indexSource, { url: 'http://localhost/' }).window;
  const document = window.document;
  const requests = [];
  const nodes = [{ id: 1, name: '节点甲', access: accessFixture() }, { id: 2, name: '节点乙', access: accessFixture() }];
  const sandbox = { document, console, setTimeout, clearTimeout, location: { replace() {} },
    findManageNode: id => nodes.find(n => String(n.id) === String(id)),
    renderManageNodes() {},
    openDrawer: id => { document.getElementById('drawer-mask').classList.add('on'); document.getElementById(id).classList.add('on'); },
    closeDrawer: id => { document.getElementById('drawer-mask').classList.remove('on'); document.getElementById(id).classList.remove('on'); },
    fetch: (url, opts = {}) => { requests.push({ url, opts }); return Promise.resolve().then(() => handler(url, opts, requests)); }
  };
  vm.createContext(sandbox);
  vm.runInContext(accessSource, sandbox, { filename: 'access.js' });
  sandbox.AccessUI.bind();
  return { document, window, ui: sandbox.AccessUI, requests, nodes,
    el: id => document.getElementById(id),
    click: el => el.dispatchEvent(new window.Event('click', { bubbles: true })),
    change: el => el.dispatchEvent(new window.Event('change', { bubbles: true })) };
}

async function pureTests() {
  const a = accessFixture();
  assert.equal(pure.summaries(a).services, '服务：仅 1 项');
  assert.match(pure.summaries(null).services, /未知/);
  assert.throws(() => pure.parseAccess({ services: {}, sources: {} }));
  assert.throws(() => pure.parseAccess({ services: { mode: 'all', selected: ['Google'], dns: true, probes: true }, sources: { mode: 'all', provinces: [] } }));
  const opts = pure.parseOptions(optionFixture());
  assert.equal(pure.validateDraft(a, opts), '');
  const bad = clone(a); bad.services.selected.push('已失效');
  assert.match(pure.validateDraft(bad, opts), /失效/);
  const open = clone(a); open.services.mode = 'all'; open.sources.mode = 'all';
  assert.deepEqual(pure.payload(open).services.selected, []);
  assert.deepEqual(pure.payload(open).sources.provinces, []);
  assert.equal(open.services.selected[0], 'Google', '切换模式不清空草稿');
  assert.equal(pure.broadenings(a, open).length, 2);
  assert.notEqual(pure.canonical(a), pure.canonical(open));
  const deny = clone(a); deny.services.mode = 'denylist'; deny.services.dns = true;
  assert.deepEqual(pure.parseAccess(deny).services, { mode: 'denylist', selected: ['Google'], dns: false, probes: false });
  assert.deepEqual(pure.payload(deny).services, pure.parseAccess(deny).services);
  assert.equal(pure.summaries(deny).services, '服务：禁止 1 项');
  assert.equal(pure.validateDraft(deny, opts), '');
  assert.equal(pure.canonical(deny), pure.canonical(pure.parseAccess(deny)), '禁止模式不比较隐藏的例外草稿');
  assert.match(pure.broadenings(deny, open)[0], /服务限制将解除/);
  assert.match(pure.broadenings(deny, a)[0], /原先禁止的目标可能被放行/);
  assert.match(pure.broadenings(deny, { ...deny, services: { ...deny.services, selected: ['GitHub'] } })[0], /移除部分禁止服务/);
  deny.services.selected = [];
  assert.match(pure.validateDraft(deny, opts), /至少选择一项服务/);
  deny.services.selected = ['已失效'];
  assert.match(pure.validateDraft(deny, opts), /失效/);
  deny.sources.mode = 'denylist';
  assert.throws(() => pure.parseAccess(deny), /访问模式无法识别/);
  assert.equal(pure.escapeHTML('<img src=x>'), '&lt;img src=x&gt;');
  const badOptions = optionFixture(); badOptions.sources.ipv4_only = false;
  assert.throws(() => pure.parseOptions(badOptions));
  const invalidData = pure.parseOptions(optionFixture()); invalidData.data.verified = false;
  assert.match(pure.validateDraft(a, invalidData), /完整性/);
  const start = appSource.indexOf('function saveNodeConfig()');
  const end = appSource.indexOf('function showNodeFormError', start);
  const save = appSource.slice(start, end);
  assert(!/body\.(allow|provinces|access)\s*=/.test(save), '基本节点保存不能覆盖访问控制');
  assert(!indexSource.includes('id="node-form-prov-on"'));
  assert(!indexSource.includes('id="node-form-allow-on"'));
  console.log('✓ 纯函数、兼容性与基本节点保存隔离');
}

async function interactionTests() {
  let saved;
  const h = harness((url, opts) => {
    if (url === '/api/access-options') return reply(optionFixture());
    if (url === '/api/nodes/1/access' && opts.method === 'PUT') {
      saved = JSON.parse(opts.body);
      return reply({ ...detail(saved, { services: 'configured', sources: 'pending' }, ['策略仍在同步']), node: { id: 1, name: '节点甲' } });
    }
    if (url === '/api/nodes/1/access') return reply(detail());
    throw new Error('unexpected URL ' + url);
  });
  h.ui.open(1); await wait();
  assert.equal(h.el('access-fields').disabled, false, h.el('access-load-error-text').textContent + ' | ' + h.el('access-status').textContent);
  assert.match(h.el('access-status').textContent, /服务访问：仅允许 1 个服务/);
  assert.equal(h.el('access-service-list').querySelectorAll('[data-service]').length, 20, '服务分页限制 DOM');
  assert.equal(h.el('access-dns').checked, false);
  assert.equal(h.el('access-probes').checked, true);
  assert.match(h.el('access-source-chips').textContent, /广东/);

  // 来源快捷组可叠加，取消后不提交；服务切到不限再切回选择仍保留。
  const allServices = h.document.querySelector('input[name="access-services-mode"][value="all"]');
  const allowServices = h.document.querySelector('input[name="access-services-mode"][value="allowlist"]');
  allServices.checked = true; h.change(allServices);
  allowServices.checked = true; h.change(allowServices);
  assert.match(h.el('access-service-chips').textContent, /谷歌/);
  h.click(h.document.querySelector('[data-source-add="0"]'));
  assert.match(h.el('access-source-chips').textContent, /广西/);
  h.click(h.document.querySelector('[data-preset-add="0"]'));
  assert.match(h.el('access-service-chips').textContent, /GitHub/);
  assert.equal(h.requests.filter(r => r.opts.method === 'PUT').length, 0, '草稿操作不得写入');

  allServices.checked = true; h.change(allServices);
  h.click(h.el('access-save'));
  assert.match(h.el('access-confirm-body').textContent, /服务限制将解除/);
  h.click(h.el('access-confirm-cancel'));
  assert.equal(h.requests.filter(r => r.opts.method === 'PUT').length, 0, '取消确认不得写入');
  h.click(h.el('access-save')); h.click(h.el('access-confirm-ok')); await wait();
  assert.deepEqual(saved.services, { mode: 'all', selected: [], dns: false, probes: true });
  assert.deepEqual(saved.sources, { mode: 'allowlist', provinces: ['广东', '广西'] });
  assert.equal(Object.hasOwn(saved, 'issues'), false);
  assert.match(h.el('access-status').textContent, /等待应用/);
  assert.match(h.el('access-alert').textContent, /策略仍在同步/);
  assert.equal(h.ui.isOpen(), true, '保存警告须持续可见');
  assert.match(h.nodes[0].access.services.mode, /all/);
  h.click(h.el('access-cancel'));
  assert.equal(h.ui.isOpen(), false);
  console.log('✓ 开关保草稿、预设、地区组、确认及保存状态');
}

async function denylistInteractionTest() {
  let server = accessFixture(); server.services.dns = true;
  const h = harness((url, opts) => {
    if (url === '/api/access-options') return reply(optionFixture());
    assert.equal(url, '/api/nodes/1/access');
    if (opts.method === 'PUT') server = JSON.parse(opts.body);
    return reply(detail(server));
  });
  const modes = [...h.document.querySelectorAll('input[name="access-services-mode"]')];
  const switchMode = mode => {
    modes.find(el => el.value === mode).click();
    assert.deepEqual(modes.filter(el => el.checked).map(el => el.value), [mode]);
  };
  const visible = id => !h.el(id).closest('.hidden');
  const puts = () => h.requests.filter(r => r.opts.method === 'PUT');
  h.ui.open(1); await wait();
  assert.deepEqual(modes.map(el => el.value), ['all', 'allowlist', 'denylist']);
  assert.equal(modes[2].closest('label').textContent, '禁止访问所选服务');
  assert.deepEqual([...h.document.querySelectorAll('input[name="access-sources-mode"]')].map(el => el.value), ['all', 'allowlist']);
  switchMode('denylist');
  assert(visible('access-services-detail'));
  assert(visible('access-denylist-help'));
  assert.match(h.el('access-denylist-help').textContent, /未匹配.*当前路由.*共享 IP 段.*漏掉/);
  for (const id of ['access-dns', 'access-probes']) {
    assert(!visible(id));
    assert(h.el(id).disabled);
    assert(!h.el(id).checked);
  }
  assert.match(h.el('access-service-chips').textContent, /谷歌/);
  assert.match(h.el('access-status').textContent, /仅允许 1 个服务.*未保存的草稿/);
  h.el('access-service-clear').click();
  h.el('access-save').click();
  assert.match(h.el('access-error').textContent, /至少选择一项服务/);
  assert(!h.el('access-confirm-mask').classList.contains('on'));
  assert.equal(puts().length, 0);
  const group = h.el('access-service-group'); group.value = '1'; h.change(group);
  h.document.querySelector('[data-service="GitHub"]').click();
  switchMode('all');
  assert(!visible('access-services-detail'));
  switchMode('allowlist');
  assert(visible('access-dns') && visible('access-probes'));
  assert(h.el('access-dns').checked && h.el('access-probes').checked, '切回允许模式恢复未提交的例外');
  assert.equal(group.value, '1');
  assert(h.document.querySelector('[data-service="GitHub"]').checked);
  switchMode('denylist');
  h.el('access-save').click();
  const confirm = h.el('access-confirm-body').textContent;
  assert.match(confirm, /仅 谷歌.*→ 禁止 GitHub/);
  assert.match(confirm, /不再受仅允许模式限制.*未匹配.*当前路由.*共享 IP 段.*漏掉/);
  assert.match(confirm, /来源限制开启时，本节点 IPv6/);
  h.el('access-confirm-cancel').click();
  assert.equal(puts().length, 0);
  h.el('access-save').click(); h.el('access-confirm-ok').click(); await wait();
  assert.equal(puts().length, 1);
  assert.equal(puts()[0].opts.headers['If-Match'], '"fixture-v1"');
  assert.deepEqual(JSON.parse(puts()[0].opts.body), {
    services: { mode: 'denylist', selected: ['GitHub'], dns: false, probes: false },
    sources: { mode: 'allowlist', provinces: ['广东'] }
  });
  assert.match(h.el('access-status').textContent, /服务访问：禁止 1 个服务.*配置已保存/);
  assert.equal(h.ui.summaries(h.nodes[0].access).services, '服务：禁止 1 项');
  assert(h.el('access-save').disabled);
  h.window.close();
  console.log('✓ 三种服务模式互斥，共用选择器，禁止模式精确提交且不改地区');
}

async function staleSessionTest() {
  const late = deferred();
  const b = accessFixture(); b.sources.provinces = ['北京'];
  const h = harness((url) => {
    if (url === '/api/access-options') return reply(optionFixture());
    if (url === '/api/nodes/1/access') return late.promise;
    if (url === '/api/nodes/2/access') return reply(detail(b));
    throw new Error(url);
  });
  h.ui.open(1); await wait(); h.click(h.el('access-cancel'));
  h.ui.open(2); await wait();
  late.resolve(reply(detail(accessFixture()))); await wait();
  assert.match(h.el('access-node-name').textContent, /节点乙/);
  assert.match(h.el('access-source-chips').textContent, /北京/);
  assert.doesNotMatch(h.el('access-source-chips').textContent, /广东/, '旧请求不得污染新抽屉');
  console.log('✓ 旧节点异步响应不能污染新会话');
}

async function loadFailureTest() {
  let optionsCalls = 0;
  const h = harness((url) => {
    if (url === '/api/access-options') { optionsCalls++; if (optionsCalls === 1) throw new Error('清单离线'); return reply(optionFixture()); }
    if (url === '/api/nodes/1/access') return reply(detail());
    throw new Error(url);
  });
  h.ui.open(1); await wait();
  assert.equal(h.el('access-fields').disabled, true);
  assert.equal(h.el('access-save').disabled, true);
  assert.match(h.el('access-service-chips').textContent, /Google.*待核对/);
  assert.match(h.el('access-load-error-text').textContent, /清单离线/);
  h.click(h.el('access-retry')); await wait();
  assert.equal(h.el('access-fields').disabled, false);
  assert.match(h.el('access-service-chips').textContent, /谷歌/);
  assert.match(h.el('access-source-chips').textContent, /广东/);
  console.log('✓ 列表加载失败时保留选择、禁止保存并可重试');
}

async function saveFailureTest() {
  let puts = 0;
  const h = harness((url, opts) => {
    if (url === '/api/access-options') return reply(optionFixture());
    if (url === '/api/nodes/1/access' && opts.method === 'PUT') { puts++; throw new Error('网络超时'); }
    if (url === '/api/nodes/1/access') return reply(detail());
    throw new Error(url);
  });
  h.ui.open(1); await wait();
  h.click(h.document.querySelector('[data-source-add="0"]'));
  h.click(h.el('access-save')); h.click(h.el('access-confirm-ok')); await wait();
  assert.equal(puts, 1);
  assert.match(h.el('access-error').textContent, /保存未确认.*网络超时/);
  assert.equal(h.el('access-save').disabled, true);
  assert.match(h.el('access-source-chips').textContent, /广西/, '保存失败后草稿必须保留');
  h.click(h.el('access-retry')); await wait();
  assert.equal(h.el('access-save').disabled, false);
  assert.match(h.el('access-source-chips').textContent, /广西/);
  assert.equal(h.el('access-error').textContent, '');
  h.click(h.el('access-cancel'));
  assert.match(h.el('access-confirm-title').textContent, /放弃/);
  h.click(h.el('access-confirm-ok'));
  assert.equal(h.ui.isOpen(), false);
  console.log('✓ 保存失败可见、结果核对、草稿和取消确认');
}

async function denylistRecoveryTest() {
  let server = accessFixture(), applied = false;
  const recovery = '检测到未完成的节点访问控制变更；请按文档执行 recover-access。';
  const h = harness((url, opts) => {
    if (url === '/api/access-options') return reply(optionFixture());
    assert.equal(url, '/api/nodes/1/access');
    if (opts.method === 'PUT') {
      server = JSON.parse(opts.body); applied = true;
      throw new Error('响应超时');
    }
    return reply(applied ? { ...detail(server, { services: 'unavailable', sources: 'error' }, [recovery]), revision: 'fixture-v2' } : detail(server));
  });
  h.ui.open(1); await wait();
  const deny = h.document.querySelector('input[name="access-services-mode"][value="denylist"]');
  deny.click(); h.el('access-save').click(); h.el('access-confirm-ok').click(); await wait();
  assert.match(h.el('access-error').textContent, /保存未确认.*草稿已保留/);
  assert(deny.checked && h.el('access-save').disabled && h.el('access-fields').disabled);
  h.el('access-retry').click(); await wait();
  assert(deny.checked && h.el('access-save').disabled && !h.el('access-fields').disabled);
  assert.match(h.el('access-service-chips').textContent, /谷歌/);
  assert.match(h.el('access-status').textContent, /服务规则：不可用.*来源规则：应用失败.*服务器当前配置与所显示的配置一致/);
  assert.match(h.el('access-alert').textContent, /recover-access.*来源规则未确认生效.*服务规则不可用/);
  assert.equal(h.requests.filter(r => r.opts.method === 'PUT').length, 1, '核对只读取，不重新提交');
  h.window.close();
  console.log('✓ 禁止模式不确定保存结果可核对，恢复警告持续显示');
}

async function conditionalSaveConflictTest() {
  let puts = 0;
  const h = harness((url, opts) => {
    if (url === '/api/access-options') return reply(optionFixture());
    if (opts.method === 'PUT') {
      puts++;
      assert.equal(opts.headers['If-Match'], '"fixture-v1"', '必须提交读取时的版本');
      return reply({ error: '配置已变化', error_code: 'access_conflict' }, 409);
    }
    return reply({ access: accessFixture(), status: { services: 'configured', sources: 'applied' } });
  });
  h.ui.open(1); await wait();
  const deny = h.document.querySelector('input[name="access-services-mode"][value="denylist"]');
  deny.click();
  h.click(h.document.querySelector('[data-source-add="0"]'));
  h.click(h.el('access-save')); h.click(h.el('access-confirm-ok')); await wait();
  assert.equal(puts, 1);
  assert.match(h.el('access-error').textContent, /保存冲突.*草稿已保留/);
  assert.match(h.el('access-alert').textContent, /服务器配置已变化/);
  assert(deny.checked);
  assert.match(h.el('access-service-chips').textContent, /谷歌/);
  assert.match(h.el('access-source-chips').textContent, /广西/);
  assert(h.el('access-save').disabled && h.el('access-fields').disabled);
  h.click(h.el('access-save')); await wait();
  assert.equal(puts, 1, '冲突后不得自动重试覆盖');
  console.log('✓ 条件保存携带版本、冲突保留草稿并禁止覆盖');
}

async function legacySourceStatusTest() {
  let saved = accessFixture();
  let serverStatus = { services: 'configured', sources: 'unrestricted' };
  const h = harness(url => url === '/api/access-options' ? reply(optionFixture()) : reply(detail(saved, serverStatus)));
  h.ui.open(1); await wait();
  const status = h.el('access-status');
  assert.match(status.textContent, /已设置限制（应用状态未确认）/);
  assert.doesNotMatch(status.textContent, /未设置限制|已应用/);
  const all = h.document.querySelector('input[name="access-sources-mode"][value="all"]');
  all.checked = true; h.change(all);
  assert.match(status.textContent, /已设置限制.*未保存的草稿/, '状态以保存的限制为准，而非草稿');
  serverStatus = { services: 'configured' };
  h.click(h.el('access-refresh')); await wait();
  assert.match(status.textContent, /已设置限制（应用状态未确认）/);
  const limited = h.document.querySelector('input[name="access-sources-mode"][value="allowlist"]');
  limited.checked = true; h.change(limited);
  saved = pure.payload({ ...saved, services: { ...saved.services, mode: 'all', selected: [] }, sources: { mode: 'all', provinces: [] } });
  h.click(h.el('access-refresh')); await wait();
  assert.match(status.textContent, /服务访问：不限 · 连接来源：不限/, '旧后端的 configured 不能覆盖已保存的不限模式');
  serverStatus.sources = 'error';
  h.click(h.el('access-refresh')); await wait();
  assert.match(status.textContent, /应用失败/, '明确的应用状态优先');
  h.window.close();
  console.log('✓ 旧版来源状态按保存配置回退，不会误显示「不限」');
}

async function ruleDataTest() {
  const oldToken = 'a'.repeat(64), newToken = 'b'.repeat(64);
  const state = { services: { active: '', last_applied: 'svc-1', previous: '' },
    provinces: { active: 'cn-2', previous: 'cn-1', rollback_token: oldToken } };
  const candidate = { id: 'opaque-id', revision: 'svc-2', restart: true, can_apply: true,
    changes: [{ name: '<img src=x>', added: 2, removed: 1, added_sample: ['example.org'], removed_sample: ['old.example.org'] }],
    nodes: [{ id: '1', name: '节点甲' }], skipped: ['跳过项'],
    omissions: [{ name: '服务 <i>A</i>', items: [{ kind: 'PROCESS-NAME', count: 2 }, { kind: 'MODIFIER:NO-RESOLVE', count: 3 }] }] };
  let allowApply = false, reportOnly = false, finalizationPending = false;
  const delayedApply = deferred();
  const h = harness((url, opts) => {
    if (url === '/api/access-options') return reply(optionFixture());
    if (url === '/api/nodes/1/access') return reply(detail());
    assert.equal(url, '/api/rule-data');
    assert.equal(opts.cache, 'no-store');
    assert.equal(opts.credentials, 'same-origin');
    if (opts.method === 'POST') {
      assert.equal(opts.headers['Content-Type'], 'application/json');
      const body = JSON.parse(opts.body);
      if (body.action === 'check' && body.kind === 'services') {
        state.services.candidate = reportOnly ? { ...candidate, can_apply: false, changes: [], nodes: [], restart: false } : candidate;
      }
      if (body.action === 'apply') {
        if (finalizationPending) return reply({ error_code: 'rule_data_finalization_pending', error: '事务收尾待确认' }, 503);
        if (!allowApply) return reply({ error: '<b>候选过期</b>' }, 409);
        return delayedApply.promise;
      }
      if (body.action === 'rollback') {
        if (body.rollback_token !== state.provinces.rollback_token) return reply({ error: '目标已变更' }, 409);
        state.provinces = { active: 'cn-1', previous: '' };
      }
    } else assert.equal(opts.method, 'GET');
    return reply(state);
  });
  const el = (kind, part) => h.el(`rule-data-${kind}-${part}`);
  const click = (kind, action) => h.click(el(kind, action));
  const requests = () => h.requests.filter(r => r.url === '/api/rule-data');
  const posts = () => requests().filter(r => r.opts.method === 'POST').map(r => JSON.parse(r.opts.body));
  h.ui.open(1); await wait();
  h.el('access-dns').checked = true; h.change(h.el('access-dns'));
  assert.equal(requests().length, 0, '不在进入节点编辑时请求规则数据');
  h.el('rule-data-open').click(); await wait();
  assert.equal(h.el('access-title').textContent, '规则数据');
  assert(h.el('access-body').classList.contains('hidden'));
  assert.match(h.el('rule-data-kinds').textContent, /所选规则文件已核实版本.*上次应用候选（历史记录）/);
  assert.equal(el('services', 'active').textContent, '无统一的已核实版本');
  assert.equal(el('services', 'last-applied').textContent, 'svc-1');
  assert.equal(el('provinces', 'previous').textContent, 'cn-1');
  assert(el('services', 'preview').disabled);
  assert(el('services', 'rollback').disabled);
  assert(el('services', 'apply').disabled);
  click('services', 'check'); click('provinces', 'check'); await wait();
  assert.deepEqual(posts(), [{ kind: 'services', action: 'check' }], '请求期间禁用两组操作');
  assert.equal(el('services', 'candidate').textContent, 'svc-2');
  assert(el('services', 'apply').disabled);
  click('services', 'preview');
  assert.equal(posts().length, 1, '预览仅打开本地详情');
  assert.equal(el('services', 'preview').getAttribute('aria-expanded'), 'true');
  const preview = el('services', 'details');
  assert.match(preview.textContent, /<img src=x>：新增 2，移除 1.*example\.org.*old\.example\.org/);
  assert.match(preview.textContent, /节点甲（1）.*需要重启.*跳过项/);
  assert.match(preview.textContent, /上游转换遗漏.*服务 <i>A<\/i>.*跳过指令 PROCESS-NAME × 2.*忽略修饰符 NO-RESOLVE × 3/);
  assert.equal(preview.querySelector('i'), null, '转义转换报告的服务名');
  assert.equal(preview.querySelector('img'), null, '转义 API 文本');
  click('services', 'apply');
  assert.match(h.el('access-confirm-body').textContent, /应用候选 svc-2.*重启.*上游转换遗漏/);
  h.click(h.el('access-confirm-cancel')); assert.equal(posts().length, 1);
  click('services', 'apply'); h.click(h.el('access-confirm-ok')); await wait();
  assert.deepEqual(posts().at(-1), { kind: 'services', action: 'apply', id: 'opaque-id' });
  assert.match(h.el('rule-data-error').textContent, /<b>候选过期<\/b>/);
  assert.equal(h.el('rule-data-error').querySelector('b'), null);
  assert(el('services', 'apply').disabled && el('provinces', 'rollback').disabled);
  h.click(h.el('rule-data-refresh')); await wait();
  allowApply = true;
  click('services', 'preview'); click('services', 'apply'); h.click(h.el('access-confirm-ok')); await wait();
  h.ui.requestClose(); assert.equal(h.el('access-title').textContent, '规则数据', '应用中不会关闭并丢失结果');
  state.services = { active: 'svc-2', previous: '', last_applied: 'svc-2' };
  delayedApply.resolve(reply(state)); await wait();
  assert.equal(el('services', 'active').textContent, 'svc-2');
  assert.match(h.el('rule-data-status').textContent, /应用候选成功/);
  click('provinces', 'rollback');
  assert.match(h.el('access-confirm-body').textContent, /cn-2 → cn-1/);
  state.provinces.rollback_token = newToken; // Another writer updated the rollback generation, with the same labels.
  h.click(h.el('access-confirm-ok')); await wait();
  assert.deepEqual(posts().at(-1), { kind: 'provinces', action: 'rollback', rollback_token: oldToken });
  assert.match(h.el('rule-data-error').textContent, /目标已变更/);
  assert(el('provinces', 'rollback').disabled);
  h.click(h.el('rule-data-refresh')); await wait();
  click('provinces', 'rollback'); h.click(h.el('access-confirm-ok')); await wait();
  assert.deepEqual(posts().at(-1), { kind: 'provinces', action: 'rollback', rollback_token: newToken });
  assert.equal(el('provinces', 'active').textContent, 'cn-1');
  assert(el('provinces', 'rollback').disabled);
  finalizationPending = true;
  click('services', 'check'); await wait();
  click('services', 'preview'); click('services', 'apply'); h.click(h.el('access-confirm-ok')); await wait();
  assert.match(h.el('rule-data-status').textContent, /已应用.*收尾待确认/);
  assert.match(h.el('rule-data-error').textContent, /sbx-core recover-access finish/);
  assert(el('services', 'apply').disabled);
  h.click(h.el('rule-data-refresh')); await wait();
  reportOnly = true;
  click('services', 'check'); await wait();
  click('services', 'preview');
  assert.match(preview.textContent, /上游转换遗漏.*没有文件需要应用/);
  assert(el('services', 'apply').disabled, '只报告转换遗漏，不提供无文件的应用操作');
  h.document.dispatchEvent(new h.window.KeyboardEvent('keydown', { key: 'Escape', bubbles: true })); await wait();
  assert.equal(h.el('access-title').textContent, '访问控制');
  assert.equal(h.document.activeElement, h.el('rule-data-open'));
  assert(h.el('access-dns').checked && !h.el('access-save').disabled, '全局规则操作不丢失未保存的节点草稿');
  h.window.close();
  console.log('✓ 规则数据：版本、分步操作、预览、确认、请求与错误恢复');
}

(async () => {
  await pureTests(); await interactionTests(); await denylistInteractionTest(); await staleSessionTest(); await loadFailureTest();
  await saveFailureTest(); await denylistRecoveryTest(); await conditionalSaveConflictTest(); await legacySourceStatusTest(); await ruleDataTest();
  console.log('全部访问控制 UI 测试通过');
})().catch((err) => { console.error(err); process.exitCode = 1; });
