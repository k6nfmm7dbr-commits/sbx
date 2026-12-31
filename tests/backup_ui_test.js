'use strict';
const {JSDOM} = require('jsdom');
const fs = require('node:fs');
const assert = require('node:assert/strict');
const {window:w} = new JSDOM('<button id="backup-open"></button>',{url:'https://localhost',runScripts:'outside-only'});
w.HTMLDialogElement.prototype.showModal=function(){this.open=true;};
w.HTMLDialogElement.prototype.close=function(){this.open=false;this.dispatchEvent(new w.Event('close'));};
const id='m'+'a'.repeat(64), imported='i'+'b'.repeat(64), calls=[];
w.fetch=async(path,options)=>{
  const args=JSON.parse(options.body||'{}');calls.push([path,args]);
  const result=path.endsWith('restore')?{command:`sbx --restore ${args.id} ${args.scope}`}:{items:[id,imported,'<img src=x>'].map(ID=>({ID,Size:123,Time:123})),plan:{Hours:6,Keep:2,Next:123}};
  return {ok:true,json:async()=>result};
};
w.eval(fs.readFileSync(require.resolve('../internal/webui/static/backup.js'),'utf8'));
const q=s=>w.document.querySelector(s),tick=()=>new Promise(r=>setImmediate(r));
(async()=>{
  q('#backup-open').click();await tick();assert.ok(q('dialog').open);assert.equal(q('#bk-hours').value,'6');assert.equal(q('img'),null);
  q('#bk-save').click();await tick();assert.equal(calls[1][1].keep,2);
  const rows=w.document.querySelectorAll('#bk-list section');assert.equal(rows.length,2);assert.equal(rows[1].querySelectorAll('option').length,1);
  const buttons=rows[0].querySelectorAll('button');buttons[2].click();await tick();assert.equal(rows[0].querySelector('article').hidden,false);
  buttons[4].click();await tick();assert.equal(q('code').textContent,`sbx --restore ${id} config`);
  const scope=q('article select');scope.value='db';scope.dispatchEvent(new w.Event('change'));assert.equal(q('code').textContent,'');
  q('#bk-pass').value='secret';q('#bk-close').click();assert.equal(q('#bk-pass').value,'');
  console.log('backup UI OK');w.close();
})().catch(e=>{console.error(e);process.exitCode=1;});
