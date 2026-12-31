'use strict';
const {JSDOM}=require('jsdom');
const fs=require('node:fs'),assert=require('node:assert/strict');
const asset=name=>fs.readFileSync(`${__dirname}/../internal/webui/static/tma.${name}`,'utf8');
(async()=>{
 const {window:w}=new JSDOM(asset('html'),{runScripts:'outside-only'});
 try{
  let days=[{day:'<img>',rx:1,tx:1},{day:'today',rx:2,tx:2}];
  w.fetch=async()=>({ok:true,json:async()=>({days,ready:true})});
  const src=asset('js');assert.doesNotMatch(src,/style\s*=/i);
  w.eval(src);await new Promise(setImmediate);
  assert.deepEqual([...w.document.querySelectorAll('.bar')].map(i=>i.style.width),['100%','50%']);
  assert.equal(w.document.querySelector('#daily img'),null);
  days=[];w.document.getElementById('refresh').click();await new Promise(setImmediate);
  assert.equal(w.document.getElementById('daily').textContent,'暂无记录');console.log('✓ TMA daily bars');
 }finally{w.close()}
})().catch(e=>{console.error(e);process.exitCode=1});
