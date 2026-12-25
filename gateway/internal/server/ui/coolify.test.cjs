const {test} = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const {JSDOM} = require('jsdom');
const html = fs.readFileSync(`${__dirname}/index.html`, 'utf8');
const script = html.match(/<script>([\s\S]*)<\/script>/)[1];
const slice = (a,b) => script.slice(script.indexOf(a), script.indexOf(b));
const mainScript = html.match(/<script>([\s\S]*?)<\/script>/)[1];
function harness(t) {
 const dom = new JSDOM('<div id="content"></div><span id="resultCount"></span>', {url:'http://piso.test/#/access/coolify'});
 t.after(()=>dom.window.close());
 const calls = [];
 const sandbox = {
  window: dom.window,
  document: dom.window.document,
  URL,
  crypto: {randomUUID: () => 'uuid'},
  $: (sel) => dom.window.document.querySelector(sel),
  $$: (sel) => [...dom.window.document.querySelectorAll(sel)],
  matches: () => true,
  list: () => [],
  mountDialog: (title, body) => { sandbox.dialog = {title, html: body}; },
  api: async (path, method, body) => { calls.push({path, method, body}); return {}; },
  changed: async () => {},
  notify: () => {},
  count: () => {},
  renderContent: () => vm.runInContext('renderCoolify("")', ctx),
 };
 const ctx = vm.createContext(sandbox);
 vm.runInContext([
  slice('const esc =', 'const endpoints'),
  slice('function badge(', 'function facts('),
  slice('function empty(', 'function record('),
  slice('function replaceContent(', 'function count('),
  slice('const gitCapabilities =', '      const intros = {'),
 ].join('\n'), ctx);
 const run = (s) => vm.runInContext(s, ctx);
 const field = (name, value) => {
  const el = dom.window.document.querySelector(`[data-coolify-field="${name}"]`);
  assert.ok(el, `field ${name} rendered`);
  if (el.type === 'checkbox') el.checked = value; else el.value = value;
  el.dispatchEvent(new dom.window.Event('input', {bubbles: true}));
  el.dispatchEvent(new dom.window.Event('change', {bubbles: true}));
 };
 return {dom, run, field, calls, sandbox};
}
test('Coolify wizard traverses all panels, preserves the draft and saves', async (t) => {
 const h = harness(t);
 h.run('coolifyStart()');
 h.field('name', 'Production');
 h.field('token', 'secret-token');
 h.field('workers', 'alpha, beta');
 const token = h.dom.window.document.querySelector('[data-coolify-field="token"]');
 h.run('renderCoolify("")');
 assert.equal(h.dom.window.document.querySelector('[data-coolify-field="token"]'), token);
 h.run('coolifyGo(1)');
 assert.equal(h.dom.window.document.querySelector('#coolify-step-title').textContent, 'Instance');
 h.field('baseURL', 'https://coolify.example.test');
 h.field('confirmHost', true);
 h.run('coolifyGo(2)');
 assert.equal(h.dom.window.document.querySelector('#coolify-step-title').textContent, 'Capability hints');
 const hint = h.dom.window.document.querySelector('[data-coolify-hint="deploy"]');
 hint.value = 'denied';
 hint.dispatchEvent(new h.dom.window.Event('input', {bubbles: true}));
 await h.run('coolifySave()');
 assert.equal(h.calls.length, 1);
 assert.equal(h.calls[0].path, 'coolify');
 assert.equal(h.calls[0].method, 'POST');
 assert.equal(h.calls[0].body.token, 'secret-token');
 assert.equal(h.calls[0].body.config.baseURL, 'https://coolify.example.test');
 assert.equal(h.calls[0].body.config.hints.deploy, 'denied');
 assert.deepEqual([...h.calls[0].body.workers], ['alpha', 'beta']);
 assert.equal(h.run('coolifyDraft'), null);
});
test('Coolify wizard validates the token and the instance URL', async (t) => {
 const h = harness(t);
 h.run('coolifyStart()');
 h.run('coolifyGo(1)');
 assert.match(h.dom.window.document.body.textContent, /Enter a connection name/);
 h.field('name', 'Production');
 h.field('token', 'secret-token');
 h.run('coolifyGo(1)');
 h.field('baseURL', 'http://coolify.example.test');
 h.run('coolifyGo(2)');
 assert.match(h.dom.window.document.body.textContent, /HTTPS/);
 h.field('baseURL', 'https://coolify.example.test');
 h.run('coolifyGo(2)');
 assert.match(h.dom.window.document.body.textContent, /Confirm the credential destination/);
 h.field('confirmHost', true);
 h.run('coolifyGo(2)');
 assert.equal(h.dom.window.document.querySelector('#coolify-step-title').textContent, 'Capability hints');
});
test('Coolify wizard repaints errors and keeps the token after a failed save', async (t) => {
 const h = harness(t);
 h.sandbox.api = async () => { throw new Error('Save failed'); };
 h.run('coolifyStart()');
 h.field('name', 'Production');
 h.field('token', 'secret-token');
 h.run('coolifyGo(1)');
 h.field('baseURL', 'https://coolify.example.test');
 h.field('confirmHost', true);
 h.run('coolifyGo(2)');
 await h.run('coolifySave()');
 assert.match(h.dom.window.document.body.textContent, /Save failed/);
 h.run('coolifyGo(0)');
 assert.equal(h.dom.window.document.querySelector('[data-coolify-field="token"]').value, 'secret-token');
});
test('Coolify rows separate metadata and actions and open capability hints in a modal', (t) => {
 const h = harness(t);
 h.sandbox.list = () => [{id:'coolify-1', name:'Production', workers:['alpha'], config:{baseURL:'https://coolify.example.test', hints:{read:'allowed', deploy:'denied'}}}];
 h.run('renderCoolify("")');
 const doc = h.dom.window.document;
 assert.equal(doc.querySelector('.git-record-head h3').textContent, 'Production');
 assert.deepEqual([...doc.querySelectorAll('.git-record-meta dt')].map((el) => el.textContent), ['Instance URL', 'Credential', 'Worker scope']);
 assert.equal(doc.querySelectorAll('.git-record-workers span').length, 1);
 assert.equal(doc.querySelector('[data-action="coolify-probe"]').textContent, 'Test connection');
 assert.equal(doc.querySelector('[data-action="coolify-capabilities"]').getAttribute('aria-haspopup'), 'dialog');
 h.run('coolifyShowCapabilities("coolify-1")');
 assert.equal(h.sandbox.dialog.title, 'Capability hints');
 const body = new JSDOM(h.sandbox.dialog.html);
 t.after(() => body.window.close());
 assert.equal(body.window.document.querySelectorAll('.git-capabilities-list > div').length, 2);
 assert.match(body.window.document.body.textContent, /not verified or enforced by Piso/);
});
test('Coolify hints default to unknown and empty worker scope means all workers', (t) => {
 const h = harness(t);
 h.sandbox.list = () => [{id:'coolify-1', name:'Production', workers:[], config:{baseURL:'https://coolify.example.test'}}];
 h.run('renderCoolify("")');
 assert.equal(h.dom.window.document.querySelector('.git-record-workers').textContent, 'All workers');
 h.run('coolifyShowCapabilities("coolify-1")');
 assert.equal((h.sandbox.dialog.html.match(/<dd>Unknown<\/dd>/g) || []).length, 2);
});
test('Coolify connection test shows loading, failure and success', (t) => {
 const h = harness(t);
 h.sandbox.list = () => [{id:'coolify-1', name:'Production', workers:['alpha'], config:{baseURL:'https://coolify.example.test'}}];
 h.run('coolifyProbes.set("coolify-1", {loading:true}); renderCoolify("")');
 const doc = h.dom.window.document;
 assert.equal(doc.querySelector('[data-action="coolify-probe"]').disabled, true);
 assert.equal(doc.querySelector('.git-probe-result').getAttribute('aria-busy'), 'true');
 h.run('coolifyProbes.set("coolify-1", {error:"Access <denied>"}); renderCoolify("")');
 assert.equal(doc.querySelector('[role="alert"]').textContent, 'Access <denied>');
 h.run('coolifyProbes.set("coolify-1", {ok:true, applications:3}); renderCoolify("")');
 assert.match(doc.body.textContent, /3 applications listed/);
});
test('changing the Coolify destination clears confirmation', (t) => {
 const h = harness(t);
 h.run('coolifyStart()');
 h.field('name', 'Production');
 h.field('token', 'secret-token');
 h.run('coolifyGo(1)');
 h.field('confirmHost', true);
 h.field('baseURL', 'https://other.example.test');
 assert.equal(h.run('coolifyDraft.confirmHost'), false);
});
test('dashboard scripts parse and expose the Coolify tab', () => {
 const scripts = [...html.matchAll(/<script>([\s\S]*?)<\/script>/g)];
 for (const [, source] of scripts) assert.doesNotThrow(() => new vm.Script(source));
 assert.match(html, /parts\[1\] === "coolify"[\s\S]*?coolifyDraft = null/);
 assert.match(html, /\[\"coolify\", \"Coolify\",/);
 assert.match(html, /if \(sub === "coolify"\) return renderCoolify\(intro\)/);
});

// Full-page smoke test: the real script, real markup, stubbed transport.
const tick = () => new Promise((resolve) => setTimeout(resolve, 20));
async function page(t) {
 const dom = new JSDOM(html.replace(/<script>[\s\S]*<\/script>/, ''), {
  url: 'http://piso.local/#/access/coolify', runScripts: 'outside-only', pretendToBeVisual: true,
 });
 t.after(() => dom.window.close());
 const w = dom.window;
 w.scrollTo = () => {};
 w.EventSource = class { addEventListener() {} };
 w.AbortSignal.timeout = () => new w.AbortController().signal;
 w.setInterval = () => 0;
 const calls = [];
 w.fetch = async (path, options = {}) => {
  calls.push({ path, method: options.method || 'GET' });
  let result = [];
  if (path.endsWith('/health')) result = {};
  else if (path.endsWith('/technocore')) result = { ready: true };
  else if (path.endsWith('/asks')) result = { asks: [] };
  return { ok: true, status: 200, json: async () => result };
 };
 w.eval(mainScript);
 await tick();
 return { w, calls };
}
test('the Coolify tab is reachable from the access strip and loads its connections', async (t) => {
 const { w, calls } = await page(t);
 const tab = w.document.querySelector('[data-action="section"][data-id="coolify"]');
 assert.ok(tab, 'the access strip carries a Coolify tab');
 assert.ok(tab.dataset.tip);
 tab.click();
 await tick();
 assert.equal(w.location.hash, '#/access/coolify');
 assert.match(w.document.querySelector('#content').textContent, /Coolify API connections/);
 assert.ok(calls.some((c) => c.path === '/api/v1/coolify' && c.method === 'GET'), 'the tab fetches its connections');
});

test('Check instance probes the URL and sends the token only after confirmation', async (t) => {
 const h = harness(t);
 h.run('coolifyStart()');
 h.field('name', 'Production');
 h.field('token', 'secret-token');
 h.run('coolifyGo(1)');
 h.field('baseURL', 'https://coolify.example.test');
 const calls = [];
 h.sandbox.api = async (path, method, body) => { calls.push({path, method, body}); return {state: 'ok', host: 'coolify.example.test', version: 'v4.0.0'}; };
 await h.run('coolifyCheckInstance()');
 assert.equal(calls.length, 1);
 assert.equal(calls[0].path, 'coolify/probe');
 assert.equal(calls[0].method, 'POST');
 assert.equal(calls[0].body.token, '', 'the token must not be sent before confirmation');
 assert.match(h.dom.window.document.querySelector('.git-probe-result').textContent, /v4\.0\.0/);
 // After confirmation the same button verifies the token.
 h.field('confirmHost', true);
 await h.run('coolifyCheckInstance()');
 assert.equal(calls[1].body.token, 'secret-token');
});
test('changing the Coolify URL clears a previous instance check', async (t) => {
 const h = harness(t);
 h.sandbox.api = async () => ({state: 'ok', host: 'coolify.example.test'});
 h.run('coolifyStart()');
 h.field('name', 'Production');
 h.field('token', 'secret-token');
 h.run('coolifyGo(1)');
 h.field('baseURL', 'https://coolify.example.test');
 await h.run('coolifyCheckInstance()');
 assert.ok(h.dom.window.document.querySelector('.git-probe-result'));
 h.field('baseURL', 'https://other.example.test');
 assert.equal(h.run('coolifyDraft.check'), null);
 assert.equal(h.dom.window.document.querySelector('.git-probe-result'), null);
});
test('Check instance reports a wrong URL instead of a generic failure', async (t) => {
 const h = harness(t);
 h.sandbox.api = async () => ({state: 'unreachable', host: 'nope.example.test', message: 'host not found'});
 h.run('coolifyStart()');
 h.field('name', 'Production');
 h.field('token', 'secret-token');
 h.run('coolifyGo(1)');
 h.field('baseURL', 'https://nope.example.test');
 await h.run('coolifyCheckInstance()');
 assert.equal(h.dom.window.document.querySelector('[role="alert"]').textContent, 'host not found');
});

const flush = () => new Promise((resolve) => setTimeout(resolve, 0));
test('Coolify card shows connection details first and loads servers', async (t) => {
 const h = harness(t);
 h.sandbox.list = () => [{id:'coolify-1', name:'Production', workers:['alpha'], config:{baseURL:'https://coolify.example.test'}}];
 h.sandbox.api = async (path) => {
  h.calls.push({path});
  if (path === 'coolify/coolify-1/servers')
   return {servers:[{uuid:'srv-1', name:'db', ipEnv:'SERVER_1_IP', ipValue:'10.0.0.2', roles:[{name:'database', description:'primary DB'}]}]};
  return {};
 };
 h.run('renderCoolify("")');
 await flush();
 const doc = h.dom.window.document;
 assert.deepEqual([...doc.querySelectorAll('.git-record-meta dt')].map((el) => el.textContent), ['Instance URL', 'Credential', 'Worker scope']);
 assert.ok(doc.querySelector('[data-action="coolify-edit"]'), 'token controls stay at the top');
 assert.equal(doc.querySelectorAll('.server-block').length, 1);
 assert.equal(doc.querySelector('.server-name').textContent, 'db');
 assert.equal(doc.querySelector('[data-field="ipEnv"]').value, 'SERVER_1_IP');
 assert.equal(doc.querySelector('[data-field="ipValue"]').value, '10.0.0.2');
 assert.equal(doc.querySelector('.role-name').textContent, 'database');
 assert.equal(doc.querySelector('.role-desc').textContent, 'primary DB');
 assert.ok(doc.querySelector('[data-action="coolify-set-ip"]'));
 assert.ok(doc.querySelector('[data-action="coolify-add-role"]'));
 assert.ok(doc.querySelector('[data-action="coolify-remove-role"]'));
 assert.equal(doc.querySelector('.role-title').textContent, 'Roles');
 assert.ok(doc.querySelector('.role-subtitle'), 'the roles section has a subtitle');
});

test('Coolify add role reads and clears the row inputs', async (t) => {
 const h = harness(t);
 h.sandbox.list = () => [{id:'coolify-1', name:'Production', workers:[], config:{baseURL:'https://coolify.example.test'}}];
 h.sandbox.api = async (path, method, body) => {
  h.calls.push({path, method, body});
  if (path === 'coolify/coolify-1/servers' && (!method || method === 'GET'))
   return {servers:[{uuid:'srv-1', name:'db', roles:[]}]};
  return {};
 };
 h.run('renderCoolify("")');
 await flush();
 const doc = h.dom.window.document;
 doc.querySelector('[data-field="draftName"]').value = 'database';
 doc.querySelector('[data-field="draftDescription"]').value = 'primary DB';
 h.sandbox.addBtn = doc.querySelector('[data-action="coolify-add-role"]');
 await h.run('coolifyAddRole("coolify-1", "srv-1", addBtn)');
 const put = h.calls.filter((c) => c.method === 'PUT').pop();
 assert.deepEqual(JSON.parse(JSON.stringify(put.body.servers[0].roles)), [{name:'database', description:'primary DB'}]);
 assert.equal(doc.querySelector('[data-field="draftName"]').value, '', 'the name field is cleared');
 assert.equal(doc.querySelector('[data-field="draftDescription"]').value, '', 'the description field is cleared');
});

test('Coolify Set writes the IP variable and its server in one call', async (t) => {
 const h = harness(t);
 h.sandbox.list = () => [{id:'coolify-1', name:'Production', workers:[], config:{baseURL:'https://coolify.example.test'}}];
 h.sandbox.api = async (path, method, body) => {
  h.calls.push({path, method, body});
  if (path === 'coolify/coolify-1/servers' && (!method || method === 'GET'))
   return {servers:[{uuid:'srv-1', name:'db', ipEnv:'SERVER_1_IP', ipValue:'10.0.0.2', roles:[]}]};
  return method === 'POST' ? {updated:true, replicated:true} : {};
 };
 h.run('renderCoolify("")');
 await flush();
 await h.run('coolifySetIP("coolify-1", "srv-1")');
 const post = h.calls.find((c) => c.method === 'POST');
 assert.equal(post.path, 'coolify/coolify-1/team-envs');
 assert.deepEqual(JSON.parse(JSON.stringify(post.body)), {uuid:'srv-1', key:'SERVER_1_IP', value:'10.0.0.2'});
 // Saving the topology here would be a second writer for the same row, and it
 // is what dropped the value tag on a server with no stored topology yet.
 assert.equal(h.calls.filter((c) => c.method === 'PUT').length, 0, 'Set must not also save the topology');
 assert.match(h.dom.window.document.body.textContent, /Updated SERVER_1_IP at Coolify/);
});

test('Coolify roles add and remove persist to the topology', async (t) => {
 const h = harness(t);
 h.sandbox.list = () => [{id:'coolify-1', name:'Production', workers:[], config:{baseURL:'https://coolify.example.test'}}];
 h.sandbox.api = async (path, method, body) => {
  h.calls.push({path, method, body});
  if (path === 'coolify/coolify-1/servers' && (!method || method === 'GET'))
   return {servers:[{uuid:'srv-1', name:'db', ipEnv:'SERVER_1_IP', ipValue:'10.0.0.2', roles:[]}]};
  return {};
 };
 h.run('renderCoolify("")');
 await flush();
 h.run('coolifyTopology.get("coolify-1").servers[0].draftName = "database"');
 h.run('coolifyTopology.get("coolify-1").servers[0].draftDescription = "primary DB"');
 await h.run('coolifyAddRole("coolify-1", "srv-1")');
 let put = h.calls.filter((c) => c.method === 'PUT').pop();
 assert.deepEqual(JSON.parse(JSON.stringify(put.body.servers[0].roles)), [{name:'database', description:'primary DB'}]);
 assert.equal(h.dom.window.document.querySelector('.role-name').textContent, 'database');
 await h.run('coolifyRemoveRole("coolify-1", "srv-1", "database")');
 put = h.calls.filter((c) => c.method === 'PUT').pop();
 assert.deepEqual(JSON.parse(JSON.stringify(put.body.servers[0].roles)), []);
});

test('Coolify add role refuses a blank name', async (t) => {
 const h = harness(t);
 h.sandbox.list = () => [{id:'coolify-1', name:'Production', workers:[], config:{baseURL:'https://coolify.example.test'}}];
 h.sandbox.api = async (path, method, body) => {
  h.calls.push({path, method, body});
  if (path === 'coolify/coolify-1/servers' && (!method || method === 'GET'))
   return {servers:[{uuid:'srv-1', name:'db', roles:[]}]};
  return {};
 };
 h.run('renderCoolify("")');
 await flush();
 await h.run('coolifyAddRole("coolify-1", "srv-1")');
 assert.ok(!h.calls.some((c) => c.method === 'PUT'), 'nothing was saved');
 assert.match(h.dom.window.document.body.textContent, /Enter a role name/);
});

test('Coolify IP variables come from Coolify and fill the value by reference', async (t) => {
 const h = harness(t);
 h.sandbox.list = () => [{id:'coolify-1', name:'Production', workers:[], config:{baseURL:'https://coolify.example.test'}}];
 h.sandbox.api = async (path, method, body) => {
  h.calls.push({path, method, body});
  if (path === 'coolify/coolify-1/servers' && (!method || method === 'GET'))
   return {servers:[{uuid:'srv-1', name:'db', ipEnv:'SERVER_1_IP', ipValue:'10.0.0.2', ipEnvExists:true, roles:[]}], ipVariables:[{id:3,key:'SERVER_1_IP',value:'10.0.0.2'},{id:4,key:'SERVER_2_IP',value:'10.0.0.3'}]};
  return {};
 };
 h.run('renderCoolify("")');
 await flush();
 const doc = h.dom.window.document;
 assert.equal(doc.querySelector('[data-field="ipEnv"]').value, 'SERVER_1_IP');
 assert.equal(doc.querySelector('[data-field="ipValue"]').value, '10.0.0.2');
 assert.ok(doc.querySelector('datalist#coolify-ipvars-coolify-1 option[value="SERVER_2_IP"]'), 'the fetched variables populate the reference list');
 const envEl = doc.querySelector('[data-field="ipEnv"]');
 envEl.value = 'SERVER_2_IP';
 envEl.dispatchEvent(new h.dom.window.Event('input', {bubbles: true}));
 assert.equal(doc.querySelector('[data-field="ipValue"]').value, '10.0.0.3', 'the value follows the selected reference');
});
