(() => {
  'use strict';
  function bind() {
    const open = document.getElementById('iprecord-open');
    if (!open || document.getElementById('iprecord-dialog')) return;
    const d = document.createElement('dialog');
    d.id = 'iprecord-dialog';
    d.setAttribute('aria-labelledby', 'ipr-title');
    d.innerHTML = `<div class="ipr-bar"><strong id="ipr-title">在线 IP 历史</strong><button type="button" id="ipr-close">完成</button></div>
      <div class="ipr-main"><fieldset disabled>
        <div class="ipr-panel">
          <div class="ipr-line"><label><input type="checkbox" id="ipr-enabled">记录历史</label><label><input type="checkbox" id="ipr-tg">Telegram 提醒</label><button id="ipr-save">保存设置</button></div>
          <p>默认关闭。开启后每 30 秒采样节点和转发，完整 IP、来源编号、省份、时间和备注保存在服务器数据库，关闭后不再采样，历史不自动清除。连续采样估算时长，短连接可能遗漏。</p>
          <p>陌生指该编号下首次记录、尚未确认的地址，不代表入侵。开启 Telegram 后会向已配置用户发送新地址及来源编号（每轮最多 20 条）。确认不改变访问权限；只有转发支持来源 IP 名单。</p>
        </div>
        <div class="ipr-line"><select aria-label="来源" id="ipr-kind"><option value="">全部来源</option><option value="node">节点</option><option value="forward">转发</option></select><label><input type="checkbox" id="ipr-new">仅陌生</label><button id="ipr-refresh">刷新</button></div>
        <div id="ipr-rows"></div>
        <div class="ipr-line"><button id="ipr-prev">上一页</button><span id="ipr-page"></span><button id="ipr-next">下一页</button></div>
      </fieldset><div id="ipr-msg" role="status"></div></div>`;
    document.body.append(d);
    const get = id => d.querySelector('#ipr-' + id);
    const field = d.querySelector('fieldset'), enabled = get('enabled'), tg = get('tg');
    let page = 1, config, busy = false;
    async function request(path, body) {
      const options = {cache:'no-store', credentials:'same-origin'};
      if (body) Object.assign(options, {method:'POST', headers:{'Content-Type':'application/json'}, body:JSON.stringify(body)});
      const res = await fetch('/api/ip-records' + path, options);
      const data = await res.json();
      if (!res.ok) throw new Error(data.error || '请求失败');
      return data;
    }
    function add(parent, tag, text) {
      const el = document.createElement(tag);
      el.textContent = text;
      parent.append(el);
      return el;
    }
    function row(x) {
      const card = add(get('rows'), 'article', '');
      card.className = 'ipr-panel';
      add(card, 'strong', x.ip);
      if(config.enabled)add(card,'small',x.online?' · 在线':' · 未观测到');
      if (x.new) add(card, 'mark', '陌生');
      add(card, 'p', `${x.kind === 'node' ? '节点' : '转发'} #${x.source} · ${x.province || '省份未知'} · 约 ${Math.floor(x.seconds/3600)} 时 ${Math.floor(x.seconds%3600/60)} 分 ${x.seconds%60} 秒`);
      const date = n => new Date(n * 1000).toLocaleString();
      add(card, 'p', `首次 ${date(x.first)}　最近 ${date(x.last)}`);
      if (x.note) add(card, 'div', x.note);
      const line = add(card, 'div', '');
      line.className = 'ipr-line';
      add(line, 'button', x.new ? '确认 / 备注' : '修改备注').onclick = () => {
        const note = window.prompt('保存将标记为已确认。备注最多 120 字，可留空。', x.note);
        if (note !== null) load('/review', {id:x.id, note, old:x.note});
      };
      if (['allowlist','denylist'].includes(x.action)) {
        const label = x.action === 'allowlist' ? '加入允许名单' : '加入禁止名单';
        add(line, 'button', label).onclick = () => {
          if (window.confirm(`转发 #${x.source}：将 ${x.ip} ${label}？这将修改来源访问控制，保留已有条目和其他限制。共享 IP 可能影响多人。`)) load('/list',{id:x.id, action:x.action, revision:x.revision});
        };
      }
    }
    async function load(path, body) {
      if (busy) return;
      busy = field.disabled = true;
      get('msg').textContent = '正在加载…';
      try {
        if (path) await request(path, body);
        const data = await request(`?page=${page}&kind=${get('kind').value}&new=${+get('new').checked}`);
        config = data.config;
        enabled.checked = config.enabled;
        tg.checked = config.telegram;
        tg.disabled = !enabled.checked;
        get('rows').replaceChildren();
        data.records.forEach(row);
        if (!data.records.length) add(get('rows'), 'p', '暂无匹配的历史记录');
        get('prev').disabled = page === 1;
        get('next').disabled = !data.more;
        get('page').textContent = `第 ${page} 页`;
        get('msg').textContent = path ? '已保存' : '';
      } catch (err) {
        get('msg').textContent = '请刷新核对：' + err.message;
      } finally {
        busy = field.disabled = false;
        get('save').disabled = !config;
      }
    }
    enabled.onchange = () => {tg.disabled = !enabled.checked; if (tg.disabled) tg.checked = false;};
    get('save').onclick = () => load('/config', {enabled:enabled.checked, telegram:tg.checked, revision:config.revision});
    get('kind').onchange = get('new').onchange = () => {page = 1; load();};
    get('prev').onclick = () => {page--; load();};
    get('next').onclick = () => {page++; load();};
    get('refresh').onclick = () => load();
    get('close').onclick = () => d.close();
    open.addEventListener('click', () => {d.showModal(); if (!busy) {page = 1; load();}});
  }
  if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', bind);
  else bind();
})();
