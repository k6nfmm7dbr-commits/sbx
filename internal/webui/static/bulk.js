(() => {
  'use strict';
  const byId = id => document.getElementById(id);
  const endpoint = (host, port) => `${host.includes(':') ? `[${host}]` : host}:${port}`;
  const address = r => endpoint(r.listen_host,r.listen_port)+' → '+endpoint(r.target_host,r.target_port);
  const describe = r => `${r.name || '#'+r.id} · ${r.protocol} · ${r.listen_port ? address(r) : r.port}`;
  const assert = (ok,msg) => { if (!ok) throw Error(msg); };
  async function request(path, body, revision) {
    const options = {cache:'no-store',redirect:'error'};
    if (body) Object.assign(options,{method:revision?'PUT':'POST',headers:{'Content-Type':'application/json',...(revision?{'If-Match':revision}:{})},body:JSON.stringify(body)});
    const res = await fetch('/api/'+path,options);
    const data = await res.json().catch(()=>null);
    assert(res.ok && data,data?.error || `请求失败（${res.status}），请刷新核对`);
    return data;
  }
  function button(text,fn) {
    const b=document.createElement('button'); b.type='button'; b.className='mini-btn'; b.textContent=text; b.onclick=fn; return b;
  }
  function port(s) { assert(/^\d+$/.test(s) && +s>0 && +s<=65535,'端口须为 1–65535'); return +s; }
  function parseRule(line) {
    const [listen,host,target,proto='tcp+udp',...name]=line.trim().split(/\s+/);
    assert(host && target && ['tcp','udp','tcp+udp'].includes(proto),'请核对列数与协议');
    return {name:name.join(' '),protocol:proto,listen_port:port(listen),listen_host:host.includes(':')?'::':'0.0.0.0',target_host:host,target_port:port(target),policy:{mode:'all'}};
  }
  function open(nodes) {
    if (byId('bulk-dialog')) return;
    const d=document.createElement('dialog'); d.id='bulk-dialog'; d.setAttribute('aria-labelledby','bulk-title');
    const actions=nodes ? {pause:'暂停',enable:'启用',rate:'限速',access:'访问控制',dns:'DNS',links:'复制分享链接',export:'导出 sing-box JSON'} : {add:'批量新增',target:'修改目标',enable:'启用',pause:'停用',copy:'复制规则信息',delete:'删除'};
    d.innerHTML=`<header><strong id="bulk-title">${nodes?'节点':'转发'}批量管理</strong><button type="button" class="mini-btn" id="bulk-close">关闭</button></header>
      <form autocomplete="off"><select id="bulk-action" aria-label="操作"><option value="">选择操作…</option></select>
      <section id="bulk-pick"><input type="search" placeholder="搜索名称、协议、端口或地址" aria-label="搜索" id="bulk-search">
      <div class="bulk-line"><select aria-label="分组" id="bulk-group"><option value="">不分组</option><option value="protocol">按协议</option><option value="status">按状态</option>${nodes?'':'<option value="target_host">按目标</option>'}</select>
      <select aria-label="排序" id="bulk-sort"><option value="id">编号</option><option value="port">端口升序</option><option value="desc">端口降序</option><option value="name">名称</option></select>
      <button type="button" id="bulk-all" class="mini-btn">全选</button></div><div id="bulk-list"></div></section>
      <section id="bulk-fields"></section><p id="bulk-note"></p><p role="alert"></p>
      <button class="btn primary" id="bulk-run" disabled>继续</button></form>
      <section id="bulk-review" hidden></section><section id="bulk-report" hidden><strong role="status"></strong><ol></ol></section>`;
    document.body.append(d);
    const q=s=>d.querySelector(s), form=q('form'), action=q('#bulk-action'), fields=q('#bulk-fields'), list=q('#bulk-list'), run=q('#bulk-run'), report=q('#bulk-report'), review=q('#bulk-review'), close=q('#bulk-close');
    let rows=[],visible=[],busy=false;
    const chosen=new Set();
    close.onclick=()=>{if(!busy)d.close();};
    d.oncancel=e=>{if(busy)e.preventDefault();}; d.onclose=()=>{d.replaceChildren();d.remove();};
    d.showModal();
    for(const [key,label] of Object.entries(actions)) action.add(new Option(label,key));
    const status=r=>nodes?(r.paused?'暂停':'启用'):(r.policy_invalid?'隔离':r.enabled?'启用':'停用');
    const selected=()=>visible.filter(r=>chosen.has(r));
    function count(){
      const n=selected().length;
      q('#bulk-all').textContent=n && n===visible.length?'取消全选':'全选';
      run.textContent=action.value==='add'?'检查新增规则':`继续 · 已选 ${n} / ${visible.length}`;
      run.disabled=!action.value || (action.value!=='add' && !n);
    }
    function draw(){
      list.replaceChildren();
      const search=q('#bulk-search').value.trim().toLowerCase(),group=q('#bulk-group').value,sort=q('#bulk-sort').value;
      const key=r=>group==='status'?status(r):r[group]||'';
      const p=r=>r.port||r.listen_port;
      visible=rows.filter(r=>`${describe(r)} ${r.id} ${r.resolved_ip||''} ${status(r)}`.toLowerCase().includes(search));
      visible.sort((a,b)=>key(a).localeCompare(key(b)) || (sort==='name'?a.name.localeCompare(b.name):sort==='id'?a.id-b.id:(p(a)-p(b))*(sort==='desc'?-1:1)));
      if(!visible.length)list.textContent='暂无匹配项';
      let prev;
      for(const r of visible){
        const k=key(r);
        if(k && prev!==k)list.append(button(k+' · 选择本组',()=>toggle(visible.filter(x=>key(x)===k))));
        prev=k;
        const line=document.createElement('label'),box=document.createElement('input'); box.type='checkbox';box.checked=chosen.has(r);
        box.onchange=()=>{if(box.checked)chosen.add(r);else chosen.delete(r); count();};
        line.append(box,describe(r)+' · '+status(r)+(r.rate_limit_enabled?' · '+r.rate_limit_mbps+' Mbps':''));list.append(line);
      }
      count();
    }
    function toggle(items){const remove=items.every(r=>chosen.has(r));for(const r of items)chosen[remove?'delete':'add'](r);draw();}
    q('#bulk-all').onclick=()=>toggle(visible);
    q('#bulk-search').oninput=()=>{chosen.clear();draw();};
    q('#bulk-group').onchange=q('#bulk-sort').onchange=draw;
    const isRead=a=>['links','export','copy'].includes(a);
    action.onchange=()=>{
      const a=action.value;
      q('[role=alert]').textContent='';q('#bulk-pick').hidden=a==='add';
      fields.innerHTML=({
        add:'<label>每行：监听端口 目标地址 目标端口 [协议] [名称]<textarea required rows="5" placeholder="8080 example.org 443 tcp 网站&#10;8081 2001:db8::1 443 tcp+udp"></textarea></label>默认 TCP+UDP，域名默认 IPv4；监听所有接口，新增即启用，无访问限制。',
        target:'<label>目标地址<input required placeholder="IP 或域名"></label><label>目标端口<input placeholder="留空保留原端口" inputmode="numeric"></label>保留监听地址与地址族。',
        rate:'<label>限速 Mbps（0 解除）<input inputmode="numeric" required placeholder="0–100000"></label>',
        dns:'<label>公网 IP 或 HTTPS DoH 地址<input required placeholder="https://dns.google/dns-query"></label><label><input type="checkbox">恢复默认 DNS</label>逐节点重启服务，可能短暂断连。',
        access:'<label>使用以下节点作为模板<select required><option value="">选择模板…</option></select></label><select aria-label="覆盖范围"><option value="services">仅服务规则</option><option value="sources">仅来源地区</option><option value="both">服务及地区</option></select><p></p>将替换所选范围，可能中断连接。地区白名单会拒绝 IPv6 和未知地区。',
        links:'复制所有可用地址；无通用链接时使用 Surge 配置。',
        export:'每个节点优先 IPv4，其次 IPv6；仅导出 outbounds，Snell 不支持。自签名 TLS 可能未验证证书，请核对。',
        delete:'删除后无法恢复。'
      })[a]||'';
      if(a==='dns')q('#bulk-fields [type=checkbox]').onchange=e=>{fields.querySelector('input').disabled=e.target.checked;};
      if(a==='access'){
        const select=fields.querySelector('select');
        rows.forEach((r,i)=>{if(r.access && !r.access.issues?.length)select.add(new Option(describe(r),String(i)));});
        select.onchange=()=>{
          const x=rows[select.value]?.access;
          fields.querySelector('p').textContent=x?`服务 ${x.services.mode} ${(x.services.selected||[]).join('、')} · DNS ${x.services.dns?'开':'关'} · 探测 ${x.services.probes?'开':'关'}；地区 ${x.sources.mode} ${(x.sources.provinces||[]).join('、')}`:'';
        };
      }
      q('#bulk-note').textContent=isRead(a)?(nodes?'含节点凭据，请妥善保管。':'仅复制端点和协议，不包含访问策略。'):'逐项执行，失败不自动回滚，已成功的操作不可批量撤销。';count();
    };
    function plan(a){
      const inputs=Array.from(fields.querySelectorAll('input'),i=>i.value.trim()),data={action:a};
      let items=selected(),detail='';
      if(a==='add'){
        const lines=q('textarea').value.trim().split(/\r?\n/).filter(l=>l.trim());
        assert(lines.length<=100,'每批最多新增 100 条');
        items=lines.map((line,i)=>{try{return parseRule(line);}catch(e){throw Error(`第 ${i+1} 行：${e.message}`);}});
        detail='监听所有接口，立即启用，不限制来源。';
      }
      assert(items.length,'请选择项目或填写新增规则');
      if(a==='target'){
        assert(inputs[0]&&!/\s/.test(inputs[0]),'请输入目标地址');data.host=inputs[0];if(inputs[1])data.port=port(inputs[1]);detail=data.host+' · '+(data.port||'端口不变');
      }
      if(a==='rate'){
        assert(/^\d+$/.test(inputs[0]) && +inputs[0]<=100000,'请输入 0–100000 的整数');data.mbps=+inputs[0];detail=data.mbps?data.mbps+' Mbps':'解除限速';
      }
      if(a==='dns'){
        const reset=fields.querySelector('[type=checkbox]').checked;
        assert(reset || inputs[0],'请填写 DNS 地址');data.dns=reset?'':inputs[0];detail=data.dns||'恢复默认 DNS';
      }
      let template,scope;
      if(a==='access'){
        const [sel,mode]=fields.querySelectorAll('select');template=rows[sel.value]?.access;scope=mode.value;
        assert(template,'请选择模板');detail=mode.selectedOptions[0].text+' · '+fields.querySelector('p').textContent;
      }
      async function apply(r,output){
        if(a==='add')return request('port-forwards',r);
        if(a==='copy'){output.push(describe(r));return;}
        const path='nodes/'+r.id;
        if(a==='access'){
          const latest=await request(path+'/access');
          assert(latest.revision && latest.node.port===r.port && latest.node.protocol===r.protocol && !latest.access.issues?.length && JSON.stringify(latest.access)===JSON.stringify(r.access),'访问配置已变化或异常，请重新核对');
          const desired={...latest.access};
          for(const part of ['services','sources']) if(scope===part || scope==='both')desired[part]=template[part];
          return request(path+'/access',desired,latest.revision);
        }
        if(isRead(a)){
          const x=await request(path+'/links');
          if(a==='links'){
            const lines=[x.ipv4,x.ipv6].filter(Boolean); if(!lines.length)lines.push(...(x.surge||[]));assert(lines.length,'无分享链接');output.push(...lines);
          }else{
            const outbound=(x.sing_box?.ipv4||x.sing_box?.ipv6)?.outbounds?.[0];assert(outbound,'无可用 sing-box 配置');output.push({...outbound,tag:`${outbound.tag||r.name}-${r.id}`});
          }
          return;
        }
        const {id,port,protocol,paused,rate_limit_enabled,rate_limit_mbps,node_dns}=r;
        return request('bulk',{...data,...(nodes?{node:{id,port,protocol,paused,rate_limit_enabled,rate_limit_mbps,node_dns}}:{rule:r})});
      }
      return {items,detail,apply};
    }
    function offer(a,output){
      const text=a==='export'?JSON.stringify({outbounds:output},null,2):output.join('\n');
      const btn=button(a==='export'?'下载 JSON':'复制全部',async()=>{
        try{
          if(a==='export'){
            const link=document.createElement('a');link.download='sbx-outbounds.json';link.href=URL.createObjectURL(new Blob([text],{type:'application/json'}));
            report.append(link);link.click();link.remove();setTimeout(()=>URL.revokeObjectURL(link.href),3000);btn.textContent='已请求下载';
          }else{
            if(navigator.clipboard)await navigator.clipboard.writeText(text);
            else {const t=document.createElement('textarea'); t.value=text; report.append(t);t.select();try{assert(document.execCommand('copy'),'复制失败');}finally{t.remove();}}
            btn.textContent='已复制';
          }
        }catch{
          const t=document.createElement('textarea');t.readOnly=true;t.value=text;btn.replaceWith('请手动复制',t);t.select();
        }
      });report.append(btn);
    }
    async function execute(a,{items,apply}){
      if(busy)return;
      close.disabled=busy=true;review.hidden=form.hidden=true;report.hidden=false;report.scrollTop=0;
      const status=report.querySelector('strong'), log=report.querySelector('ol'),output=[];
      let ok=0;
      for(const r of items){
        status.textContent=`处理中 ${log.children.length+1} / ${items.length}`;
        const li=document.createElement('li');li.textContent=describe(r);log.append(li);
        try{
          const result=await apply(r,output);ok++;
          li.append(' · 成功'+(result?.warning?' · '+result.warning:''));
        }catch(e){li.className='bulk-error';li.append(' · 失败：'+e.message);}
      }
      status.textContent=`${actions[a]} · 成功 ${ok}，失败 ${items.length-ok}。`+(isRead(a)?(nodes?'含凭据，请妥善保管。':''):'逐项提交，不可自动回滚；请求中断请刷新核对。');
      close.disabled=busy=false;
      if(output.length)offer(a,output);
      report.append(button('重新管理',()=>{d.addEventListener('close',()=>open(nodes),{once:true});d.close();}));
      if(!isRead(a)){
        const reload=nodes?window.refreshAfterNodeMutation:window.forwardLoad;
        if(reload)Promise.resolve().then(reload).catch(()=>status.append(' 请手动刷新列表。'));
      }
    }
    form.onsubmit=e=>{
      e.preventDefault();if(run.disabled||busy||form.hidden)return;
      const a=action.value;
      try{
        const task=plan(a);
        if(isRead(a)){execute(a,task);return;}
        form.hidden=true;review.hidden=false;
        review.innerHTML='<strong></strong><p></p><ol></ol><p>逐项执行，失败不自动回滚。请核对后继续。</p>';
        review.querySelector('strong').textContent=`${actions[a]} · ${task.items.length} 项`;
        review.querySelector('p').textContent=task.detail;
        for(const r of task.items){const li=document.createElement('li');li.textContent=describe(r);review.querySelector('ol').append(li);}
        const yes=button('确认'+actions[a],()=>execute(a,task));yes.id='bulk-confirm';
        if(a==='delete'){
          const t=document.createElement('input');t.placeholder='输入“我已确定”以永久删除';t.autocomplete='off';review.append(t);yes.disabled=true;yes.classList.add('danger');t.oninput=()=>yes.disabled=t.value!=='我已确定';
        }
        review.append(button('返回修改',()=>{review.hidden=true;form.hidden=false;}),yes);review.scrollTop=0;
      }catch(err){q('[role=alert]').textContent=err.message;}
    };
    list.textContent='正在加载…';action.disabled=true;
    request(nodes?'nodes':'port-forwards?view=selector').then(v=>{
      if(!d.isConnected)return;
      assert(!v.syncing,'正在同步，请稍后重试');rows=(nodes?v.nodes:v.rules)||[];
      assert(rows.every(x=>Number.isSafeInteger(x.id)&&x.id>0),'编号无效，请检查配置');
      draw();action.disabled=false;action.onchange();
    }).catch(e=>{list.textContent='加载失败：'+e.message;});
  }
  function bind(){
    for(const nodes of [true,false])byId(nodes?'bulk-nodes-open':'bulk-forward-open')?.addEventListener('click',()=>open(nodes));
    const box=byId('forward-list');if(!box)return;
    function attach(){
      for(const slot of box.querySelectorAll('.forward-actions')){
        if(slot.querySelector('.bulk-copy'))continue;
        const b=button('复制',async e=>{
          e.stopPropagation();const id=slot.closest('[data-forward-id]').dataset.forwardId;
          const r=window.forwarding?.rows.find(x=>String(x.id)===id);
          try{await window.copyText(describe(r));window.toast('已复制转发信息');}catch{window.toast('复制失败，请使用批量管理');}
        });b.classList.add('bulk-copy');slot.append(b);
      }
    }
    new MutationObserver(attach).observe(box,{childList:true});attach();
  }
  if(document.readyState==='loading')document.addEventListener('DOMContentLoaded',bind);else bind();
})();
