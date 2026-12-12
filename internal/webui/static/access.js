/* 节点访问控制：草稿与服务器配置分离；所有网络结果都绑定一次抽屉会话。 */
'use strict';
var AccessUI = (function () {
  var current = null;
  var serial = 0;
  var bound = false;
  var PAGE_SIZE = 20;
  var CHIP_PAGE_SIZE = 12;

  function hasOwn(o, k) { return Object.prototype.hasOwnProperty.call(o, k); }
  function escapeHTML(s) {
    return String(s == null ? '' : s).replace(/[&<>"']/g, function (c) {
      return { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c];
    });
  }
  function uniqueStrings(values, field) {
    if (!Array.isArray(values)) throw new Error(field + '不是有效数组');
    var seen = Object.create(null), out = [];
    values.forEach(function (v) {
      if (typeof v !== 'string' || !v.trim()) throw new Error(field + '包含无效项目');
      if (!hasOwn(seen, v)) { seen[v] = true; out.push(v); }
    });
    return out;
  }
  // 不能把缺字段或损坏的配置推断为 all，否则普通保存可能解除限制。
  function parseAccess(a) {
    if (!a || typeof a !== 'object' || !a.services || !a.sources) throw new Error('服务器未返回完整访问配置');
    var s = a.services, p = a.sources;
    var exceptions = s.mode !== 'denylist';
    if ((s.mode !== 'all' && s.mode !== 'allowlist' && s.mode !== 'denylist') || (p.mode !== 'all' && p.mode !== 'allowlist')) throw new Error('访问模式无法识别');
    if (typeof s.dns !== 'boolean' || typeof s.probes !== 'boolean') throw new Error('DNS 或探测例外状态缺失');
    var selected = uniqueStrings(s.selected, '服务列表'), provinces = uniqueStrings(p.provinces, '来源列表');
    if ((s.mode === 'all' && selected.length) || (p.mode === 'all' && provinces.length)) throw new Error('不限模式包含意外的选择，请检查配置');
    return {
      services: { mode: s.mode, selected: selected, dns: exceptions && s.dns, probes: exceptions && s.probes },
      sources: { mode: p.mode, provinces: provinces },
      issues: Array.isArray(a.issues) ? a.issues.filter(function (v) { return typeof v === 'string'; }) : []
    };
  }
  function copyAccess(a) {
    return { services: { mode: a.services.mode, selected: a.services.selected.slice(), dns: a.services.dns, probes: a.services.probes },
      sources: { mode: a.sources.mode, provinces: a.sources.provinces.slice() }, issues: (a.issues || []).slice() };
  }
  // 保留草稿选择和例外，只按当前模式构造提交值。
  function payload(a) {
    var s = a.services, exceptions = s.mode !== 'denylist';
    return { services: { mode: s.mode,
      selected: s.mode === 'all' ? [] : s.selected.slice(), dns: exceptions && s.dns, probes: exceptions && s.probes },
      sources: { mode: a.sources.mode, provinces: a.sources.mode === 'all' ? [] : a.sources.provinces.slice() } };
  }
  function canonical(a) {
    var p = payload(a);
    p.services.selected.sort(); p.sources.provinces.sort();
    return JSON.stringify(p);
  }
  function isDirty(s) { return !!(s.original && s.draft && canonical(s.original) !== canonical(s.draft)); }
  function summaries(a) {
    try {
      var x = parseAccess(a);
      return { services: x.services.mode === 'all' ? '服务：不限' :
        (x.services.mode === 'denylist' ? '服务：禁止 ' : '服务：仅 ') + x.services.selected.length + ' 项',
        sources: x.sources.mode === 'all' ? '来源：不限' : '来源：仅 ' + x.sources.provinces.length + ' 个地区', issues: x.issues.length > 0 };
    } catch (_) { return { services: '服务：状态未知', sources: '来源：状态未知', issues: true }; }
  }
  function parseGroups(groups, what) {
    if (!Array.isArray(groups)) throw new Error(what + '分组不可用');
    var all = Object.create(null), out = groups.map(function (g) {
      if (!g || typeof g.name !== 'string' || !Array.isArray(g.items)) throw new Error(what + '分组格式无效');
      return { name: g.name, items: g.items.map(function (it) {
        if (!it || typeof it.name !== 'string' || !it.name.trim()) throw new Error(what + '项目格式无效');
        var item = { name: it.name, label: typeof it.label === 'string' && it.label ? it.label : it.name, cached: it.cached };
        all[item.name] = item;
        return item;
      }) };
    });
    if (!Object.keys(all).length) throw new Error(what + '列表为空');
    return { groups: out, byName: all };
  }
  function parseOptions(data) {
    if (!data || !data.services || !data.sources || data.sources.ipv4_only !== true) throw new Error('服务端未返回兼容的访问选项');
    var sv = parseGroups(data.services.groups, '服务'), so = parseGroups(data.sources.groups, '地区');
    var presets = data.services.presets == null ? [] : data.services.presets;
    if (!Array.isArray(presets)) throw new Error('服务预设格式无效');
    presets = presets.map(function (p) {
      if (!p || typeof p.name !== 'string' || !p.name.trim()) throw new Error('服务预设格式无效');
      var names = uniqueStrings(p.selected, '服务预设');
      return { name: p.name, label: typeof p.label === 'string' && p.label ? p.label : p.name,
        selected: names, usable: names.length > 0 && names.every(function (n) { return hasOwn(sv.byName, n); }) };
    });
    return { services: sv, sources: so, presets: presets, data: data.sources.data || {} };
  }
  function validateDraft(d, options) {
    if (!options) return '可选列表尚未加载，不能保存';
    if (d.services.mode !== 'all') {
      if (!d.services.selected.length) return '请至少选择一项服务，或选择「不限服务」';
      if (d.services.selected.some(function (n) { return !hasOwn(options.services.byName, n); })) return '有已失效或未知的服务，请移除后重新选择';
    }
    if (d.sources.mode === 'allowlist') {
      if (options.data && options.data.verified === false) return '来源 IP 数据完整性校验未通过，暂不能保存来源限制';
      if (!d.sources.provinces.length) return '请至少选择一个来源地区，或选择「不限来源」';
      if (d.sources.provinces.some(function (n) { return !hasOwn(options.sources.byName, n); })) return '有未知来源地区，请移除后重新选择';
    }
    return '';
  }
  function broadenings(before, after) {
    var a = [];
    if (before.services.mode !== 'all' && after.services.mode === 'all') a.push('服务限制将解除，可访问其他目标。');
    if (before.services.mode === 'allowlist' && after.services.mode === 'denylist') a.push('切换为禁止模式后，其他目标将不再受仅允许模式限制。');
    if (before.services.mode === 'denylist' && after.services.mode === 'allowlist') a.push('切换为仅允许模式后，原先禁止的目标可能被放行。');
    if (before.services.mode === 'denylist' && after.services.mode === 'denylist' &&
        before.services.selected.some(function (n) { return after.services.selected.indexOf(n) === -1; })) a.push('移除部分禁止服务后，原先匹配这些规则的流量可能不再被拦截。');
    if (before.sources.mode === 'allowlist' && after.sources.mode === 'all') a.push('来源限制将解除，不再按省份或 IPv6 限制连接。');
    if (after.services.mode === 'allowlist' && !before.services.dns && after.services.dns) a.push('将额外放行所有目标的 TCP/UDP 53 端口（DNS 兼容例外，并非仅匹配 DNS 协议）。');
    if (after.services.mode === 'allowlist' && !before.services.probes && after.services.probes) a.push('将额外放行连通性探测域名及后缀。');
    return a;
  }
  function byId(id) { return document.getElementById(id); }
  function visible(el, on) { el.classList.toggle('hidden', !on); }
  function still(s) { return current === s && s.token === serial; }
  function errorText(e) { return e && e.message ? e.message : '请求失败，请检查网络后重试'; }

  function request(url, method, body, revision) {
    var headers = body ? { 'Content-Type': 'application/json' } : undefined;
    if (revision) { headers = headers || {}; headers['If-Match'] = '"' + revision + '"'; }
    return fetch(url, { method: method || 'GET', cache: 'no-store', credentials: 'same-origin',
      headers: headers,
      body: body ? JSON.stringify(body) : undefined }).then(function (r) {
      if (r.status === 401) { location.replace('/login'); throw new Error('未登录'); }
      return r.text().then(function (text) {
        var d;
        try { d = text ? JSON.parse(text) : {}; } catch (_) { d = {}; }
        if (!r.ok) { var e = new Error(d.error || ('请求失败 ' + r.status)); e.status = r.status; e.code = d.error_code; throw e; }
        return d;
      });
    });
  }

  function renderStatus(s) {
    var parts = [];
    if (s.saving) parts.push('正在保存，请勿关闭。');
    else if (!s.original) parts.push('正在读取当前配置…');
    else {
      var st = s.status || {};
      var sourceLabels = { applied: '来源规则：已应用', pending: '来源规则：等待应用', error: '来源规则：应用失败' };
      // Older servers can report “unrestricted” even when a saved allowlist exists.
      // Never infer that a configured restriction is active (or absent) from that status.
      var src = hasOwn(sourceLabels, st.sources) ? sourceLabels[st.sources] :
        (s.original.sources.mode === 'allowlist' ? '来源地区：已设置限制（应用状态未确认）' :
          (!st.sources || st.sources === 'unrestricted' ? '连接来源：不限' : '来源规则：状态未确认'));
      // Report the saved configuration, not a claim about live routing.
      var svc = st.services === 'unavailable' ? '服务规则：不可用' :
        (s.original.services.mode === 'all' ? '服务访问：不限' :
          (st.services === 'configured' ? '服务访问：' + (s.original.services.mode === 'denylist' ? '禁止 ' : '仅允许 ') +
            s.original.services.selected.length + ' 个服务' : '服务规则：状态未确认'));
      parts.push(svc + ' · ' + src + '。');
      if (isDirty(s)) parts.push('正在编辑未保存的草稿；以上是上次确认的状态。');
      if (s.savedMessage) parts.push(s.savedMessage);
    }
    byId('access-status').textContent = parts.join(' ');
    var alerts = [];
    if (s.original && s.original.issues) alerts = alerts.concat(s.original.issues);
    if (Array.isArray(s.warnings)) alerts = alerts.concat(s.warnings.filter(function (w) { return typeof w === 'string' && w; }));
    if (s.status && s.status.sources === 'error') alerts.push('来源规则未确认生效，请检查策略状态并重试。');
    if (s.status && s.status.services === 'unavailable') alerts.push('服务规则不可用，请检查已选服务与服务状态。');
    if (s.conflict) alerts.push('服务器配置已变化，当前草稿未覆盖服务器。请复制需要的选择，关闭后重新打开核对。');
    if (s.options && s.options.data && s.options.data.verified === false) alerts.push('来源 IP 数据完整性校验未通过，不能保存来源限制。');
    alerts = alerts.filter(function (v, i) { return alerts.indexOf(v) === i; });
    var alert = byId('access-alert');
    alert.innerHTML = alerts.map(function (v) { return '<div>' + escapeHTML(v) + '</div>'; }).join('');
    visible(alert, alerts.length > 0);
    var problems = [];
    if (s.detailError) problems.push('配置读取失败：' + s.detailError);
    if (s.optionsError) problems.push('可选列表读取失败：' + s.optionsError);
    if (s.uncertain) problems.push('保存结果未确认；请核对服务器状态后再操作。');
    byId('access-load-error-text').textContent = problems.join(' ');
    visible(byId('access-load-error'), problems.length > 0);
    byId('access-retry').disabled = !!(s.loadingDetail || s.loadingOptions || s.saving || s.conflict);
    byId('access-retry').textContent = s.uncertain ? '核对服务器状态' : '重新加载';
  }
  function syncBase(s) {
    var ready = !!(s.original && s.draft && s.options && !s.loadingDetail && !s.loadingOptions && !s.detailError && !s.optionsError && !s.saving && !s.uncertain && !s.conflict);
    byId('access-fields').disabled = !ready;
    byId('access-body').setAttribute('aria-busy', (s.loadingDetail || s.loadingOptions || s.saving) ? 'true' : 'false');
    byId('access-save').disabled = !ready || !isDirty(s);
    byId('rule-data-open').disabled = !!s.saving;
    byId('access-refresh').disabled = !!(!s.original || s.loadingDetail || s.loadingOptions || s.saving || s.uncertain || s.conflict);
    byId('access-save').textContent = s.saving ? '保存中…' : '检查并保存';
    if (s.draft) {
      var d = s.draft;
      document.querySelectorAll('input[name="access-services-mode"]').forEach(function (el) { el.checked = el.value === d.services.mode; });
      document.querySelectorAll('input[name="access-sources-mode"]').forEach(function (el) { el.checked = el.value === d.sources.mode; });
      byId('access-dns').checked = d.services.mode !== 'denylist' && d.services.dns;
      byId('access-probes').checked = d.services.mode !== 'denylist' && d.services.probes;
      var allowlist = d.services.mode === 'allowlist';
      byId('access-dns').disabled = !allowlist;
      byId('access-probes').disabled = !allowlist;
      visible(byId('access-services-detail'), d.services.mode !== 'all');
      visible(byId('access-exceptions'), allowlist);
      visible(byId('access-allowlist-help'), allowlist);
      visible(byId('access-denylist-help'), d.services.mode === 'denylist');
      visible(byId('access-sources-detail'), d.sources.mode === 'allowlist');
    }
    renderStatus(s);
  }
  function itemLabel(map, n) { return hasOwn(map, n) ? map[n].label : n; }
  function chipHTML(name, map, kind, verified) {
    var known = hasOwn(map, name), label = itemLabel(map, name);
    var note = known ? '' : (verified ? '（未知或失效）' : '（待核对）');
    return '<span class="access-chip' + (known || !verified ? '' : ' unknown') + '">' + escapeHTML(label) +
      note + '<button type="button" data-remove-' + kind + '="' + escapeHTML(name) + '" aria-label="移除' + escapeHTML(label) + '">×</button></span>';
  }
  function renderChips(s) {
    if (!s.draft) return;
    var names = s.draft.services.selected, opts = s.options;
    var svMap = opts ? opts.services.byName : Object.create(null);
    var soMap = opts ? opts.sources.byName : Object.create(null);
    var pages = Math.max(1, Math.ceil(names.length / CHIP_PAGE_SIZE));
    s.chipPage = Math.min(s.chipPage, pages - 1);
    var slice = names.slice(s.chipPage * CHIP_PAGE_SIZE, (s.chipPage + 1) * CHIP_PAGE_SIZE);
    var html = slice.map(function (n) { return chipHTML(n, svMap, 'service', !!opts); }).join('');
    if (!names.length) html = '<span class="access-empty">尚未选择服务</span>';
    if (pages > 1) html += '<div class="access-chip-pages"><button type="button" data-chip-page="-1"' + (s.chipPage === 0 ? ' disabled' : '') + '>上一组</button><span>' + (s.chipPage + 1) + ' / ' + pages + '</span><button type="button" data-chip-page="1"' + (s.chipPage + 1 >= pages ? ' disabled' : '') + '>下一组</button></div>';
    byId('access-service-chips').innerHTML = html;
    byId('access-service-count').textContent = '已选 ' + names.length + ' 项服务';
    var provs = s.draft.sources.provinces;
    byId('access-source-chips').innerHTML = provs.length ? provs.map(function (n) { return chipHTML(n, soMap, 'source', !!opts); }).join('') : '<span class="access-empty">尚未选择来源地区</span>';
    byId('access-source-count').textContent = '已选 ' + provs.length + ' 个地区';
  }
  function renderPresets(s) {
    var host = byId('access-presets');
    if (!s.options || !s.options.presets.length) { host.innerHTML = ''; return; }
    host.innerHTML = '<b>快捷组合</b><small>可叠加；移除组合只移除其中的服务。</small>' + s.options.presets.map(function (p, i) {
      return '<div class="access-preset"><span>' + escapeHTML(p.label) + ' · ' + p.selected.length + ' 项' + (p.usable ? '' : '（不可用）') + '</span>' +
        '<button type="button" data-preset-add="' + i + '"' + (p.usable ? '' : ' disabled') + ' aria-label="添加' + escapeHTML(p.label) + '">添加</button>' +
        '<button type="button" data-preset-remove="' + i + '"' + (p.usable ? '' : ' disabled') + ' aria-label="移除' + escapeHTML(p.label) + '">移除</button></div>';
    }).join('');
  }
  function renderGroupSelect(s) {
    if (!s.options) return;
    var sel = byId('access-service-group');
    sel.innerHTML = '<option value="">全部分组</option>' + s.options.services.groups.map(function (g, i) {
      return '<option value="' + i + '">' + escapeHTML(g.name) + '</option>';
    }).join('');
    sel.value = s.serviceGroup;
  }
  function filteredServices(s) {
    var groups = s.options.services.groups, q = s.serviceQuery.trim().toLowerCase(), result = [], seen = Object.create(null);
    groups.forEach(function (g, i) {
      if (s.serviceGroup !== '' && String(i) !== s.serviceGroup) return;
      g.items.forEach(function (it) {
        if (q && (it.name + ' ' + it.label).toLowerCase().indexOf(q) < 0) return;
        if (!hasOwn(seen, it.name)) { seen[it.name] = true; result.push(it); }
      });
    });
    return result;
  }
  function renderServices(s) {
    if (!s.options || !s.draft) { byId('access-service-list').innerHTML = ''; byId('access-service-page').innerHTML = ''; return; }
    var items = filteredServices(s), pages = Math.max(1, Math.ceil(items.length / PAGE_SIZE));
    s.servicePage = Math.min(s.servicePage, pages - 1);
    var shown = items.slice(s.servicePage * PAGE_SIZE, (s.servicePage + 1) * PAGE_SIZE);
    byId('access-service-list').innerHTML = shown.length ? shown.map(function (it) {
      var checked = s.draft.services.selected.indexOf(it.name) >= 0;
      var sub = it.label !== it.name ? it.name : '';
      if (it.cached === false) sub += (sub ? ' · ' : '') + '未缓存';
      return '<label class="access-choice"><input type="checkbox" data-service="' + escapeHTML(it.name) + '"' + (checked ? ' checked' : '') + '><span><b>' + escapeHTML(it.label) + '</b>' + (sub ? '<small>' + escapeHTML(sub) + '</small>' : '') + '</span></label>';
    }).join('') : '<div class="access-empty">没有匹配的服务</div>';
    byId('access-service-page').innerHTML = '<button type="button" data-service-page="-1"' + (s.servicePage === 0 ? ' disabled' : '') + '>上一页</button>' +
      '<span>' + (items.length ? (s.servicePage + 1) + ' / ' + pages + ' 页 · ' + items.length + ' 项' : '0 项') + '</span>' +
      '<button type="button" data-service-page="1"' + (s.servicePage + 1 >= pages ? ' disabled' : '') + '>下一页</button>';
  }

  function renderSources(s) {
    if (!s.options || !s.draft) { byId('access-source-list').innerHTML = ''; return; }
    var q = s.sourceQuery.trim().toLowerCase(), parts = [];
    s.options.sources.groups.forEach(function (g, gi) {
      var shown = g.items.filter(function (it) { return !q || (it.name + ' ' + it.label).toLowerCase().indexOf(q) >= 0; });
      if (!shown.length) return;
      parts.push('<section class="access-source-group"><div class="access-group-head"><b>' + escapeHTML(g.name) + '</b>' +
        '<div><button type="button" data-source-add="' + gi + '" aria-label="添加整个' + escapeHTML(g.name) + '组">全组选入</button>' +
        '<button type="button" data-source-remove="' + gi + '" aria-label="移除整个' + escapeHTML(g.name) + '组">移除全组</button></div></div>' +
        '<div class="access-source-grid">' + shown.map(function (it) {
          var checked = s.draft.sources.provinces.indexOf(it.name) >= 0;
          return '<label class="access-choice"><input type="checkbox" data-source="' + escapeHTML(it.name) + '"' + (checked ? ' checked' : '') + '><span><b>' + escapeHTML(it.label) + '</b></span></label>';
        }).join('') + '</div></section>');
    });
    byId('access-source-list').innerHTML = parts.length ? parts.join('') : '<div class="access-empty">没有匹配的地区</div>';
    var data = s.options.data || {}, bits = [];
    if (typeof data.source === 'string' && data.source) bits.push('数据来源：' + data.source);
    if (typeof data.version === 'string' && data.version) bits.push('版本：' + data.version);
    if (typeof data.updated_at === 'string' && data.updated_at) bits.push('更新：' + data.updated_at);
    if (typeof data.source_commit === 'string' && data.source_commit) bits.push('数据版本：' + data.source_commit.slice(0, 12));
    if (data.verified === true) bits.push('内置数据完整性已校验（不代表归属实时准确）');
    if (data.verified === false) bits.push('内置数据完整性校验失败');
    byId('access-source-data').textContent = bits.join(' · ');
  }
  function render(s) {
    if (!still(s)) return;
    syncBase(s);
    renderChips(s);
    renderServices(s);
    renderSources(s);
  }
  function setError(s, message, focus) {
    if (!still(s)) return;
    var el = byId('access-error');
    el.textContent = message || '';
    visible(el, !!message);
    if (message && focus) {
      if (el.scrollIntoView) el.scrollIntoView({ block: 'nearest' });
      el.focus();
    }
  }
  function change(s) { s.savedMessage = ''; setError(s, ''); syncBase(s); renderChips(s); }
  function setNames(target, names, add) {
    names.forEach(function (name) {
      var i = target.indexOf(name);
      if (add && i < 0) target.push(name);
      if (!add && i >= 0) target.splice(i, 1);
    });
  }
  function updateCard(s, data, next) {
    var node = typeof findManageNode === 'function' ? findManageNode(s.id) : null;
    if (!node) return;
    if (data.node && typeof data.node === 'object') Object.assign(node, data.node);
    node.access = copyAccess(next);
    if (typeof renderManageNodes === 'function') renderManageNodes();
  }
  function readRevision(data) {
    if (!data || typeof data.revision !== 'string' || !data.revision) throw new Error('服务器未返回访问配置版本，禁止无条件覆盖，请更新服务端并重新读取');
    return data.revision;
  }
  function installDetail(s, data, verifying) {
    var next = parseAccess(data.access), revision = readRevision(data);
    var status = data.status && typeof data.status === 'object' ? data.status : {};
    var warnings = Array.isArray(data.warnings) ? data.warnings.slice() : [];
    if (typeof data.warning === 'string' && data.warning) warnings.push(data.warning);
    if (!s.original) {
      s.original = copyAccess(next); s.draft = copyAccess(next);
    } else if (verifying) {
      if (canonical(next) === canonical(s.draft)) {
        s.original = copyAccess(next); s.draft = copyAccess(next);
        s.savedMessage = '服务器当前配置与所显示的配置一致，请继续查看规则状态。';
      } else if (canonical(next) === canonical(s.original)) {
        s.original = copyAccess(next);
        s.savedMessage = isDirty(s) ? '服务器仍是上次配置；草稿保留，可检查后再次保存。' : '已刷新服务器配置和规则状态。';
      } else if (!isDirty(s)) {
        s.original = copyAccess(next); s.draft = copyAccess(next);
        s.savedMessage = '服务器配置已变化，显示内容已更新。';
      } else {
        s.conflict = true;
        s.savedMessage = '服务器返回了不同配置，请重新核对。';
      }
    }
    if (!s.conflict) s.revision = revision;
    s.status = status; s.warnings = warnings;
    updateCard(s, data, next);
  }
  function loadDetail(s, verifying) {
    var seq = ++s.detailSeq;
    s.loadingDetail = true; s.detailError = ''; syncBase(s);
    return request('/api/nodes/' + encodeURIComponent(s.id) + '/access').then(function (data) {
      if (!still(s) || seq !== s.detailSeq) return;
      installDetail(s, data, verifying);
      s.loadingDetail = false; s.uncertain = false; s.detailError = '';
      if (verifying) setError(s, '');
      render(s);
    }).catch(function (e) {
      if (!still(s) || seq !== s.detailSeq) return;
      s.loadingDetail = false;
      if (e.message !== '未登录') s.detailError = errorText(e);
      render(s);
    });
  }
  function loadOptions(s) {
    var seq = ++s.optionsSeq;
    s.loadingOptions = true; s.optionsError = ''; syncBase(s);
    return request('/api/access-options').then(function (data) {
      if (!still(s) || seq !== s.optionsSeq) return;
      s.options = parseOptions(data); s.loadingOptions = false; s.optionsError = '';
      renderGroupSelect(s); renderPresets(s); render(s);
    }).catch(function (e) {
      if (!still(s) || seq !== s.optionsSeq) return;
      s.loadingOptions = false;
      if (e.message !== '未登录') s.optionsError = errorText(e);
      render(s);
    });
  }
  function open(nodeId, trigger) {
    if (current) return;
    var node = typeof findManageNode === 'function' ? findManageNode(nodeId) : null;
    var s = current = { id: String(nodeId), token: ++serial, trigger: trigger || document.activeElement,
      original: null, draft: null, options: null, status: null, warnings: [], savedMessage: '',
      loadingDetail: false, loadingOptions: false, detailError: '', optionsError: '',
      detailSeq: 0, optionsSeq: 0, saving: false, uncertain: false, conflict: false,
      serviceQuery: '', sourceQuery: '', serviceGroup: '', servicePage: 0, chipPage: 0 };
    byId('access-node-name').textContent = node && node.name ? node.name : '节点 #' + s.id;
    byId('access-service-search').value = ''; byId('access-source-search').value = '';
    byId('access-service-group').innerHTML = '<option value="">全部分组</option>';
    byId('access-service-list').innerHTML = ''; byId('access-source-list').innerHTML = '';
    byId('access-service-chips').innerHTML = ''; byId('access-source-chips').innerHTML = '';
    byId('access-service-page').innerHTML = ''; byId('access-presets').innerHTML = '';
    byId('access-source-data').textContent = ''; setError(s, '');
    var drawer = byId('access-drawer');
    drawer.removeAttribute('inert'); drawer.setAttribute('aria-hidden', 'false');
    openDrawer('access-drawer');
    byId('access-close').focus();
    loadDetail(s, false); loadOptions(s);
  }
  function closeNow(s) {
    if (!still(s)) return;
    serial++; current = null;
    closeDrawer('access-drawer');
    var drawer = byId('access-drawer');
    drawer.setAttribute('inert', ''); drawer.setAttribute('aria-hidden', 'true');
    if (s.trigger && s.trigger.isConnected && typeof s.trigger.focus === 'function') s.trigger.focus();
  }
  var confirmCallback = null, confirmReturnFocus = null;
  function hideConfirm() {
    var mask = byId('access-confirm-mask'), dialog = byId('access-confirm');
    mask.classList.remove('on'); mask.setAttribute('aria-hidden', 'true'); dialog.classList.remove('on');
    var prev = confirmReturnFocus; confirmCallback = null; confirmReturnFocus = null;
    if (prev && prev.isConnected && typeof prev.focus === 'function') prev.focus();
  }
  function showConfirm(title, html, okText, callback) {
    confirmReturnFocus = document.activeElement; confirmCallback = callback;
    byId('access-confirm-title').textContent = title;
    byId('access-confirm-body').innerHTML = html;
    byId('access-confirm-ok').textContent = okText;
    byId('access-confirm-mask').classList.add('on'); byId('access-confirm-mask').setAttribute('aria-hidden', 'false');
    byId('access-confirm').classList.add('on'); byId('access-confirm').focus();
  }
  var ruleKinds = { services: '服务规则', provinces: '省份 IP 规则' };
  var ruleActions = { check: '检查更新', preview: '预览变更', apply: '应用候选', rollback: '回滚版本' };
  function ruleId(kind, part) { return 'rule-data-' + kind + '-' + part; }
  function ruleElement(kind, part) { return byId(ruleId(kind, part)); }
  function ruleList(value, valid) {
    // A nil list from the server represents an empty list.
    return value == null || (Array.isArray(value) && value.every(valid));
  }
  function ruleString(value) { return typeof value === 'string'; }
  function ruleCount(value) { return Number.isSafeInteger(value) && value >= 0; }
  function readRuleData(data) {
    Object.keys(ruleKinds).forEach(function (kind) {
      var state = data && data[kind];
      if (!state || !ruleString(state.active) || !ruleString(state.previous) ||
          (state.last_applied != null && !ruleString(state.last_applied)) ||
          (state.rollback_token != null && (!ruleString(state.rollback_token) || !/^[0-9a-f]{64}$/.test(state.rollback_token)))) {
        throw new Error('规则数据状态格式无效');
      }
      var c = state.candidate;
      if (c == null) return;
      if (!ruleString(c.id) || !c.id.trim() || !ruleString(c.revision) || !c.revision.trim() || typeof c.restart !== 'boolean' || typeof c.can_apply !== 'boolean' ||
          !ruleList(c.nodes, function (n) { return n && ruleString(n.id) && ruleString(n.name); }) ||
          !ruleList(c.skipped, ruleString) || !ruleList(c.omissions, function (d) {
            return d && ruleString(d.name) && Array.isArray(d.items) && d.items.every(function (item) {
              return item && ruleString(item.kind) && ruleCount(item.count);
            });
          }) || !ruleList(c.changes, function (d) {
            return d && ruleString(d.name) && ruleCount(d.added) && ruleCount(d.removed) &&
              ruleList(d.added_sample, ruleString) && ruleList(d.removed_sample, ruleString);
          })) throw new Error('候选规则数据格式无效');
    });
    return data;
  }
  function rulePreview(c) {
    var changes = (c.changes || []).map(function (d) {
      return '<li><b>' + escapeHTML(d.name) + '</b>：新增 ' + d.added + '，移除 ' + d.removed +
        (d.added_sample && d.added_sample.length ? '<small>新增示例：' + escapeHTML(d.added_sample.join('、')) + '</small>' : '') +
        (d.removed_sample && d.removed_sample.length ? '<small>移除示例：' + escapeHTML(d.removed_sample.join('、')) + '</small>' : '') + '</li>';
    });
    var omissions = (c.omissions || []).map(function (d) {
      var items = d.items.map(function (item) {
        var modifier = item.kind.indexOf('MODIFIER:') === 0;
        return (modifier ? '忽略修饰符 ' : '跳过指令 ') + escapeHTML(modifier ? item.kind.slice(9) : item.kind) + ' × ' + item.count;
      });
      return '<li><b>' + escapeHTML(d.name) + '</b>：' + items.join('、') + '</li>';
    });
    var nodes = (c.nodes || []).map(function (n) { return escapeHTML(n.name ? n.name + '（' + n.id + '）' : n.id); });
    return '<p><b>变更明细</b></p>' + (changes.length ? '<ul>' + changes.join('') + '</ul>' : '<p>无变更明细。</p>') +
      '<p><b>受影响节点（' + nodes.length + '）</b>：' + (nodes.join('、') || '无') + '</p>' +
      '<p><b>需要重启</b>：' + (c.restart ? '是，可能短暂中断连接' : '否') + '</p>' +
      (c.skipped && c.skipped.length ? '<p><b>不更新手工规则</b>：' + escapeHTML(c.skipped.join('、')) + '</p>' : '') +
      (omissions.length ? '<p><b>上游转换遗漏</b>（不是版本间的变更或覆盖范围）：</p><ul>' + omissions.join('') + '</ul>' : '') +
      (!c.can_apply ? '<p>没有文件需要应用。</p>' : '');
  }
  function renderRuleData(v) {
    byId('rule-data-status').textContent = v.message;
    var error = byId('rule-data-error');
    error.textContent = v.error; visible(error, !!v.error);
    byId('rule-data-refresh').disabled = !!v.busy;
    byId('rule-data-kinds').setAttribute('aria-busy', v.busy ? 'true' : 'false');
    Object.keys(ruleKinds).forEach(function (kind) {
      var state = v.data && v.data[kind], c = state && state.candidate;
      var shown = !!c && !!v.preview[kind];
      var services = kind === 'services';
      ruleElement(kind, 'active').textContent = state ? (state.active || (services ? '无统一的已核实版本' : '未设置')) : '—';
      if (services) ruleElement(kind, 'last-applied').textContent = state ? (state.last_applied || '无记录') : '—';
      ruleElement(kind, 'previous').textContent = state ? (state.previous || '无') : '—';
      ruleElement(kind, 'candidate').textContent = state ? (c ? c.revision : '无') : '—';
      ruleElement(kind, 'check').disabled = !!v.busy || !state;
      ruleElement(kind, 'preview').disabled = !!v.busy || !c;
      ruleElement(kind, 'preview').setAttribute('aria-expanded', String(shown));
      ruleElement(kind, 'apply').disabled = !!v.busy || !shown || !c.can_apply;
      ruleElement(kind, 'rollback').disabled = !!v.busy || !state || !state.previous || !state.rollback_token;
      var details = ruleElement(kind, 'details');
      details.innerHTML = shown ? rulePreview(c) : '';
      visible(details, shown);
    });
  }
  function fetchRuleData(s, body) {
    var v = s.rules;
    if (!v || v.busy) return;
    if (body && body.action !== 'check') s.rulesChanged = true; // An interrupted write may have taken effect.
    var action = body && ruleActions[body.action];
    var label = body && ruleKinds[body.kind] + '：';
    var status = byId('rule-data-status');
    if (body || document.activeElement === byId('rule-data-refresh')) status.focus();
    v.busy = body ? 'post' : 'get'; v.error = ''; v.preview = {};
    v.message = body ? label + '正在' + action + '…' : '正在读取规则数据…';
    renderRuleData(v);
    function finish(focus) {
      v.busy = ''; renderRuleData(v);
      if (document.activeElement === status && focus && !focus.disabled) focus.focus();
    }
    request('/api/rule-data', body ? 'POST' : 'GET', body).then(function (data) {
      if (!still(s) || s.rules !== v) return;
      v.data = readRuleData(data);
      v.message = body ? label + (body.action === 'check' ?
        (v.data[body.kind].candidate ? '检查完成，有候选版本可预览。' : '检查完成，没有候选版本。') : action + '成功。') : '已读取规则数据版本。';
      var next = body && body.action === 'check' && v.data[body.kind].candidate ? 'preview' : 'check';
      finish(body ? ruleElement(body.kind, next) : byId('rule-data-refresh'));
    }).catch(function (e) {
      if (!still(s) || s.rules !== v) return;
      v.data = null;
      if (e.code === 'rule_data_finalization_pending') {
        v.message = '规则数据已应用，事务收尾待确认。';
        v.error = '请管理员运行 sbx-core recover-access finish，完成后刷新版本状态。';
      } else {
        v.message = '规则数据状态未确认。';
        if (e.message !== '未登录') v.error = (body ? label + action + '未确认：' : '读取规则数据失败：') + errorText(e) + '。请刷新版本状态。';
      }
      finish(byId('rule-data-refresh'));
    });
  }
  function showRuleData(on) {
    visible(byId('rule-data-panel'), on);
    visible(byId('access-body'), !on);
    visible(byId('access-foot'), !on);
    byId('access-title').textContent = on ? '规则数据' : '访问控制';
    var close = byId('access-close');
    close.textContent = on ? '←' : '×';
    close.setAttribute('aria-label', on ? '返回访问控制' : '关闭访问控制');
  }
  function openRuleData() {
    var s = current;
    if (!s || s.rules || s.saving) return;
    s.rules = { data: null, preview: {}, message: '', error: '', busy: '' };
    showRuleData(true);
    byId('rule-data-panel').scrollTop = 0;
    byId('access-close').focus();
    fetchRuleData(s);
  }
  function backFromRuleData(s) {
    if (s.rules.busy === 'post') { byId('rule-data-status').focus(); return; }
    s.rules = null;
    showRuleData(false);
    byId('rule-data-open').focus();
    if (s.rulesChanged) {
      s.rulesChanged = false;
      loadOptions(s);
      if (!s.uncertain && !s.conflict) loadDetail(s, true);
    }
  }
  function chooseRuleAction(kind, action) {
    var s = current, v = s && s.rules;
    if (!v || v.busy || !v.data || !hasOwn(ruleKinds, kind)) return;
    var state = v.data[kind], c = state.candidate;
    if (action === 'preview' && c) { v.preview[kind] = !v.preview[kind]; renderRuleData(v); return; }
    var body = { kind: kind, action: action };
    if (action === 'check') { fetchRuleData(s, body); return; }
    var applying = action === 'apply';
    if (applying ? !(c && c.can_apply && v.preview[kind]) : (action !== 'rollback' || !state.previous || !state.rollback_token)) return;
    if (applying) body.id = c.id;
    else body.rollback_token = state.rollback_token; // bind to the exact generation shown in this confirmation
    var target = escapeHTML(applying ? c.revision : state.previous);
    var services = kind === 'services';
    var version = services ? (applying ? '应用候选 <b>' + target + '</b> 中可更新的服务规则；不改动手工规则。' :
      '将恢复本次确认的 <b>' + target + '</b>；仅恢复上次更新涉及的规则文件。') :
      escapeHTML(state.active || '未设置') + ' → <b>' + target + '</b>。';
    var html = '<p>' + ruleKinds[kind] + '：' + version + '</p>' +
      '<p>' + (applying ? (c.restart ? '此操作需要重启，可能短暂中断连接。' : '此操作将更新共享规则数据。') :
        '回滚可能影响使用此规则数据的节点。') + '</p>' +
      (applying && c.omissions && c.omissions.length ? '<p>请注意预览中列出的上游转换遗漏。</p>' : '');
    showConfirm('确认' + ruleActions[action] + '？', html, '确认' + ruleActions[action], function () {
      if (still(s) && s.rules === v && v.data && v.data[kind] === state) fetchRuleData(s, body);
    });
  }
  function bindRuleData() {
    var host = byId('rule-data-kinds');
    host.innerHTML = Object.keys(ruleKinds).map(function (kind) {
      function id(part) { return ruleId(kind, part); }
      return '<section class="access-section rule-data-card" aria-labelledby="' + id('title') + '">' +
        '<div class="access-section-head"><h4 id="' + id('title') + '">' + ruleKinds[kind] + '</h4></div>' +
        '<dl>' + (kind === 'services' ? '<dt>所选规则文件已核实版本</dt><dd id="' + id('active') + '"></dd>' +
          '<dt>上次应用候选（历史记录）</dt><dd id="' + id('last-applied') + '"></dd><dt>可回滚到</dt>' :
          '<dt>当前版本</dt><dd id="' + id('active') + '"></dd><dt>上一版本</dt>') + '<dd id="' + id('previous') + '"></dd>' +
        '<dt>候选版本</dt><dd id="' + id('candidate') + '"></dd></dl><div class="rule-data-actions">' +
        Object.keys(ruleActions).map(function (action) {
          var attrs = action === 'preview' ? ' aria-expanded="false" aria-controls="' + id('details') + '"' : '';
          return '<button type="button" class="access-refresh" disabled id="' + id(action) + '" aria-label="' + ruleKinds[kind] + '：' +
            ruleActions[action] + '" data-kind="' + kind + '" data-rule-action="' + action + '"' + attrs + '>' + ruleActions[action] + '</button>';
        }).join('') + '</div><div class="rule-data-preview hidden" id="' + id('details') + '"></div></section>';
    }).join('');
    host.addEventListener('click', function (e) {
      var el = e.target.closest('[data-rule-action]');
      if (el && !el.disabled) chooseRuleAction(el.dataset.kind, el.dataset.ruleAction);
    });
    byId('rule-data-open').addEventListener('click', openRuleData);
    byId('rule-data-refresh').addEventListener('click', function () { if (current) fetchRuleData(current); });
  }
  function requestClose() {
    var s = current; if (!s) return;
    if (s.rules) { backFromRuleData(s); return; }
    if (s.saving) { setError(s, '正在保存，请等待操作完成。', true); return; }
    if (isDirty(s) || s.uncertain) {
      showConfirm('放弃未保存的修改？', '<p>草稿不会写入服务器。' + (s.uncertain ? '上次保存结果尚未确认，关闭后请重新打开核对。' : '原有配置保持不变。') + '</p>', '放弃并关闭', function () { closeNow(s); });
    } else closeNow(s);
  }

  function describe(a, options) {
    var s = a.services, p = a.sources;
    function names(list, map) {
      var shown = list.slice(0, 6).map(function (n) { return itemLabel(map, n); }).join('、');
      return shown + (list.length > 6 ? ' 等共 ' + list.length + ' 项' : '');
    }
    var sv = s.mode === 'all' ? '不限服务' : (s.mode === 'denylist' ? '禁止 ' : '仅 ') + names(s.selected, options.services.byName);
    var so = p.mode === 'all' ? '不限来源' : '仅 ' + names(p.provinces, options.sources.byName);
    if (s.mode === 'allowlist') sv += '；DNS ' + (s.dns ? '放行' : '不放行') + '，探测 ' + (s.probes ? '放行' : '不放行');
    return { services: sv, sources: so };
  }
  function prepareSave() {
    var s = current;
    if (!s || s.saving || s.uncertain || s.conflict || !s.original || !s.options || s.loadingDetail || s.loadingOptions || s.detailError || s.optionsError) return;
    var invalid = validateDraft(s.draft, s.options);
    if (invalid) { setError(s, invalid, true); return; }
    if (!isDirty(s)) return;
    setError(s, '');
    var before = describe(s.original, s.options), after = describe(s.draft, s.options);
    var risks = broadenings(s.original, s.draft);
    var html = '<p><b>服务范围</b><br>' + escapeHTML(before.services) + ' → ' + escapeHTML(after.services) + '</p>' +
      '<p><b>连接来源</b><br>' + escapeHTML(before.sources) + ' → ' + escapeHTML(after.sources) + '</p>';
    if (risks.length) html += '<div class="access-confirm-warning"><b>请确认访问范围变化：</b><ul>' + risks.map(function (r) { return '<li>' + escapeHTML(r) + '</li>'; }).join('') + '</ul></div>';
    if (s.draft.services.mode === 'denylist') html += '<p>' + escapeHTML(byId('access-denylist-help').textContent) + '</p>';
    if (s.draft.sources.mode === 'allowlist') html += '<p>来源限制开启时，本节点 IPv6 来源及未知归属将被拒绝。</p>';
    showConfirm('确认保存访问控制', html, '确认保存', function () { performSave(s); });
  }
  function performSave(s) {
    if (!still(s) || s.saving) return;
    var submitted = payload(s.draft);
    s.saving = true; s.savedMessage = ''; setError(s, ''); syncBase(s);
    request('/api/nodes/' + encodeURIComponent(s.id) + '/access', 'PUT', submitted, s.revision).then(function (data) {
      if (!still(s)) return;
      var next = parseAccess(data.access), revision = readRevision(data);
      s.revision = revision;
      s.original = copyAccess(next); s.draft = copyAccess(next);
      s.status = data.status && typeof data.status === 'object' ? data.status : {};
      s.warnings = Array.isArray(data.warnings) ? data.warnings.slice() : [];
      if (typeof data.warning === 'string' && data.warning) s.warnings.push(data.warning);
      s.saving = false;
      s.savedMessage = canonical(next) === canonical(submitted) ? '配置已保存。' : '服务器返回的配置与提交值不同，请重新核对。';
      // 先用响应更新当前卡片，避免旧的 /api/nodes 缓存覆盖新配置。
      updateCard(s, data, next);
      render(s);
    }).catch(function (e) {
      if (!still(s)) return;
      s.saving = false;
      if (e.message === '未登录') return;
      if (e.status === 409) {
        s.conflict = true;
        setError(s, '保存冲突：服务器配置已变化，草稿已保留且没有覆盖新策略。请关闭后重新打开核对。', true);
        render(s); return;
      }
      // 超时、异常响应、回滚不完整都不能简单地显示“未保存”。
      s.uncertain = true;
      setError(s, '保存未确认：' + errorText(e) + '。草稿已保留，请先核对服务器状态。', true);
      render(s);
    });
  }
  function trapTab(e, host) {
    var elements = Array.prototype.slice.call(host.querySelectorAll('button, input, select, [tabindex]:not([tabindex="-1"])')).filter(function (el) {
      return !el.matches(':disabled') && !el.closest('.hidden') && el.getClientRects().length > 0;
    });
    if (!elements.length) { e.preventDefault(); host.focus(); return; }
    var i = elements.indexOf(document.activeElement);
    if (e.shiftKey && i <= 0) { e.preventDefault(); elements[elements.length - 1].focus(); }
    else if (!e.shiftKey && (i < 0 || i === elements.length - 1)) { e.preventDefault(); elements[0].focus(); }
  }
  function bind() {
    if (bound) return; bound = true;
    bindRuleData();
    byId('access-close').addEventListener('click', requestClose);
    byId('access-cancel').addEventListener('click', requestClose);
    byId('access-save').addEventListener('click', prepareSave);
    byId('access-refresh').addEventListener('click', function () { var s = current; if (s && !s.saving && !s.uncertain && !s.conflict) loadDetail(s, true); });
    byId('access-retry').addEventListener('click', function () {
      var s = current; if (!s || s.saving || s.conflict) return;
      if (s.uncertain) loadDetail(s, true);
      else if (s.detailError || !s.original) loadDetail(s, false);
      if (s.optionsError || !s.options) loadOptions(s);
    });
    byId('access-confirm-cancel').addEventListener('click', hideConfirm);
    byId('access-confirm-ok').addEventListener('click', function () {
      var fn = confirmCallback; hideConfirm(); if (fn) fn();
    });
    byId('access-confirm-mask').addEventListener('click', function (e) { if (e.target === this) hideConfirm(); });
    document.addEventListener('keydown', function (e) {
      if (!current) return;
      var confirmOpen = byId('access-confirm-mask').classList.contains('on');
      if (e.key === 'Escape') { e.preventDefault(); if (confirmOpen) hideConfirm(); else requestClose(); }
      else if (e.key === 'Tab') trapTab(e, confirmOpen ? byId('access-confirm') : byId('access-drawer'));
    });
    byId('access-fields').addEventListener('change', function (e) {
      var s = current, el = e.target; if (!s || !s.draft || !s.options || s.saving) return;
      if (el.name === 'access-services-mode') { s.draft.services.mode = el.value; change(s); return; }
      if (el.name === 'access-sources-mode') { s.draft.sources.mode = el.value; change(s); return; }
      if (el.id === 'access-dns' || el.id === 'access-probes') {
        if (s.draft.services.mode !== 'allowlist') return;
        s.draft.services[el.id === 'access-dns' ? 'dns' : 'probes'] = el.checked;
        change(s); return;
      }
      if (el.hasAttribute('data-service')) { setNames(s.draft.services.selected, [el.getAttribute('data-service')], el.checked); change(s); return; }
      if (el.hasAttribute('data-source')) { setNames(s.draft.sources.provinces, [el.getAttribute('data-source')], el.checked); change(s); return; }
      if (el.id === 'access-service-group') { s.serviceGroup = el.value; s.servicePage = 0; renderServices(s); }
    });
    var timer = null;
    byId('access-service-search').addEventListener('input', function (e) {
      var s = current, value = e.target.value; clearTimeout(timer);
      timer = setTimeout(function () { if (!s || !still(s)) return; s.serviceQuery = value; s.servicePage = 0; renderServices(s); }, 120);
    });
    byId('access-source-search').addEventListener('input', function (e) {
      var s = current; if (!s) return; s.sourceQuery = e.target.value; renderSources(s);
    });
    byId('access-service-clear').addEventListener('click', function () {
      var s = current; if (!s || !s.draft) return; s.draft.services.selected = []; s.chipPage = 0; change(s); renderServices(s);
    });
    byId('access-source-clear').addEventListener('click', function () {
      var s = current; if (!s || !s.draft) return; s.draft.sources.provinces = []; change(s); renderSources(s);
    });
    byId('access-service-chips').addEventListener('click', function (e) {
      var s = current, el = e.target.closest('button'); if (!s || !el || !s.draft) return;
      if (el.hasAttribute('data-remove-service')) { setNames(s.draft.services.selected, [el.getAttribute('data-remove-service')], false); change(s); renderServices(s); }
      else if (el.hasAttribute('data-chip-page')) { s.chipPage += Number(el.getAttribute('data-chip-page')); renderChips(s); }
    });
    byId('access-source-chips').addEventListener('click', function (e) {
      var s = current, el = e.target.closest('[data-remove-source]'); if (!s || !el || !s.draft) return;
      setNames(s.draft.sources.provinces, [el.getAttribute('data-remove-source')], false); change(s); renderSources(s);
    });
    byId('access-service-page').addEventListener('click', function (e) {
      var s = current, el = e.target.closest('[data-service-page]'); if (!s || !el) return;
      s.servicePage += Number(el.getAttribute('data-service-page')); renderServices(s);
    });
    byId('access-presets').addEventListener('click', function (e) {
      var s = current, el = e.target.closest('[data-preset-add], [data-preset-remove]'); if (!s || !el || !s.options || !s.draft) return;
      var add = el.hasAttribute('data-preset-add');
      var p = s.options.presets[Number(el.getAttribute(add ? 'data-preset-add' : 'data-preset-remove'))];
      if (!p || !p.usable) return;
      setNames(s.draft.services.selected, p.selected, add); change(s); renderServices(s);
    });
    byId('access-source-list').addEventListener('click', function (e) {
      var s = current, el = e.target.closest('[data-source-add], [data-source-remove]'); if (!s || !el || !s.options || !s.draft) return;
      var add = el.hasAttribute('data-source-add');
      var g = s.options.sources.groups[Number(el.getAttribute(add ? 'data-source-add' : 'data-source-remove'))];
      if (!g) return;
      setNames(s.draft.sources.provinces, g.items.map(function (it) { return it.name; }), add); change(s); renderSources(s);
    });
  }
  return { bind: bind, open: open, requestClose: requestClose, isOpen: function () { return !!current; }, summaries: summaries,
    _test: { parseAccess: parseAccess, parseOptions: parseOptions, payload: payload, canonical: canonical,
      validateDraft: validateDraft, broadenings: broadenings, summaries: summaries, setNames: setNames, escapeHTML: escapeHTML } };
})();
if (typeof module !== 'undefined' && module.exports) module.exports = AccessUI._test;
