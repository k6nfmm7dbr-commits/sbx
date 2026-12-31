(function(){'use strict';
var tg=window.Telegram&&window.Telegram.WebApp, initData=tg&&tg.initData||new URLSearchParams(location.hash.slice(1)).get('tgWebAppData')||'';
if(tg){tg.ready();tg.expand();}
var $=function(id){return document.getElementById(id)}, esc=function(v){return String(v==null?'—':v).replace(/[&<>"']/g,function(c){return {'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]})};
function fmt(n){n=Number(n)||0;if(n<1024)return n+' B';var u=['KB','MB','GB','TB'],i=-1;do{n/=1024;i++}while(n>=1024&&i<3);return n.toFixed(n<10?1:0)+' '+u[i]}
function api(path){var h={'Accept':'application/json'};if(initData)h.Authorization='TMA '+initData;return fetch(path,{headers:h,credentials:'omit'}).then(function(r){if(!r.ok)throw Error('请求失败（HTTP '+r.status+'）');return r.json()})}
function showError(e){$('error').textContent=e.message||'加载失败';$('error').hidden=false}
function render(d){var s=d.summary||{},l=d.live||{},rate=Number(l.rate||s.rate||0);$('rate').textContent=fmt(rate)+'/s';$('up').textContent=fmt(l.up||l.upload||0)+'/s';$('down').textContent=fmt(l.down||l.download||0)+'/s';$('today').textContent=fmt(s.today_total||s.today||s.day_total);$('total').textContent=fmt(s.all_total||s.total);$('tcp').textContent=String(l.tcp||l.connections_tcp||s.tcp||0);$('udp').textContent=String(l.udp||l.connections_udp||s.udp||0);var nodes=s.nodes||d.nodes||[];$('node-count').textContent=nodes.length+' 个';$('nodes').innerHTML=nodes.length?nodes.map(function(n){return '<li class="node"><span><i class="dot '+(n.paused?'off':'')+'"></i>'+esc(n.name||('节点 '+n.id))+'</span><span class="muted">'+(n.paused?'已暂停':'运行中')+'</span></li>'}).join(''):'<li class="muted">暂无节点</li>'}
function renderDays(days) {
  var host=$('daily');host.replaceChildren();
  var rows=days.slice(-7).reverse();
  if(!rows.length){host.textContent='暂无记录';return;}
  function total(row){return Math.max(0,(Number(row.rx)||0)+(Number(row.tx)||0));}
  var max=Math.max(1,...rows.map(total));
  rows.forEach(function(x){
    var row=document.createElement('div'), label=document.createElement('span');
    var bar=document.createElement('i'), value=document.createElement('b');
    row.className='day';label.textContent=x.day||x.date||'—';bar.className='bar';
    bar.style.width=Math.max(2,total(x)/max*100)+'%';value.textContent=fmt(total(x));
    row.append(label,bar,value);host.append(row);
  });
}
function load(){
  $('error').hidden=true;
  api('/api/telegram/status?stats=1').then(function(a){
    render({summary:a,live:a});$('user').textContent=a.ready?'服务就绪':'服务未就绪';
    renderDays(a.days||[]);
    if(tg&&tg.initDataUnsafe&&tg.initDataUnsafe.user)$('user').textContent='你好，'+(tg.initDataUnsafe.user.first_name||'用户');
  }).catch(showError);
}
$('refresh').addEventListener('click',load);load();
})();
