(function () {
  'use strict';
  const open = document.getElementById('backup-open');
  if (!open) return;
  const d = document.createElement('dialog');
  d.id = 'backup-sheet';
  d.setAttribute('aria-labelledby','bk-title');
  d.innerHTML = `<div><strong id="bk-title">备份与恢复</strong><button id="bk-close">完成</button></div>
    <section><div><b>本机快照</b><button id="bk-create">立即备份</button></div>
    <p>节点与凭据、sing-box 配置、默认证书、节点策略、转发规则、流量历史。含敏感数据，仅本机保存，单份 ≤ 32 MiB。</p>
    <div><select aria-label="定时备份频率" id="bk-hours"><option value="0">关闭定时</option><option value="6">每 6 小时</option><option value="24">每天</option><option value="168">每周</option></select>
    <label>保留 <input aria-label="定时保留份数" id="bk-keep" type="number" min="1" max="10"> 份</label><button id="bk-save">保存计划</button></div><p id="bk-next"></p></section>
    <section><details id="bk-transfer"><summary>跨机迁移 · 仅流量历史</summary>
    <p>仅通过 HTTPS 或本机 SSH 隧道操作。输入独立口令后选择快照导出，或导入可信 .sbx 文件。口令遗失无法找回。</p>
    <input id="bk-pass" aria-label="加密口令" type="password" placeholder="至少 12 个字符" autocomplete="new-password">
    <div><input id="bk-file" type="file" accept=".sbx" aria-label="选择加密文件"><button id="bk-import">导入历史</button></div></details></section>
    <div><b>备份记录</b><button id="bk-refresh">刷新</button></div>
    <p role="status"></p><div id="bk-list"></div>`;
  document.body.append(d);
  const q = s => d.querySelector(s), note = q('[role=status]');
  let busy = false;
  async function run(fn) {
    if (busy) return;
    busy = true;
    d.setAttribute('aria-busy','true');
    note.textContent = '正在处理…';
    try { note.textContent = await fn() || ''; }
    catch (e) { note.textContent = e.message; }
    finally { busy = false; d.removeAttribute('aria-busy'); }
  }
  async function request(path, data) {
    const file = path === '/import';
    const r = await fetch('/api/backups'+path, data ? {method:'POST', headers:{'Content-Type':file?'application/octet-stream':'application/json'},body:file?data:JSON.stringify(data)} : {cache:'no-store'});
    if (!r.ok) throw new Error((await r.json()).error || '操作失败');
    return path === '/export' ? r.blob() : r.json();
  }
  function password() {
    q('#bk-transfer').open = true;
    const field = q('#bk-pass');
    if (!window.isSecureContext && !['localhost','127.0.0.1','[::1]'].includes(location.hostname)) throw new Error('请通过 HTTPS 或 SSH 隧道迁移');
    if (Array.from(field.value).length < 12) { field.focus(); throw new Error('请输入至少 12 个字符的独立口令'); }
    const value = field.value; field.value = ''; return value;
  }
  function el(parent,tag,text) {
    const child = document.createElement(tag); child.textContent = text || ''; parent.append(child); return child;
  }
  function row(x) {
    const id = x.ID;
    if (!/^[mair][a-f0-9]{64}$/.test(id)) return;
    const item = el(q('#bk-list'),'section');
    const head = el(item,'div');
    el(head,'b',({m:'手动',a:'定时',i:'导入历史',r:'回滚点'})[id[0]] + ' · '+id.slice(1,9));
    el(head,'small',(x.Size/1024).toFixed(1)+' KiB');
    el(item,'p',new Date(x.Time).toLocaleString());
    const ops = el(item,'div');
    function button(name,fn) {el(ops,'button',name).onclick = () => run(fn);}
    button('验证',async () => { await request('/verify',{id}); return '摘要与格式校验通过 · '+id.slice(1,9); });
    button('导出历史',async () => {
      const data = await request('/export',{id,password:password()});
      const a = el(d,'a'); a.href = URL.createObjectURL(data); a.download = 'history-'+id.slice(1,9)+'.sbx'; a.click(); a.remove();
      setTimeout(()=>URL.revokeObjectURL(a.href),30000); return '已生成加密历史文件';
    });
    const plan = el(item,'article'); plan.hidden = true;
    button('恢复',()=>{plan.hidden = !plan.hidden;});
    if (id[0] !== 'r') button('删除',async () => {
      if (!confirm('永久删除快照 '+id.slice(1,9)+'？')) return;
      await request('/delete',{id}); await load(); return '已删除';
    });
    el(plan,'p','一次仅替换所选范围。SSH 停止 sbx-panel 和 sing-box 后执行；先建回滚点，不自动启动服务。');
    const line = el(plan,'div'), scope = el(line,'select'); scope.setAttribute('aria-label','恢复范围');
    if (id[0] !== 'i') {el(scope,'option','节点配置与策略').value='config';el(scope,'option','转发规则').value='forward';}
    el(scope,'option','数据库 · 流量历史').value='db';
    const generate = el(line,'button','生成恢复计划'), cmd = el(plan,'code');
    scope.onchange=()=>{cmd.textContent='';};
    generate.onclick=()=>run(async()=>{
      const val = scope.value; const result = await request('/restore',{id,scope:val});
      if(scope.value===val && result.command==='sbx --restore '+id+' '+val) cmd.textContent=result.command;
    });
  }
  async function load() {
    const {items,plan} = await request('');
    q('#bk-hours').value = plan.Hours; q('#bk-keep').value = plan.Keep;
    q('#bk-next').textContent = plan.Hours ? (plan.Failed?'上次失败，重试：':'下次备份：') + new Date(plan.Next*1000).toLocaleString() : '定时关闭 · 仅面板运行时执行';
    q('#bk-list').replaceChildren(); items.forEach(row);
    if (!items.length) el(q('#bk-list'),'p','还没有备份');
  }
  q('#bk-refresh').onclick = ()=>run(load);
  q('#bk-save').onclick = ()=>run(async()=>{
    await request('/schedule',{hours:+q('#bk-hours').value,keep:+q('#bk-keep').value});await load();return '计划已保存';
  });
  q('#bk-create').onclick = ()=>run(async()=>{await request('',{});await load();return '已创建快照';});
  q('#bk-import').onclick = ()=>run(async()=>{
    const file = q('#bk-file').files[0];if (!file || file.size > 32*1024*1024+64) throw new Error('请选择不超过限制的 .sbx 文件');
    const key = new TextEncoder().encode(password());
    await request('/import',new Blob([new Uint8Array([key.length>>8,key.length&255]),key,file]));
    q('#bk-file').value='';await load();return '历史已导入，尚未恢复';
  });
  q('#bk-close').onclick = ()=>d.close();
  d.onclose=()=>{q('#bk-pass').value='';q('#bk-file').value='';};
  open.addEventListener('click',()=>{d.showModal();run(load);});
})();
