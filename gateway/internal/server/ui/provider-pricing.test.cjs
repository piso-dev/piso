const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const { JSDOM } = require('jsdom');
const html = fs.readFileSync(`${__dirname}/index.html`, 'utf8');
const script = html.match(/<script>([\s\S]*?)<\/script>/)[1];
new vm.Script(script);
const block = script.slice(script.indexOf('      async function providerPricing('), script.indexOf('      function renderTraffic()'));
function harness(t, automatic=true) {
 const dom = new JSDOM('<section id="content"></section>');t.after(()=>dom.window.close());
 const document=dom.window.document;
 const esc=v=>String(v??'').replaceAll('&','&amp;').replaceAll('<','&lt;').replaceAll('"','&quot;');
 const calls=[];
 const result={automatic,state:{fetchedAt:1,error:'Refresh failed'},prices:[{model:'model',input:0,output:2,source:'manual',stale:true}]};
 let submit;
 const sandbox={Map,Set,Date,Number,enc:encodeURIComponent,esc,
  data:{provider:{providers:[{id:'piso-test',name:'Test',models:['model','missing']}]}},
  api:async (...args)=>{calls.push(args);return result},
  button:(label,action,id)=>`<button data-action="${action}" data-id="${id}">${label}</button>`,
  mountDialog:(title,body)=>{document.querySelector('#content').innerHTML=`<h2>${esc(title)}</h2>${body}`},
  field:(id,label,value)=>`<label>${label}<input name="${id}" value="${esc(value)}"></label>`,
  formDialog:(title,desc,fields,cta,callback)=>{document.querySelector('#content').innerHTML=fields;submit=callback},
  action:()=>{throw Error('pricing event fell through')},errorDialog:e=>{throw e},document,
 };
 vm.createContext(sandbox);vm.runInContext(block,sandbox);
 const event=script.slice(script.indexOf('      document.addEventListener("click", async (e) => {'),script.indexOf('      $(".skip").addEventListener'));
 vm.runInContext(event,sandbox);
 return {document,calls,result,run:code=>vm.runInContext(code,sandbox),submit:values=>submit(values)};
}
test('provider pricing shows rates, unknowns, stale source and refresh',async t=>{
 const h=harness(t);await h.run('providerPricing("piso-test")');
 assert.match(h.document.body.textContent,/Automatic pricing from OpenRouter/);
 assert.match(h.document.body.textContent,/Manual override \(stale\)/);
 assert.match(h.document.body.textContent,/Unknown/);
 const row=[...h.document.querySelectorAll('tbody tr')].find(row=>row.querySelector('th').textContent==='model');
 assert.equal(row.querySelector('td').textContent,'$0');
 assert.equal(h.document.querySelector('[role=alert]').textContent,'Refresh failed');
 await h.run('providerPricing("piso-test",true)');assert.equal(h.calls.at(-1)[1],'POST');
 h.document.querySelector('[data-action=provider-price-reset]').click();
 await new Promise(setImmediate);
 assert.equal(h.calls.at(-2)[1],'DELETE');assert.equal(h.calls.at(-2)[2].model,'model');
});
test('manual override editor preloads and writes provider-bound rates',async t=>{
 const h=harness(t);await h.run('providerPriceEdit("piso-test","model")');
 assert.equal(h.document.querySelector('[name=input]').value,'0');
 assert.equal(h.document.querySelector('[name=provider]'),null);
 await h.submit({model:'model',input:'3',output:'6',cacheRead:'',cacheWrite:''});
 assert.equal(h.calls.at(-1)[0],'pi-provider/pricing?id=piso-test');
 assert.equal(h.calls.at(-1)[2].input,3);
 assert.equal(h.calls.at(-1)[2].cacheRead,undefined);
});
test('unsupported providers offer manual rates, Traffic offers no pricing editor',async t=>{
 const h=harness(t,false);await h.run('providerPricing("piso-test")');
 assert.match(h.document.body.textContent,/Automatic pricing unavailable/);
 assert.equal(h.document.querySelector('[data-action=provider-pricing-refresh]'),null);
 assert.ok(h.document.querySelector('[data-action=provider-price-add]'));
 assert.doesNotMatch(script,/usage-price|Set model pricing|usagePriceDialog/);
 assert.match(script,/button\("Pricing", "provider-pricing", p.id/);
});
