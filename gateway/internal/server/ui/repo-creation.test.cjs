// Run with jsdom installed: NODE_PATH=<node_modules> node --test repo-creation.test.cjs
const {test}=require('node:test');
const assert=require('node:assert/strict');
const fs=require('node:fs');
const {JSDOM}=require('jsdom');
const html=fs.readFileSync(`${__dirname}/index.html`,'utf8');
const script=html.match(/<script>([\s\S]*?)<\/script>/)[1];
const tick=()=>new Promise(resolve=>setTimeout(resolve,20));
const proposal={id:'repo-1',revision:1,status:'proposed',owner:'acme',ownerType:'organization',name:'new',baseURL:'https://git.test',visibility:'private',rationale:'New <application>',slug:'demo',automatic:false};
async function harness(t,{rows=[proposal],paired=true}={}){
 const dom=new JSDOM(html.replace(/<script>[\s\S]*<\/script>/,''),{url:'http://piso.local/#/tasks',runScripts:'outside-only',pretendToBeVisual:true});t.after(()=>dom.window.close());
 const w=dom.window;w.scrollTo=()=>{};w.EventSource=class{addEventListener(){}};w.setInterval=()=>0;
 w.HTMLDialogElement.prototype.showModal=function(){this.open=true};w.HTMLDialogElement.prototype.close=function(){this.open=false};w.AbortSignal.timeout=()=>new w.AbortController().signal;
 const calls=[];
 w.fetch=async(path,options={})=>{
  calls.push({path,options});let result=[];let ok=true,status=200;
  if(path.endsWith('/health'))result={};
  else if(path.endsWith('/technocore'))result={status:paired?'active':'unpaired'};
  else if(path.endsWith('/asks'))result={asks:[]};
  else if(path.includes('group='))result={tasks:[],nextCursor:null};
  else if(path.endsWith('/git/repo-creations'))result=rows.filter(r=>!r.automatic);
  else if(path.endsWith('/approve')){
   const body=JSON.parse(options.body);assert.equal(body.expectedRevision,1);
   const error='Git server denied repository creation (HTTP 403). Check the token scopes and account permissions.';
   rows=[{...proposal,status:'failed',approved:true,retryable:true,revision:3,error}];result={error,request:rows[0]};ok=false;status=502;
  }else if(path.endsWith('/retry')){assert.equal(JSON.parse(options.body).expectedRevision,3);rows=[{...proposal,status:'created',approved:true,revision:5,repository:{cloneURL:'https://git.test/acme/new.git'}}];result=rows[0]}
  return{ok,status,json:async()=>result};
 };
 w.eval(script);await tick();await tick();return{w,doc:w.document,calls};
}
test('kanban approval displays permission failure inline and offers explicit retry',async t=>{
 const h=await harness(t);const button=h.doc.querySelector('[data-action="repo-approve"]');assert.ok(button);
 const card=button.closest('.card');assert.match(card.textContent,/Repository creation/);assert.match(card.textContent,/private/);assert.match(card.textContent,/https:\/\/git.test/);assert.equal(card.querySelector('application'),null);
 button.click();await tick();await tick();
 assert.match(h.doc.querySelector('[data-key="repo-repo-1"] [role="alert"]').textContent,/HTTP 403/);
 assert.match(h.doc.querySelector('[data-key="repo-repo-1"]').textContent,/Approved · Creation failed/);
 h.doc.querySelector('[data-action="repo-retry"]').click();await tick();await tick();
 const created=h.doc.querySelector('[data-key="repo-repo-1"]');assert.equal(created.closest('.column').getAttribute('aria-label'),'Finished');assert.match(created.textContent,/https:\/\/git.test\/acme\/new.git/);
 assert.equal(h.calls.filter(c=>c.path.endsWith('/approve')).length,1);
});
test('automatic requests never render proposal cards',async t=>{
 const h=await harness(t,{rows:[{...proposal,automatic:true,status:'created'}]});assert.equal(h.doc.querySelector('[data-key="repo-repo-1"]'),null);
});
test('gateway-local proposals remain actionable without coordinator pairing',async t=>{
 const h=await harness(t,{paired:false});assert.ok(h.doc.querySelector('[data-action="repo-approve"]'));
});
test('unknown outcomes have no retry button',async t=>{
 const h=await harness(t,{rows:[{...proposal,status:'unknown',error:'Inspect the Git server; do not retry.'}]});assert.match(h.doc.querySelector('[data-key="repo-repo-1"]').textContent,/Inspect the Git server/);assert.equal(h.doc.querySelector('[data-action="repo-retry"]'),null);
});
