const {test} = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const {JSDOM} = require('jsdom');
const html = fs.readFileSync(`${__dirname}/index.html`, 'utf8');
const script = html.match(/<script>([\s\S]*)<\/script>/)[1];
const slice = (a,b) => script.slice(script.indexOf(a), script.indexOf(b));
function harness(t) {
 const dom = new JSDOM('<div id="content"></div><span id="resultCount"></span>', {url:'http://piso.local/#/access/git'});
 t.after(()=>dom.window.close());
 const calls=[];
 dom.window.scrollTo=()=>{};
 const sandbox={window:dom.window,document:dom.window.document,URL, $:s=>dom.window.document.querySelector(s), matches:()=>true,list:()=>[],
  mountDialog:(title,html)=>{sandbox.dialog={title,html}},
  api:async(path,method,body)=>{calls.push({path,method,body});return {}},changed:async()=>{},notify:()=>{},count:()=>{},
  renderContent:()=>vm.runInContext('renderGit("")',ctx)};
 const ctx=vm.createContext(sandbox);
 vm.runInContext([slice('const esc =','const endpoints'),slice('function badge(','function facts('),slice('function empty(','function record('),slice('function replaceContent(','function count('),slice('const gitCapabilities =','      const intros = {')].join('\n'),ctx);
 const run=s=>vm.runInContext(s,ctx);
 const field=(name,value)=>{
  const el=dom.window.document.querySelector(`[data-git-field="${name}"]`);
  assert.ok(el,`field ${name} rendered`);
  if(el.type==='checkbox') el.checked=value; else el.value=value;
  el.dispatchEvent(new dom.window.Event('input',{bubbles:true}));
  el.dispatchEvent(new dom.window.Event('change',{bubbles:true}));
 };
 return {dom,run,field,calls,sandbox};
}
const connection={id:'git-1',name:'Gitea',envKey:'TEA_TOKEN',workers:['demo'],config:{provider:'gitea',baseURL:'https://git.example.test',hints:{}}};

test('editing an existing connection sends the replacement token', async t => {
 const h=harness(t); h.sandbox.list=()=>[connection];
 h.run('gitStart("git-1")');
 h.field('token','new-token');
 h.run('gitGo(1)'); h.run('gitGo(2)'); h.field('confirmHost',true); h.run('gitGo(3)');
 await h.run('gitSave()');
 assert.equal(h.calls.length,1,'one save call');
 assert.equal(h.calls[0].method,'PUT');
 assert.equal(h.calls[0].path,'git/git-1');
 assert.equal(h.calls[0].body.token,'new-token','replacement token must travel');
});

test('editing sends an admin token when entered', async t => {
 const h=harness(t); h.sandbox.list=()=>[{...connection,adminTokenSet:true}];
 h.run('gitStart("git-1")');
 assert.equal(h.dom.window.document.querySelector('[data-git-field="adminToken"]').value,'','stored admin token is never rendered');
 h.field('adminToken','admin-token');
 h.run('gitGo(1)'); h.run('gitGo(2)'); h.field('confirmHost',true); h.run('gitGo(3)');
 await h.run('gitSave()');
 assert.equal(h.calls.length,1,'one save call');
 assert.equal(h.calls[0].body.adminToken,'admin-token','admin token must travel');
});

test('editing without host confirmation does not save the token', async t => {
 const h=harness(t); h.sandbox.list=()=>[connection];
 h.run('gitStart("git-1")');
 h.field('token','new-token');
 h.run('gitGo(1)'); h.run('gitGo(2)'); h.run('gitGo(3)');
 const err = h.dom.window.document.body.textContent.match(/Confirm the credential destinations/);
 assert.ok(err, 'show why save is blocked');
 await h.run('gitSave()');
 assert.equal(h.calls.length, 0, 'no request before destination confirmation');
});
