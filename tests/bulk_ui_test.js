'use strict';
const assert=require('node:assert/strict');
const {JSDOM}=require('jsdom');
const code=require('fs').readFileSync(require('path').join(__dirname,'../internal/webui/static/bulk.js'),'utf8');
const tick=()=>new Promise(r=>setTimeout(r,10));
const dom=new JSDOM('<button id="bulk-nodes-open"></button><button id="bulk-forward-open"></button><div id="forward-list"></div>',{runScripts:'outside-only'});
const w=dom.window, q=s=>w.document.querySelector(s), clicks=s=>q(s).click();
w.HTMLDialogElement.prototype.showModal=function(){this.open=true;};
w.HTMLDialogElement.prototype.close=function(){this.open=false;this.dispatchEvent(new w.Event('close'));};
const changes=(s,v,event='change')=>{const t=q(s);t.value=v;t.dispatchEvent(new w.Event(event));};
const nodes=[1,2].map(id=>({id,name:'<b>test</b>'+id,port:100+id,protocol:'vless',ip_limit_max:33,access:{services:{mode:'all'},sources:{mode:'allowlist',provinces:['p'+id]}}}));
const rules=[1,2].map(id=>({id,name:'r'+id,protocol:'tcp',listen_host:'::',listen_port:900+id,target_host:'example.org',target_port:443,enabled:true}));
let writes=[],copied='',failure=false;
w.navigator.clipboard={writeText:async t=>copied=t};
w.toast=()=>{};w.copyText=w.navigator.clipboard.writeText;w.forwarding={rows:rules};
w.fetch=async(path,o)=>{
 const result=(data,status=200)=>({ok:status===200,status,json:async()=>data});
 if(o.body){writes.push([path,JSON.parse(o.body),o.headers]);return failure&&writes.length===1?result({error:'冲突'},409):result({ok:true});}
 if(path.endsWith('/access'))return result({revision:'R',access:nodes[1].access,node:nodes[1]});
 if(path.endsWith('/links'))return result({ipv4:'test://'+path,sing_box:{ipv4:{outbounds:[{tag:'tag'}]}}});
 return result({nodes,rules});
};
w.eval(code);
async function start(type,action){
 q('#bulk-close')?.click();writes=[];
 clicks('#bulk-'+type+'-open');await tick();changes('#bulk-action',action);clicks('#bulk-all');
}
async function run(){clicks('#bulk-run');assert.equal(writes.length,0);clicks('#bulk-confirm');await tick();}
(async()=>{
 await tick();
 q('#forward-list').innerHTML='<article data-forward-id="2"><div class="forward-actions"></div></article>';await tick();clicks('.bulk-copy');await tick();assert.match(copied,/902/);
 await start('nodes','rate');assert.equal(q('#bulk-list b'),null);
 failure=true;changes('#bulk-fields input','12');await run();
 assert.equal(writes.length,2);assert.equal(writes[0][1].mbps,12);assert.equal(writes[0][1].node.ip_limit_max,undefined);
 assert.match(q('#bulk-report').textContent,/成功 1，失败 1/);failure=false;
 await start('nodes','access');clicks('#bulk-list input');changes('#bulk-fields select','0');await run();
 assert.equal(writes[0][2]['If-Match'],'R');assert.equal(writes[0][1].sources.provinces[0],'p2');
 await start('nodes','dns');clicks('#bulk-fields input[type=checkbox]');await run();assert.equal(writes[0][1].dns,'');
 await start('nodes','links');clicks('#bulk-run');await tick();clicks('#bulk-report button');await tick();assert.equal(copied.split('\n').length,2);assert(!q('dialog').innerHTML.includes('test://'));
 let blob;w.URL.createObjectURL=b=>{blob=b;return 'blob:test';};w.HTMLAnchorElement.prototype.click=()=>{};w.URL.revokeObjectURL=()=>{};
 await start('nodes','export');clicks('#bulk-run');await tick();clicks('#bulk-report button');assert.equal(blob.type,'application/json');
 await start('forward','delete');changes('#bulk-sort','desc');assert.match(q('#bulk-list label').textContent,/902/);changes('#bulk-group','protocol');assert(q('#bulk-list button'));
 changes('#bulk-search','901','input');assert(q('#bulk-run').disabled);clicks('#bulk-all');clicks('#bulk-run');assert(q('#bulk-confirm').disabled);
 changes('#bulk-review input','我已确定','input');clicks('#bulk-confirm');await tick();assert.equal(writes.length,1);assert.equal(writes[0][1].rule.id,1);
 await start('forward','target');changes('#bulk-fields input','new.example.org');await run();assert.equal(writes[0][1].host,'new.example.org');assert(!('port' in writes[0][1]));
 await start('forward','add');changes('textarea','0 a 443');clicks('#bulk-run');assert.match(q('[role=alert]').textContent,/端口/);
 changes('textarea','888 example.org 443 tcp test\n889 2001:db8::1 443');await run();assert.equal(writes[1][1].listen_host,'::');assert.equal(writes[0][0],'/api/port-forwards');
 console.log('bulk UI tests passed');
})().catch(e=>{console.error(e);process.exitCode=1;}).finally(()=>w.close());
