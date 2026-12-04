// Run with jsdom installed: NODE_PATH=<node_modules> node --test dns-change.test.cjs
const {test}=require('node:test');
const assert=require('node:assert/strict');
const fs=require('node:fs');
const {JSDOM}=require('jsdom');
const html=fs.readFileSync(`${__dirname}/index.html`,'utf8');
const script=html.match(/<script>([\s\S]*?)<\/script>/)[1];
const tick=()=>new Promise(resolve=>setTimeout(resolve,20));
const proposal={
 id:'dns-1',revision:1,status:'proposed',domain:'example.com',slug:'demo',baseRevision:'abc',
 rationale:'Point www at the new host',
 records:[{name:'@',type:'A',address:'203.0.113.1',ttl:1800},{name:'www',type:'CNAME',address:'example.com.',ttl:3600}],
 changes:[
  {action:'add',after:{name:'www',type:'CNAME',address:'example.com.',ttl:3600}},
  {action:'delete',before:{name:'old',type:'A',address:'203.0.113.2'}},
  {action:'modify',before:{name:'@',type:'A',address:'203.0.113.1'},after:{name:'@',type:'A',address:'203.0.113.99'}},
 ],
};
async function harness(t,{rows=[proposal]}={}){
 const dom=new JSDOM(html.replace(/<script>[\s\S]*<\/script>/,''),{url:'http://piso.local/#/tasks',runScripts:'outside-only',pretendToBeVisual:true});t.after(()=>dom.window.close());
 const w=dom.window;w.scrollTo=()=>{};w.EventSource=class{addEventListener(){}};w.setInterval=()=>0;
 w.HTMLDialogElement.prototype.showModal=function(){this.open=true};w.HTMLDialogElement.prototype.close=function(){this.open=false};w.AbortSignal.timeout=()=>new w.AbortController().signal;
 const calls=[];
 w.fetch=async(path,options={})=>{
  calls.push({path,options});let result=[];let ok=true,status=200;
  if(path.endsWith('/health'))result={};
  else if(path.endsWith('/technocore'))result={status:'unpaired'};
  else if(path.endsWith('/asks'))result={asks:[]};
  else if(path.includes('group='))result={tasks:[],nextCursor:null};
  else if(path.endsWith('/namecheap/dns-changes'))result=rows;
  else if(path.endsWith('/approve')){
   const body=JSON.parse(options.body);assert.equal(body.expectedRevision,1);
   const error='namecheap namecheap.domains.dns.setHosts failed: Namecheap did not report success';
   rows=[{...proposal,status:'failed',approved:true,retryable:true,revision:3,error}];result={error,request:rows[0]};ok=false;status=502;
  }else if(path.endsWith('/retry')){assert.equal(JSON.parse(options.body).expectedRevision,3);rows=[{...proposal,status:'applied',approved:true,revision:5}];result=rows[0]}
  return{ok,status,json:async()=>result};
 };
 w.eval(script);await tick();await tick();return{w,doc:w.document,calls};
}
test('a proposed DNS change shows its diff and the approval posts the exact revision',async t=>{
 const h=await harness(t);
 const button=h.doc.querySelector('[data-action="dns-approve"]');
 assert.ok(button,'approve button missing');
 const card=button.closest('.card');
 assert.match(card.textContent,/Replace DNS for example.com/);
 assert.match(card.textContent,/Point www at the new host/);
 assert.equal(card.querySelector('application'),null);
 // The diff is a table with one row per changed record, not a collapsed
 // name+type summary, so several values at one name stay distinct.
 const table=card.querySelector('table.dns-diff');
 assert.ok(table,'the diff renders as a table');
 const header=[...table.querySelectorAll('thead th')].map(th=>th.textContent.trim());
 assert.deepEqual(header,['Change','Record','Value','TTL / pref']);
 const rows=[...table.querySelectorAll('tbody tr')].map(tr=>[...tr.children].map(td=>td.textContent.trim()));
 assert.deepEqual(rows,[
  ['add','www CNAME','example.com.','ttl 3600'],
  ['delete','old A','203.0.113.2',''],
  ['change','@ A','203.0.113.1 → 203.0.113.99',''],
 ]);
 button.click();await tick();await tick();
 const failed=h.doc.querySelector('[data-key="dns-dns-1"]');
 assert.match(failed.querySelector('[role="alert"]').textContent,/did not report success/);
 assert.match(failed.textContent,/Approved · Write failed/);
 assert.ok(failed.querySelector('[data-action="dns-retry"]'));
 h.doc.querySelector('[data-action="dns-retry"]').click();await tick();await tick();
 const applied=h.doc.querySelector('[data-key="dns-dns-1"]');
 assert.equal(applied.closest('.column').getAttribute('aria-label'),'Finished');
 assert.equal(h.calls.filter(c=>c.path.endsWith('/approve')).length,1);
});
test('a DNS change carries the reason a destination cannot be written',async t=>{
 const h=await harness(t,{rows:[{...proposal,status:'failed',retryable:false,revision:4,error:'dns records changed since they were read'}]});
 const card=h.doc.querySelector('[data-key="dns-dns-1"]');
 assert.match(card.textContent,/dns records changed since they were read/);
 assert.equal(card.querySelector('[data-action="dns-retry"]'),null);
});
