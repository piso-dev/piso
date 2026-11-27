const {test} = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const {JSDOM} = require('jsdom');
const html = fs.readFileSync(`${__dirname}/index.html`, 'utf8');
const script = html.match(/<script>([\s\S]*?)<\/script>/)[1];
const tick = () => new Promise(resolve => setTimeout(resolve, 25));

test('full dashboard navigates worker focus, scopes Add, and clears back to vault', async t => {
 const dom=new JSDOM(html.replace(/<script>[\s\S]*<\/script>/,''), {url:'http://piso.local/#/access/secrets',runScripts:'outside-only',pretendToBeVisual:true});
 t.after(()=>dom.window.close());
 const w=dom.window,doc=w.document;
 w.HTMLElement.prototype.scrollIntoView=()=>{};
 w.scrollTo=()=>{};w.EventSource=class{addEventListener(){}};w.setInterval=()=>0;
 w.HTMLDialogElement.prototype.showModal=function(){this.open=true};
 w.HTMLDialogElement.prototype.close=function(){this.open=false};
 const secrets=[
  {id:'a',name:'Alpha',envKey:'ALPHA_KEY',placeholder:'piso_alpha',workers:['alpha'],allowedHosts:['api.test']},
  {id:'b',name:'Beta',envKey:'BETA_KEY',placeholder:'piso_beta',workers:['beta']},
  {id:'s',name:'Shared',envKey:'SHARED_KEY',placeholder:'piso_shared',workers:[]},
 ];
 w.fetch=async path=>({ok:true,status:200,json:async()=>path.endsWith('/secrets')?secrets:path.endsWith('/workers')?[{slug:'alpha',name:'piso-worker-alpha'},{slug:'beta',name:'piso-worker-beta'}]:path.endsWith('/asks')?{asks:[]}:path.endsWith('/technocore')?{status:'unpaired'}:path.endsWith('/health')?{}:[]});
 w.eval(script);await tick();
 assert.equal(doc.querySelectorAll('#content .record').length,3);
 const input=doc.querySelector('#secretWorkerInput');
 assert.equal(doc.querySelector('.toolbar').firstElementChild.id,'secretWorkerFilter');
 input.focus();input.value='alp';input.dispatchEvent(new w.Event('input'));
 assert.equal(doc.querySelector('#secretWorkerOptions li').textContent,'alpha');
 input.dispatchEvent(new w.KeyboardEvent('keydown',{key:'ArrowDown',cancelable:true}));
 input.dispatchEvent(new w.KeyboardEvent('keydown',{key:'Enter',cancelable:true}));
 await tick();
 assert.equal(w.location.hash,'#/access/secrets?worker=alpha');
 assert.equal(doc.querySelector('[data-action="section"][data-id="secrets"]').getAttribute('aria-pressed'),'true');
 assert.equal(doc.querySelectorAll('#content .record').length,2);
 doc.querySelector('[data-action="worker-secret-add"]').click();await tick();
 assert.equal(doc.querySelector('#dialog').open,true);
 assert.equal(doc.querySelector('#workerScope'),null);
 doc.querySelector('[data-action="close"]').click();await tick();
 doc.querySelector('[data-action="secret-worker-clear"]').click();await tick();
 assert.equal(w.location.hash,'#/access/secrets');
 assert.equal(doc.querySelector('#secretWorkerInput').value,'');
 assert.equal(doc.querySelectorAll('#content .record').length,3);
 assert.ok(doc.querySelector('[data-action="secret-add"]'));
});
